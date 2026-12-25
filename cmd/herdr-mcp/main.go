package main

import (
	"cmp"
	"context"
	"encoding/json"
	"errors"
	"flag"
	"fmt"
	"log"
	"net"
	"net/http"
	"os"
	"os/signal"
	"slices"
	"strconv"
	"strings"
	"syscall"
	"time"

	"github.com/execution-associates/herdr-mcp/internal/app"
	"github.com/execution-associates/herdr-mcp/internal/hc"
	"github.com/execution-associates/herdr-mcp/internal/herdr"
	"github.com/execution-associates/herdr-mcp/internal/httptransport"
	"github.com/execution-associates/herdr-mcp/internal/mcpserver"
	"github.com/execution-associates/herdr-mcp/internal/service"
	"github.com/modelcontextprotocol/go-sdk/mcp"
)

const version = "0.7.0"

// schemaLoadBudget caps how long a degraded start waits on the Herdr binary
// before falling back to the cached schema.
const schemaLoadBudget = 20 * time.Second

const defaultDenyMethods = "events.subscribe,pane.report_agent,pane.report_agent_session,pane.report_metadata,workspace.report_metadata,pane.clear_agent_authority,pane.release_agent,pane.graphics.*,server.ssh_agent.register"

const hcInstructions = `Each tool calls one herdr-core (hc) method, named with underscores for dots: terminal_list calls terminal.list. A tool named here but missing from your list is off, and only the operator can enable it.

Address terminals by ID (t7), name, or machine/t7 on another machine.

To delegate, call terminal_run without wait, keep working, then call terminal_wait instead of polling. If it times out, wait again; if an agent's status is null, hc can't see its turns, so read its screen. With children, terminal_wait covers one parent; if yours have no parent, wait on each.

To give an agent its first task, call terminal_run with task and without wait. argv is the agent or a template (templates_list); for a template with on, put the task in argv after its name instead. Then check first_message.sent:
- true: it was typed, so don't send it again. Call terminal_wait; if started is false, check the screen too, because the wait can end before the task begins.
- false: it was not typed. Read the screen, and use terminal_send once the agent is ready.
- null: it may have been typed. Read the screen, and send it only if it isn't there.
If terminal_run has no task argument, start the agent without it, call terminal_wait, check the screen, then use terminal_send.
If terminal_run itself fails or times out, look in terminal_list before starting another.

Status blocked means a person is needed: read the screen and ask your user. Don't answer for them with force, terminal_keys or an hc command.

terminal_list includes the user's other work. Clean up (terminal_kill, terminal_rm) only what you started, once it's no longer needed.

server_stop and server_restart affect every terminal, so they are off by default. If missing, tell the user instead of finding another way; if present, use only when asked.

hc's own errors carry a kind and usually a hint.`

type commonFlags struct {
	appTools           bool
	appBinary          string
	experimentalEvents bool // stdio only
	stdio              bool // only stdio speaks as the terminal it runs in
	backend            string
	socket             string
	herdrBinary        string
	allowMethods       string
	denyMethods        string
	concurrency        int
	longConcurrency    int
	queueDepth         int
	outageGrace        time.Duration
	machines           bool
	machineIdle        time.Duration
	schemaRefresh      time.Duration
}

// runtimeBundle is what a successful startup produced, including the parts a
// degraded startup could not verify.
type runtimeBundle struct {
	Server       *mcpserver.Server
	Client       herdr.Backend
	Queue        *herdr.Queue
	Machines     *herdr.Pool
	HerdrVersion string
	Protocol     int
	SchemaDigest string
	Notes        []string
}

func main() {
	log.SetFlags(log.Ldate | log.Ltime | log.LUTC)
	if err := run(os.Args[1:]); err != nil {
		log.Printf("error: %v", err)
		os.Exit(1)
	}
}

func run(arguments []string) error {
	if len(arguments) == 0 {
		return runServe(nil)
	}
	switch arguments[0] {
	case "serve":
		return runServe(arguments[1:])
	case "stdio":
		return runStdio(arguments[1:])
	case "doctor":
		return runDoctor(arguments[1:])
	case "install-service":
		return runInstallService(arguments[1:])
	case "version", "--version", "-version":
		fmt.Println(version)
		return nil
	case "help", "--help", "-h":
		printUsage()
		return nil
	default:
		if strings.HasPrefix(arguments[0], "-") {
			return runServe(arguments)
		}
		printUsage()
		return fmt.Errorf("unknown command %q", arguments[0])
	}
}

