package install

import (
	"flag"
	"os"
	"path/filepath"
	"strings"
	"testing"

	"github.com/jxdn/gpucloud-api/api"
	"github.com/stretchr/testify/require"
)

var update = flag.Bool("update", false, "rewrite the golden files in testdata/")

// Fixed fake values: not a real token, and the "certificate" is base64 of
// "fake-ca-for-tests", not a certificate at all (Render only checks PEM armour).
const (
	fakeHubURL    = "https://hub.example.test"
	fakeClusterID = "c-abcdefghij"
	fakeImage     = "ghcr.io/example/hub-agent:v0.0.0-test"
	fakeCAPEM     = "-----BEGIN CERTIFICATE-----\nZmFrZS1jYS1mb3ItdGVzdHM=\n-----END CERTIFICATE-----\n"
)

var fakeToken = strings.Repeat("0123456789abcdef", 4)

func fakeParams() Params {
	return Params{HubURL: fakeHubURL, ClusterID: fakeClusterID, Token: fakeToken, Image: fakeImage}
}

func checkGolden(t *testing.T, name string, got []byte) {
	t.Helper()
	path := filepath.Join("testdata", name)
	if *update {
		require.NoError(t, os.WriteFile(path, got, 0o644))
	}
	want, err := os.ReadFile(path)
	require.NoError(t, err, "run go test ./internal/install -update to create it")
	require.Equal(t, string(want), string(got), "rendered manifest differs from %s (regenerate with -update)", path)
}

func TestRenderWithoutCA(t *testing.T) {
	got, err := Render(fakeParams())
	require.NoError(t, err)
	checkGolden(t, "install.golden.yaml", got)

	s := string(got)
	require.Contains(t, s, `HUB_URL: "`+fakeHubURL+`"`)
	require.Contains(t, s, `HUB_CLUSTER_ID: "`+fakeClusterID+`"`)
	require.Contains(t, s, `HUB_TOKEN: "`+fakeToken+`"`)
	require.Contains(t, s, `image: "`+fakeImage+`"`)
	require.NotContains(t, s, "HUB_CA_PEM")
	require.NotContains(t, s, "BEGIN CERTIFICATE")
}

func TestRenderWithCA(t *testing.T) {
	p := fakeParams()
	p.CAPEM = []byte(fakeCAPEM)
	got, err := Render(p)
	require.NoError(t, err)
	checkGolden(t, "install-ca.golden.yaml", got)

	require.Contains(t, string(got), "  HUB_CA_PEM: |\n"+
		"    -----BEGIN CERTIFICATE-----\n"+
		"    ZmFrZS1jYS1mb3ItdGVzdHM=\n"+
		"    -----END CERTIFICATE-----\n---\n")
}

func TestManifestStructure(t *testing.T) {
	got, err := Render(fakeParams())
	require.NoError(t, err)

	// Order from spec 09 §9.9; RBAC from doc 10 §9.3.
	var kinds []string
	for _, doc := range strings.Split(string(got), "\n---\n") {
		var kind, name string
		for _, line := range strings.Split(doc, "\n") {
			if v, ok := strings.CutPrefix(line, "kind: "); ok {
				kind = v
			}
			if v, ok := strings.CutPrefix(line, "  name: "); ok && name == "" {
				name = v
			}
		}
		kinds = append(kinds, kind+"/"+name)
		// The README's uninstall command selects on this label.
		require.Contains(t, doc+"\n", "  labels:\n    app.kubernetes.io/name: hub-agent\n", kind+"/"+name)
	}
	require.Equal(t, []string{
		"Namespace/hub-system",
		"Namespace/hub-workloads",
		"ServiceAccount/hub-agent",
		"ClusterRole/hub-agent",
		"ClusterRole/hub-pod-user",
		"ClusterRoleBinding/hub-agent",
		"Role/hub-agent-workloads",
		"RoleBinding/hub-agent-workloads",
		"ClusterRoleBinding/hub-admins",
		"RoleBinding/hub-operators",
		"RoleBinding/hub-viewers",
		"Secret/hub-agent",
		"Deployment/hub-agent",
	}, kinds)

	// The agent's own ServiceAccount is never bound to cluster-admin: only the hub:admins group is.
	require.Equal(t, 1, strings.Count(string(got), "name: cluster-admin"))
	require.NotContains(t, string(got), "\t", "YAML must not contain tabs")

	// The user role has no kubectl (doc 10 §2): its kube group is empty. For
	// pods (spec 13 §1.1) the agent may impersonate hub:users, but the
	// manifest binds nothing to it: the group appears only in that list.
	require.Empty(t, api.KubeGroupForRole(api.RoleUser))
	require.Equal(t, 1, strings.Count(string(got), `resourceNames: ["hub:admins", "hub:operators", "hub:viewers", "hub:users"]`),
		"the agent may impersonate exactly the four groups")
	require.Equal(t, 1, strings.Count(string(got), "hub:users"))
}

func TestCAIsCanonicalised(t *testing.T) {
	p := fakeParams()
	// Text around the block, CRLF line endings and a PEM header are dropped.
	p.CAPEM = []byte("subject=CN = test\r\n" + strings.ReplaceAll(fakeCAPEM, "\n", "\r\n") + "\r\n\r\n")
	got, err := Render(p)
	require.NoError(t, err)
	want, err := os.ReadFile(filepath.Join("testdata", "install-ca.golden.yaml"))
	require.NoError(t, err)
	require.Equal(t, string(want), string(got))
}

func TestRenderRejectsBadInput(t *testing.T) {
	tests := map[string]func(*Params){
		"no hub URL":       func(p *Params) { p.HubURL = "" },
		"newline in URL":   func(p *Params) { p.HubURL = "https://x\nkind: Pod" },
		"bad cluster ID":   func(p *Params) { p.ClusterID = "edge-1" },
		"bad token":        func(p *Params) { p.Token = "short" },
		"no image":         func(p *Params) { p.Image = "" },
		"newline in image": func(p *Params) { p.Image = "a\nb" },
		"CA without PEM":   func(p *Params) { p.CAPEM = []byte("not a pem file") },
		"CA with a key": func(p *Params) {
			p.CAPEM = []byte("-----BEGIN PRIVATE KEY-----\nZmFrZQ==\n-----END PRIVATE KEY-----\n")
		},
	}
	for name, mutate := range tests {
		t.Run(name, func(t *testing.T) {
			p := fakeParams()
			mutate(&p)
			_, err := Render(p)
			require.Error(t, err)
		})
	}
}

func TestQuoteEscapes(t *testing.T) {
	require.Equal(t, `"a\"b\\c\n"`, quote("a\"b\\c\n"))
}
