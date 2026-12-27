// Package config resolves, validates, and provides access to wideboi's
// configuration from defaults, TOML config files, environment variables,
// and command-line flags.
package config

import (
	"errors"
	"fmt"
	"log/slog"
	"os"
	"path/filepath"
	"regexp"
	"strings"
	"sync"
	"sync/atomic"
	"syscall"

	"github.com/lmorchard/wideboi/internal/keys"
	"github.com/lmorchard/wideboi/internal/logger"
	"github.com/lmorchard/wideboi/internal/protocol"
	"github.com/lmorchard/wideboi/internal/transport"
	toml "github.com/pelletier/go-toml/v2"
)

// Config represents the resolved, fully-validated configuration for wideboi.
type Config struct {
	Socket         string `toml:"socket"`
	Websocket      string `toml:"websocket"`
	WebsocketToken string `toml:"websocket_token"`
	// Session is the resolved session name, or empty when a socket path
	// was chosen instead. Socket is what is used.
	Session      string              `toml:"session"`
	Layout       string              `toml:"layout"`
	LayoutMode   protocol.LayoutMode `toml:"-"`
	Prefix       string              `toml:"prefix"`
	PrefixLabel  string              `toml:"-"`
	Shell        string              `toml:"shell"`
	WidthPresets []int               `toml:"width_presets"`
	PanStep      int                 `toml:"pan_step"`
	Startup      []StartupPane       `toml:"startup"`
	Theme        ThemeConfig         `toml:"theme"`
	Keys         map[string]any      `toml:"keys"`
	Bindings     []keys.Binding      `toml:"-"`
	// Mouse is a pointer so an absent key reads as the default (on)
	// rather than as false. Read MouseEnabled, not this.
	Mouse        *bool `toml:"mouse"`
	MouseEnabled bool  `toml:"-"`
	// Clipboard is a pointer so an absent key reads as the default (on)
	// rather than as false. Read ClipboardEnabled, not this. Off, this
	// client ignores clipboard writes from panes (OSC 52).
	Clipboard        *bool `toml:"clipboard"`
	ClipboardEnabled bool  `toml:"-"`
	// AutoCleanup is a pointer so an absent key reads as the default (on)
	// rather than as false. Read AutoCleanupEnabled, not this.
	AutoCleanup        *bool `toml:"auto_cleanup"`
	AutoCleanupEnabled bool  `toml:"-"`
	// KeepSessionOnOwnerLoss is a pointer so an absent key reads as the
	// default (on) rather than as false. Read
	// KeepSessionOnOwnerLossEnabled, not this. On, an owner whose
	// terminal hangs up detaches, and an owner that dies without a word
	// leaves the session running; off, either ends the session.
	KeepSessionOnOwnerLoss        *bool `toml:"keep_session_on_owner_loss"`
	KeepSessionOnOwnerLossEnabled bool  `toml:"-"`
	// TLS is a pointer so an absent key reads as the default (on)
	// rather than as false. Read TLSEnabled, not this.
	TLS        *bool  `toml:"tls"`
	TLSEnabled bool   `toml:"-"`
	TLSCert    string `toml:"tls_cert"`
	TLSKey     string `toml:"tls_key"`
	// LogLevelName is what was configured; LogLevel is it resolved.
	LogLevelName   string     `toml:"log_level"`
	LogLevel       slog.Level `toml:"-"`
	ConfigFile     string     `toml:"-"`
	ProjectTrusted bool       `toml:"-"`
	Notifications  string     `toml:"notifications"`
	// HostStatus reports the focused pane's status to the host terminal
	// with OSC 7501, for rich tab support (iTerm2 3.7.10). "auto" (the
	// default) or "off".
	HostStatus string        `toml:"host_status"`
	Macros     []MacroConfig `toml:"macros"`
	// FollowSet, FollowID and FollowReadOnly come from the attach
	// command line, not the config file: they describe this attach, not
	// the session. FollowID 0 means "the first other client" (#329).
	FollowSet      bool `toml:"-"`
	FollowID       int  `toml:"-"`
	FollowReadOnly bool `toml:"-"`
}

// MacroStepConfig describes one step in a configured input macro.
type MacroStepConfig = protocol.MacroStep

// MacroConfig describes a named input macro.
type MacroConfig = protocol.Macro

// StartupPane describes a column opened when a new session first attaches.
// An empty command starts the configured interactive shell.
// Type can be "dashboard" (or Dashboard can be true) to open the status dashboard.
type StartupPane struct {
	Type      string `toml:"type"`
	Dashboard bool   `toml:"dashboard"`
	Command   string `toml:"command"`
	Width     int    `toml:"width"`
	Pinned    bool   `toml:"pinned"`
}

