package config

import (
	"bytes"
	"crypto/ecdsa"
	"crypto/elliptic"
	"crypto/rand"
	"crypto/x509"
	"crypto/x509/pkix"
	"encoding/json"
	"encoding/pem"
	"errors"
	"fmt"
	"log/slog"
	"math/big"
	"net/netip"
	"os"
	"path/filepath"
	"strings"
	"testing"
	"time"

	"github.com/stretchr/testify/require"
)

func env(kv map[string]string) func(string) string {
	return func(k string) string { return kv[k] }
}

func TestDefaults(t *testing.T) {
	c, err := Load(env(nil), false)
	require.NoError(t, err)
	require.Equal(t, "Asia/Singapore", c.BillingLocation.String())
	c.BillingLocation = nil
	require.Equal(t, Config{
		ListenAddr:       "127.0.0.1:8080",
		PublicURL:        "https://localhost:8443",
		AgentURL:         "https://localhost:8443",
		InternalURL:      "https://localhost:8443",
		DataDir:          "./data",
		AgentImage:       "hub-agent:dev",
		MockImage:        "hub-mockllm:dev",
		ShellBinDir:      "/opt/hub-shell/bin",
		ShellMaxSessions: 10,
		ShellIdleTimeout: 30 * time.Minute,

		PodExecMaxSessions: 50,
		PodExecIdleTimeout: 30 * time.Minute,
		BillingCurrency:    "USD",
		BillingTimeZone:    "Asia/Singapore",
		LogLevel:           slog.LevelInfo,
		LogFormat:          LogFormatJSON,

		SessionIdleTimeout: 8 * time.Hour,
		SessionMaxAge:      24 * time.Hour,
		TokenDefaultTTL:    2160 * time.Hour,
		TokenMaxTTL:        8760 * time.Hour,
		LocalLoginEnabled:  true,
	}, c)
}

func TestAuthSettings(t *testing.T) {
	c, err := Load(env(map[string]string{
		"HUB_SESSION_IDLE_TIMEOUT":  "1h",
		"HUB_SESSION_MAX_AGE":       "12h",
		"HUB_TOKEN_DEFAULT_TTL":     "720h",
		"HUB_TOKEN_MAX_TTL":         "2160h",
		"HUB_TOKEN_ALLOW_NO_EXPIRY": "true",
		"HUB_LOCAL_LOGIN_ENABLED":   "true",
		"HUB_TRUSTED_PROXIES":       "172.18.0.0/16, 10.0.0.5 ,::1, 192.168.1.77/24",
	}), false)
	require.NoError(t, err)
	require.Equal(t, time.Hour, c.SessionIdleTimeout)
	require.Equal(t, 12*time.Hour, c.SessionMaxAge)
	require.Equal(t, 720*time.Hour, c.TokenDefaultTTL)
	require.Equal(t, 2160*time.Hour, c.TokenMaxTTL)
	require.True(t, c.TokenAllowNoExpiry)
	require.True(t, c.LocalLoginEnabled)
	require.Equal(t, []netip.Prefix{
		netip.MustParsePrefix("172.18.0.0/16"),
		netip.MustParsePrefix("10.0.0.5/32"),
		netip.MustParsePrefix("::1/128"),
		netip.MustParsePrefix("192.168.1.0/24"),
	}, c.TrustedProxies, "single addresses become /32 or /128; prefixes are masked")
}

// IPv4-mapped entries become the IPv4 addresses and prefixes they mean,
// because client addresses are compared unmapped.
func TestTrustedProxiesUnmapped(t *testing.T) {
	c, err := Load(env(map[string]string{
		"HUB_TRUSTED_PROXIES": "::ffff:10.0.0.0/104, ::ffff:192.0.2.7, ::ffff:198.51.100.0/120, ::ffff:0:0/96",
	}), false)
	require.NoError(t, err)
	require.Equal(t, []netip.Prefix{
		netip.MustParsePrefix("10.0.0.0/8"),
		netip.MustParsePrefix("192.0.2.7/32"),
		netip.MustParsePrefix("198.51.100.0/24"),
		netip.MustParsePrefix("0.0.0.0/0"),
	}, c.TrustedProxies)
	require.True(t, c.TrustedProxies[0].Contains(netip.MustParseAddr("10.1.2.3")))
}

