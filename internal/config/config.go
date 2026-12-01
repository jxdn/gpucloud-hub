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
	"net/netip"
	"net/url"
	"os"
	"regexp"
	"strconv"
	"strings"
	"time"
	_ "time/tzdata" // billing time zones without the host's zoneinfo (distroless image)

	"github.com/jxdn/gpucloud-api/api"
)

// Config is the hub's configuration. Build it with Load.
type Config struct {
	ListenAddr  string // HUB_LISTEN_ADDR: where the hub's plain-HTTP server listens; the gateway terminates TLS
	PublicURL   string // HUB_PUBLIC_URL: what browsers and hubctl use, without a trailing slash
	AgentURL    string // HUB_AGENT_URL: what agents dial; defaults to PublicURL
	InternalURL string // HUB_INTERNAL_URL: the hub URL in the web shell's kubeconfig (https); defaults to PublicURL

	// AgentCAPEM is the content of HUB_AGENT_CA_FILE: certificates agents and
	// clients need to trust the gateway. Empty when the gateway's CA is public.
	AgentCAFile string
	AgentCAPEM  []byte

	AllowInsecureHTTP bool // HUB_ALLOW_INSECURE_HTTP: allow http:// public and agent URLs (Go tests only)

	DataDir           string // HUB_DATA_DIR: holds hub.db
	AgentImage        string // HUB_AGENT_IMAGE
	MockImage         string // HUB_MOCK_IMAGE
	PodToolsImage     string // HUB_POD_TOOLS_IMAGE: "" = no SSH in GPU pods (spec 13 §10.4)
	EnableMockRuntime bool   // HUB_ENABLE_MOCK_RUNTIME

	ShellBinDir      string        // HUB_SHELL_BIN_DIR
	ShellMaxSessions int           // HUB_SHELL_MAX_SESSIONS
	ShellIdleTimeout time.Duration // HUB_SHELL_IDLE_TIMEOUT

	// GPU pods (spec 13).
	PodsAllowCustomImages bool          // HUB_PODS_ALLOW_CUSTOM_IMAGES: operators and admins may use their own images (D3)
	PodExecMaxSessions    int           // HUB_POD_EXEC_MAX_SESSIONS
	PodExecIdleTimeout    time.Duration // HUB_POD_EXEC_IDLE_TIMEOUT

	// Browser links to pods (spec 13 §10.2): both set or neither; off when unset.
	PodsListenAddr string // HUB_PODS_LISTEN_ADDR: the pods listener, behind the gateway's :8444 site
	PodsPublicURL  string // HUB_PODS_PUBLIC_URL: https://<host>:8444, another origin than HUB_PUBLIC_URL

	// Billing (spec 13 §10.1).
	BillingCurrency string         // HUB_BILLING_CURRENCY: ISO 4217 code shown with amounts
	BillingTimeZone string         // HUB_BILLING_TIMEZONE: IANA name; month and day boundaries
	BillingLocation *time.Location // BillingTimeZone, loaded

	// LiteLLM metering add-on (spec 12 §3.1). Off when LiteLLMURL is empty;
	// then the other fields are ignored and left zero.
	LiteLLMURL       string // HUB_LITELLM_URL: LiteLLM's internal URL, e.g. http://litellm:4000
	LiteLLMMasterKey Secret // HUB_LITELLM_MASTER_KEY: LiteLLM's LITELLM_MASTER_KEY, for its admin API only
	LiteLLMKeySecret Secret // HUB_LITELLM_KEY_SECRET: derives the LiteLLM virtual keys (32+ bytes)
	UpstreamAddr     string // HUB_UPSTREAM_ADDR: the internal listener LiteLLM calls the model servers through
	UpstreamURL      string // HUB_UPSTREAM_URL: how LiteLLM reaches that listener (the models' api_base)
	UpstreamKey      Secret // HUB_UPSTREAM_KEY: the bearer LiteLLM sends to that listener (32+ bytes)

	LogLevel  slog.Level // LOG_LEVEL: debug, info, warn, error
	LogFormat string     // LOG_FORMAT: json or text ("auto" resolves at Load)

	// Auth (doc 10 §6, §7, §15).
	SessionIdleTimeout time.Duration  // HUB_SESSION_IDLE_TIMEOUT: sliding idle expiry
	SessionMaxAge      time.Duration  // HUB_SESSION_MAX_AGE: absolute expiry
	TokenDefaultTTL    time.Duration  // HUB_TOKEN_DEFAULT_TTL: when a token request leaves expiresIn empty
	TokenMaxTTL        time.Duration  // HUB_TOKEN_MAX_TTL: longest lifetime a token request may ask for
	TokenAllowNoExpiry bool           // HUB_TOKEN_ALLOW_NO_EXPIRY: allow expiresIn "0" (never expires)
	LocalLoginEnabled  bool           // HUB_LOCAL_LOGIN_ENABLED: list the local provider on the login page
	TrustedProxies     []netip.Prefix // HUB_TRUSTED_PROXIES: peers whose X-Forwarded-For is believed (the gateway)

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

	DefaultPodExecMaxSessions = 50
	DefaultPodExecIdleTimeout = DefaultShellIdleTimeout // as the web shell (spec 13 §5.5)

	DefaultBillingCurrency = "USD"
	DefaultBillingTimeZone = "Asia/Singapore"

	DefaultUpstreamAddr = ":8081"
	DefaultUpstreamURL  = "http://hub:8081" // the hub's compose service name
	MinAddonSecretLen   = 32                // bytes of HUB_LITELLM_KEY_SECRET and HUB_UPSTREAM_KEY

	DefaultSessionIdleTimeout = 8 * time.Hour
	DefaultSessionMaxAge      = 24 * time.Hour
	DefaultTokenDefaultTTL    = 2160 * time.Hour // 90 days
	DefaultTokenMaxTTL        = 8760 * time.Hour // 1 year, also the API's limit (api.MaxTokenExpiresIn)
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
		ListenAddr:            l.str("HUB_LISTEN_ADDR", DefaultListenAddr),
		AllowInsecureHTTP:     l.boolean("HUB_ALLOW_INSECURE_HTTP"),
		DataDir:               l.str("HUB_DATA_DIR", DefaultDataDir),
		AgentImage:            l.str("HUB_AGENT_IMAGE", DefaultAgentImage),
		MockImage:             l.str("HUB_MOCK_IMAGE", DefaultMockImage),
		PodToolsImage:         l.str("HUB_POD_TOOLS_IMAGE", ""),
		EnableMockRuntime:     l.boolean("HUB_ENABLE_MOCK_RUNTIME"),
		ShellBinDir:           l.str("HUB_SHELL_BIN_DIR", DefaultShellBinDir),
		ShellMaxSessions:      l.positiveInt("HUB_SHELL_MAX_SESSIONS", DefaultShellMaxSessions),
		ShellIdleTimeout:      l.positiveDuration("HUB_SHELL_IDLE_TIMEOUT", DefaultShellIdleTimeout),
		PodsAllowCustomImages: l.boolean("HUB_PODS_ALLOW_CUSTOM_IMAGES"),
		PodExecMaxSessions:    l.positiveInt("HUB_POD_EXEC_MAX_SESSIONS", DefaultPodExecMaxSessions),
		PodExecIdleTimeout:    l.positiveDuration("HUB_POD_EXEC_IDLE_TIMEOUT", DefaultPodExecIdleTimeout),
		SessionIdleTimeout:    l.positiveDuration("HUB_SESSION_IDLE_TIMEOUT", DefaultSessionIdleTimeout),
		SessionMaxAge:         l.positiveDuration("HUB_SESSION_MAX_AGE", DefaultSessionMaxAge),
		TokenDefaultTTL:       l.positiveDuration("HUB_TOKEN_DEFAULT_TTL", DefaultTokenDefaultTTL),
		TokenMaxTTL:           l.positiveDuration("HUB_TOKEN_MAX_TTL", DefaultTokenMaxTTL),
		TokenAllowNoExpiry:    l.boolean("HUB_TOKEN_ALLOW_NO_EXPIRY"),
		LocalLoginEnabled:     l.booleanDefault("HUB_LOCAL_LOGIN_ENABLED", true),
		TrustedProxies:        l.prefixes("HUB_TRUSTED_PROXIES"),
		LogLevel:              l.logLevel("LOG_LEVEL"),
		LogFormat:             l.logFormat("LOG_FORMAT", isTerminal),
	}

	l.listenPort(c.ListenAddr)

	c.PublicURL = l.externalURL("HUB_PUBLIC_URL", l.str("HUB_PUBLIC_URL", DefaultPublicURL), c.AllowInsecureHTTP)
	c.AgentURL = c.PublicURL
	if v := l.str("HUB_AGENT_URL", ""); v != "" {
		c.AgentURL = l.externalURL("HUB_AGENT_URL", v, c.AllowInsecureHTTP)
	}
	c.InternalURL = c.PublicURL
	if v := l.str("HUB_INTERNAL_URL", ""); v != "" {
		c.InternalURL = l.internalURL(v, c.AllowInsecureHTTP)
	}

	// Doc 10 §15. Static admin auth only for now: the local provider is the
	// only one, so an auth.yaml (LDAP providers) is refused rather than ignored.
	c.BootstrapAdminPassword = Secret(getenv("HUB_BOOTSTRAP_ADMIN_PASSWORD"))
	if v := l.str("HUB_AUTH_CONFIG", ""); v != "" {
		l.fail("HUB_AUTH_CONFIG: %q is set, but this hub supports only the local provider (LDAP comes later); unset it", v)
	}
	if !c.LocalLoginEnabled {
		l.fail("HUB_LOCAL_LOGIN_ENABLED: false would hide the only provider; it needs a directory provider (LDAP comes later)")
	}
	if c.TokenDefaultTTL > c.TokenMaxTTL {
		l.fail("HUB_TOKEN_DEFAULT_TTL: %s is longer than HUB_TOKEN_MAX_TTL (%s)", c.TokenDefaultTTL, c.TokenMaxTTL)
	}
	if c.TokenMaxTTL > DefaultTokenMaxTTL {
		l.fail("HUB_TOKEN_MAX_TTL: %s is longer than the API allows (%s)", c.TokenMaxTTL, DefaultTokenMaxTTL)
	}

	l.litellm(&c)
	l.billing(&c)
	l.podLinks(&c)
	if c.PodToolsImage != "" && !api.ValidImageRef(c.PodToolsImage) {
		l.fail("HUB_POD_TOOLS_IMAGE: %q is not an image reference", c.PodToolsImage)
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

// podLinks reads the pods origin settings (spec 13 §10.2). The pods origin
// must differ from the hub's: the hub's exact Origin check is what keeps pod
// pages from calling the API with the owner's session.
func (l *loader) podLinks(c *Config) {
	c.PodsListenAddr = l.str("HUB_PODS_LISTEN_ADDR", "")
	raw := l.str("HUB_PODS_PUBLIC_URL", "")
	if (c.PodsListenAddr == "") != (raw == "") {
		l.fail("HUB_PODS_LISTEN_ADDR and HUB_PODS_PUBLIC_URL: set both (browser links on) or neither (off)")
		return
	}
	if raw == "" {
		return
	}
	c.PodsPublicURL = l.externalURL("HUB_PODS_PUBLIC_URL", raw, c.AllowInsecureHTTP)
	if originOf(c.PodsPublicURL) == originOf(c.PublicURL) {
		l.fail("HUB_PODS_PUBLIC_URL: %q must be another origin than HUB_PUBLIC_URL (another port or host, e.g. https://<host>:8444)", raw)
	}
	_, port, err := net.SplitHostPort(c.PodsListenAddr)
	switch {
	case err != nil || port == "":
		l.fail("HUB_PODS_LISTEN_ADDR: %q must be host:port or :port", c.PodsListenAddr)
	case c.PodsListenAddr == c.ListenAddr || (c.LiteLLMURL != "" && c.PodsListenAddr == c.UpstreamAddr):
		l.fail("HUB_PODS_LISTEN_ADDR: %q is already used by HUB_LISTEN_ADDR or HUB_UPSTREAM_ADDR", c.PodsListenAddr)
	}
}

// originOf is scheme://host[:port], lower-cased, without a default port.
func originOf(raw string) string {
	u, err := url.Parse(raw)
	if err != nil {
		return raw
	}
	port := u.Port()
	if (u.Scheme == "https" && port == "443") || (u.Scheme == "http" && port == "80") {
		port = ""
	}
	host := strings.ToLower(u.Hostname())
	if port != "" {
		host = net.JoinHostPort(host, port)
	}
	return strings.ToLower(u.Scheme) + "://" + host
}

// billing reads the currency and time zone of statements (spec 13 §10.1).
func (l *loader) billing(c *Config) {
	c.BillingCurrency = l.str("HUB_BILLING_CURRENCY", DefaultBillingCurrency)
	if !currencyRe.MatchString(c.BillingCurrency) {
		l.fail("HUB_BILLING_CURRENCY: %q must be a three-letter ISO 4217 code, such as USD or SGD", c.BillingCurrency)
	}
	c.BillingTimeZone = l.str("HUB_BILLING_TIMEZONE", DefaultBillingTimeZone)
	loc, err := time.LoadLocation(c.BillingTimeZone)
	if err != nil || c.BillingTimeZone == "Local" {
		l.fail("HUB_BILLING_TIMEZONE: %q is not an IANA time zone, such as Asia/Singapore or UTC", c.BillingTimeZone)
		return
	}
	c.BillingLocation = loc
}

var currencyRe = regexp.MustCompile(`^[A-Z]{3}$`)

// litellm reads the LiteLLM add-on settings (spec 12 §3.1). They are only
// read when HUB_LITELLM_URL is set. LiteLLM and the upstream listener live
// on the internal compose network, which the gateway never routes to, so
// their URLs may be plain http (spec 12 §2).
func (l *loader) litellm(c *Config) {
	c.LiteLLMURL = strings.TrimRight(l.str("HUB_LITELLM_URL", ""), "/")
	if c.LiteLLMURL == "" {
		return
	}
	l.serviceURL("HUB_LITELLM_URL", c.LiteLLMURL)
	c.LiteLLMMasterKey = Secret(strings.TrimSpace(l.getenv("HUB_LITELLM_MASTER_KEY")))
	if c.LiteLLMMasterKey == "" {
		l.fail("HUB_LITELLM_MASTER_KEY: required when HUB_LITELLM_URL is set (LiteLLM's LITELLM_MASTER_KEY)")
	}
	c.LiteLLMKeySecret = l.addonSecret("HUB_LITELLM_KEY_SECRET")
	c.UpstreamKey = l.addonSecret("HUB_UPSTREAM_KEY")
	c.UpstreamAddr = l.str("HUB_UPSTREAM_ADDR", DefaultUpstreamAddr)
	if _, port, err := net.SplitHostPort(c.UpstreamAddr); err != nil || port == "" {
		l.fail("HUB_UPSTREAM_ADDR: %q must be host:port or :port", c.UpstreamAddr)
	}
	c.UpstreamURL = strings.TrimRight(l.str("HUB_UPSTREAM_URL", DefaultUpstreamURL), "/")
	l.serviceURL("HUB_UPSTREAM_URL", c.UpstreamURL)
}

// serviceURL checks an internal service URL: http or https, a host, no
// query, fragment or credentials.
func (l *loader) serviceURL(key, v string) {
	u, err := url.Parse(v)
	if err != nil || (u.Scheme != "http" && u.Scheme != "https") || u.Host == "" ||
		u.User != nil || u.RawQuery != "" || u.Fragment != "" {
		l.fail("%s: %q must be an http:// or https:// URL with a host, such as http://litellm:4000", key, v)
	}
}

// addonSecret reads a required add-on secret of at least MinAddonSecretLen bytes.
func (l *loader) addonSecret(key string) Secret {
	v := strings.TrimSpace(l.getenv(key))
	switch {
	case v == "":
		l.fail("%s: required when HUB_LITELLM_URL is set; generate one with: openssl rand -base64 32", key)
	case len(v) < MinAddonSecretLen:
		l.fail("%s: must be at least %d characters; generate one with: openssl rand -base64 32", key, MinAddonSecretLen)
	}
	return Secret(v)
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

// booleanDefault is boolean with a default for unset or invalid values
// (an invalid value is still reported).
func (l *loader) booleanDefault(key string, def bool) bool {
	v := l.str(key, "")
	if v == "" {
		return def
	}
	if _, err := strconv.ParseBool(v); err != nil {
		l.fail("%s: %q is not a boolean (use true or false)", key, v)
		return def
	}
	return l.boolean(key)
}

// prefixes parses a comma-separated list of IP addresses and CIDR prefixes.
func (l *loader) prefixes(key string) []netip.Prefix {
	var out []netip.Prefix
	for item := range strings.SplitSeq(l.str(key, ""), ",") {
		item = strings.TrimSpace(item)
		if item == "" {
			continue
		}
		if a, err := netip.ParseAddr(item); err == nil {
			out = append(out, netip.PrefixFrom(a.Unmap(), a.Unmap().BitLen()))
			continue
		}
		p, err := netip.ParsePrefix(item)
		if err != nil {
			l.fail("%s: %q is not an IP address or CIDR prefix (example: 172.18.0.0/16)", key, item)
			continue
		}
		// Client addresses are compared unmapped, so an IPv4-mapped prefix
		// (::ffff:10.0.0.0/104) becomes the IPv4 prefix it means (10.0.0.0/8).
		if p.Addr().Is4In6() {
			if p.Bits() < 96 {
				l.fail("%s: %q mixes IPv4-mapped and plain IPv6 addresses; write the IPv4 prefix instead", key, item)
				continue
			}
			p = netip.PrefixFrom(p.Addr().Unmap(), p.Bits()-96)
		}
		out = append(out, p.Masked())
	}
	return out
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
	// Port 0 picks a free port (tests).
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

// internalURL validates HUB_INTERNAL_URL, the hub URL the web shell's
// kubeconfig points kubectl at (doc 11 §2.5). It must be https, like the
// external URLs: kubectl refuses to send a bearer token to a plain http://
// server, so every command in the shell would get 401. The kubeconfig trusts
// HUB_AGENT_CA_FILE, so the gateway's certificate must cover this host.
func (l *loader) internalURL(raw string, allowHTTP bool) string {
	if u, err := url.Parse(raw); err == nil && u.Scheme == "http" && !allowHTTP {
		l.fail("HUB_INTERNAL_URL: %q must use https://: kubectl in the web shell refuses to send its token over plain http; "+
			"point it at the gateway (e.g. https://gateway:8443) or leave it unset to use HUB_PUBLIC_URL", raw)
		return raw
	}
	return l.externalURL("HUB_INTERNAL_URL", raw, allowHTTP)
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