// IsDashboard reports whether the pane is designated as a status dashboard pane.
func (p StartupPane) IsDashboard() bool {
	return p.Dashboard || strings.EqualFold(p.Type, "dashboard") || strings.EqualFold(p.Type, "status")
}

// ThemeConfig holds optional user-configured color and attribute overrides
// for the terminal UI chrome.
type ThemeConfig struct {
	Working      string `toml:"working"`
	NeedsInput   string `toml:"needs_input"`
	Done         string `toml:"done"`
	Failed       string `toml:"failed"`
	Focus        string `toml:"focus"`
	Dim          string `toml:"dim"`
	Divider      string `toml:"divider"`
	FocusDivider string `toml:"focus_divider"`
	HeaderFocus  string `toml:"header_focus"`
	Header       string `toml:"header"`
	ControlHints string `toml:"control_hints"`
	ControlKey   string `toml:"control_key"`
	ControlDesc  string `toml:"control_desc"`
}

// Limit explicit startup widths before allocating a VT grid or converting
// the width to the PTY's uint16 winsize. This still leaves ample room for
// intentionally wide columns.
const maxStartupWidth = 4096

// ConfigFlags contains command-line flag overrides passed into Load.
type ConfigFlags struct {
	ConfigFile         string
	Layout             string
	Prefix             string
	Socket             string
	Session            string
	Websocket          string
	WebsocketToken     string
	Shell              string
	DisableAutoCleanup bool
	DisableClipboard   bool
	// EndSessionOnOwnerLoss turns KeepSessionOnOwnerLoss off.
	EndSessionOnOwnerLoss bool
	DisableTLS            bool
	TLS                   bool
	TLSCert               string
	TLSKey                string
	TrustProject          bool
	AllowNested           bool
	Notifications         string
	HostStatus            string
	PromptTrust           func(path string, hasSensitive bool) bool
}

// DefaultConfigPath returns the standard XDG path for the wideboi config file.
func DefaultConfigPath(getenv func(string) string) string {
	if getenv == nil {
		getenv = os.Getenv
	}
	if xdg := getenv("XDG_CONFIG_HOME"); xdg != "" {
		return filepath.Join(xdg, "wideboi", "config.toml")
	}
	home, err := os.UserHomeDir()
	if err != nil {
		return ""
	}
	return filepath.Join(home, ".config", "wideboi", "config.toml")
}

// SessionDir holds the sockets of named sessions, and so their locks
// and logs.
func SessionDir() string {
	return filepath.Join(os.TempDir(), fmt.Sprintf("wideboi-%d", os.Getuid()))
}

// StateDir holds the durable state that must outlive a reboot, unlike
// the session directory under the system's temp dir: session
// checkpoints, today.
func StateDir() string {
	if xdg := os.Getenv("XDG_STATE_HOME"); xdg != "" {
		return filepath.Join(xdg, "wideboi")
	}
	home, err := os.UserHomeDir()
	if err != nil {
		return ""
	}
	return filepath.Join(home, ".local", "state", "wideboi")
}

// SessionCheckpointPath is the file a named session checkpoints its
// layout to. Empty for an unnamed session: with no name there is nothing
// for a later `wideboi -L` to find it by.
func SessionCheckpointPath(name string) string {
	if name == "" {
		return ""
	}
	return filepath.Join(StateDir(), "sessions", name+".json")
}

// EnsureSecureSessionDir validates ownership, type, symlinks, and permissions
// of the managed session directory, creating or securing it as needed.
//
// A symlinked directory (macOS /tmp, or a $TMPDIR a user names) is resolved
// to its real target and that target is checked, so a legitimate link is not
// refused (#397); the owner and chmod checks run on the resolved target.
func EnsureSecureSessionDir(dir string) error {
	resolved, fi, err := transport.SafeDir(dir)
	if errors.Is(err, os.ErrNotExist) {
		if err := os.MkdirAll(dir, 0700); err != nil {
			return fmt.Errorf("creating session directory %s: %w", dir, err)
		}
		resolved, fi, err = transport.SafeDir(dir)
	}
	if err != nil {
		return fmt.Errorf("inspecting session directory %s: %w", dir, err)
	}
	if !fi.IsDir() {
		return fmt.Errorf("session directory %s is not a directory", dir)
	}

	if err := checkDirOwner(resolved, fi); err != nil {
		return err
	}

	if fi.Mode().Perm()&0077 != 0 {
		if err := os.Chmod(resolved, 0700); err != nil {
			return fmt.Errorf("securing session directory %s: %w", resolved, err)
		}
		if fi, err = os.Lstat(resolved); err != nil {
			return fmt.Errorf("inspecting session directory %s after chmod: %w", resolved, err)
		}
		if fi.Mode().Perm()&0077 != 0 {
			return fmt.Errorf("session directory %s has insecure permissions %04o", resolved, fi.Mode().Perm())
		}
	}

	return nil
}

