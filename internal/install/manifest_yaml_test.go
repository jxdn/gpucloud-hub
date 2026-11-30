package install

import (
	"strings"
	"testing"

	yaml "github.com/stretchr/testify/assert/yaml"
	"github.com/stretchr/testify/require"
)

// parseDocs splits the manifest on document separators and parses every
// document as YAML. The separator consumes the line break that ends each
// document, so it is put back before parsing.
func parseDocs(t *testing.T, manifest []byte) []map[string]any {
	t.Helper()
	var docs []map[string]any
	for _, d := range strings.Split(string(manifest), "\n---\n") {
		var m map[string]any
		require.NoError(t, yaml.Unmarshal([]byte(d+"\n"), &m), d)
		require.NotEmpty(t, m)
		docs = append(docs, m)
	}
	return docs
}

// dig walks nested maps and lists: string keys for maps, ints for lists.
func dig(t *testing.T, v any, path ...any) any {
	t.Helper()
	for _, p := range path {
		switch k := p.(type) {
		case string:
			m, ok := v.(map[string]any)
			require.True(t, ok, "want a map at %v, got %T", p, v)
			v = m[k]
		case int:
			l, ok := v.([]any)
			require.True(t, ok, "want a list at %v, got %T", p, v)
			require.Less(t, k, len(l))
			v = l[k]
		}
	}
	return v
}

func find(t *testing.T, docs []map[string]any, kind, name string) map[string]any {
	t.Helper()
	for _, d := range docs {
		if d["kind"] == kind && dig(t, d, "metadata", "name") == name {
			return d
		}
	}
	t.Fatalf("no %s/%s", kind, name)
	return nil
}