func runServe(arguments []string) error {
	flags := flag.NewFlagSet("serve", flag.ContinueOnError)
	flags.SetOutput(os.Stderr)
	common := addCommonFlags(flags)
	httpConfig, allowedHosts := addHTTPFlags(flags, "127.0.0.1:8091")
	addBackendFlag(flags, common)
	if err := flags.Parse(arguments); err != nil {
		return err
	}
	if flags.NArg() != 0 {
		return fmt.Errorf("serve does not accept positional arguments")
	}
	if err := selectBackend(flags, common); err != nil {
		return err
	}
	markHTTPFlags(flags, httpConfig)
	httpConfig.AllowedHosts = splitCSV(*allowedHosts)
	transport, err := httptransport.New(*httpConfig)
	if err != nil {
		return err
	}
	log.Printf("auth: %s", transport.AuthMode())

	ctx, cancel := signal.NotifyContext(context.Background(), os.Interrupt, syscall.SIGTERM)
	defer cancel()
	bundle, err := buildRuntime(ctx, *common, false)
	if err != nil {
		return err
	}
	for _, note := range bundle.Notes {
		log.Printf("startup: %s", note)
	}

	mux := http.NewServeMux()
	mux.Handle("/mcp", bundle.Server.HTTPHandler())
	mux.HandleFunc("/healthz", healthHandler(bundle))

	minimalHealth := http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		w.Header().Set("Content-Type", "application/json")
		status := bundle.Queue.Availability()
		if status.ProtocolMismatch {
			w.WriteHeader(http.StatusServiceUnavailable)
		}
		_ = json.NewEncoder(w).Encode(map[string]bool{"ok": !status.ProtocolMismatch})
	})

	httpServer := &http.Server{
		Addr:              httpConfig.Listen,
		Handler:           transport.Guard(mux, minimalHealth),
		ReadHeaderTimeout: 10 * time.Second,
		IdleTimeout:       2 * time.Minute,
	}
	shutdownDone := make(chan struct{})
	go func() {
		defer close(shutdownDone)
		<-ctx.Done()
		shutdownCtx, shutdownCancel := context.WithTimeout(context.Background(), 10*time.Second)
		defer shutdownCancel()
		if err := httpServer.Shutdown(shutdownCtx); err != nil {
			log.Printf("HTTP shutdown: %v", err)
		}
	}()

	go watchSchema(ctx, bundle, *common)
	defer closeMachines(bundle)

	log.Printf("herdr: version=%s protocol=%d socket=%s", describeVersion(bundle.HerdrVersion), bundle.Protocol, bundle.Client.Socket())
	log.Printf("queue: %d concurrent, %d long-poll, %d queued per lane, %s outage grace",
		common.concurrency, common.longConcurrency, common.queueDepth, common.outageGrace)
	log.Printf("machines: %s", describeMachineRouting(ctx, bundle, *common))
	log.Printf("mcp: %d tools at %s://%s/mcp", bundle.Server.ToolCount(), transport.Scheme(), httpConfig.Listen)
	listener, err := net.Listen("tcp", httpConfig.Listen)
	if err != nil {
		return err
	}
	err = transport.Serve(httpServer, listener)
	if errors.Is(err, http.ErrServerClosed) {
		<-shutdownDone
		return nil
	}
	return err
}

