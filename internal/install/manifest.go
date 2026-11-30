// Package install renders the agent install manifest (spec 09 §9.9, doc 10
// §9.3, doc 11 §2.5): the YAML a user pipes into kubectl apply to connect a cluster.
package install

import (
	"bytes"
	"encoding/json"
	"encoding/pem"
	"errors"
	"fmt"
	"strings"
	"text/template"

	"github.com/jxdn/gpucloud-api/ids"
)

// Params are the values rendered into the manifest.
type Params struct {
	HubURL    string // HUB_AGENT_URL: what the agent dials, stored as HUB_URL
	ClusterID string
	Token     string // the cluster's agent token, in clear: the manifest is a secret
	Image     string // HUB_AGENT_IMAGE
	CAPEM     []byte // HUB_AGENT_CA_FILE contents; empty when the gateway's CA is public
}

// Render returns the multi-document install YAML for p.
func Render(p Params) ([]byte, error) {
	if err := p.validate(); err != nil {
		return nil, err
	}
	ca, err := canonicalPEM(p.CAPEM)
	if err != nil {
		return nil, err
	}
	var b bytes.Buffer
	err = manifest.Execute(&b, map[string]any{
		"HubURL":    p.HubURL,
		"ClusterID": p.ClusterID,
		"Token":     p.Token,
		"Image":     p.Image,
		"CAPEM":     ca,
	})
	if err != nil {
		return nil, fmt.Errorf("install: render manifest: %w", err)
	}
	return b.Bytes(), nil
}

func (p Params) validate() error {
	var problems []string
	if p.HubURL == "" || strings.ContainsAny(p.HubURL, "\r\n") {
		problems = append(problems, "hub URL is required")
	}
	if !ids.IsClusterID(p.ClusterID) {
		problems = append(problems, "cluster ID is malformed")
	}
	if !ids.IsToken(p.Token) {
		problems = append(problems, "token is malformed")
	}
	if p.Image == "" || strings.ContainsAny(p.Image, "\r\n") {
		problems = append(problems, "agent image is required")
	}
	if len(problems) > 0 {
		return errors.New("install: " + strings.Join(problems, "; "))
	}
	return nil
}

// canonicalPEM re-encodes the certificates in caPEM, dropping any text around
// the PEM blocks, so the result is safe to embed in a YAML block scalar: LF
// line endings, no leading spaces, one trailing newline.
func canonicalPEM(caPEM []byte) (string, error) {
	if len(bytes.TrimSpace(caPEM)) == 0 {
		return "", nil
	}
	var out bytes.Buffer
	rest := caPEM
	for {
		var block *pem.Block
		block, rest = pem.Decode(rest)
		if block == nil {
			break
		}
		if block.Type != "CERTIFICATE" {
			return "", fmt.Errorf("install: CA bundle contains a %q block; only certificates are allowed", block.Type)
		}
		// Headers are not part of a certificate PEM; drop them.
		if err := pem.Encode(&out, &pem.Block{Type: block.Type, Bytes: block.Bytes}); err != nil {
			return "", fmt.Errorf("install: encode CA: %w", err)
		}
	}
	if out.Len() == 0 {
		return "", errors.New("install: CA bundle holds no PEM certificates")
	}
	return out.String(), nil
}

// quote renders s as a YAML double-quoted scalar. A JSON string is a valid one.
func quote(s string) string {
	b, _ := json.Marshal(s) // a string always marshals
	return string(b)
}

// indent prefixes every line of s with n spaces and drops the final newline.
func indent(n int, s string) string {
	pad := strings.Repeat(" ", n)
	return pad + strings.ReplaceAll(strings.TrimSuffix(s, "\n"), "\n", "\n"+pad)
}

var manifest = template.Must(template.New("install").
	Funcs(template.FuncMap{"quote": quote, "indent": indent}).
	Option("missingkey=error").
	Parse(manifestTemplate))