func TestAllSet(t *testing.T) {
	ca := writeCA(t)
	c, err := Load(env(map[string]string{
		"HUB_LISTEN_ADDR":              "0.0.0.0:9090",
		"HUB_PUBLIC_URL":               "https://10-0-0-5.sslip.io/",
		"HUB_AGENT_URL":                "https://10.0.0.5:443",
		"HUB_INTERNAL_URL":             "https://gateway:8443/",
		"HUB_AGENT_CA_FILE":            ca,
		"HUB_DATA_DIR":                 "/var/lib/hub",
		"HUB_AGENT_IMAGE":              "ghcr.io/jxdn/gpucloud-agent:v0.1.0",
		"HUB_MOCK_IMAGE":               "ghcr.io/jxdn/gpucloud-mockllm:v0.1.0",
		"HUB_ENABLE_MOCK_RUNTIME":      "true",
		"HUB_SHELL_BIN_DIR":            "/opt/bin",
		"HUB_SHELL_MAX_SESSIONS":       "3",
		"HUB_SHELL_IDLE_TIMEOUT":       "5m",
		"HUB_PODS_ALLOW_CUSTOM_IMAGES": "true",
		"HUB_POD_EXEC_MAX_SESSIONS":    "7",
		"HUB_POD_EXEC_IDLE_TIMEOUT":    "10m",
		"HUB_BILLING_CURRENCY":         "SGD",
		"HUB_BILLING_TIMEZONE":         "UTC",
		"HUB_PODS_LISTEN_ADDR":         ":8082",
		"HUB_PODS_PUBLIC_URL":          "https://10-0-0-5.sslip.io:8444/",
		"HUB_POD_TOOLS_IMAGE":          "ghcr.io/jxdn/gpucloud-podtools:v0.1.0",
		"LOG_LEVEL":                    "DEBUG",
		"LOG_FORMAT":                   "text",
	}), false)
	require.NoError(t, err)
	require.Equal(t, "0.0.0.0:9090", c.ListenAddr)
	require.Equal(t, "https://10-0-0-5.sslip.io", c.PublicURL, "trailing slash removed")
	require.Equal(t, "https://10.0.0.5:443", c.AgentURL)
	require.Equal(t, "https://gateway:8443", c.InternalURL, "trailing slash removed")
	require.Equal(t, ca, c.AgentCAFile)
	require.Contains(t, string(c.AgentCAPEM), "BEGIN CERTIFICATE")
	require.True(t, c.EnableMockRuntime)
	require.Equal(t, 3, c.ShellMaxSessions)
	require.Equal(t, 5*time.Minute, c.ShellIdleTimeout)
	require.True(t, c.PodsAllowCustomImages)
	require.Equal(t, 7, c.PodExecMaxSessions)
	require.Equal(t, 10*time.Minute, c.PodExecIdleTimeout)
	require.Equal(t, "SGD", c.BillingCurrency)
	require.Equal(t, ":8082", c.PodsListenAddr)
	require.Equal(t, "https://10-0-0-5.sslip.io:8444", c.PodsPublicURL)
	require.Equal(t, "ghcr.io/jxdn/gpucloud-podtools:v0.1.0", c.PodToolsImage)
	require.Equal(t, time.UTC.String(), c.BillingLocation.String())
	require.Equal(t, slog.LevelDebug, c.LogLevel)
	require.Equal(t, LogFormatText, c.LogFormat)
}