// ValidateCustomSocketDir verifies that a user-specified custom socket directory
// is a real directory and not insecurely accessible by other users.
func ValidateCustomSocketDir(dir string) error {
	resolved, fi, err := transport.SafeDir(dir)
	if errors.Is(err, os.ErrNotExist) {
		if err := os.MkdirAll(dir, 0700); err != nil {
			return fmt.Errorf("creating custom socket directory %s: %w", dir, err)
		}
		return nil
	}
	if err != nil {
		return fmt.Errorf("inspecting custom socket directory %s: %w", dir, err)
	}
	if !fi.IsDir() {
		return fmt.Errorf("custom socket directory %s is not a directory", dir)
	}

	// Disallow a world-writable directory without the sticky bit, owned by
	// someone else, so one user's socket cannot be swapped for another's.
	if fi.Mode().Perm()&0002 != 0 && fi.Mode()&os.ModeSticky == 0 {
		if err := checkDirOwner(resolved, fi); err != nil {
			return fmt.Errorf("custom socket directory %s is world-writable without sticky bit and owned by another user: %w", resolved, err)
		}
	}

	return nil
}

func checkDirOwner(dir string, fi os.FileInfo) error {
	stat, ok := fi.Sys().(*syscall.Stat_t)
	if ok && stat.Uid != uint32(os.Getuid()) {
		return fmt.Errorf("directory %s is owned by uid %d, want %d", dir, stat.Uid, os.Getuid())
	}
	return nil
}

// SessionSocketPath is where the session called name listens.
func SessionSocketPath(name string) string {
	return filepath.Join(SessionDir(), name+".sock")
}

// DefaultSocketPath is the session a bare wideboi means.
func DefaultSocketPath() string {
	return SessionSocketPath("default")
}

var sessionNameRE = regexp.MustCompile(`^[A-Za-z0-9_][A-Za-z0-9_.-]*$`)

// validateSessionName keeps a name a single, visible path element that
// cannot be mistaken for a flag.
func validateSessionName(name string) error {
	if !sessionNameRE.MatchString(name) {
		return fmt.Errorf("session name %q: use letters, digits, '_', '-' and '.', not starting with '.' or '-'", name)
	}
	return nil
}

// ValidSessionName reports whether -L could address name. Shared with
// `wideboi ls`, so both apply one rule.
func ValidSessionName(name string) bool {
	return validateSessionName(name) == nil
}

// SessionName reports the name a user would pass to -L for socket, if
// it is a named session's socket at all.
func SessionName(socket string) (string, bool) {
	if filepath.Dir(socket) != SessionDir() || !strings.HasSuffix(socket, ".sock") {
		return "", false
	}
	name := strings.TrimSuffix(filepath.Base(socket), ".sock")
	return name, ValidSessionName(name)
}

// applySessionLayer applies one precedence layer's choice of session:
// a name, a path, or neither. Both at once is ambiguous, so it is an
// error rather than a silent preference.
func applySessionLayer(cfg *Config, layer, session, socket string) error {
	switch {
	case session != "" && socket != "":
		if socket != SessionSocketPath(session) {
			return fmt.Errorf("%s sets both a session name (%q) and a socket path (%q); set one, not both", layer, session, socket)
		}
		if err := validateSessionName(session); err != nil {
			return fmt.Errorf("%s: %w", layer, err)
		}
		cfg.Socket = socket
		cfg.Session = session
	case session != "":
		if err := validateSessionName(session); err != nil {
			return fmt.Errorf("%s: %w", layer, err)
		}
		cfg.Socket = SessionSocketPath(session)
		cfg.Session = session
	case socket != "":
		cfg.Socket = socket
		cfg.Session = ""
	}
	return nil
}

