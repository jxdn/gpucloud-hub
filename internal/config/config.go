// Package config reads the hub's settings from environment variables
// (spec 09 T04, spec 11 §2.5) and refuses to start on any invalid value.
package config

import (
	"crypto/x509"
	"encoding/pem"
	"errors"
	"fmt"
	"log/slog"
	"net"
	"net/url"
	"os"
	"strconv"
	"strings"
	"time"
)

// Config is the hub's configuration. Build it with Load.
type Config struct {
	ListenAddr  string // HUB_LISTEN_ADDR: where the hub's plain-HTTP server listens; the gateway terminates TLS
	PublicURL   string // HUB_PUBLIC_URL: what browsers and hubctl use, without a trailing slash
	AgentURL    string // HUB_AGENT_URL: what agents dial; defaults to PublicURL
	InternalURL string // HUB_INTERNAL_URL: loopback URL for the web shell's kubeconfig

	// AgentCAPEM is the content of HUB_AGENT_CA_FILE: certificates agents and
	// clients need to trust the gateway. Empty when the gateway's CA is public.
	AgentCAFile string
	AgentCAPEM  []byte

	AllowInsecureHTTP bool // HUB_ALLOW_INSECURE_HTTP: allow http:// public and agent URLs (Go tests only)

	DataDir           string // HUB_DATA_DIR: holds hub.db
	AgentImage        string // HUB_AGENT_IMAGE
	MockImage         string // HUB_MOCK_IMAGE
	EnableMockRuntime bool   // HUB_ENABLE_MOCK_RUNTIME

	ShellBinDir      string        // HUB_SHELL_BIN_DIR
	ShellMaxSessions int           // HUB_SHELL_MAX_SESSIONS
	ShellIdleTimeout time.Duration // HUB_SHELL_IDLE_TIMEOUT

	LogLevel  slog.Level // LOG_LEVEL: debug, info, warn, error
	LogFormat string     // LOG_FORMAT: json or text ("auto" resolves at Load)

	// BootstrapAdminPassword is HUB_BOOTSTRAP_ADMIN_PASSWORD (doc 10 §4.2),
	// exactly as set (not trimmed). Empty = generate one on first start. The
	// password policy is checked by auth.Local.Bootstrap.
	BootstrapAdminPassword Secret
}

// Secret is a configuration value that must never be printed or logged. fmt
// and slog show "[redacted]" (or "" when unset); Reveal returns the value.
type Secret string

// Reveal returns the secret value.
func (s Secret) Reveal() string { return string(s) }

// String implements fmt.Stringer (%v, %s, %q, %x) without the value.
func (s Secret) String() string {
	if s == "" {
		return ""
	}
	return "[redacted]"
}

// GoString implements fmt.GoStringer (%#v) without the value.
func (s Secret) GoString() string { return `config.Secret("` + s.String() + `")` }

// LogValue implements slog.LogValuer without the value.
func (s Secret) LogValue() slog.Value { return slog.StringValue(s.String()) }

// MarshalText keeps the value out of JSON and other text encodings.
func (s Secret) MarshalText() ([]byte, error) { return []byte(s.String()), nil }

// Log formats.
const (
	LogFormatJSON = "json"
	LogFormatText = "text"
)

// Defaults (spec 09 T04).
const (
	DefaultListenAddr       = "127.0.0.1:8080"
	DefaultPublicURL        = "https://localhost:8443"
	DefaultDataDir          = "./data"
	DefaultAgentImage       = "hub-agent:dev"
	DefaultMockImage        = "hub-mockllm:dev"
	DefaultShellBinDir      = "/opt/hub-shell/bin"
	DefaultShellMaxSessions = 10
	DefaultShellIdleTimeout = 30 * time.Minute
)

// Error lists every problem found, one per line.
type Error struct {
	Problems []string
}

func (e *Error) Error() string {
	return "invalid configuration:\n  " + strings.Join(e.Problems, "\n  ")
}