func TestBootstrapAdminPassword(t *testing.T) {
	pw := " pw-" + rand.Text() + " "
	c, err := Load(env(map[string]string{"HUB_BOOTSTRAP_ADMIN_PASSWORD": pw}), false)
	require.NoError(t, err)
	require.Equal(t, pw, c.BootstrapAdminPassword.Reveal(), "taken exactly as set, spaces included")

	// The value never shows up when the config is printed, logged or encoded.
	var logs bytes.Buffer
	slog.New(slog.NewJSONHandler(&logs, nil)).Info("config", slog.Any("cfg", c), slog.Any("pw", c.BootstrapAdminPassword))
	j, err := json.Marshal(c)
	require.NoError(t, err)
	secret := strings.TrimSpace(pw)
	for _, out := range []string{
		fmt.Sprintf("%v", c), fmt.Sprintf("%+v", c), fmt.Sprintf("%#v", c),
		fmt.Sprintf("%s|%v", c.BootstrapAdminPassword, c), fmt.Sprintf("%q", c.BootstrapAdminPassword),
		fmt.Sprintf("%x", c.BootstrapAdminPassword), fmt.Sprint(c.BootstrapAdminPassword),
		logs.String(), string(j),
	} {
		require.NotContains(t, out, secret)
	}
	require.Contains(t, fmt.Sprintf("%+v", c), "BootstrapAdminPassword:[redacted]")
	require.Contains(t, string(j), `"BootstrapAdminPassword":"[redacted]"`)

	unset, err := Load(env(nil), false)
	require.NoError(t, err)
	require.Empty(t, unset.BootstrapAdminPassword.Reveal())
	require.Empty(t, unset.BootstrapAdminPassword.String(), "unset reads as empty, not [redacted]")
}

// HUB_INTERNAL_URL defaults to HUB_PUBLIC_URL, not to the listen address:
// the web shell's kubectl needs https (doc 11 §2.5).
func TestInternalURLDefaultsToPublicURL(t *testing.T) {
	c, err := Load(env(map[string]string{"HUB_LISTEN_ADDR": "0.0.0.0:8081", "HUB_PUBLIC_URL": "https://hub.example.test"}), false)
	require.NoError(t, err)
	require.Equal(t, "https://hub.example.test", c.InternalURL)
}

// kubectl refuses to send a bearer token over plain http, so an http
// HUB_INTERNAL_URL is refused unless tests opt in.
func TestInternalURLHTTPSRequired(t *testing.T) {
	for _, v := range []string{"http://127.0.0.1:8080", "HTTP://127.0.0.1:8080"} {
		_, err := Load(env(map[string]string{"HUB_INTERNAL_URL": v}), false)
		requireProblems(t, err, "HUB_INTERNAL_URL")
		require.ErrorContains(t, err, "must use https://")
		require.ErrorContains(t, err, "refuses to send its token over plain http")
	}

	c, err := Load(env(map[string]string{
		"HUB_PUBLIC_URL":          "http://127.0.0.1:8080",
		"HUB_INTERNAL_URL":        "http://127.0.0.1:9090",
		"HUB_ALLOW_INSECURE_HTTP": "true",
	}), false)
	require.NoError(t, err)
	require.Equal(t, "http://127.0.0.1:9090", c.InternalURL)

	c, err = Load(env(map[string]string{"HUB_PUBLIC_URL": "http://127.0.0.1:8080", "HUB_ALLOW_INSECURE_HTTP": "true"}), false)
	require.NoError(t, err)
	require.Equal(t, "http://127.0.0.1:8080", c.InternalURL, "tests: follows the http public URL")
}

func TestLogFormatAuto(t *testing.T) {
	c, err := Load(env(nil), true)
	require.NoError(t, err)
	require.Equal(t, LogFormatText, c.LogFormat, "text on a terminal")
	c, err = Load(env(map[string]string{"LOG_FORMAT": "json"}), true)
	require.NoError(t, err)
	require.Equal(t, LogFormatJSON, c.LogFormat, "explicit value wins")
}

func TestHTTPSRequired(t *testing.T) {
	_, err := Load(env(map[string]string{"HUB_PUBLIC_URL": "http://localhost:8080"}), false)
	requireProblems(t, err, "HUB_PUBLIC_URL")
	require.ErrorContains(t, err, "must use https://")

	_, err = Load(env(map[string]string{"HUB_AGENT_URL": "http://gateway:8080"}), false)
	requireProblems(t, err, "HUB_AGENT_URL")

	// Tests may opt in to plain HTTP.
	c, err := Load(env(map[string]string{
		"HUB_PUBLIC_URL":          "http://127.0.0.1:8080",
		"HUB_ALLOW_INSECURE_HTTP": "true",
	}), false)
	require.NoError(t, err)
	require.Equal(t, "http://127.0.0.1:8080", c.PublicURL)
	require.Equal(t, "http://127.0.0.1:8080", c.AgentURL)
}