func runStdio(arguments []string) error {
	flags := flag.NewFlagSet("stdio", flag.ContinueOnError)
	flags.SetOutput(os.Stderr)
	common := addCommonFlags(flags)
	experimentalEvents := flags.Bool("experimental-events", false, "offer experimental MCP Events, by polling only: pane agent status, or terminal status with --backend hc")
	addBackendFlag(flags, common)
	flags.BoolVar(&common.appTools, "app-tools", false, "offer Herdr desktop window tools with --backend hc")
	if err := flags.Parse(arguments); err != nil {
		return err
	}
	if flags.NArg() != 0 {
		return fmt.Errorf("stdio does not accept positional arguments")
	}
	common.experimentalEvents = *experimentalEvents
	common.stdio = true
	common.appBinary = cmp.Or(os.Getenv("HERDR_MCP_APP"), "herdr-app")
	if err := selectBackend(flags, common); err != nil {
		return err
	}

	ctx, cancel := signal.NotifyContext(context.Background(), os.Interrupt, syscall.SIGTERM)
	defer cancel()
	bundle, err := buildRuntime(ctx, *common, false)
	if err != nil {
		return err
	}
	for _, note := range bundle.Notes {
		log.Printf("startup: %s", note)
	}
	go watchSchema(ctx, bundle, *common)
	defer closeMachines(bundle)
	defer bundle.Server.Close()
	count := bundle.Server.ToolCount()
	if common.appTools {
		count += 5
	}
	log.Printf("herdr: version=%s protocol=%d socket=%s tools=%d", describeVersion(bundle.HerdrVersion), bundle.Protocol, bundle.Client.Socket(), count)
	log.Printf("machines: %s", describeMachineRouting(ctx, bundle, *common))
	return bundle.Server.MCP.Run(ctx, &mcp.StdioTransport{})
}

func runDoctor(arguments []string) error {
	flags := flag.NewFlagSet("doctor", flag.ContinueOnError)
	flags.SetOutput(os.Stderr)
	common := addCommonFlags(flags)
	if err := flags.Parse(arguments); err != nil {
		return err
	}
	if flags.NArg() != 0 {
		return fmt.Errorf("doctor does not accept positional arguments")
	}

	ctx, cancel := context.WithTimeout(context.Background(), 15*time.Second)
	defer cancel()
	bundle, err := buildRuntime(ctx, *common, true)
	if err != nil {
		return err
	}
	report := map[string]any{
		"herdr_version":     bundle.HerdrVersion,
		"protocol":          bundle.Server.Schema.Protocol,
		"schema_version":    bundle.Server.Schema.SchemaVersion,
		"schema_digest":     bundle.Server.Schema.Digest,
		"socket":            bundle.Client.Socket(),
		"tools":             bundle.Server.ToolCount(),
		"herdr_mcp_version": version,
	}
	if bundle.Machines != nil {
		defer closeMachines(bundle)
		report["machines"] = bundle.Machines.Status(ctx)
	} else {
		report["machines"] = nil
	}
	return json.NewEncoder(os.Stdout).Encode(report)
}

func runInstallService(arguments []string) error {
	flags := flag.NewFlagSet("install-service", flag.ContinueOnError)
	flags.SetOutput(os.Stderr)
	httpConfig, allowedHosts := addHTTPFlags(flags, "", false)
	timeout := flags.Duration("timeout", 15*time.Second, "maximum time to wait for service health")
	if err := flags.Parse(arguments); err != nil {
		if errors.Is(err, flag.ErrHelp) {
			return nil
		}
		return err
	}
	if flags.NArg() != 0 {
		return fmt.Errorf("install-service does not accept positional arguments")
	}
	if *timeout <= 0 {
		return fmt.Errorf("--timeout must be greater than zero")
	}

	ctx, cancel := signal.NotifyContext(context.Background(), os.Interrupt, syscall.SIGTERM)
	defer cancel()
	installer, err := service.NewInstaller()
	if err != nil {
		return err
	}
	markHTTPFlags(flags, httpConfig)
	result, err := installer.Install(ctx, service.Options{
		Listen:        httpConfig.Listen,
		HTTP:          *httpConfig,
		AllowedHosts:  *allowedHosts,
		HTTPFlags:     httpConfig.Explicit,
		HealthTimeout: *timeout,
	})
	if err != nil {
		return err
	}
	fmt.Printf("Installed %s\n", result.BinaryPath)
	fmt.Printf("Enabled %s\n", result.UnitPath)
	fmt.Printf("Healthy %s\n", result.HealthURL)
	fmt.Printf("Optional environment: %s\n", result.EnvPath)
	return nil
}