// Load loads and validates configuration by resolving precedence:
// Defaults -> TOML file -> Environment variables -> Command-line flags.
func Load(flags ConfigFlags, getenv func(string) string) (Config, []keys.Binding, error) {
	if getenv == nil {
		getenv = os.Getenv
	}

	// 1. Defaults.
	// SHELL is a general POSIX environment variable set by login shells, so it
	// serves as the baseline default when not configured in TOML. WIDEBOI_SHELL
	// is the wideboi-specific environment override that takes precedence over TOML.
	cfg := Config{
		Layout:         "cards",
		PanStep:        10,
		Prefix:         "ctrl+b",
		Socket:         DefaultSocketPath(),
		Session:        "default",
		Shell:          getenv("SHELL"),
		Websocket:      "",
		WebsocketToken: "",
	}
	if cfg.Shell == "" {
		cfg.Shell = "/bin/sh"
	}

	// Environment variable for project trust
	if envTrust := getenv("WIDEBOI_TRUST_PROJECT"); envTrust != "" {
		if v, err := ParseBoolEnv("WIDEBOI_TRUST_PROJECT", envTrust); err == nil && v {
			flags.TrustProject = true
		}
	}

	// 2. Discover or read TOML config files
	applyFile := func(cfgFile string, explicit bool, trusted bool) error {
		if cfgFile == "" {
			return nil
		}
		data, err := os.ReadFile(cfgFile)
		if err != nil {
			if explicit || !os.IsNotExist(err) {
				return fmt.Errorf("config file %q: %w", cfgFile, err)
			}
			// Implicit file not existing is ignored
			return nil
		}
		var fileCfg Config
		if err := toml.Unmarshal(data, &fileCfg); err != nil {
			return fmt.Errorf("parsing config file %q: %w", cfgFile, err)
		}
		var panSetting struct {
			PanStep *int `toml:"pan_step"`
		}
		if err := toml.Unmarshal(data, &panSetting); err != nil {
			return err
		}

		// Always apply safe appearance and layout settings
		if fileCfg.Layout != "" {
			cfg.Layout = fileCfg.Layout
		}
		if fileCfg.Prefix != "" {
			cfg.Prefix = fileCfg.Prefix
		}
		if len(fileCfg.Keys) > 0 {
			if cfg.Keys == nil {
				cfg.Keys = make(map[string]any)
			}
			for k, v := range fileCfg.Keys {
				cfg.Keys[k] = v
			}
		}
		if fileCfg.Mouse != nil {
			cfg.Mouse = fileCfg.Mouse
		}
		// An untrusted project may turn pane clipboard writes off but
		// not on: a user's global opt-out guards against clipboard
		// poisoning, and a checkout must not be able to undo it.
		if fileCfg.Clipboard != nil && (trusted || !*fileCfg.Clipboard) {
			cfg.Clipboard = fileCfg.Clipboard
		}
		if fileCfg.AutoCleanup != nil {
			cfg.AutoCleanup = fileCfg.AutoCleanup
		}
		if fileCfg.KeepSessionOnOwnerLoss != nil {
			cfg.KeepSessionOnOwnerLoss = fileCfg.KeepSessionOnOwnerLoss
		}
		if len(fileCfg.WidthPresets) > 0 {
			cfg.WidthPresets = fileCfg.WidthPresets
		}
		if panSetting.PanStep != nil {
			cfg.PanStep = *panSetting.PanStep
		}
		if fileCfg.LogLevelName != "" {
			cfg.LogLevelName = fileCfg.LogLevelName
		}
		if fileCfg.Theme != (ThemeConfig{}) {
			cfg.Theme = fileCfg.Theme
		}
		if fileCfg.Notifications != "" {
			cfg.Notifications = fileCfg.Notifications
		}

		if !trusted {
			hasSensitive := fileCfg.Startup != nil ||
				fileCfg.Shell != "" ||
				fileCfg.Session != "" ||
				fileCfg.Socket != "" ||
				fileCfg.Websocket != "" ||
				fileCfg.WebsocketToken != "" ||
				fileCfg.TLS != nil ||
				fileCfg.TLSCert != "" ||
				fileCfg.TLSKey != "" ||
				len(fileCfg.Macros) > 0

			if hasSensitive {
				slog.Warn("ignoring sensitive settings from untrusted project configuration; run 'wideboi trust' to enable", "path", cfgFile)
			}
		} else {
			// Apply sensitive settings for trusted configurations
			if err := applySessionLayer(&cfg, "config file "+cfgFile, fileCfg.Session, fileCfg.Socket); err != nil {
				return err
			}
			if fileCfg.Shell != "" {
				cfg.Shell = fileCfg.Shell
			}
			if fileCfg.Startup != nil {
				cfg.Startup = fileCfg.Startup
			}
			if fileCfg.Websocket != "" {
				cfg.Websocket = fileCfg.Websocket
			}
			if fileCfg.WebsocketToken != "" {
				cfg.WebsocketToken = fileCfg.WebsocketToken
			}
			if fileCfg.TLS != nil {
				cfg.TLS = fileCfg.TLS
			}
			if fileCfg.TLSCert != "" {
				cfg.TLSCert = fileCfg.TLSCert
			}
			if fileCfg.TLSKey != "" {
				cfg.TLSKey = fileCfg.TLSKey
			}
			if len(fileCfg.Macros) > 0 {
				cfg.Macros = fileCfg.Macros
			}
		}

		if cfg.ConfigFile == "" {
			cfg.ConfigFile = cfgFile
		} else {
			cfg.ConfigFile += ", " + cfgFile
		}
		return nil
	}

	if flags.ConfigFile != "" {
		cfg.ProjectTrusted = true
		if err := applyFile(flags.ConfigFile, true, true); err != nil {
			return Config{}, nil, err
		}
	} else {
		if err := applyFile(DefaultConfigPath(getenv), false, true); err != nil {
			return Config{}, nil, err
		}
		projectFile := ".wideboi.toml"
		trusted := flags.TrustProject
		if !trusted {
			if data, err := os.ReadFile(projectFile); err == nil {
				trusted = IsProjectTrusted(projectFile, data, getenv)
				if !trusted && flags.PromptTrust != nil {
					var testCfg Config
					if err := toml.Unmarshal(data, &testCfg); err == nil {
						hasSensitive := testCfg.Startup != nil ||
							testCfg.Shell != "" ||
							testCfg.Session != "" ||
							testCfg.Socket != "" ||
							testCfg.Websocket != "" ||
							testCfg.WebsocketToken != "" ||
							testCfg.TLS != nil ||
							testCfg.TLSCert != "" ||
							testCfg.TLSKey != "" ||
							len(testCfg.Macros) > 0

						if hasSensitive && flags.PromptTrust(projectFile, true) {
							if _, _, err := TrustProject(projectFile, getenv); err == nil {
								trusted = true
							}
						}
					}
				}
			}
		}
		cfg.ProjectTrusted = trusted
		if err := applyFile(projectFile, false, trusted); err != nil {
			return Config{}, nil, err
		}
	}

	if len(cfg.Macros) == 0 {
		macrosFile := UserMacrosPath(getenv)
		if data, err := os.ReadFile(macrosFile); err == nil {
			var mf struct {
				Macros []MacroConfig `toml:"macros"`
			}
			if err := toml.Unmarshal(data, &mf); err == nil && len(mf.Macros) > 0 {
				cfg.Macros = mf.Macros
			}
		}
	}

	// 3. Environment variables
	if envLayout := getenv("WIDEBOI_LAYOUT"); envLayout != "" {
		cfg.Layout = envLayout
	}
	if envWS := getenv("WIDEBOI_WEBSOCKET"); envWS != "" {
		cfg.Websocket = envWS
	}
	if envToken := getenv("WIDEBOI_WEBSOCKET_TOKEN"); envToken != "" {
		cfg.WebsocketToken = envToken
	}
	if envPrefix := getenv("WIDEBOI_PREFIX"); envPrefix != "" {
		cfg.Prefix = envPrefix
	}
	if err := applySessionLayer(&cfg, "environment", getenv("WIDEBOI_SESSION"), getenv("WIDEBOI_SOCK")); err != nil {
		return Config{}, nil, err
	}
	if envShell := getenv("WIDEBOI_SHELL"); envShell != "" {
		cfg.Shell = envShell
	}
	if envLevel := getenv("WIDEBOI_LOG_LEVEL"); envLevel != "" {
		cfg.LogLevelName = envLevel
	}
	if envNotifications := getenv("WIDEBOI_NOTIFICATIONS"); envNotifications != "" {
		cfg.Notifications = envNotifications
	}
	if envHostStatus := getenv("WIDEBOI_HOST_STATUS"); envHostStatus != "" {
		cfg.HostStatus = envHostStatus
	}
	if envClipboard := getenv("WIDEBOI_CLIPBOARD"); envClipboard != "" {
		v, err := ParseBoolEnv("WIDEBOI_CLIPBOARD", envClipboard)
		if err != nil {
			return Config{}, nil, err
		}
		cfg.Clipboard = &v
	}
	if envAutoCleanup := getenv("WIDEBOI_AUTO_CLEANUP"); envAutoCleanup != "" {
		v, err := ParseBoolEnv("WIDEBOI_AUTO_CLEANUP", envAutoCleanup)
		if err != nil {
			return Config{}, nil, err
		}
		cfg.AutoCleanup = &v
	}
	if envKeep := getenv("WIDEBOI_KEEP_SESSION_ON_OWNER_LOSS"); envKeep != "" {
		v, err := ParseBoolEnv("WIDEBOI_KEEP_SESSION_ON_OWNER_LOSS", envKeep)
		if err != nil {
			return Config{}, nil, err
		}
		cfg.KeepSessionOnOwnerLoss = &v
	}
	envTLS := getenv("WIDEBOI_TLS")
	envDisableTLS := getenv("WIDEBOI_DISABLE_TLS")
	if envTLS != "" || envDisableTLS != "" {
		var tlsVal *bool
		if envTLS != "" {
			v, err := ParseBoolEnv("WIDEBOI_TLS", envTLS)
			if err != nil {
				return Config{}, nil, err
			}
			tlsVal = &v
		}
		if envDisableTLS != "" {
			v, err := ParseBoolEnv("WIDEBOI_DISABLE_TLS", envDisableTLS)
			if err != nil {
				return Config{}, nil, err
			}
			disableTLS := !v
			if tlsVal != nil && *tlsVal != disableTLS {
				return Config{}, nil, fmt.Errorf("conflicting environment variables: WIDEBOI_TLS=%q and WIDEBOI_DISABLE_TLS=%q", envTLS, envDisableTLS)
			}
			tlsVal = &disableTLS
		}
		cfg.TLS = tlsVal
	}
	if envCert := getenv("WIDEBOI_TLS_CERT"); envCert != "" {
		cfg.TLSCert = envCert
	}
	if envKey := getenv("WIDEBOI_TLS_KEY"); envKey != "" {
		cfg.TLSKey = envKey
	}

	// 4. Command line flags
	if flags.Layout != "" {
		cfg.Layout = flags.Layout
	}
	if flags.Websocket != "" {
		cfg.Websocket = flags.Websocket
	}
	if flags.WebsocketToken != "" {
		cfg.WebsocketToken = flags.WebsocketToken
	}
	if flags.Prefix != "" {
		cfg.Prefix = flags.Prefix
	}
	if err := applySessionLayer(&cfg, "command line", flags.Session, flags.Socket); err != nil {
		return Config{}, nil, err
	}
	if flags.Shell != "" {
		cfg.Shell = flags.Shell
	}
	if flags.Notifications != "" {
		cfg.Notifications = flags.Notifications
	}
	if flags.HostStatus != "" {
		cfg.HostStatus = flags.HostStatus
	}
	if flags.DisableAutoCleanup {
		v := false
		cfg.AutoCleanup = &v
	}
	if flags.DisableClipboard {
		v := false
		cfg.Clipboard = &v
	}
	if flags.EndSessionOnOwnerLoss {
		v := false
		cfg.KeepSessionOnOwnerLoss = &v
	}
	if flags.DisableTLS && flags.TLS {
		return Config{}, nil, fmt.Errorf("command line sets both --tls and --disable-tls; set one, not both")
	}
	if flags.DisableTLS {
		v := false
		cfg.TLS = &v
	}
	if flags.TLS {
		v := true
		cfg.TLS = &v
	}
	if flags.TLSCert != "" {
		cfg.TLSCert = flags.TLSCert
	}
	if flags.TLSKey != "" {
		cfg.TLSKey = flags.TLSKey
	}

	// 5. Validation
	// Layout
	switch strings.ToLower(strings.TrimSpace(cfg.Layout)) {
	case "", "cards":
		cfg.Layout = "cards"
		cfg.LayoutMode = protocol.LayoutCards
	case "scroll":
		cfg.Layout = "scroll"
		cfg.LayoutMode = protocol.LayoutScroll
	default:
		return Config{}, nil, fmt.Errorf("layout %q: want \"scroll\" or \"cards\"", cfg.Layout)
	}

	// Prefix
	prefix, prefixLabel, err := parsePrefix(cfg.Prefix)
	if err != nil {
		return Config{}, nil, err
	}
	cfg.Prefix = prefix
	cfg.PrefixLabel = prefixLabel

	// Socket
	if cfg.Socket == "" {
		cfg.Socket = DefaultSocketPath()
	}
	socketDir := filepath.Dir(cfg.Socket)
	if socketDir == SessionDir() {
		if err := EnsureSecureSessionDir(socketDir); err != nil {
			return Config{}, nil, fmt.Errorf("ensuring session directory: %w", err)
		}
	} else {
		if err := ValidateCustomSocketDir(socketDir); err != nil {
			return Config{}, nil, fmt.Errorf("validating socket directory: %w", err)
		}
	}

	// Shell
	if cfg.Shell == "" {
		cfg.Shell = "/bin/sh"
	}

	// Log level
	level, err := logger.ParseLevel(cfg.LogLevelName)
	if err != nil {
		return Config{}, nil, err
	}
	cfg.LogLevel = level

	// Notifications
	switch strings.ToLower(strings.TrimSpace(cfg.Notifications)) {
	case "", "auto":
		cfg.Notifications = "auto"
	case "osc9", "osc99", "bell", "off":
		cfg.Notifications = strings.ToLower(strings.TrimSpace(cfg.Notifications))
	default:
		return Config{}, nil, fmt.Errorf("notifications %q: want \"auto\", \"osc9\", \"osc99\", \"bell\", or \"off\"", cfg.Notifications)
	}

	// Host status: OSC 7501 reports to the host terminal for rich tabs.
	switch strings.ToLower(strings.TrimSpace(cfg.HostStatus)) {
	case "", "auto":
		cfg.HostStatus = "auto"
	case "off":
		cfg.HostStatus = "off"
	default:
		return Config{}, nil, fmt.Errorf("host_status %q: want \"auto\" or \"off\"", cfg.HostStatus)
	}

	// Mouse
	cfg.MouseEnabled = cfg.Mouse == nil || *cfg.Mouse

	// Clipboard
	cfg.ClipboardEnabled = cfg.Clipboard == nil || *cfg.Clipboard

	// AutoCleanup
	cfg.AutoCleanupEnabled = cfg.AutoCleanup == nil || *cfg.AutoCleanup

	// KeepSessionOnOwnerLoss
	cfg.KeepSessionOnOwnerLossEnabled = cfg.KeepSessionOnOwnerLoss == nil || *cfg.KeepSessionOnOwnerLoss

	// TLS
	if (cfg.TLSCert != "" && cfg.TLSKey == "") || (cfg.TLSCert == "" && cfg.TLSKey != "") {
		return Config{}, nil, fmt.Errorf("both tls_cert and tls_key must be specified")
	}
	if cfg.TLSCert != "" && cfg.TLSKey != "" && cfg.TLS == nil {
		v := true
		cfg.TLS = &v
	}
	cfg.TLSEnabled = cfg.TLS == nil || *cfg.TLS

	// Keys
	lists, err := keyLists(cfg.Keys)
	if err != nil {
		return Config{}, nil, fmt.Errorf("keys configuration: %w", err)
	}
	bindings, err := keys.BuildBindings(lists)
	if err != nil {
		return Config{}, nil, fmt.Errorf("keys configuration: %w", err)
	}

	// Width presets
	if cfg.PanStep <= 0 {
		return Config{}, nil, fmt.Errorf("pan_step: must be positive")
	}
	for _, p := range cfg.WidthPresets {
		if p < 20 || p > maxStartupWidth {
			return Config{}, nil, fmt.Errorf("width_presets: invalid preset %d (must be between 20 and %d)", p, maxStartupWidth)
		}
	}
	for i, pane := range cfg.Startup {
		if pane.Width != 0 && (pane.Width < 20 || pane.Width > maxStartupWidth) {
			return Config{}, nil, fmt.Errorf("startup pane %d: width %d must be between 20 and %d", i+1, pane.Width, maxStartupWidth)
		}
		if pane.Command != "" && strings.TrimSpace(pane.Command) == "" {
			return Config{}, nil, fmt.Errorf("startup pane %d: command must not be blank", i+1)
		}
	}

	cfg.Bindings = bindings
	return cfg, bindings, nil
}