func TestLiteLLM(t *testing.T) {
	c, err := Load(env(nil), false)
	require.NoError(t, err)
	require.Empty(t, c.LiteLLMURL, "off by default")
	require.Empty(t, c.UpstreamAddr)

	// install.sh --no-litellm leaves the secrets in .env.hub: still off, no error.
	c, err = Load(env(map[string]string{
		"HUB_LITELLM_MASTER_KEY": "m", "HUB_LITELLM_KEY_SECRET": "short", "HUB_UPSTREAM_KEY": "short",
		"HUB_UPSTREAM_ADDR": "not an address",
	}), false)
	require.NoError(t, err)
	require.Empty(t, c.LiteLLMURL)
	require.Empty(t, c.LiteLLMMasterKey)
	require.Empty(t, c.UpstreamAddr, "no upstream listener")

	key := strings.Repeat("k", MinAddonSecretLen)
	on := map[string]string{
		"HUB_LITELLM_URL":        "http://litellm:4000/",
		"HUB_LITELLM_MASTER_KEY": " sk-master ",
		"HUB_LITELLM_KEY_SECRET": key,
		"HUB_UPSTREAM_KEY":       key + "u",
	}
	c, err = Load(env(on), false)
	require.NoError(t, err)
	require.Equal(t, "http://litellm:4000", c.LiteLLMURL, "http is fine on the internal network; trailing slash trimmed")
	require.Equal(t, Secret("sk-master"), c.LiteLLMMasterKey)
	require.Equal(t, Secret(key), c.LiteLLMKeySecret)
	require.Equal(t, Secret(key+"u"), c.UpstreamKey)
	require.Equal(t, DefaultUpstreamAddr, c.UpstreamAddr)
	require.Equal(t, DefaultUpstreamURL, c.UpstreamURL)

	on["HUB_UPSTREAM_ADDR"] = "127.0.0.1:18081"
	on["HUB_UPSTREAM_URL"] = "https://hub.internal:18081/"
	c, err = Load(env(on), false)
	require.NoError(t, err)
	require.Equal(t, "127.0.0.1:18081", c.UpstreamAddr)
	require.Equal(t, "https://hub.internal:18081", c.UpstreamURL)

	bad := map[string]struct {
		env  map[string]string
		keys []string
	}{
		"secrets missing": {map[string]string{"HUB_LITELLM_URL": "http://litellm:4000"},
			[]string{"HUB_LITELLM_MASTER_KEY", "HUB_LITELLM_KEY_SECRET", "HUB_UPSTREAM_KEY"}},
		"short secrets": {map[string]string{"HUB_LITELLM_URL": "http://litellm:4000", "HUB_LITELLM_MASTER_KEY": "m",
			"HUB_LITELLM_KEY_SECRET": "short", "HUB_UPSTREAM_KEY": "short"},
			[]string{"HUB_LITELLM_KEY_SECRET", "HUB_UPSTREAM_KEY"}},
		"bad urls and addr": {map[string]string{"HUB_LITELLM_URL": "litellm:4000", "HUB_LITELLM_MASTER_KEY": "m",
			"HUB_LITELLM_KEY_SECRET": key, "HUB_UPSTREAM_KEY": key,
			"HUB_UPSTREAM_ADDR": "8081", "HUB_UPSTREAM_URL": "http://hub:8081?x=1"},
			[]string{"HUB_LITELLM_URL", "HUB_UPSTREAM_ADDR", "HUB_UPSTREAM_URL"}},
	}
	for name, tt := range bad {
		t.Run(name, func(t *testing.T) {
			_, err := Load(env(tt.env), false)
			requireProblems(t, err, tt.keys...)
			require.NotContains(t, err.Error(), "short", "secret values are never echoed")
		})
	}
}