func addCommonFlags(flags *flag.FlagSet) *commonFlags {
	defaultSocket, err := herdr.DefaultSocketPath()
	if err != nil {
		defaultSocket = os.Getenv("HERDR_SOCKET_PATH")
	}
	common := &commonFlags{}
	flags.StringVar(&common.socket, "socket", defaultSocket, "Herdr API socket path")
	flags.StringVar(&common.herdrBinary, "herdr-bin", envDefault("HERDR_BIN", "herdr"), "Herdr binary used to load the API schema")
	// Unset and empty both mean no allow list: every method not denied is exposed.
	flags.StringVar(&common.allowMethods, "allow-methods", os.Getenv("HERDR_MCP_ALLOW_METHODS"), "comma-separated method globs to expose (default: all)")
	flags.StringVar(&common.denyMethods, "deny-methods", envDefault("HERDR_MCP_DENY_METHODS", defaultDenyMethods), "comma-separated method globs to omit")
	flags.IntVar(&common.concurrency, "max-concurrent", envInt("HERDR_MCP_MAX_CONCURRENT", 8), "simultaneous Herdr calls; further calls queue")
	flags.IntVar(&common.longConcurrency, "max-long-concurrent", envInt("HERDR_MCP_MAX_LONG_CONCURRENT", 64), "simultaneous long-poll calls (agent_wait, events_wait, pane_wait_for_output, agent_prompt; with hc: terminal_run, terminal_send, terminal_put, terminal_wait, terminal_keys, machine_exec)")
	flags.IntVar(&common.queueDepth, "queue-depth", envInt("HERDR_MCP_QUEUE_DEPTH", 256), "calls allowed to wait per lane before new ones are shed")
	flags.DurationVar(&common.outageGrace, "outage-grace", envDuration("HERDR_MCP_OUTAGE_GRACE", 2*time.Minute), "how long a call waits for an unreachable Herdr before failing")
	flags.BoolVar(&common.machines, "machines", envBool("HERDR_MCP_MACHINES", true), "accept a \"machine\" argument routing calls to local sessions and saved Herdr SSH machines")
	flags.DurationVar(&common.machineIdle, "machine-idle", envDuration("HERDR_MCP_MACHINE_IDLE", 15*time.Minute), "disconnect a saved machine untouched for this long; negative keeps it until shutdown")
	flags.DurationVar(&common.schemaRefresh, "schema-refresh", envDuration("HERDR_MCP_SCHEMA_REFRESH", 5*time.Minute), "how often to re-read Herdr's schema and reload the tools if it changed; zero disables")
	return common
}

func addBackendFlag(flags *flag.FlagSet, common *commonFlags) {
	flags.StringVar(&common.backend, "backend", "herdr", "terminal runtime to use: herdr, or hc (herdr-core; runs hc from PATH and keeps server.stop, server.restart, machine.add, machine.rename and machine.rm off unless HERDR_MCP_HC_ENABLE_METHODS names them)")
}

// classicFlags shape only the classic backend. Each value says what hc has
// instead, if anything.
var classicFlags = map[string]string{
	"socket":         "; set HC_SOCKET instead",
	"herdr-bin":      "; put hc on PATH instead",
	"machines":       "",
	"machine-idle":   "",
	"schema-refresh": "",
}

// selectBackend applies what --backend hc changes about the common flags.
func selectBackend(flags *flag.FlagSet, common *commonFlags) error {
	switch common.backend {
	case "herdr":
		if common.appTools {
			return errors.New("--app-tools needs --backend hc")
		}
		return nil
	case "hc":
	default:
		return fmt.Errorf("--backend must be herdr or hc, not %q", common.backend)
	}
	var refused error
	flags.Visit(func(f *flag.Flag) {
		if instead, classic := classicFlags[f.Name]; classic {
			refused = fmt.Errorf("--backend hc does not use --%s%s", f.Name, instead)
		}
	})
	if refused != nil {
		return refused
	}
	// Added to the operator's policy, so a deny setting written for something
	// else cannot turn one of these on.
	enabled := splitCSV(os.Getenv("HERDR_MCP_HC_ENABLE_METHODS"))
	for _, method := range hc.DefaultDenyMethods {
		if !slices.Contains(enabled, method) {
			common.denyMethods += "," + method
		}
	}
	// hc addresses other machines itself, and its schema is read once.
	common.machines = false
	common.schemaRefresh = 0
	return nil
}