// Load reads the configuration. getenv is os.Getenv in production; isTerminal
// reports whether stderr is a terminal and picks the log format for "auto".
func Load(getenv func(string) string, isTerminal bool) (Config, error) {
	l := loader{getenv: getenv}

	c := Config{
		ListenAddr:        l.str("HUB_LISTEN_ADDR", DefaultListenAddr),
		AllowInsecureHTTP: l.boolean("HUB_ALLOW_INSECURE_HTTP"),
		DataDir:           l.str("HUB_DATA_DIR", DefaultDataDir),
		AgentImage:        l.str("HUB_AGENT_IMAGE", DefaultAgentImage),
		MockImage:         l.str("HUB_MOCK_IMAGE", DefaultMockImage),
		EnableMockRuntime: l.boolean("HUB_ENABLE_MOCK_RUNTIME"),
		ShellBinDir:       l.str("HUB_SHELL_BIN_DIR", DefaultShellBinDir),
		ShellMaxSessions:  l.positiveInt("HUB_SHELL_MAX_SESSIONS", DefaultShellMaxSessions),
		ShellIdleTimeout:  l.positiveDuration("HUB_SHELL_IDLE_TIMEOUT", DefaultShellIdleTimeout),
		LogLevel:          l.logLevel("LOG_LEVEL"),
		LogFormat:         l.logFormat("LOG_FORMAT", isTerminal),
	}

	port := l.listenPort(c.ListenAddr)

	c.PublicURL = l.externalURL("HUB_PUBLIC_URL", l.str("HUB_PUBLIC_URL", DefaultPublicURL), c.AllowInsecureHTTP)
	c.AgentURL = c.PublicURL
	if v := l.str("HUB_AGENT_URL", ""); v != "" {
		c.AgentURL = l.externalURL("HUB_AGENT_URL", v, c.AllowInsecureHTTP)
	}
	c.InternalURL = l.internalURL(l.str("HUB_INTERNAL_URL", "http://127.0.0.1:"+port))

	// Doc 10 §15. Static admin auth only for now: the local provider is the
	// only one, so an auth.yaml (LDAP providers) is refused rather than ignored.
	c.BootstrapAdminPassword = Secret(getenv("HUB_BOOTSTRAP_ADMIN_PASSWORD"))
	if v := l.str("HUB_AUTH_CONFIG", ""); v != "" {
		l.fail("HUB_AUTH_CONFIG: %q is set, but this hub supports only the local provider (LDAP comes later); unset it", v)
	}

	c.AgentCAFile = l.str("HUB_AGENT_CA_FILE", "")
	if c.AgentCAFile != "" {
		c.AgentCAPEM = l.caFile(c.AgentCAFile)
	}

	if len(l.problems) > 0 {
		return Config{}, &Error{Problems: l.problems}
	}
	return c, nil
}

type loader struct {
	getenv   func(string) string
	problems []string
}

func (l *loader) fail(format string, args ...any) {
	l.problems = append(l.problems, fmt.Sprintf(format, args...))
}

// str returns the trimmed value, or def when unset or blank.
func (l *loader) str(key, def string) string {
	if v := strings.TrimSpace(l.getenv(key)); v != "" {
		return v
	}
	return def
}

func (l *loader) boolean(key string) bool {
	v := l.str(key, "")
	if v == "" {
		return false
	}
	b, err := strconv.ParseBool(v)
	if err != nil {
		l.fail("%s: %q is not a boolean (use true or false)", key, v)
	}
	return b
}

func (l *loader) positiveInt(key string, def int) int {
	v := l.str(key, "")
	if v == "" {
		return def
	}
	n, err := strconv.Atoi(v)
	if err != nil || n < 1 {
		l.fail("%s: %q must be a whole number of at least 1", key, v)
	}
	return n
}

func (l *loader) positiveDuration(key string, def time.Duration) time.Duration {
	v := l.str(key, "")
	if v == "" {
		return def
	}
	d, err := time.ParseDuration(v)
	if err != nil || d <= 0 {
		l.fail("%s: %q must be a positive duration such as 30m or 1h", key, v)
	}
	return d
}

func (l *loader) logLevel(key string) slog.Level {
	v := l.str(key, "info")
	var lvl slog.Level
	switch strings.ToLower(v) {
	case "debug", "info", "warn", "error":
		_ = lvl.UnmarshalText([]byte(v))
	default:
		l.fail("%s: %q must be debug, info, warn or error", key, v)
	}
	return lvl
}

func (l *loader) logFormat(key string, isTerminal bool) string {
	switch v := strings.ToLower(l.str(key, "auto")); v {
	case "auto":
		if isTerminal {
			return LogFormatText
		}
		return LogFormatJSON
	case LogFormatJSON, LogFormatText:
		return v
	default:
		l.fail("%s: %q must be auto, json or text", key, v)
		return LogFormatJSON
	}
}