func TestInvalidValues(t *testing.T) {
	tests := map[string]struct {
		env  map[string]string
		keys []string
	}{
		"public url not a url":    {map[string]string{"HUB_PUBLIC_URL": "localhost:8443"}, []string{"HUB_PUBLIC_URL"}},
		"public url other scheme": {map[string]string{"HUB_PUBLIC_URL": "ftp://hub"}, []string{"HUB_PUBLIC_URL"}},
		"public url with path":    {map[string]string{"HUB_PUBLIC_URL": "https://hub/portal"}, []string{"HUB_PUBLIC_URL"}},
		"public url with query":   {map[string]string{"HUB_PUBLIC_URL": "https://hub?x=1"}, []string{"HUB_PUBLIC_URL"}},
		"public url with creds":   {map[string]string{"HUB_PUBLIC_URL": "https://u:p@hub"}, []string{"HUB_PUBLIC_URL"}},
		"public url quote host":   {map[string]string{"HUB_PUBLIC_URL": "https://hub'x.example.test"}, []string{"HUB_PUBLIC_URL"}},
		"public url bad label":    {map[string]string{"HUB_PUBLIC_URL": "https://-hub.example.test"}, []string{"HUB_PUBLIC_URL"}},
		"agent url odd host":      {map[string]string{"HUB_AGENT_URL": "https://hub$(id)"}, []string{"HUB_AGENT_URL"}},
		"internal url bad":        {map[string]string{"HUB_INTERNAL_URL": "127.0.0.1:8080"}, []string{"HUB_INTERNAL_URL"}},
		"internal url with path":  {map[string]string{"HUB_INTERNAL_URL": "https://gateway:8443/x"}, []string{"HUB_INTERNAL_URL"}},
		"internal url other":      {map[string]string{"HUB_INTERNAL_URL": "ws://gateway:8443"}, []string{"HUB_INTERNAL_URL"}},
		"internal url odd host":   {map[string]string{"HUB_INTERNAL_URL": "https://hub$(id)"}, []string{"HUB_INTERNAL_URL"}},
		"listen addr no port":     {map[string]string{"HUB_LISTEN_ADDR": "127.0.0.1"}, []string{"HUB_LISTEN_ADDR"}},
		"listen addr bad port":    {map[string]string{"HUB_LISTEN_ADDR": ":99999"}, []string{"HUB_LISTEN_ADDR"}},
		"bool":                    {map[string]string{"HUB_ENABLE_MOCK_RUNTIME": "yes please"}, []string{"HUB_ENABLE_MOCK_RUNTIME"}},
		"int zero":                {map[string]string{"HUB_SHELL_MAX_SESSIONS": "0"}, []string{"HUB_SHELL_MAX_SESSIONS"}},
		"int text":                {map[string]string{"HUB_SHELL_MAX_SESSIONS": "ten"}, []string{"HUB_SHELL_MAX_SESSIONS"}},
		"pod exec sessions zero":  {map[string]string{"HUB_POD_EXEC_MAX_SESSIONS": "0"}, []string{"HUB_POD_EXEC_MAX_SESSIONS"}},
		"pod exec idle bad":       {map[string]string{"HUB_POD_EXEC_IDLE_TIMEOUT": "soon"}, []string{"HUB_POD_EXEC_IDLE_TIMEOUT"}},
		"pod tools image":         {map[string]string{"HUB_POD_TOOLS_IMAGE": "Not An Image!"}, []string{"HUB_POD_TOOLS_IMAGE"}},
		"pods url only":           {map[string]string{"HUB_PODS_PUBLIC_URL": "https://hub:8444"}, []string{"HUB_PODS_LISTEN_ADDR and HUB_PODS_PUBLIC_URL"}},
		"pods addr only":          {map[string]string{"HUB_PODS_LISTEN_ADDR": ":8082"}, []string{"HUB_PODS_LISTEN_ADDR and HUB_PODS_PUBLIC_URL"}},
		"pods same origin":        {map[string]string{"HUB_PUBLIC_URL": "https://hub", "HUB_PODS_LISTEN_ADDR": ":8082", "HUB_PODS_PUBLIC_URL": "https://HUB:443"}, []string{"HUB_PODS_PUBLIC_URL"}},
		"pods http":               {map[string]string{"HUB_PODS_LISTEN_ADDR": ":8082", "HUB_PODS_PUBLIC_URL": "http://hub:8444"}, []string{"HUB_PODS_PUBLIC_URL"}},
		"pods addr clash":         {map[string]string{"HUB_LISTEN_ADDR": "127.0.0.1:8080", "HUB_PODS_LISTEN_ADDR": "127.0.0.1:8080", "HUB_PODS_PUBLIC_URL": "https://hub:8444"}, []string{"HUB_PODS_LISTEN_ADDR"}},
		"billing currency":        {map[string]string{"HUB_BILLING_CURRENCY": "usd"}, []string{"HUB_BILLING_CURRENCY"}},
		"billing time zone":       {map[string]string{"HUB_BILLING_TIMEZONE": "Mars/Olympus"}, []string{"HUB_BILLING_TIMEZONE"}},
		"billing time zone local": {map[string]string{"HUB_BILLING_TIMEZONE": "Local"}, []string{"HUB_BILLING_TIMEZONE"}},
		"duration":                {map[string]string{"HUB_SHELL_IDLE_TIMEOUT": "30"}, []string{"HUB_SHELL_IDLE_TIMEOUT"}},
		"duration negative":       {map[string]string{"HUB_SHELL_IDLE_TIMEOUT": "-1m"}, []string{"HUB_SHELL_IDLE_TIMEOUT"}},
		"log level":               {map[string]string{"LOG_LEVEL": "verbose"}, []string{"LOG_LEVEL"}},
		"log format":              {map[string]string{"LOG_FORMAT": "xml"}, []string{"LOG_FORMAT"}},
		"ca missing":              {map[string]string{"HUB_AGENT_CA_FILE": "/does/not/exist.pem"}, []string{"HUB_AGENT_CA_FILE"}},
		"auth config":             {map[string]string{"HUB_AUTH_CONFIG": "/etc/hub/auth.yaml"}, []string{"HUB_AUTH_CONFIG"}},
		"session idle":            {map[string]string{"HUB_SESSION_IDLE_TIMEOUT": "0s"}, []string{"HUB_SESSION_IDLE_TIMEOUT"}},
		"session max age":         {map[string]string{"HUB_SESSION_MAX_AGE": "forever"}, []string{"HUB_SESSION_MAX_AGE"}},
		"token ttl negative":      {map[string]string{"HUB_TOKEN_DEFAULT_TTL": "-1h"}, []string{"HUB_TOKEN_DEFAULT_TTL"}},
		"token default over max":  {map[string]string{"HUB_TOKEN_DEFAULT_TTL": "2000h", "HUB_TOKEN_MAX_TTL": "1000h"}, []string{"HUB_TOKEN_DEFAULT_TTL"}},
		"token max over a year":   {map[string]string{"HUB_TOKEN_MAX_TTL": "8761h"}, []string{"HUB_TOKEN_MAX_TTL"}},
		"no expiry not a bool":    {map[string]string{"HUB_TOKEN_ALLOW_NO_EXPIRY": "sometimes"}, []string{"HUB_TOKEN_ALLOW_NO_EXPIRY"}},
		"local login off":         {map[string]string{"HUB_LOCAL_LOGIN_ENABLED": "false"}, []string{"HUB_LOCAL_LOGIN_ENABLED"}},
		"local login not a bool":  {map[string]string{"HUB_LOCAL_LOGIN_ENABLED": "nah"}, []string{"HUB_LOCAL_LOGIN_ENABLED"}},
		"trusted proxies":         {map[string]string{"HUB_TRUSTED_PROXIES": "10.0.0.0/8, gateway"}, []string{"HUB_TRUSTED_PROXIES"}},
		"trusted proxies 4in6":    {map[string]string{"HUB_TRUSTED_PROXIES": "::ffff:10.0.0.0/80"}, []string{"HUB_TRUSTED_PROXIES"}},
		"several at once": {map[string]string{
			"HUB_PUBLIC_URL": "http://x", "LOG_LEVEL": "loud", "HUB_SHELL_MAX_SESSIONS": "-2",
		}, []string{"HUB_SHELL_MAX_SESSIONS", "LOG_LEVEL", "HUB_PUBLIC_URL"}},
	}
	for name, tt := range tests {
		t.Run(name, func(t *testing.T) {
			_, err := Load(env(tt.env), false)
			requireProblems(t, err, tt.keys...)
		})
	}
}