func TestManifestParsesAsYAML(t *testing.T) {
	p := fakeParams()
	p.CAPEM = []byte(fakeCAPEM)
	got, err := Render(p)
	require.NoError(t, err)
	docs := parseDocs(t, got)
	require.Len(t, docs, 13)

	// Secret: spec 09 §9.9 item 4 and doc 11 §2.5.
	sec := find(t, docs, "Secret", "hub-agent")
	require.Equal(t, "hub-system", dig(t, sec, "metadata", "namespace"))
	require.Equal(t, map[string]any{
		"HUB_URL":        fakeHubURL,
		"HUB_CLUSTER_ID": fakeClusterID,
		"HUB_TOKEN":      fakeToken,
		"HUB_CA_PEM":     fakeCAPEM,
	}, sec["stringData"])

	// Deployment: spec 09 §9.9 item 5.
	dep := find(t, docs, "Deployment", "hub-agent")
	require.Equal(t, "hub-system", dig(t, dep, "metadata", "namespace"))
	require.Equal(t, 1, dig(t, dep, "spec", "replicas"))
	c := dig(t, dep, "spec", "template", "spec", "containers", 0)
	require.Equal(t, fakeImage, dig(t, c, "image"))
	require.Equal(t, "IfNotPresent", dig(t, c, "imagePullPolicy"))
	require.Equal(t, "hub-agent", dig(t, c, "envFrom", 0, "secretRef", "name"))
	require.Equal(t, "/healthz", dig(t, c, "livenessProbe", "httpGet", "path"))
	require.Equal(t, "health", dig(t, c, "livenessProbe", "httpGet", "port"))
	require.Equal(t, 8081, dig(t, c, "ports", 0, "containerPort"))
	require.Equal(t, "health", dig(t, c, "ports", 0, "name"))
	require.Equal(t, map[string]any{
		"requests": map[string]any{"cpu": "50m", "memory": "64Mi"},
		"limits":   map[string]any{"cpu": "500m", "memory": "256Mi"},
	}, dig(t, c, "resources"))
	require.Equal(t, true, dig(t, c, "securityContext", "runAsNonRoot"))
	require.Equal(t, true, dig(t, c, "securityContext", "readOnlyRootFilesystem"))
	require.Equal(t, []any{"ALL"}, dig(t, c, "securityContext", "capabilities", "drop"))
	require.Equal(t, "RuntimeDefault", dig(t, c, "securityContext", "seccompProfile", "type"))
	require.Equal(t, "hub-agent", dig(t, dep, "spec", "template", "spec", "serviceAccountName"))
	require.Equal(t, dig(t, dep, "spec", "selector", "matchLabels"), dig(t, dep, "spec", "template", "metadata", "labels"))

	// RBAC: doc 10 §9.3, plus GPU pods (spec 13 §4.3).
	manage := []any{"get", "list", "watch", "create", "patch", "delete"}
	read := []any{"get", "list", "watch"}
	podUserRules := []any{
		map[string]any{"apiGroups": []any{""}, "resources": []any{"pods"}, "verbs": read},
		map[string]any{"apiGroups": []any{""}, "resources": []any{"pods/exec", "pods/portforward"}, "verbs": []any{"create", "get"}},
		map[string]any{"apiGroups": []any{""}, "resources": []any{"pods/log"}, "verbs": []any{"get"}},
		map[string]any{"apiGroups": []any{""}, "resources": []any{"events"}, "verbs": read},
	}
	cr := find(t, docs, "ClusterRole", "hub-agent")
	require.Equal(t, []any{
		map[string]any{"apiGroups": []any{""}, "resources": []any{"users"}, "verbs": []any{"impersonate"}},
		map[string]any{"apiGroups": []any{""}, "resources": []any{"groups"},
			"resourceNames": []any{"hub:admins", "hub:operators", "hub:viewers", "hub:users"}, "verbs": []any{"impersonate"}},
		map[string]any{"apiGroups": []any{""}, "resources": []any{"nodes"}, "verbs": read},
		map[string]any{"nonResourceURLs": []any{"/version", "/api", "/apis", "/apis/*"}, "verbs": []any{"get"}},
		map[string]any{"apiGroups": []any{""}, "resources": []any{"namespaces"}, "verbs": manage},
		map[string]any{"apiGroups": []any{"apps"}, "resources": []any{"statefulsets"}, "verbs": manage},
		map[string]any{"apiGroups": []any{""}, "resources": []any{"services", "persistentvolumeclaims"}, "verbs": manage},
		map[string]any{"apiGroups": []any{"networking.k8s.io"}, "resources": []any{"networkpolicies"}, "verbs": manage},
		map[string]any{"apiGroups": []any{"rbac.authorization.k8s.io"}, "resources": []any{"rolebindings"}, "verbs": manage},
		map[string]any{"apiGroups": []any{"rbac.authorization.k8s.io"}, "resources": []any{"clusterroles"},
			"resourceNames": []any{"hub-pod-user"}, "verbs": []any{"bind"}},
		map[string]any{"apiGroups": []any{""}, "resources": []any{"pods"}, "verbs": []any{"get", "list", "watch", "delete"}},
		// The agent holds every hub-pod-user permission, so it may grant them.
		podUserRules[1], podUserRules[2], podUserRules[3],
		map[string]any{"apiGroups": []any{"storage.k8s.io"}, "resources": []any{"storageclasses"}, "verbs": read},
		map[string]any{"apiGroups": []any{"authorization.k8s.io"}, "resources": []any{"selfsubjectaccessreviews"}, "verbs": []any{"create"}},
	}, cr["rules"])

	// hub-pod-user (spec 13 §3.1, §4.3): what a pod's owner may do in their
	// namespace. Read, exec, port-forward, logs and events; nothing that
	// creates or changes workloads.
	pu := find(t, docs, "ClusterRole", "hub-pod-user")
	require.Equal(t, podUserRules, pu["rules"])
	for _, r := range pu["rules"].([]any) {
		for _, v := range dig(t, r, "verbs").([]any) {
			if v == "create" {
				require.Subset(t, []any{"pods/exec", "pods/portforward"}, dig(t, r, "resources"), "create only on exec and portforward")
			}
			require.NotContains(t, []any{"*", "update", "patch", "delete", "deletecollection"}, v)
		}
	}

	role := find(t, docs, "Role", "hub-agent-workloads")
	require.Equal(t, "hub-workloads", dig(t, role, "metadata", "namespace"))
	require.Equal(t, []any{
		map[string]any{"apiGroups": []any{"apps"}, "resources": []any{"deployments"}, "verbs": []any{"*"}},
		map[string]any{"apiGroups": []any{""}, "resources": []any{"services"}, "verbs": []any{"*"}},
		map[string]any{"apiGroups": []any{""}, "resources": []any{"pods", "pods/log"}, "verbs": []any{"get", "list", "watch"}},
		map[string]any{"apiGroups": []any{""}, "resources": []any{"events"}, "verbs": []any{"get", "list", "watch"}},
	}, role["rules"])

	sa := []any{map[string]any{"kind": "ServiceAccount", "name": "hub-agent", "namespace": "hub-system"}}
	crb := find(t, docs, "ClusterRoleBinding", "hub-agent")
	require.Equal(t, "hub-agent", dig(t, crb, "roleRef", "name"))
	require.Equal(t, "ClusterRole", dig(t, crb, "roleRef", "kind"))
	require.Equal(t, sa, crb["subjects"])
	rb := find(t, docs, "RoleBinding", "hub-agent-workloads")
	require.Equal(t, "hub-workloads", dig(t, rb, "metadata", "namespace"))
	require.Equal(t, "Role", dig(t, rb, "roleRef", "kind"))
	require.Equal(t, sa, rb["subjects"])

	// Only admins are bound cluster-wide. Operators and viewers are bound in
	// hub-workloads only, so on a shared cluster they can't reach hub-system
	// (the agent's token) or other namespaces (doc 10 §9.3).
	for name, want := range map[string][3]string{
		"hub-admins":    {"hub:admins", "cluster-admin", "ClusterRoleBinding"},
		"hub-operators": {"hub:operators", "edit", "RoleBinding"},
		"hub-viewers":   {"hub:viewers", "view", "RoleBinding"},
	} {
		b := find(t, docs, want[2], name)
		if want[2] == "RoleBinding" {
			require.Equal(t, "hub-workloads", dig(t, b, "metadata", "namespace"), name)
		}
		require.Equal(t, "ClusterRole", dig(t, b, "roleRef", "kind"), name)
		require.Equal(t, want[1], dig(t, b, "roleRef", "name"), name)
		require.Equal(t, []any{map[string]any{
			"apiGroup": "rbac.authorization.k8s.io", "kind": "Group", "name": want[0],
		}}, b["subjects"], name)
	}

	// No binding of any kind names hub:users (spec 13 §1.1), and nothing in
	// the manifest binds hub-pod-user: the agent does, per user namespace.
	for _, d := range docs {
		if d["kind"] != "ClusterRoleBinding" && d["kind"] != "RoleBinding" {
			continue
		}
		require.NotEqual(t, "hub-pod-user", dig(t, d, "roleRef", "name"))
		subjects, _ := d["subjects"].([]any)
		for _, s := range subjects {
			require.NotEqual(t, "hub:users", dig(t, s, "name"), "binding for hub:users: %v", d["metadata"])
		}
	}

	// Nothing but hub-admins binds a hub group cluster-wide.
	for _, d := range docs {
		if d["kind"] != "ClusterRoleBinding" || dig(t, d, "metadata", "name") == "hub-admins" {
			continue
		}
		subjects, _ := d["subjects"].([]any)
		for _, s := range subjects {
			require.NotEqual(t, "Group", dig(t, s, "kind"), "cluster-wide binding for a hub group: %v", d["metadata"])
		}
	}

	// No binding gives the agent's ServiceAccount cluster-admin, edit or view.
	for _, d := range docs {
		if d["kind"] != "ClusterRoleBinding" && d["kind"] != "RoleBinding" {
			continue
		}
		subjects, _ := d["subjects"].([]any)
		for _, s := range subjects {
			if dig(t, s, "kind") == "ServiceAccount" {
				require.Contains(t, []any{"hub-agent", "hub-agent-workloads"}, dig(t, d, "roleRef", "name"))
			}
		}
	}

	// Every object carries the uninstall label.
	for _, d := range docs {
		require.Equal(t, "hub-agent", dig(t, d, "metadata", "labels", "app.kubernetes.io/name"), d["kind"])
	}
}