// loadHC reads hc's schema and builds the client for its socket.
func loadHC(ctx context.Context, flags commonFlags) (*herdr.Schema, herdr.Backend, error) {
	ctx, cancel := context.WithTimeout(ctx, schemaLoadBudget)
	defer cancel()
	config, err := hc.LoadConfig()
	if err != nil {
		return nil, nil, err
	}
	// hc may reject a config file the bridge reads a socket from, so name that
	// socket. Never a default one: a core started with HC_SOCKET passes it to its
	// terminals, where it overrides HC_SESSION.
	if config.SocketFromFile {
		if err := os.Setenv("HC_SOCKET", config.Socket); err != nil {
			return nil, nil, fmt.Errorf("set HC_SOCKET: %w", err)
		}
	}
	// hc before 0.1.23 starts its core with the launcher's environment, which
	// its terminals inherit, so keep the bridge's settings and bearer token out
	// of it. Everything that reads them has already run.
	for _, entry := range os.Environ() {
		if name, _, _ := strings.Cut(entry, "="); strings.HasPrefix(name, "HERDR_MCP_") {
			if err := os.Unsetenv(name); err != nil {
				return nil, nil, fmt.Errorf("unset %s: %w", name, err)
			}
		}
	}
	schema, takesCaller, err := hc.LoadSchema(ctx, "hc")
	if err != nil {
		return nil, nil, err
	}
	// Without a terminal the bridge is still a caller, so hc's wait after a send
	// waits for the turn that send started.
	client := &hc.Client{Config: config, TakesCaller: takesCaller, Caller: fmt.Sprintf("herdr-mcp:%d", os.Getpid())}
	if flags.stdio {
		if id := hc.TerminalID(config.Socket); id != "" {
			client.Caller = id
		}
	}
	return schema, client, nil
}