// manifestTemplate follows spec 09 §9.9 in order, with the RBAC of doc 10 §9.3:
// the agent itself never gets cluster-admin. Only hub:admins is bound
// cluster-wide; hub:operators (edit) and hub:viewers (view) are bound in
// hub-workloads only, so they can't reach hub-system (the agent's token) or
// other tenants' namespaces on a shared cluster.
//
// GPU pods (spec 13 §4.3): the agent creates a hub-u-<userId> namespace per
// user with pods, and binds the ClusterRole hub-pod-user there to the user's
// impersonated identity (exec, port-forward, logs and events of their own
// pods; no create on workloads, so nobody bypasses the hub). For that the
// agent may manage namespaces, StatefulSets, Services, PVCs, NetworkPolicies
// and RoleBindings cluster-wide, bind hub-pod-user (and holds its rules
// itself), delete pods (restarts), read StorageClasses, and impersonate the
// group hub:users. RBAC can't scope by namespace prefix, so the agent's own
// guard is the control there. hub:users is bound to nothing here: pod access
// comes only from the per-namespace RoleBinding. Clusters installed before
// this must re-apply the manifest; until then the agent reports
// podsSupported=false.
const manifestTemplate = `# NUS-IT GPU Cloud agent for cluster {{ .ClusterID }}.
# This file contains the cluster's agent token: treat it as a secret.
apiVersion: v1
kind: Namespace
metadata:
  name: hub-system
  labels:
    app.kubernetes.io/name: hub-agent
---
apiVersion: v1
kind: Namespace
metadata:
  name: hub-workloads
  labels:
    app.kubernetes.io/name: hub-agent
---
apiVersion: v1
kind: ServiceAccount
metadata:
  name: hub-agent
  namespace: hub-system
  labels:
    app.kubernetes.io/name: hub-agent
---
apiVersion: rbac.authorization.k8s.io/v1
kind: ClusterRole
metadata:
  name: hub-agent
  labels:
    app.kubernetes.io/name: hub-agent
rules:
  - apiGroups: [""]
    resources: ["users"]
    verbs: ["impersonate"]
  - apiGroups: [""]
    resources: ["groups"]
    resourceNames: ["hub:admins", "hub:operators", "hub:viewers", "hub:users"]
    verbs: ["impersonate"]
  - apiGroups: [""]
    resources: ["nodes"]
    verbs: ["get", "list", "watch"]
  - nonResourceURLs: ["/version", "/api", "/apis", "/apis/*"]
    verbs: ["get"]
  - apiGroups: [""]
    resources: ["namespaces"]
    verbs: ["get", "list", "watch", "create", "patch", "delete"]
  - apiGroups: ["apps"]
    resources: ["statefulsets"]
    verbs: ["get", "list", "watch", "create", "patch", "delete"]
  - apiGroups: [""]
    resources: ["services", "persistentvolumeclaims"]
    verbs: ["get", "list", "watch", "create", "patch", "delete"]
  - apiGroups: ["networking.k8s.io"]
    resources: ["networkpolicies"]
    verbs: ["get", "list", "watch", "create", "patch", "delete"]
  - apiGroups: ["rbac.authorization.k8s.io"]
    resources: ["rolebindings"]
    verbs: ["get", "list", "watch", "create", "patch", "delete"]
  - apiGroups: ["rbac.authorization.k8s.io"]
    resources: ["clusterroles"]
    resourceNames: ["hub-pod-user"]
    verbs: ["bind"]
  - apiGroups: [""]
    resources: ["pods"]
    verbs: ["get", "list", "watch", "delete"]
  - apiGroups: [""]
    resources: ["pods/exec", "pods/portforward"]
    verbs: ["create", "get"]
  - apiGroups: [""]
    resources: ["pods/log"]
    verbs: ["get"]
  - apiGroups: [""]
    resources: ["events"]
    verbs: ["get", "list", "watch"]
  - apiGroups: ["storage.k8s.io"]
    resources: ["storageclasses"]
    verbs: ["get", "list", "watch"]
  - apiGroups: ["authorization.k8s.io"]
    resources: ["selfsubjectaccessreviews"]
    verbs: ["create"]
---
apiVersion: rbac.authorization.k8s.io/v1
kind: ClusterRole
metadata:
  name: hub-pod-user
  labels:
    app.kubernetes.io/name: hub-agent
rules:
  - apiGroups: [""]
    resources: ["pods"]
    verbs: ["get", "list", "watch"]
  - apiGroups: [""]
    resources: ["pods/exec", "pods/portforward"]
    verbs: ["create", "get"]
  - apiGroups: [""]
    resources: ["pods/log"]
    verbs: ["get"]
  - apiGroups: [""]
    resources: ["events"]
    verbs: ["get", "list", "watch"]
---
apiVersion: rbac.authorization.k8s.io/v1
kind: ClusterRoleBinding
metadata:
  name: hub-agent
  labels:
    app.kubernetes.io/name: hub-agent
roleRef:
  apiGroup: rbac.authorization.k8s.io
  kind: ClusterRole
  name: hub-agent
subjects:
  - kind: ServiceAccount
    name: hub-agent
    namespace: hub-system
---
apiVersion: rbac.authorization.k8s.io/v1
kind: Role
metadata:
  name: hub-agent-workloads
  namespace: hub-workloads
  labels:
    app.kubernetes.io/name: hub-agent
rules:
  - apiGroups: ["apps"]
    resources: ["deployments"]
    verbs: ["*"]
  - apiGroups: [""]
    resources: ["services"]
    verbs: ["*"]
  - apiGroups: [""]
    resources: ["pods", "pods/log"]
    verbs: ["get", "list", "watch"]
  - apiGroups: [""]
    resources: ["events"]
    verbs: ["get", "list", "watch"]
---
apiVersion: rbac.authorization.k8s.io/v1
kind: RoleBinding
metadata:
  name: hub-agent-workloads
  namespace: hub-workloads
  labels:
    app.kubernetes.io/name: hub-agent
roleRef:
  apiGroup: rbac.authorization.k8s.io
  kind: Role
  name: hub-agent-workloads
subjects:
  - kind: ServiceAccount
    name: hub-agent
    namespace: hub-system
---
apiVersion: rbac.authorization.k8s.io/v1
kind: ClusterRoleBinding
metadata:
  name: hub-admins
  labels:
    app.kubernetes.io/name: hub-agent
roleRef:
  apiGroup: rbac.authorization.k8s.io
  kind: ClusterRole
  name: cluster-admin
subjects:
  - apiGroup: rbac.authorization.k8s.io
    kind: Group
    name: hub:admins
---
apiVersion: rbac.authorization.k8s.io/v1
kind: RoleBinding
metadata:
  name: hub-operators
  namespace: hub-workloads
  labels:
    app.kubernetes.io/name: hub-agent
roleRef:
  apiGroup: rbac.authorization.k8s.io
  kind: ClusterRole
  name: edit
subjects:
  - apiGroup: rbac.authorization.k8s.io
    kind: Group
    name: hub:operators
---
apiVersion: rbac.authorization.k8s.io/v1
kind: RoleBinding
metadata:
  name: hub-viewers
  namespace: hub-workloads
  labels:
    app.kubernetes.io/name: hub-agent
roleRef:
  apiGroup: rbac.authorization.k8s.io
  kind: ClusterRole
  name: view
subjects:
  - apiGroup: rbac.authorization.k8s.io
    kind: Group
    name: hub:viewers
---
apiVersion: v1
kind: Secret
metadata:
  name: hub-agent
  namespace: hub-system
  labels:
    app.kubernetes.io/name: hub-agent
type: Opaque
stringData:
  HUB_URL: {{ quote .HubURL }}
  HUB_CLUSTER_ID: {{ quote .ClusterID }}
  HUB_TOKEN: {{ quote .Token }}
{{- if .CAPEM }}
  HUB_CA_PEM: |
{{ indent 4 .CAPEM }}
{{- end }}
---
apiVersion: apps/v1
kind: Deployment
metadata:
  name: hub-agent
  namespace: hub-system
  labels:
    app.kubernetes.io/name: hub-agent
spec:
  replicas: 1
  selector:
    matchLabels:
      app.kubernetes.io/name: hub-agent
  template:
    metadata:
      labels:
        app.kubernetes.io/name: hub-agent
    spec:
      serviceAccountName: hub-agent
      securityContext:
        runAsNonRoot: true
        seccompProfile:
          type: RuntimeDefault
      containers:
        - name: agent
          image: {{ quote .Image }}
          imagePullPolicy: IfNotPresent
          envFrom:
            - secretRef:
                name: hub-agent
          ports:
            - name: health
              containerPort: 8081
          livenessProbe:
            httpGet:
              path: /healthz
              port: health
          resources:
            requests:
              cpu: 50m
              memory: 64Mi
            limits:
              cpu: 500m
              memory: 256Mi
          securityContext:
            runAsNonRoot: true
            readOnlyRootFilesystem: true
            allowPrivilegeEscalation: false
            capabilities:
              drop: ["ALL"]
            seccompProfile:
              type: RuntimeDefault
`