func TestManifestWithoutCAHasNoCAKey(t *testing.T) {
	got, err := Render(fakeParams())
	require.NoError(t, err)
	sec := find(t, parseDocs(t, got), "Secret", "hub-agent")
	require.Equal(t, map[string]any{
		"HUB_URL": fakeHubURL, "HUB_CLUSTER_ID": fakeClusterID, "HUB_TOKEN": fakeToken,
	}, sec["stringData"])
}

// Values that are YAML-special still round-trip as plain strings and can't
// add keys or documents. Render only rejects line breaks in them.
func TestManifestQuotesSpecialValues(t *testing.T) {
	p := fakeParams()
	p.HubURL = `https://hub.example.test:8443/#x: "y" 'z' --- {a: b}`
	p.Image = `registry.example.test:5000/agent:v1 # comment "q"`
	got, err := Render(p)
	require.NoError(t, err)
	docs := parseDocs(t, got)
	require.Len(t, docs, 13)
	sec := find(t, docs, "Secret", "hub-agent")
	require.Equal(t, p.HubURL, dig(t, sec, "stringData", "HUB_URL"))
	require.Len(t, dig(t, sec, "stringData"), 3)
	dep := find(t, docs, "Deployment", "hub-agent")
	require.Equal(t, p.Image, dig(t, dep, "spec", "template", "spec", "containers", 0, "image"))
}

// A multi-certificate bundle keeps every certificate, in order.
func TestManifestCABundle(t *testing.T) {
	second := strings.Replace(fakeCAPEM, "ZmFrZS1jYS1mb3ItdGVzdHM=", "c2Vjb25kLWNh", 1)
	p := fakeParams()
	p.CAPEM = []byte(fakeCAPEM + "\n\n" + second)
	got, err := Render(p)
	require.NoError(t, err)
	sec := find(t, parseDocs(t, got), "Secret", "hub-agent")
	require.Equal(t, fakeCAPEM+second, dig(t, sec, "stringData", "HUB_CA_PEM"))
}