func parsePrefix(name string) (prefix, label string, err error) {
	name = strings.ToLower(strings.TrimSpace(name))
	if name == "" {
		return "ctrl+b", "C-b", nil
	}
	if name == "ctrl+space" {
		return "ctrl+space", "C-space", nil
	}
	if strings.HasPrefix(name, "ctrl+") && len(name) == 6 {
		letter := name[5:6]
		if letter >= "a" && letter <= "z" {
			if why, bad := keys.Reserved[letter]; bad {
				return "", "", fmt.Errorf("prefix %q is reserved: ctrl+%s is %s, so it has no repeat form",
					name, letter, why)
			}
			return name, "C-" + letter, nil
		}
	}
	return "", "", fmt.Errorf("prefix %q: want \"ctrl+<a-z>\" or \"ctrl+space\"", name)
}

// keyLists turns the decoded [keys] table into one key list per action.
// A string is a one-key list; an empty list unbinds the action.
func keyLists(raw map[string]any) (map[string][]string, error) {
	out := make(map[string][]string, len(raw))
	for act, v := range raw {
		switch v := v.(type) {
		case string:
			out[act] = []string{v}
		case []any:
			list := make([]string, 0, len(v))
			for _, e := range v {
				s, ok := e.(string)
				if !ok {
					return nil, fmt.Errorf("action %q: list entries must be quoted key names, got %v", act, e)
				}
				list = append(list, s)
			}
			out[act] = list
		default:
			return nil, fmt.Errorf("action %q: want a key name or a list of key names, got %v", act, v)
		}
	}
	return out, nil
}

