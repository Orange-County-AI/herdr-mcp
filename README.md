# herdr-mcp

`herdr-mcp` exposes the active [Herdr](https://github.com/herdrdev/herdr) session's local socket API as Model Context Protocol tools.

At startup it:

1. reads the selected Herdr binary's versioned schema with `herdr api schema --json`;
2. pings the selected socket and refuses a binary/socket protocol mismatch;
3. registers one named MCP tool per selected socket method; and
4. forwards tool calls over Herdr's newline-delimited local socket protocol.

The tool surface follows the socket method names: `agent.read` becomes `agent_read`, `pane.wait_for_output` becomes `pane_wait_for_output`, and so on. Results are returned as both MCP structured content and JSON text.

It re-reads that schema on an interval and swaps the tools when it changed, and
most tools take an optional `machine` argument that runs them on one of Herdr's
local sessions or saved SSH machines. See [Saved SSH machines](#saved-ssh-machines) and
[Keeping up with Herdr](#keeping-up-with-herdr).

To drive [herdr-core](https://github.com/herdrdev/herdr-core) (`hc`) terminals
instead, see [herdr-core (`hc`) backend](#herdr-core-hc-backend).

## Saved SSH machines

Most tools take an optional `machine` argument selecting a Herdr session.
Omitting it keeps using the bridge's startup socket, including an explicit
`--socket` or `HERDR_SOCKET_PATH`. Local routing needs no SSH or saved profile.

```jsonc
{"name": "machine_list", "arguments": {}}
{"name": "agent_list", "arguments": {}}                              // startup socket
{"name": "agent_list", "arguments": {"machine": "local:work"}}        // another local session
{"name": "pane_list", "arguments": {"machine": "minime"}}             // profile's configured session
{"name": "agent_list", "arguments": {"machine": "ssh:0fb972d6/work"}} // specific remote session
```

`machine_list` returns `local_sessions` and `machines`. Each session has its
name, running state, socket path and a stable `selector`; saved machines retain
their labels, IDs and configured session, and add a selector, connection state,
`sessions`, or `sessions_error` if that host could not be listed. Local discovery
uses `herdr session list --json`, so it follows Herdr's socket paths, including
`~/.config/herdr/sessions/<name>/herdr.sock`. Saved profiles come from
`herdr machine list --json`; remote sessions come from the same session-list
command over SSH. Disabled profiles are listed without probing them. `connections` lists every
forwarded session held for a profile; `connected` is true when any is held.

Discovery is live on every roster request and selector resolution: sessions
and machines added later need no bridge restart. Remote roster probes are
read-only, run at most sixteen at once, and share a five-second budget. A sleeping
host gets its own discovery error while the rest of the roster remains usable;
listing never starts a Herdr server or opens a forwarded socket. Health reporting
keeps its existing no-SSH behavior and short discovery cache. During a Herdr
binary upgrade, the roster
can report cached local sessions or profiles with `local_sessions_error` or
`machines_error` identifying the failed source. Dispatch always requires fresh
discovery; cached reporting never authorizes a routed call.

Copy selectors from the roster. `local:<name>` always selects a local session;
`ssh:<profile-id>/<session>` always selects that remote session;
`ssh:<profile-id>` uses the profile's configured session. Components are
percent-encoded when necessary. Existing saved machine labels and IDs still
work, and an unambiguous bare local session name also works. If a local session
and a machine share a name, the bare selector fails and asks for an explicit
selector. Labels and session names are case-sensitive. An empty selector is an
error; omit the argument to use the startup socket.

**IDs are scoped to one session.** Two sessions can both have `w1:p1`, or an
agent named `reviewer`. List on the session you intend to drive and pass the
same selector on subsequent tools. Every routed session uses the bridge's
existing allow/deny method policy, short/long-poll admission queues and outage
settings, through the same authenticated HTTP or stdio transport.

**How it connects.** On first use the bridge asks that host for its Herdr socket
path (`herdr status server --json` over SSH -- the path is not assumable, it is
`~/.config/herdr/herdr.sock` on a normal host and `/dev/shm/herdr/herdr.sock` on
an agent box), then forwards that socket to a local one over an SSH control
master and talks to it exactly as it talks to the local session. That is why
every method works remotely and not just the subset Herdr's own
`herdr --machine` CLI covers. Remote connections are made lazily, verified to speak the
same protocol the tools were registered from, and dropped after `--machine-idle`
without use. The system `ssh` binary does the work, so `~/.ssh/config`
(ProxyJump, IdentityFile, agent, Tailscale aliases) applies unchanged.

**Requirements and limits.** Herdr 0.9+ on both ends, with the remote server
already running -- forwarding never starts one. Stopped sessions, missing sockets,
unknown or ambiguous selectors and protocol mismatches produce explicit errors.
Routed sockets are checked against the registered protocol before delivering
a method, including after a restart. A failed routed call never falls
back to the local session, and a connection error does **not** prove a mutation
was not applied: inspect remote state before retrying. Tools that act on the
attached client (`client_window_title_*`, `client_shell_surface_set`,
`popup_close`, the dismiss tools, `server_live_handoff`) are local-only and
carry no `machine` argument, because there is no attached client on the far end.

Pass `--machines=false` to drop routing entirely, leaving a local-only bridge.

## Keeping up with Herdr

Herdr updates itself, and a bridge whose tools only change on restart is
quietly wrong in between. **The protocol number is not a sufficient staleness
signal**: Herdr 0.9.1 added `pane.link.resolve` inside protocol 22, so a bridge
started against 0.9.0 kept reporting a matching protocol while serving one tool
fewer than the running Herdr had.

So the bridge digests the schema document, re-reads it every
`--schema-refresh` (default 5m), and when the digest moves it re-registers the
tool surface in place and emits the MCP `tools/list_changed` notification.
Removed methods are unregistered, added ones appear, the expected protocol is
re-pointed, and every routed session connection is dropped so the next call
re-verifies the far end against the new protocol. `/healthz` and `doctor` both
report `schema_digest` so a stale bridge is visible rather than inferred.

Set `--schema-refresh 0` to disable it and go back to restart-only updates.

## Herdr plugin

**Recommended.** Let Herdr own the checkout and build instead of placing a
second copy in `GOBIN`:

```sh
herdr plugin install execution-associates/herdr-mcp --yes
herdr plugin action invoke ocai.herdr-mcp.doctor
```

On Linux, install or update the always-on user service from that managed
plugin binary:

```sh
herdr plugin action invoke ocai.herdr-mcp.install-service
```

This avoids collisions with a pre-existing `go install` binary and keeps the
plugin build isolated under Herdr's managed checkout. Do not mix the plugin and
standalone installation methods unless you intentionally manage which binary
is first on `PATH`.

For an interactive HTTP server in a Herdr-managed tab instead of systemd:

```sh
herdr plugin pane open --plugin ocai.herdr-mcp --entrypoint server
```

## Standalone Go binary

Use this only when you are not installing the Herdr plugin, or when you need a
standalone stdio binary:

```sh
go install github.com/execution-associates/herdr-mcp/cmd/herdr-mcp@latest
herdr-mcp doctor
```

Herdr must be running. `herdr-mcp` uses `HERDR_SOCKET_PATH` when set and
otherwise targets the default session at the platform's Herdr config directory.

## Agent skill

Install the repository's root skill globally for supported coding agents:

```sh
npx skills add execution-associates/herdr-mcp --skill herdr-mcp -g
```

Omit `-g` to install it only in the current project. The skill teaches agents
how to select stdio or HTTP, install the user service, configure method policy,
set up Cloudflare Tunnel and Access Managed OAuth, and diagnose socket,
protocol, health, and Access assertion failures.

## Local MCP

For a local client, use stdio:

```sh
herdr-mcp stdio
```

For example, Claude Code can launch it directly:

```sh
claude mcp add --transport stdio --scope user herdr -- herdr-mcp stdio
```

## herdr-core (`hc`) backend

`stdio` and `serve` can expose
[herdr-core](https://github.com/herdrdev/herdr-core), the terminal runtime whose
CLI is `hc`, instead of classic Herdr:

```sh
herdr-mcp stdio --backend hc
```

> [!WARNING]
> **Any connected client can run commands and read or change files as your
> user**, through `machine_exec` and the `file_*` and `terminal_*` tools, on
> every machine `hc` has added. Unauthenticated, `serve` accepts any local process.

**Tools and policy.** Tools come from `hc schema`, one per method:
`terminal.list` becomes `terminal_list`. Only the `herdr_app_*` tools, under
"Desktop window" below, don't. Five hc methods are off: `server.stop`,
`server.restart`, `machine.add`, `machine.rename` and `machine.rm`.
`--deny-methods` and `HERDR_MCP_DENY_METHODS` only add to them. To turn some on,
name each exactly in `HERDR_MCP_HC_ENABLE_METHODS` (comma-separated, no globs),
such as `HERDR_MCP_HC_ENABLE_METHODS=server.stop`; your deny patterns still win.
`hello`, `rpc.discover`, streams and piecewise uploads (`events.subscribe`,
`terminal.attach`, `terminal.put_*`) are never offered.

**Which core.** `hc` must be on `PATH`. The bridge picks the socket from
`HC_SOCKET`, else `socket` in hc's config (even if `hc` rejects the rest of that
file), else `HC_SESSION`. Starting the bridge runs `hc schema` (with `HC_SOCKET`
set to a socket from the config), which starts a core if none is running. If that
fails, so does startup: there is no cached schema and no fallback to classic
Herdr. Restart the bridge after updating `hc` to pick up new methods.
If a different core later answers at that socket (hc's state was wiped, or a
core with other state started there), `t7` may be another terminal. The bridge
then refuses every `terminal_*` call, sending nothing, until you restart it or
the first core answers again. A restarted bridge doesn't remember the earlier
core, so look up terminal IDs again. Restarting or updating the same core is fine.

**Calls.** `terminal_send` and `terminal_keys` wait for a person typing in that
terminal to pause, which can take minutes. If a call hits the bridge's own
timeout or loses its connection to `hc` after it was sent, the error says the
outcome is unknown, and the bridge doesn't resend it. When `hc` reports a lost
or unanswered line to another machine, the action may still have happened there,
so check before retrying. hc tracks senders, so `terminal_wait` after your
`terminal_send` waits for that turn. The bridge's sender name is
`herdr-mcp:<pid>` or, for `stdio` inside a terminal of the same core, that
terminal's ID. `terminal_wait` with `children` needs a `terminal` unless the
bridge is `stdio` inside a terminal of the same core. All clients of one `serve`
share a name, so one client's wait can use up the turn another client's send
started. A failed call also carries `hc`'s `kind` and `hint`, when `hc` sends
them.

**First task.** Give `terminal_run` a `task` to start an agent with its first
message. A template gets it after its own text; any other program only if it
reports `idle` within 45 s. The result keeps the terminal's address, and
`first_message.sent` is `true` (typed), `false` (not typed) or `null` (unknown,
such as a send still held at 55 s while a person types: read the screen before
resending). With `on`, even naming this machine, a template takes its task in
`argv`, after its name. `wait` is refused with `task` except for a template
without `on`. `task` is offered only while `templates_list`, `terminal_wait` and
`terminal_send` are.

**Desktop window.** To let an agent see and arrange the Herdr desktop app's
window, start the bridge on the machine where that window is open:

```sh
herdr-mcp stdio --backend hc --app-tools
```

These tools are off by default; `serve` and classic Herdr refuse the flag.
`herdr_app_ls` lists spaces, tabs, terminals and pane IDs. `herdr_app_status`
shows the layout, focus and any errors. `herdr_app_commands` lists the app's
commands and, under `allowed`, those an agent may run. `herdr_app_do` runs one,
and the window changes at once. `herdr_app_shot` returns a screenshot of
everything in the window, even if you deny `terminal.read`.

An agent can create, name, move and select spaces and tabs, arrange panes, show
terminals and agents, and switch or adjust layouts. Through these tools it can't
close anything, type or paste, change the app, or add or open a mod itself, though
an installed layout it switches to may use its own mods. The allowed list is
fixed, and method patterns don't hide these five tools.

The `argv` and `task` arguments start programs, so both are refused unless your
method policy offers `terminal.run`; `task` also needs `terminal_run` to offer it.
**Denying `terminal.run` alone doesn't stop programs:** an agent can still open a
tab with a plain shell, then type into it with `terminal_send`.

The bridge runs `herdr-app` from `PATH`, or the binary named in `HERDR_MCP_APP`.
If your app uses `HERDR_APP_HOME`, give the bridge the same value so it finds that
window. Terminal IDs from the window match the bridge's only when both use the
same hc core. If the app is missing or its window is closed, only these tools
fail. Each call gets 30 s. If `herdr_app_do` times out, the command may still have
happened. Check `herdr_app_ls` and `herdr_app_status` before repeating it.

**Text and binary.** Commands, files and reads use plain text: `machine_exec`
takes `input`, `file_write` `text`, and `terminal_put` `text` or `base64`.
Output that isn't UTF-8 comes back unaltered as `stdout_base64` or
`stderr_base64`. `terminal_read` and `file_read` return only text, without
structured content. File reads start with a line like `[lines 1-40 of 200]`;
an incomplete terminal read says so. `terminal_put` with `base64` writes a
binary file beside a live terminal, removed with it. Elsewhere, use
`machine_exec` with `base64 -d > logo.png` as `line` and base64 `input` (`hc`
takes 8 MB; over `serve` a whole request is limited to 4 MiB, about 3 MiB of
binary). The folder must exist and, unlike `file_write`, this doesn't replace
the file in one step.

**Classic only.** `doctor`, `install-service`, saved SSH machine routing and
schema refresh; their flags, `--socket` and `--herdr-bin` are refused. To reach
another machine, use a tool's `on` argument or a terminal address such as `box/t7`.

## Streamable HTTP protocol support

`/mcp` serves both protocol generations, chosen by the `Mcp-Protocol-Version`
request header:

- **MCP 2026-07-28** is stateless: `server/discover`, `tools/list` and
  `tools/call` need no handshake. Tool-list changes arrive over
  `subscriptions/listen`, and closing a request cancels its call.
- **Older revisions** use `initialize` and `Mcp-Session-Id` sessions, with the
  GET event stream for notifications.

Authentication is checked on every request in both modes.

## Native private HTTPS with bearer authentication

The default remains `127.0.0.1:8091` over HTTP; stdio is unchanged. For a
private network, the bridge can serve HTTPS directly through Go's standard TLS
server. No proxy or automatic certificate issuance is involved.

Provision a random bearer secret through your secret manager into a regular
file owned by the service user, with mode `0600` (or `0400`). The file must
contain 32–4096 ASCII characters from `A-Z a-z 0-9 - . _ ~ + /`, optionally
followed by `=` padding and a single LF or CRLF. Symlinks, empty files,
whitespace, and group/other permissions are rejected. Use at least 32 random
bytes encoded as base64. Alternatively inject `HERDR_MCP_BEARER_TOKEN` into the
server environment; an explicitly empty value fails startup. Choose one source.
Never put the credential in command arguments, URLs, logs, unit files, or
client configuration committed to source control. Configure the client's
Authorization header through its secret store.

With owner-provisioned files, start a private listener:

```sh
herdr-mcp serve --listen 192.168.1.20:8091 --allow-private \
  --bearer-token-file /home/you/.config/herdr-mcp/bearer-secret \
  --tls-cert-file /home/you/.config/herdr-mcp/server-chain.pem \
  --tls-key-file /home/you/.config/herdr-mcp/server-key.pem \
  --allowed-hosts herdr.internal.example:8091
```

Private binding is explicit and limited to RFC1918 IPv4 and IPv6 ULA addresses.
Wildcards, public IPs, DNS bind names, and the CGNAT range `100.64.0.0/10` are
refused. Private listeners require both native bearer auth and native TLS.
Loopback HTTP remains available for local clients. Do not send bearer credentials
across a public plaintext link. This feature does not open firewall ports,
publish ports, provision certificates, or change production networking.

Private-key files must be regular, service-user-owned, and inaccessible to
group/others, like bearer files. Ports must be numeric in `1–65535`; zero is
refused. Standard HTTP/HTTPS ports may be omitted from Host and Origin.

The certificate chain must match the client's hostname or IP in its Subject
Alternative Names. Use a certificate trusted by the client, or install the
private CA's root certificate into the client machine's trust store and any
application-specific trust store. On Debian/Ubuntu, place the **CA certificate**
under `/usr/local/share/ca-certificates/` with a `.crt` extension and run
`update-ca-certificates`; macOS clients can trust it through Keychain Access.
Clients with a separate CA configuration must also trust that CA there. Keep the
server private key readable only by the service user. Never disable certificate
verification (`-k`, `InsecureSkipVerify`, or equivalent). TLS 1.2 is the minimum;
incomplete, unreadable, malformed, or mismatched certificate/key configuration
fails startup, with no HTTP fallback.

Bearer authentication covers every HTTP method and route except exact
`GET /healthz`: initialization, tool discovery/calls, SSE streaming,
reconnection, session deletion, and unknown/discovery routes all require the
header on every request. A session ID never authenticates a request. Missing,
wrong, malformed, or duplicate credentials receive `401` with a Bearer
challenge. Token digests are compared in constant time. There is no native
OAuth discovery or version route; use the local `version` command.

Host authorities are checked against the bind address and explicit
`--allowed-hosts` entries, including their ports. Loopback aliases at the bind
port are also accepted. Additional non-loopback hosts require authentication.
An Origin, if present, must exactly match the request's scheme and Host;
otherwise the request receives `403`. Forwarded headers do not grant trust or
bypass authentication. No cross-origin browser access is enabled.

Secrets and TLS files are read once at startup. Replace them atomically and
restart **herdr-mcp** to rotate credentials or renew certificates; a restart
ends old MCP sessions and streams, and clients must initialize again with the
new credential. File replacement alone leaves the old credential and certificate
active. This does not restart Herdr or alter its sessions.

For the Linux service, place source paths and the private-bind opt-in in the
existing `~/.config/herdr-mcp/env` (keep it owner-only):

```dotenv
HERDR_MCP_LISTEN=192.168.1.20:8091
HERDR_MCP_ALLOW_PRIVATE=true
HERDR_MCP_BEARER_TOKEN_FILE=/home/you/.config/herdr-mcp/bearer-secret
HERDR_MCP_TLS_CERT_FILE=/home/you/.config/herdr-mcp/server-chain.pem
HERDR_MCP_TLS_KEY_FILE=/home/you/.config/herdr-mcp/server-key.pem
HERDR_MCP_ALLOWED_HOSTS=herdr.internal.example:8091
```

`install-service` accepts the same HTTP/TLS flags, validates configuration and certificate validity/SAN/trust
before writing or restarting anything, and generates units containing only
source paths and nonsecret settings. It preserves the existing environment file. Installer precedence is explicit flags (including false) > existing service
environment > defaults. Transient shell HTTP defaults are ignored, and a raw
bearer value supplied only to the installer process is rejected. All validated
nonsecret HTTP settings are recorded in the unit; rerun `install-service` when
changing auth mode, source paths, TLS/Host settings or the bind address.
Generated authenticated units require auth at startup, so a missing credential
source cannot silently start an anonymous service. Unvalidated manager
environment settings are removed. The existing service environment supports
simple single-line `NAME=value` assignments, optionally wholly single/double
quoted; security settings with `export`, escapes, multiline values, duplicate
keys or mixed quoting fail installation. A file containing the raw bearer
credential must also be regular, service-user-owned and owner-only. Rotating
the value at an existing credential source requires only a bridge restart. The HTTPS health check uses system
trusted roots and the bind address, so the certificate must include that IP SAN (DNS SAN for
`localhost`) and
the installer host must trust its CA before installation. It never skips TLS
verification. Native HTTPS does not require TLS termination. The supported
external termination path is Cloudflare's authenticated tunnel to a loopback
origin, described below; arbitrary forwarded headers are not trusted.

## Remote MCP through Cloudflare Tunnel

For Cloudflare Access, keep the HTTP transport on loopback. Point a Cloudflare Tunnel hostname at it, then protect that hostname with a Cloudflare Access **MCP server application** and enable **Managed OAuth**. Cloudflare owns the OAuth 2.0 authorization-code + PKCE flow; `herdr-mcp` remains the resource origin.

This split is deliberate. Claude and ChatGPT need interactive OAuth, and current MCP/OpenAI guidance recommends an established identity provider rather than a bespoke authorization server. Cloudflare Managed OAuth publishes the required discovery metadata, performs dynamic client registration, applies the Access policy, rotates tokens, and forwards the authenticated identity to the origin.

### 1. Run the loopback origin

The recommended plugin flow installs the Linux systemd user service with:

```sh
herdr plugin action invoke ocai.herdr-mcp.install-service
```

The action copies the managed plugin binary to `~/.local/bin`, writes and
enables the user unit, restarts it, and waits for the health endpoint.

With the standalone Go installation, run the equivalent CLI command:

```sh
herdr-mcp install-service
```

Both forms resolve the absolute Herdr binary before writing the unit, are
idempotent, and can update an existing installation. `install-service` first
honors an explicit `--listen`, then `HERDR_MCP_LISTEN` in the existing service
environment file, and finally defaults to `127.0.0.1:8091`. Configure a
non-default port before invoking the plugin action:

```dotenv
# ~/.config/herdr-mcp/env
HERDR_MCP_LISTEN=127.0.0.1:18091
```

`deploy/herdr-mcp.service` remains available as a manual template.

If the service does not inherit the correct session socket, add it to `~/.config/herdr-mcp/env`:

```dotenv
HERDR_SOCKET_PATH=/home/you/.config/herdr/herdr.sock
```

### 2. Route the tunnel

Merge `deploy/cloudflared-ingress.yml` into the named tunnel's configuration, replacing `herdr-mcp.example.com`, then validate and restart the existing `cloudflared` service:

```yaml
- hostname: herdr-mcp.example.com
  service: http://127.0.0.1:8091
```

Keep the origin loopback-only. Cloudflare Tunnel is outbound-only; no firewall port should be opened.

### 3. Enable Access Managed OAuth

In **Zero Trust → Access controls → Applications**:

1. create an MCP server application for the public hostname;
2. add an allow policy for the intended users;
3. enable **Managed OAuth** under Advanced settings;
4. allow the redirect URI classes needed by Claude and ChatGPT; and
5. use a short access-token lifetime with a longer grant-session duration.

Cloudflare's MCP server application contract requires the origin to validate the signed Access assertion. Configure the application audience and team domain in `~/.config/herdr-mcp/env`:

```dotenv
CF_ACCESS_TEAM_DOMAIN=https://your-team.cloudflareaccess.com
CF_ACCESS_AUD=your-access-application-audience
HERDR_MCP_ALLOWED_HOSTS=herdr-mcp.example.com
```

`HERDR_MCP_ALLOWED_HOSTS` must name the tunnel hostname: cloudflared forwards
it as the Host header, and the bridge refuses to start under Access without it.

Bearer and Cloudflare settings are mutually exclusive: remove the bearer source
when selecting Access, and remove both Access settings when selecting bearer.
There is no OR fallback between them. After adding these settings, rerun
`herdr-mcp install-service` (or its plugin action) to validate and record them
before restarting the bridge.

When both Access values are present, `herdr-mcp` requires `Cf-Access-Jwt-Assertion` on `/mcp`, fetches Cloudflare's current RSA signing keys, and verifies the signature, issuer, audience, and expiry on every request. `GET /healthz` is an unprivileged health probe: tunnel requests receive only
`{"ok":true}` (or `false` with 503). Direct loopback probes retain existing
diagnostics only in the unauthenticated default mode. Access always returns
the minimal probe, including when the tunnel rewrites Host to loopback. Bearer mode always returns
only the minimal probe, including on loopback. All other health methods require
authentication first, then return 405. Access accepts an HTTPS Origin matching
the explicitly allowed tunnel Host even though its local connection is HTTP.

Do not put another origin OAuth server behind Access Managed OAuth. Managed OAuth replaces the protected application's `401` behavior by design.

### 4. Connect Claude or ChatGPT

Use the public MCP URL:

```text
https://herdr-mcp.example.com/mcp
```

Claude can add it as a remote HTTP MCP server. In ChatGPT, add the URL as a custom MCP-backed plugin/app. The first connection opens the Cloudflare Access login flow; no client secret is copied into either product.

## Availability and queueing

`serve` and `stdio` start whether or not Herdr is running, and stay up when it
goes away. That covers the two windows where the bridge used to be unreachable
at exactly the wrong moment: a Herdr restart, and an upgrade that swaps the
`herdr` binary out from under it.

**Starting without Herdr.** Tools come from `herdr api schema --json`, which
needs the binary but not a running session. The parsed document is cached at
`$XDG_CACHE_HOME/herdr-mcp/schema.json` on every successful read, so a start
during an upgrade falls back to the cached copy and logs that it did. With
neither a binary nor a cache there is no honest tool surface, and startup fails.

**Calls wait instead of failing.** A call that cannot reach the socket is parked
and released as soon as Herdr answers, so a restart shows up as latency rather
than a wall of errors. One shared prober does the reconnecting, so a hundred
parked callers are still one connection attempt every 500ms. Past
`--outage-grace` a caller gives up with an error naming the outage and its
duration. That grace is measured from each call's own arrival, so a call that
lands an hour into an outage still gets a full period rather than an instant
failure.

**Only failed dials are retried.** Once a request is on the wire, a failure is
ambiguous -- Herdr may have applied `pane_close` and died before answering --
so it is reported, never resent. A failed dial wrote nothing, which is what
makes it safe to retry.

**Bursts are metered, not dropped.** `--max-concurrent` bounds simultaneous
requests against Herdr; the rest queue. Long polls (`agent_wait`, `agent_prompt`,
`events_wait`, `pane_wait_for_output`) hold a connection for minutes while
consuming no Herdr capacity, so they get their own `--max-long-concurrent` lane
and cannot starve ordinary calls. `--queue-depth` bounds each lane's waiting
room; past it, new calls are shed immediately. That is deliberate: an unbounded
queue during an outage only guarantees that everyone waits and then fails.

**Health.** `GET /healthz` reports the bridge, with Herdr nested underneath:

```json
{"ok": true, "protocol": 22, "tools": 94, "schema_digest": "sha256:226d4ecb...",
 "herdr": {"available": false, "down_for_seconds": 12, "waiting": 3, "in_flight": 8,
           "detail": "Herdr socket unreachable; calls are parked until it returns"},
 "machines": [{"id": "0fb972d6...", "label": "minime", "target": "minime",
               "enabled": true, "connected": true, "herdr_version": "0.9.1",
               "protocol": 22, "idle_for_seconds": 41}]}
```

`machines` lists every saved profile and marks the ones this bridge holds a
connection to. Reporting never dials, so polling `/healthz` cannot cost an SSH
handshake to a sleeping laptop.

`ok` now means the MCP endpoint is serving tools, which stopped being the same
fact as "Herdr is up" the moment the bridge was allowed to outlive an outage.
**A monitor that alerted on Herdr being down must watch `herdr.available`.**
`ok` goes false, with HTTP 503, only when the bridge itself cannot serve
correctly -- today that means Herdr came back on a different protocol than the
one its registered tools were built from. Calls then return that mismatch rather
than sending well-formed requests with the wrong meaning. The next schema
refresh normally clears it on its own by re-registering the tools; restarting
`herdr-mcp` forces it immediately. `doctor` is unchanged and still strict: it fails if the binary,
the socket, or the protocols disagree.

## Method policy

By default every non-streaming client-facing method in the selected Herdr schema is exposed. `events.subscribe` is omitted because a one-shot MCP tool call cannot preserve that streaming socket lifetime; use `events_wait` or `pane_wait_for_output` instead. Harness-internal lifecycle reporting (`pane.report_*`, `pane.release_agent`, and `pane.clear_agent_authority`) and terminal graphics (`pane.graphics.*`, removed outright in Herdr 0.9.2) are also omitted to keep client tool discovery focused on agent and pane control. `server.ssh_agent.register` (Herdr 0.9.2) is omitted for the same reason as `events.subscribe`: a registration lasts only as long as the API connection that made it, and the bridge dials a fresh connection per call, so the tool could only register and immediately unregister.

To re-expose the internal methods for a specialized client while keeping the unsupported subscription excluded, pass `--deny-methods 'events.subscribe'`.
The full surface includes destructive operations such as `server_stop`, `worktree_remove`, `pane_close`, plugin unlinking, and integration uninstalling. Restrict a deployment with exact names or shell-style globs:

```sh
herdr-mcp serve \
  --allow-methods 'ping,session.snapshot,agent.*,events.wait,pane.read,pane.wait_for_output' \
  --deny-methods 'agent.view.*,agent.rename'
```

Equivalent environment variables:

```dotenv
HERDR_MCP_ALLOW_METHODS=ping,session.snapshot,agent.*,events.wait,pane.read,pane.wait_for_output
HERDR_MCP_DENY_METHODS=events.subscribe,pane.report_agent,pane.report_agent_session,pane.report_metadata,workspace.report_metadata,pane.clear_agent_authority,pane.release_agent,pane.graphics.*,server.ssh_agent.register
```

An allow list is evaluated first; the deny list always wins. An unset or empty
allow list exposes every method that is not denied. A malformed pattern, or a
policy that leaves no methods, stops startup. The bridge's own `machine_list`
tool is not a Herdr method and is not filtered; `--machines=false` removes it.

## Commands

```text
herdr-mcp serve [flags]            Streamable HTTP/HTTPS at /mcp plus GET /healthz
herdr-mcp stdio [flags]            MCP over stdin/stdout; see Experimental status Events
herdr-mcp doctor [flags]           schema/socket compatibility check
herdr-mcp install-service [flags]  install and start a systemd user service
herdr-mcp version
```

Common configuration:

| Flag | Environment | Default |
| --- | --- | --- |
| `--backend` (`serve`, `stdio`) | none | `herdr` |
| `--socket` | `HERDR_SOCKET_PATH` | default Herdr session socket |
| `--herdr-bin` | `HERDR_BIN` | `herdr` |
| `--allow-methods` | `HERDR_MCP_ALLOW_METHODS` | all methods |
| `--deny-methods` | `HERDR_MCP_DENY_METHODS` | internal reporting, graphics, and `events.subscribe` |
| environment only (`--backend hc`) | `HERDR_MCP_HC_ENABLE_METHODS` | unset |
| `--app-tools` (`stdio --backend hc`) | none | `false` |
| environment only (`--app-tools`) | `HERDR_MCP_APP` | `herdr-app` |
| `--listen` | `HERDR_MCP_LISTEN` | `127.0.0.1:8091` |
| `--require-auth` | none (generated authenticated service invariant) | `false` |
| `--allow-private` | `HERDR_MCP_ALLOW_PRIVATE` | `false` |
| `--bearer-token-file` | `HERDR_MCP_BEARER_TOKEN_FILE` | unset |
| environment only | `HERDR_MCP_BEARER_TOKEN` | unset |
| `--tls-cert-file` | `HERDR_MCP_TLS_CERT_FILE` | unset |
| `--tls-key-file` | `HERDR_MCP_TLS_KEY_FILE` | unset |
| `--allowed-hosts` | `HERDR_MCP_ALLOWED_HOSTS` | bind authority and loopback aliases |
| `--access-team-domain` | `CF_ACCESS_TEAM_DOMAIN` | unset |
| `--access-aud` | `CF_ACCESS_AUD` | unset |
| `--max-concurrent` | `HERDR_MCP_MAX_CONCURRENT` | `8` |
| `--max-long-concurrent` | `HERDR_MCP_MAX_LONG_CONCURRENT` | `64` |
| `--queue-depth` | `HERDR_MCP_QUEUE_DEPTH` | `256` |
| `--outage-grace` | `HERDR_MCP_OUTAGE_GRACE` | `2m` |
| `--machines` | `HERDR_MCP_MACHINES` | `true` |
| `--machine-idle` | `HERDR_MCP_MACHINE_IDLE` | `15m` |
| `--schema-refresh` | `HERDR_MCP_SCHEMA_REFRESH` | `5m` |

`serve` refuses wildcard/public listeners and unauthenticated private listeners.
Use native authenticated private HTTPS, or Cloudflare Access with a loopback origin.

## Experimental status Events (stdio only)

`herdr-mcp stdio --experimental-events` offers the
[MCP Events extension](https://github.com/modelcontextprotocol/ext-events/blob/main/specification/beta/events/events.mdx)
(Beta, [SEP-3415](https://github.com/modelcontextprotocol/modelcontextprotocol/blob/main/seps/3415-events-extension.md))
for one event per backend: `pane.agent_status_changed` on classic Herdr and
`terminal.status` on [hc](#events-on-hc). It is off by default. Delivery
is poll only: `events/list` and `events/poll`. `serve` does not accept the flag,
and push and webhooks are not implemented.

These are protocol requests made by the client, not tools a model can call. A
client needs MCP `2026-07-28` and support for poll delivery; ordinary tool
support does not imply either.

### Events on classic Herdr

```json
{"name":"pane.agent_status_changed","arguments":{"pane_id":"w1:p1","machine":"local:work"},"cursor":null}
```

`pane_id` is required. `machine` takes the same selectors as tools; omit it for
the startup socket. A null or missing `cursor` means "from now": no events and a
fresh cursor. Send that cursor back, with the same arguments, to receive later
events. `hasMore` means poll again at once, otherwise wait `nextPollMs`
(2000). `maxEvents` defaults to 100 and is capped at 256; `maxAgeMs` bounds
replay age.

Each event carries `eventId`, `name`, `timestamp` (when the bridge received it)
and `data` with `pane_id` and `agent_status`, nothing else. A report that
repeats the current status, such as a title change, is dropped.

`truncated: true` means events may have been missed: the pane went unpolled for
five minutes, more than 256 events piled up, `maxAgeMs` excluded some, the
connection to Herdr dropped, the tool schema reloaded or the bridge restarted.
Read the pane's current state with tools when that matters. Nothing is
persisted, and even without `truncated` not every transition is guaranteed:
Herdr can fall behind its own event history without saying so.

The bridge holds one `events.subscribe` connection per watched pane, at most 32;
a further pane gets `ResourceExhausted`. A dropped connection is reopened by the
next poll, after buffered events are delivered. The events follow the
`events.wait` method policy: deny it and `events/list` is empty and polls fail.
`events.subscribe` stays unavailable as a tool.

### Events on hc

`herdr-mcp stdio --backend hc --experimental-events` offers `terminal.status` for
one terminal (`t3`, or `box/t3` on another machine) or all your direct children on
any machine. `children` needs the bridge to run inside a terminal of the same core.

```json
{"name":"terminal.status","arguments":{"terminal":"box/t3"},"cursor":null}
{"name":"terminal.status","arguments":{"children":true},"cursor":null}
```

Each scope omits changes before its first poll. **Poll `children` before starting
helpers.** After first polling one terminal, check it with `terminal_get`.
`maxEvents` is capped at 1,000. Cursors require the same arguments.

`data` has `terminal`, `machine` (null for this one), `parent` (or null), `change`,
`status` (or null) and any reported `kind`. `change` is `status` (now `idle`, `done`,
`blocked` or `error`, or a new `kind`; never `working`), `finished`, `lost` or
`restarted`. `finished` and `lost` add `exit`: `code`, `signal` and `reason`.

`truncated: true` means check current state with tools. Every older cursor gets it
after five minutes without a poll, a bridge restart, a dropped connection to hc, or
an overflow in hc or the bridge (1,000 events across all terminals). Only the
affected scope gets it when `maxAgeMs` excluded events, a terminal was removed
before its end was heard, a terminal first appeared already finished, lost,
`idle`, `done`, `blocked` or `error`, or a remote terminal changed while its machine
was disconnected. Every poll says it while a machine with an unfinished or missing
terminal in scope is disconnected or can't be checked, or when hc no longer lists
the one remote terminal you’re polling after a reconnect.

Without `truncated`, you can still miss a remote outage hc hasn't noticed (about
45 s by default), a child both started and removed during an outage, or a hung
local core for up to 45 s. While hc is unreachable, polls return buffered events,
then fail; the bridge keeps reconnecting. Denying `terminal.wait` empties
`events/list` and makes polls fail.

## Development

```sh
make setup   # the pinned Go (go.mod) and the modules
make check   # formatting, vet and tests
make build
```

`make fmt` formats the sources. A claude.ai cloud session runs `make setup` as it starts.

The bridge has no generated copy of Herdr's API types. Tests cover schema extraction and reference closure, socket request/response behavior, MCP tool forwarding, stdio, systemd service installation, Cloudflare Access JWT
validation, bearer/session authentication, Host/Origin checks, and native HTTPS
with trusted and untrusted test CAs. Run `go test ./...`, `go test -race ./...`,
`go vet ./...`, and `go build ./...` before handoff.

## License

Apache-2.0.