func TestCAFileMustHoldOnlyCertificates(t *testing.T) {
	dir := t.TempDir()
	write := func(name, content string) string {
		p := filepath.Join(dir, name)
		require.NoError(t, os.WriteFile(p, []byte(content), 0o600))
		return p
	}

	certPEM, err := os.ReadFile(writeCA(t))
	require.NoError(t, err)
	keyPEM := pem.EncodeToMemory(&pem.Block{Type: "PRIVATE KEY", Bytes: []byte("not really a key")})

	for name, path := range map[string]string{
		"empty":            write("empty.pem", ""),
		"not pem":          write("junk.pem", "hello"),
		"bad certificate":  write("bad.pem", string(pem.EncodeToMemory(&pem.Block{Type: "CERTIFICATE", Bytes: []byte("x")}))),
		"cert plus a key":  write("mixed.pem", string(certPEM)+string(keyPEM)),
		"only private key": write("key.pem", string(keyPEM)),
	} {
		t.Run(name, func(t *testing.T) {
			_, err := Load(env(map[string]string{"HUB_AGENT_CA_FILE": path}), false)
			requireProblems(t, err, "HUB_AGENT_CA_FILE")
		})
	}

	_, err = Load(env(map[string]string{"HUB_AGENT_CA_FILE": write("key2.pem", string(keyPEM))}), false)
	require.ErrorContains(t, err, "served publicly", "the message explains why keys are refused")

	// A bundle of two certificates is fine.
	c, err := Load(env(map[string]string{"HUB_AGENT_CA_FILE": write("bundle.pem", string(certPEM)+string(certPEM))}), false)
	require.NoError(t, err)
	require.Len(t, c.AgentCAPEM, 2*len(certPEM))
}