// DefaultMacros returns the standard input macros provided by wideboi.
func DefaultMacros() []protocol.Macro {
	return []protocol.Macro{
		{
			Name: "History Search",
			Steps: []protocol.MacroStep{
				{Key: "r", Code: "KeyR", Ctrl: true},
			},
		},
		{
			Name: "Git Status",
			Steps: []protocol.MacroStep{
				{Text: "git status"},
				{Key: "Enter", Code: "Enter"},
			},
		},
		{
			Name: "Interrupt",
			Steps: []protocol.MacroStep{
				{Key: "c", Code: "KeyC", Ctrl: true},
			},
		},
		{
			Name: "Clear",
			Steps: []protocol.MacroStep{
				{Key: "l", Code: "KeyL", Ctrl: true},
			},
		},
	}
}

// ParseBoolEnv parses a boolean environment variable value.
func ParseBoolEnv(name, val string) (bool, error) {
	switch strings.ToLower(strings.TrimSpace(val)) {
	case "1", "true", "yes", "on":
		return true, nil
	case "0", "false", "no", "off":
		return false, nil
	default:
		return false, fmt.Errorf("%s %q: want boolean (true/false/1/0/yes/no/on/off)", name, val)
	}
}

// ResolvedMacros returns the configured macros, or DefaultMacros if none are configured.
func (c *Config) ResolvedMacros() []protocol.Macro {
	if len(c.Macros) == 0 {
		return DefaultMacros()
	}
	out := make([]protocol.Macro, len(c.Macros))
	for i, m := range c.Macros {
		out[i] = protocol.Macro{
			Name:  m.Name,
			Steps: append([]protocol.MacroStep(nil), m.Steps...),
		}
	}
	return out
}