// buildRuntime prepares the MCP tool surface. In strict mode (doctor) every
// dependency must be present and agreeing. Otherwise the bridge starts anyway:
// a missing Herdr binary falls back to the cached schema, an unreachable socket
// becomes a parked queue rather than a failed boot, and a protocol that has
// moved on is reported per call instead of crashing the process into a systemd
// restart loop. The whole point is that the MCP endpoint stays answerable while
// Herdr is not.
func buildRuntime(ctx context.Context, flags commonFlags, strict bool) (*runtimeBundle, error) {
	bundle := &runtimeBundle{}

	var schema *herdr.Schema
	var client herdr.Backend = &herdr.Client{SocketPath: flags.socket}
	var err error
	if flags.backend == "hc" {
		schema, client, err = loadHC(ctx, flags)
		if err != nil {
			return nil, err
		}
	} else if strict {
		schema, err = herdr.LoadSchema(ctx, flags.herdrBinary)
		if err != nil {
			return nil, err
		}
	} else {
		cache, cacheErr := herdr.DefaultSchemaCache()
		if cacheErr != nil {
			bundle.Notes = append(bundle.Notes, cacheErr.Error())
		}
		// A wedged `herdr api schema` must not hold the bridge down forever;
		// past this budget the cached schema is the better answer.
		schemaCtx, cancelSchema := context.WithTimeout(ctx, schemaLoadBudget)
		var note string
		schema, note, err = herdr.LoadSchemaCached(schemaCtx, flags.herdrBinary, cache)
		cancelSchema()
		if err != nil {
			return nil, err
		}
		if note != "" {
			bundle.Notes = append(bundle.Notes, note)
		}
	}
	bundle.Protocol = schema.Protocol

	bundle.Client = client
	queue := herdr.NewQueue(ctx, client, schema.Protocol)
	queue.Concurrency = flags.concurrency
	queue.LongConcurrency = flags.longConcurrency
	queue.Backlog = flags.queueDepth
	queue.OutageGrace = flags.outageGrace
	bundle.Queue = queue

	herdrVersion, protocol, pingErr := client.Ping(ctx)
	switch {
	case pingErr != nil && strict:
		return nil, pingErr
	case pingErr != nil:
		queue.MarkUnreachable(pingErr)
		bundle.Notes = append(bundle.Notes, fmt.Sprintf("socket %s is not answering yet (%v); tools are registered and calls will wait for it", client.Socket(), pingErr))
	case protocol != schema.Protocol && strict:
		return nil, fmt.Errorf("protocol mismatch: %s reports schema protocol %d, socket reports %d", flags.herdrBinary, schema.Protocol, protocol)
	default:
		queue.MarkObserved(protocol)
		bundle.HerdrVersion = herdrVersion
		if protocol != schema.Protocol {
			bundle.Notes = append(bundle.Notes, fmt.Sprintf("protocol mismatch: schema protocol %d, socket protocol %d; tool calls will report this until herdr-mcp restarts", schema.Protocol, protocol))
		}
	}

	options := mcpserver.Options{
		Schema:  schema,
		Client:  queue,
		Version: version,
		Allow:   splitCSV(flags.allowMethods),
		Deny:    splitCSV(flags.denyMethods),

		ExperimentalEvents: flags.experimentalEvents,
	}
	if flags.backend == "hc" {
		options.Instructions = hcInstructions
		core := client.(*hc.Client)
		options.Terminals = core.TerminalFeed
		options.Terminal = hc.TerminalID(core.Socket())
		options.Readable = hc.Readable
	}
	if flags.machines {
		runtimeDir, dirErr := herdr.DefaultRuntimeDir()
		if dirErr != nil {
			// Routing is an addition, not a precondition: a bridge that cannot
			// place its forwarded sockets must still serve the local session.
			bundle.Notes = append(bundle.Notes, fmt.Sprintf("machine routing disabled: %v", dirErr))
		} else {
			pool := herdr.NewPool(ctx, flags.herdrBinary, schema.Protocol, runtimeDir)
			pool.StartupQueue = queue
			pool.IdleTimeout = flags.machineIdle
			pool.Tune = func(remote *herdr.Queue) {
				remote.Concurrency = flags.concurrency
				remote.LongConcurrency = flags.longConcurrency
				remote.Backlog = flags.queueDepth
				remote.OutageGrace = flags.outageGrace
			}
			bundle.Machines = pool
			options.Machines = pool
		}
	}

	if flags.appTools {
		options.Instructions += "\nThe herdr_app_* tools are different: they act on the Herdr desktop window."
	}
	server, err := mcpserver.New(options)
	if err != nil {
		return nil, err
	}
	if flags.appTools {
		opts := app.Options{Binary: flags.appBinary}
		for _, method := range server.Methods {
			if method.Method == "terminal.run" {
				opts.Run = true
				props, _ := method.InputSchema["properties"].(map[string]any)
				_, opts.Task = props["task"]
			}
		}
		app.Register(server.MCP, opts)
	}
	bundle.Server = server
	bundle.SchemaDigest = schema.Digest
	return bundle, nil
}

// watchSchema re-reads Herdr's schema on an interval and hot-swaps the tool
// surface when the document changed.
//
// The protocol number alone does not catch this. Herdr 0.9.1 added
// pane.link.resolve inside protocol 22, so a bridge started against 0.9.0 kept
// reporting a matching protocol while serving one tool fewer than the running
// Herdr had -- for a week, with nothing in /healthz to say so. Herdr updates
// itself, so a bridge that only picks up a new surface on restart is a bridge
// that is quietly wrong most of the time.
func watchSchema(ctx context.Context, bundle *runtimeBundle, flags commonFlags) {
	if flags.schemaRefresh <= 0 {
		return
	}
	cache, _ := herdr.DefaultSchemaCache()
	ticker := time.NewTicker(flags.schemaRefresh)
	defer ticker.Stop()
	for {
		select {
		case <-ctx.Done():
			return
		case <-ticker.C:
		}
		loadCtx, cancel := context.WithTimeout(ctx, schemaLoadBudget)
		schema, _, err := herdr.LoadSchemaCached(loadCtx, flags.herdrBinary, cache)
		cancel()
		if err != nil || schema == nil || schema.Digest == bundle.SchemaDigest {
			continue
		}
		added, removed, reloadErr := bundle.Server.Reload(schema)
		if reloadErr != nil {
			log.Printf("schema: Herdr's schema changed but the new tools could not be registered, keeping the old ones: %v", reloadErr)
			continue
		}
		bundle.SchemaDigest = schema.Digest
		bundle.Protocol = schema.Protocol
		bundle.Queue.SetExpectedProtocol(schema.Protocol)
		if bundle.Machines != nil {
			// Every forwarded machine was verified against the old protocol.
			// Drop them so the next call re-probes and re-checks.
			bundle.Machines.SetProtocol(schema.Protocol)
		}
		log.Printf("schema: reloaded at protocol %d (%s): %d tools, added %s, removed %s",
			schema.Protocol, schema.Digest[:19], bundle.Server.ToolCount(), describeList(added), describeList(removed))
	}
}