func (l *loader) listenPort(addr string) string {
	_, port, err := net.SplitHostPort(addr)
	if err != nil {
		l.fail("HUB_LISTEN_ADDR: %q must be host:port, e.g. 127.0.0.1:8080", addr)
		return "8080"
	}
	// Port 0 picks a free port (tests); the caller then fixes InternalURL.
	if n, err := strconv.Atoi(port); err != nil || n < 0 || n > 65535 {
		l.fail("HUB_LISTEN_ADDR: port %q must be between 0 and 65535", port)
		return "8080"
	}
	return port
}

// externalURL validates a URL that agents, browsers or hubctl use. It must be
// https (spec 11 §2.5) unless insecure HTTP is allowed, with no path, query or fragment.
func (l *loader) externalURL(key, raw string, allowHTTP bool) string {
	u, err := url.Parse(raw)
	if err != nil || u.Host == "" || u.Hostname() == "" {
		l.fail("%s: %q must be an absolute URL such as https://hub.example.com", key, raw)
		return raw
	}
	switch {
	case u.Scheme == "https":
	case u.Scheme == "http" && allowHTTP:
	case u.Scheme == "http":
		l.fail("%s: %q must use https:// (HTTPS is required in every environment; HUB_ALLOW_INSECURE_HTTP=true is for tests only)", key, raw)
	default:
		l.fail("%s: %q must use https://", key, raw)
	}
	if u.User != nil || (u.Path != "" && u.Path != "/") || u.RawQuery != "" || u.Fragment != "" {
		l.fail("%s: %q must be just scheme://host[:port], with no credentials, path, query or fragment", key, raw)
	}
	// url.Parse accepts sub-delimiters such as ' in hosts. The URL ends up in a
	// shell command (the install command), so allow only DNS names and IPs.
	if !validHost(u.Hostname()) {
		l.fail("%s: %q must have a DNS name or IP address as its host", key, raw)
	}
	return u.Scheme + "://" + u.Host
}

// validHost reports whether h is an IP address or a DNS name made of letters,
// digits and hyphens in dot-separated labels (a trailing dot is allowed).
func validHost(h string) bool {
	if net.ParseIP(h) != nil {
		return true
	}
	h = strings.TrimSuffix(h, ".")
	if h == "" || len(h) > 253 {
		return false
	}
	for label := range strings.SplitSeq(h, ".") {
		if label == "" || len(label) > 63 || label[0] == '-' || label[len(label)-1] == '-' {
			return false
		}
		for _, r := range label {
			if (r < 'a' || r > 'z') && (r < 'A' || r > 'Z') && (r < '0' || r > '9') && r != '-' {
				return false
			}
		}
	}
	return true
}

// internalURL validates HUB_INTERNAL_URL: the web shell reaches the hub over
// loopback inside its own container, so plain http is expected here.
func (l *loader) internalURL(raw string) string {
	u, err := url.Parse(raw)
	if err != nil || (u.Scheme != "http" && u.Scheme != "https") || u.Hostname() == "" {
		l.fail("HUB_INTERNAL_URL: %q must be an absolute http(s) URL such as http://127.0.0.1:8080", raw)
		return raw
	}
	if u.User != nil || (u.Path != "" && u.Path != "/") || u.RawQuery != "" || u.Fragment != "" {
		l.fail("HUB_INTERNAL_URL: %q must be just scheme://host:port", raw)
	}
	return u.Scheme + "://" + u.Host
}

// caFile reads a PEM bundle and checks it holds only certificates. The hub
// serves this file publicly (GET /ca.pem), so a private key in it is refused.
func (l *loader) caFile(path string) []byte {
	data, err := os.ReadFile(path)
	if err != nil {
		l.fail("HUB_AGENT_CA_FILE: %v", unwrapPathError(err))
		return nil
	}
	rest, certs := data, 0
	for {
		var block *pem.Block
		block, rest = pem.Decode(rest)
		if block == nil {
			break
		}
		if block.Type != "CERTIFICATE" {
			l.fail("HUB_AGENT_CA_FILE: %s contains a %q block; it must hold only CA certificates (it is served publicly)", path, block.Type)
			return nil
		}
		if _, err := x509.ParseCertificate(block.Bytes); err != nil {
			l.fail("HUB_AGENT_CA_FILE: %s: bad certificate: %v", path, err)
			return nil
		}
		certs++
	}
	if certs == 0 {
		l.fail("HUB_AGENT_CA_FILE: %s holds no PEM certificates", path)
		return nil
	}
	return data
}

func unwrapPathError(err error) error {
	var pe *os.PathError
	if errors.As(err, &pe) {
		return fmt.Errorf("%s: %w", pe.Path, pe.Err)
	}
	return err
}
