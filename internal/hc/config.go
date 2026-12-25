package hc

import (
	"fmt"
	"os"
	"path/filepath"
	"strconv"
	"strings"
	"time"

	"github.com/BurntSushi/toml"
)

const (
	defaultWaitTimeout    = 180 * time.Second
	defaultMachineTimeout = 30 * time.Second
	maxSeconds            = 86400
)

// runUserDir is where logins without XDG_RUNTIME_DIR keep theirs.
var runUserDir = "/run/user"

// Config is what the bridge needs from hc's environment and config file.
type Config struct {
	Socket         string
	SocketFromFile bool // Socket is the config file's, not HC_SOCKET or a default
	WaitTimeout    time.Duration
	MachineTimeout time.Duration
}

// LoadConfig follows hc's socket rules (paths.rs) but checks only the keys it
// reads. hc ignores the whole file for a bad value in any other, so `hc` in a
// shell can then reach a different core than this socket.
func LoadConfig() (Config, error) {
	home, err := os.UserHomeDir()
	if err != nil {
		return Config{}, fmt.Errorf("resolve home directory: %w", err)
	}
	var file struct {
		Socket         string
		WaitTimeout    *float64
		MachineTimeout *float64
	}
	path := filepath.Join(envOr("XDG_CONFIG_HOME", filepath.Join(home, ".config")), "herdr-core", "config.toml")
	// Keys are looked up exactly, as hc does: decoding into a struct would
	// also accept SOCKET, which hc ignores.
	var keys map[string]toml.Primitive
	metadata, err := toml.DecodeFile(path, &keys)
	for name, field := range map[string]any{"socket": &file.Socket, "wait_timeout": &file.WaitTimeout, "machine_timeout": &file.MachineTimeout} {
		if value, set := keys[name]; set && err == nil {
			err = metadata.PrimitiveDecode(value, field)
		}
	}
	if err != nil {
		// A missing or broken config is ignored, as hc ignores it here.
		file.Socket, file.WaitTimeout, file.MachineTimeout = "", nil, nil
	}

	config := Config{Socket: os.Getenv("HC_SOCKET"), WaitTimeout: defaultWaitTimeout, MachineTimeout: defaultMachineTimeout}
	// The file only lengthens a timeout: hc waits its default when it rejects
	// the file for a key not read here.
	if file.WaitTimeout != nil {
		config.WaitTimeout = max(defaultWaitTimeout, seconds(*file.WaitTimeout))
	}
	if file.MachineTimeout != nil {
		config.MachineTimeout = max(defaultMachineTimeout, seconds(*file.MachineTimeout))
	}
	if config.Socket == "" {
		config.Socket, config.SocketFromFile = file.Socket, file.Socket != ""
	}
	if config.Socket != "" {
		return config, nil
	}

	session := strings.TrimSpace(os.Getenv("HC_SESSION"))
	if session == "" {
		session = "default"
	}
	runtimeDir := os.Getenv("XDG_RUNTIME_DIR")
	if runtimeDir == "" {
		user := filepath.Join(runUserDir, strconv.Itoa(os.Getuid()))
		if info, err := os.Stat(user); err == nil && info.IsDir() {
			runtimeDir = user
		}
	}
	if runtimeDir != "" {
		config.Socket = filepath.Join(runtimeDir, "herdr-core", session+".sock")
	} else {
		state := envOr("XDG_STATE_HOME", filepath.Join(home, ".local", "state"))
		config.Socket = filepath.Join(state, "herdr-core", session, session+".sock")
	}
	return config, nil
}

// TerminalID is the hc terminal this process runs in, if it belongs to the core
// at socket: its id means nothing to another core.
func TerminalID(socket string) string {
	if own, set := os.LookupEnv("HC_TERMINAL_SOCKET"); set && own != socket {
		return ""
	}
	return os.Getenv("HC_TERMINAL_ID")
}

func envOr(name, fallback string) string {
	if value := os.Getenv(name); value != "" {
		return value
	}
	return fallback
}

// seconds clamps to what a deadline can hold; NaN and negatives are zero.
func seconds(value float64) time.Duration {
	if !(value > 0) {
		return 0
	}
	return time.Duration(min(value, maxSeconds) * float64(time.Second))
}