func describeList(names []string) string {
	if len(names) == 0 {
		return "none"
	}
	return strings.Join(names, ", ")
}

// healthHandler reports the bridge's own health, with Herdr's reachability
// nested underneath.
//
// The split matters: "ok" now means the MCP endpoint is serving tools, not that
// Herdr is up, because those became different facts the moment the bridge was
// allowed to outlive an outage. A monitor that used to alert on Herdr being
// down must watch herdr.available instead. Only a bridge that cannot serve
// correctly -- today, a protocol that moved out from under its tools -- still
// answers 503.
func healthHandler(bundle *runtimeBundle) http.HandlerFunc {
	return func(w http.ResponseWriter, r *http.Request) {
		if r.Method != http.MethodGet {
			http.Error(w, "GET required", http.StatusMethodNotAllowed)
			return
		}
		status := bundle.Queue.Availability()
		if !status.Available {
			// A live probe costs nothing here and shortens the window between
			// Herdr returning and /healthz admitting it.
			ctx, cancel := context.WithTimeout(r.Context(), 3*time.Second)
			if _, protocol, err := bundle.Client.Ping(ctx); err == nil {
				bundle.Queue.MarkObserved(protocol)
				status = bundle.Queue.Availability()
			}
			cancel()
		}
		w.Header().Set("Content-Type", "application/json")
		if status.ProtocolMismatch {
			w.WriteHeader(http.StatusServiceUnavailable)
		}
		payload := map[string]any{
			"ok":            !status.ProtocolMismatch,
			"version":       version,
			"protocol":      bundle.Protocol,
			"schema_digest": bundle.SchemaDigest,
			"tools":         bundle.Server.ToolCount(),
			"herdr":         status,
		}
		if bundle.Machines != nil {
			// Status never dials, so reporting cannot cost a handshake to a
			// sleeping laptop -- /healthz must stay cheap enough to poll.
			payload["machines"] = bundle.Machines.Status(r.Context())
		}
		_ = json.NewEncoder(w).Encode(payload)
	}
}

// closeMachines tears down every forwarded SSH connection. Left alone they
// outlive the process: the control masters are backgrounded with -fNT and are
// nobody's child.
func closeMachines(bundle *runtimeBundle) {
	if bundle.Machines != nil {
		bundle.Machines.Close()
	}
}

func describeMachineRouting(ctx context.Context, bundle *runtimeBundle, flags commonFlags) string {
	if bundle.Machines == nil {
		return "routing disabled; every tool uses the startup socket"
	}
	listCtx, cancel := context.WithTimeout(ctx, 10*time.Second)
	defer cancel()
	machines, err := bundle.Machines.Machines(listCtx)
	if err != nil {
		return fmt.Sprintf("routing enabled, but the saved machines could not be listed: %v", err)
	}
	enabled := 0
	for _, machine := range machines {
		if machine.Enabled {
			enabled++
		}
	}
	return fmt.Sprintf("%d saved, %d enabled; connected on first use, dropped after %s idle", len(machines), enabled, flags.machineIdle)
}

func describeVersion(herdrVersion string) string {
	if herdrVersion == "" {
		return "unreachable"
	}
	return herdrVersion
}

func envInt(name string, fallback int) int {
	value, ok := os.LookupEnv(name)
	if !ok {
		return fallback
	}
	parsed, err := strconv.Atoi(strings.TrimSpace(value))
	if err != nil || parsed <= 0 {
		return fallback
	}
	return parsed
}