// UserMacrosPath returns the user-level macros configuration file path.
func UserMacrosPath(getenv func(string) string) string {
	if getenv == nil {
		getenv = os.Getenv
	}
	xdg := getenv("XDG_CONFIG_HOME")
	if xdg == "" {
		home := getenv("HOME")
		if home == "" {
			home = os.Getenv("HOME")
		}
		xdg = filepath.Join(home, ".config")
	}
	return filepath.Join(xdg, "wideboi", "macros.toml")
}

var (
	macrosSaveMu sync.Mutex
	macrosTmpSeq uint64
)

// SaveMacrosFile writes macros to a TOML file atomically with restricted permissions (0600).
func SaveMacrosFile(path string, macros []protocol.Macro) error {
	macrosSaveMu.Lock()
	defer macrosSaveMu.Unlock()

	dir := filepath.Dir(path)
	if err := os.MkdirAll(dir, 0700); err != nil {
		return fmt.Errorf("create directory: %w", err)
	}
	var data struct {
		Macros []protocol.Macro `toml:"macros"`
	}
	data.Macros = macros
	b, err := toml.Marshal(data)
	if err != nil {
		return fmt.Errorf("marshal macros: %w", err)
	}
	seq := atomic.AddUint64(&macrosTmpSeq, 1)
	tmp := fmt.Sprintf("%s.tmp.%d.%d", path, os.Getpid(), seq)
	if err := os.WriteFile(tmp, b, 0600); err != nil {
		return fmt.Errorf("write temp macros: %w", err)
	}
	if err := os.Rename(tmp, path); err != nil {
		_ = os.Remove(tmp)
		return fmt.Errorf("rename macros file: %w", err)
	}
	return nil
}