// requireProblems checks err is a config *Error with one problem per key, in order.
func requireProblems(t *testing.T, err error, keys ...string) {
	t.Helper()
	var ce *Error
	require.True(t, errors.As(err, &ce), "want *config.Error, got %v", err)
	require.Len(t, ce.Problems, len(keys), "problems: %q", ce.Problems)
	for i, k := range keys {
		require.Contains(t, ce.Problems[i], k+":")
	}
}

// writeCA writes a self-signed CA certificate and returns its path.
func writeCA(t *testing.T) string {
	t.Helper()
	key, err := ecdsa.GenerateKey(elliptic.P256(), rand.Reader)
	require.NoError(t, err)
	tmpl := &x509.Certificate{
		SerialNumber:          big.NewInt(1),
		Subject:               pkix.Name{CommonName: "test CA"},
		NotBefore:             time.Now().Add(-time.Hour),
		NotAfter:              time.Now().Add(time.Hour),
		IsCA:                  true,
		BasicConstraintsValid: true,
		KeyUsage:              x509.KeyUsageCertSign,
	}
	der, err := x509.CreateCertificate(rand.Reader, tmpl, tmpl, &key.PublicKey, key)
	require.NoError(t, err)
	p := filepath.Join(t.TempDir(), "ca.pem")
	require.NoError(t, os.WriteFile(p, pem.EncodeToMemory(&pem.Block{Type: "CERTIFICATE", Bytes: der}), 0o600))
	return p
}

func TestValidHost(t *testing.T) {
	for _, h := range []string{"localhost", "hub.example.com", "hub.example.com.", "gateway", "10.0.0.5", "::1", "a-b.c1"} {
		require.True(t, validHost(h), h)
	}
	for _, h := range []string{"", ".", "a..b", "-a", "a-", "hub'x", "hub$x", "hub_x", "hub x", strings.Repeat("a", 64)} {
		require.False(t, validHost(h), h)
	}
}