func envBool(name string, fallback bool) bool {
	value, ok := os.LookupEnv(name)
	if !ok {
		return fallback
	}
	parsed, err := strconv.ParseBool(strings.TrimSpace(value))
	if err != nil {
		return fallback
	}
	return parsed
}

func envDuration(name string, fallback time.Duration) time.Duration {
	value, ok := os.LookupEnv(name)
	if !ok {
		return fallback
	}
	parsed, err := time.ParseDuration(strings.TrimSpace(value))
	if err != nil {
		return fallback
	}
	return parsed
}

func splitCSV(value string) []string {
	var values []string
	for _, item := range strings.Split(value, ",") {
		if item = strings.TrimSpace(item); item != "" {
			values = append(values, item)
		}
	}
	return values
}

func envDefault(name, fallback string) string {
	if value, ok := os.LookupEnv(name); ok {
		return value
	}
	return fallback
}

func printUsage() {
	fmt.Fprintln(os.Stderr, `herdr-mcp exposes Herdr's socket API as MCP tools.

usage:
  herdr-mcp serve [flags]            serve Streamable HTTP/HTTPS (loopback by default)
  herdr-mcp stdio [flags]            serve MCP over stdin/stdout
  herdr-mcp doctor [flags]           verify schema/socket compatibility
  herdr-mcp install-service [flags]  install and start a systemd user service
  herdr-mcp version

serve and stdio use classic Herdr unless you pass --backend hc, which uses
herdr-core (hc). By default, hc's tools let any connected client run commands
and write files.

With classic Herdr, tools take an optional "machine" argument naming a saved
SSH machine (see machine_list); omit it for the local session.

Run "herdr-mcp <command> -h" for command flags.`)
}

// Only source paths are flags. The credential itself is never accepted on argv.
func addHTTPFlags(flags *flag.FlagSet, defaultListen string, useEnvironment ...bool) (*httptransport.Config, *string) {
	c := &httptransport.Config{}
	getenv := os.Getenv
	defaultEnv := envDefault
	allowPrivate := envBool("HERDR_MCP_ALLOW_PRIVATE", false)
	if len(useEnvironment) > 0 && !useEnvironment[0] {
		getenv = func(string) string { return "" }
		defaultEnv = func(_ string, fallback string) string { return fallback }
		allowPrivate = false
	}
	flags.StringVar(&c.Listen, "listen", defaultEnv("HERDR_MCP_LISTEN", defaultListen), "loopback address, or explicitly opted-in private IP")
	flags.BoolVar(&c.RequireAuth, "require-auth", false, "refuse startup without configured authentication (generated service guard)")
	flags.BoolVar(&c.AllowPrivate, "allow-private", allowPrivate, "allow a private IP listener (requires bearer auth and native TLS)")
	flags.StringVar(&c.BearerTokenFile, "bearer-token-file", getenv("HERDR_MCP_BEARER_TOKEN_FILE"), "owner-only bearer secret file; alternatively set HERDR_MCP_BEARER_TOKEN")
	flags.StringVar(&c.TLSCertFile, "tls-cert-file", getenv("HERDR_MCP_TLS_CERT_FILE"), "PEM server certificate chain file")
	flags.StringVar(&c.TLSKeyFile, "tls-key-file", getenv("HERDR_MCP_TLS_KEY_FILE"), "PEM server private-key file")
	flags.StringVar(&c.AccessTeam, "access-team-domain", getenv("CF_ACCESS_TEAM_DOMAIN"), "Cloudflare Access team domain (exclusive with bearer)")
	flags.StringVar(&c.AccessAudience, "access-aud", getenv("CF_ACCESS_AUD"), "Cloudflare Access application audience")
	hosts := flags.String("allowed-hosts", getenv("HERDR_MCP_ALLOWED_HOSTS"), "comma-separated additional exact Host authorities, including port if used")
	return c, hosts
}

func markHTTPFlags(flags *flag.FlagSet, c *httptransport.Config) {
	c.Explicit = make(map[string]bool)
	flags.Visit(func(f *flag.Flag) { c.Explicit[f.Name] = true })
	c.BearerFileSet = c.Explicit["bearer-token-file"]
	c.TLSSet = c.Explicit["tls-cert-file"] || c.Explicit["tls-key-file"]
}
