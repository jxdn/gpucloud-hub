package desired

import (
	"encoding/json"
	"errors"
	"fmt"
	"slices"
	"sort"
	"strconv"

	"github.com/jxdn/gpucloud-api/api"
	"github.com/jxdn/gpucloud-api/ids"
)

// Names and labels of GPU pod objects (spec 13 §3.1).
const (
	LabelPodID = "hub.local/pod-id"
	LabelOwner = "hub.local/owner"

	LabelPSAEnforce = "pod-security.kubernetes.io/enforce"
	LabelPSAWarn    = "pod-security.kubernetes.io/warn"

	// GPUProductLabel is the GPU Feature Discovery label pods select nodes by.
	GPUProductLabel = "nvidia.com/gpu.product"

	PodNetworkPolicyName = "hub-pods-default"
	PodRoleBindingName   = "hub-pod-user"
	PodClusterRoleName   = "hub-pod-user" // installed by the install manifest (spec 13 §4.3)

	// HubSystemNamespace is where the agent runs; the only ingress pods take.
	HubSystemNamespace = "hub-system"

	podContainerName = PodContainerName
	podAppName       = "gpu-pod"
	podGracePeriod   = 10
	nsNameLabel      = "kubernetes.io/metadata.name"
)

// blockedEgress are the ranges pods can't reach by default (spec 13 D10):
// RFC 1918, CGNAT and link-local (cloud metadata).
var blockedEgress = []string{"10.0.0.0/8", "172.16.0.0/12", "192.168.0.0/16", "100.64.0.0/10", "169.254.0.0/16"}

// Pod is a GPU pod as the desired state needs it. It has the same
// underlying type as store.Pod, so the hub converts with desired.Pod(p).
type Pod struct {
	api.Pod
	OwnerProvider string
	UID           string
	StorageClass  string
	Deleting      bool
}

// Pods is the GPU pod part of a cluster's desired state: its pods (deleting
// ones included; they are skipped), its pod settings and its pending
// tombstones and restarts.
type Pods struct {
	Pods             []Pod
	Settings         api.ClusterPodSettings
	DeletePVCs       []api.ObjectRef
	DeleteNamespaces []string
	RestartPods      []api.RestartRef
}

// keyedObject is a rendered object and its sort key.
type keyedObject struct {
	kind, namespace, name string
	raw                   json.RawMessage
}

// renderPods returns the objects of the cluster's live pods and their
// namespaces, and those namespaces (spec 13 §3.1).
func (c Catalog) renderPods(in Pods) ([]keyedObject, []string, error) {
	type owner struct {
		id, provider, username string
		active                 bool // has a pod that isn't orphaned: it gets its RoleBinding
	}
	owners := map[string]*owner{}
	var out []keyedObject
	add := func(kind, ns, name string, v any) error {
		raw, err := json.Marshal(v)
		if err != nil {
			return fmt.Errorf("desired: encode %s %s/%s: %w", kind, ns, name, err)
		}
		out = append(out, keyedObject{kind, ns, name, raw})
		return nil
	}
	seen := map[string]bool{}
	for _, p := range in.Pods {
		if p.Deleting {
			continue
		}
		if seen[p.ID] {
			return nil, nil, fmt.Errorf("desired: pod %s listed twice", p.ID)
		}
		seen[p.ID] = true
		objs, err := c.renderPod(p, in.Settings)
		if err != nil {
			return nil, nil, fmt.Errorf("desired: render pod %s: %w", p.ID, err)
		}
		out = append(out, objs...)
		o := owners[p.OwnerID]
		if o == nil {
			o = &owner{id: p.OwnerID, provider: p.OwnerProvider, username: p.OwnerName}
			owners[p.OwnerID] = o
		}
		o.active = o.active || !p.Orphaned
	}

	var namespaces []string
	for _, o := range owners {
		ns := ids.PodNamespace(o.id)
		namespaces = append(namespaces, ns)
		lbl := map[string]string{LabelManaged: "true", LabelOwner: o.id}
		if err := add("Namespace", "", ns, namespaceObj{
			typeMeta: typeMeta{APIVersion: "v1", Kind: "Namespace"},
			Metadata: objectMeta{Name: ns, Labels: map[string]string{
				LabelManaged: "true", LabelOwner: o.id, LabelPSAEnforce: "baseline", LabelPSAWarn: "restricted",
			}},
		}); err != nil {
			return nil, nil, err
		}
		if err := add("NetworkPolicy", ns, PodNetworkPolicyName, renderNetworkPolicy(ns, lbl, in.Settings.PodEgressAllowCIDRs)); err != nil {
			return nil, nil, err
		}
		if !o.active {
			continue // orphaned (spec 13 D8): no access for the owner
		}
		if err := add("RoleBinding", ns, PodRoleBindingName, roleBinding{
			typeMeta: typeMeta{APIVersion: "rbac.authorization.k8s.io/v1", Kind: "RoleBinding"},
			Metadata: objectMeta{Name: PodRoleBindingName, Namespace: ns, Labels: lbl},
			RoleRef:  roleRef{APIGroup: "rbac.authorization.k8s.io", Kind: "ClusterRole", Name: PodClusterRoleName},
			Subjects: []subject{{Kind: "User", APIGroup: "rbac.authorization.k8s.io", Name: "hub:" + o.provider + ":" + o.username}},
		}); err != nil {
			return nil, nil, err
		}
	}
	sort.Strings(namespaces)
	return out, namespaces, nil
}

func renderNetworkPolicy(ns string, lbl map[string]string, allow []string) networkPolicy {
	nsSel := func(name string) *labelSelector {
		return &labelSelector{MatchLabels: map[string]string{nsNameLabel: name}}
	}
	egress := []networkPolicyRule{
		{To: []networkPolicyPeer{{NamespaceSelector: nsSel("kube-system")}},
			Ports: []networkPolicyPort{{Protocol: "UDP", Port: 53}, {Protocol: "TCP", Port: 53}}},
		{To: []networkPolicyPeer{{IPBlock: &ipBlock{CIDR: "0.0.0.0/0", Except: blockedEgress}}}},
	}
	if len(allow) > 0 {
		var peers []networkPolicyPeer
		for _, cidr := range allow {
			peers = append(peers, networkPolicyPeer{IPBlock: &ipBlock{CIDR: cidr}})
		}
		egress = append(egress, networkPolicyRule{To: peers})
	}
	return networkPolicy{
		typeMeta: typeMeta{APIVersion: "networking.k8s.io/v1", Kind: "NetworkPolicy"},
		Metadata: objectMeta{Name: PodNetworkPolicyName, Namespace: ns, Labels: lbl},
		Spec: networkPolicySpec{
			PolicyTypes: []string{"Ingress", "Egress"},
			Ingress:     []networkPolicyRule{{From: []networkPolicyPeer{{NamespaceSelector: nsSel(HubSystemNamespace)}}}},
			Egress:      egress,
		},
	}
}

// PodContainerName is the pod's only container: logs and exec target it.
const PodContainerName = "main"

// RenderPod returns a live pod's PVC, StatefulSet and, if it has ports,
// Service, in that order. It fails for a malformed pod or an unknown
// template. The hub renders each new pod before storing it, so one that
// can't render never fails its cluster's whole desired state.
func (c Catalog) RenderPod(p Pod, settings api.ClusterPodSettings) ([]json.RawMessage, error) {
	objs, err := c.renderPod(p, settings)
	if err != nil {
		return nil, fmt.Errorf("desired: render pod %s: %w", p.ID, err)
	}
	out := make([]json.RawMessage, len(objs))
	for i, o := range objs {
		out[i] = o.raw
	}
	return out, nil
}

func (c Catalog) renderPod(p Pod, settings api.ClusterPodSettings) ([]keyedObject, error) {
	if err := checkPod(p); err != nil {
		return nil, err
	}
	tpl, ok := c.PodTemplate(p.Template)
	if !ok {
		return nil, fmt.Errorf("unknown template %q", p.Template)
	}
	mem, ok := parseMemory(p.Memory)
	if !ok {
		return nil, fmt.Errorf("memory %q is not a Mi or Gi quantity", p.Memory)
	}
	ns := ids.PodNamespace(p.OwnerID)
	lbl := podLabels(p)
	sel := map[string]string{LabelPodID: p.ID}
	gpus := strconv.Itoa(p.GPUs)
	ephemeral := orDefault(tpl.EphemeralStorage, DefaultPodEphemeralStorage)
	shm := tpl.ShmSizeLimit
	if shm == "" {
		shm = strconv.FormatInt(mem/2>>20, 10) + "Mi"
	}

	var ports []containerPort
	var svcPorts []gpuServicePort
	for _, pp := range p.Ports {
		name := pp.Name
		if name == "" {
			name = "p" + strconv.Itoa(pp.Port)
		}
		ports = append(ports, containerPort{Name: name, ContainerPort: int32(pp.Port), Protocol: "TCP"})
		svcPorts = append(svcPorts, gpuServicePort{Name: name, Port: int32(pp.Port), TargetPort: int32(pp.Port), Protocol: "TCP"})
	}

	var podSec *podSecurityContext
	if tpl.FSGroup != nil {
		fs := *tpl.FSGroup
		podSec = &podSecurityContext{FSGroup: &fs}
	}
	tmpl := gpuPodTemplateSpec{
		Metadata: objectMeta{Labels: lbl},
		Spec: gpuPodSpec{
			AutomountServiceAccountToken:  false,
			EnableServiceLinks:            false,
			TerminationGracePeriodSeconds: podGracePeriod,
			RuntimeClassName:              settings.RuntimeClassName,
			NodeSelector:                  map[string]string{GPUProductLabel: p.GPUProduct},
			Tolerations:                   []toleration{{Key: GPUResource, Operator: "Exists", Effect: "NoSchedule"}},
			SecurityContext:               podSec,
			Containers: []gpuContainer{{
				Name:            podContainerName,
				Image:           p.Image,
				ImagePullPolicy: "IfNotPresent",
				Command:         p.Command,
				Args:            c.podArgs(tpl, p),
				Env:             podEnv(tpl, p, settings),
				Ports:           ports,
				Resources: resources{
					Requests: map[string]string{"cpu": p.CPU, "memory": p.Memory, GPUResource: gpus},
					Limits:   map[string]string{"memory": p.Memory, GPUResource: gpus, "ephemeral-storage": ephemeral},
				},
				VolumeMounts: []volumeMount{{Name: "data", MountPath: "/workspace"}, {Name: "shm", MountPath: "/dev/shm"}},
				SecurityContext: containerSecurityContext{
					AllowPrivilegeEscalation: false,
					Capabilities:             capabilities{Drop: []string{"NET_RAW"}},
					SeccompProfile:           seccompProfile{Type: "RuntimeDefault"},
				},
			}},
			Volumes: []gpuVolume{
				{Name: "data", PersistentVolumeClaim: &pvcSource{ClaimName: PodPVCName(p.ID)}},
				{Name: "shm", EmptyDir: &emptyDir{Medium: "Memory", SizeLimit: shm}},
			},
		},
	}
	if c.podToolsImage != "" {
		c.addPodTools(&tmpl.Spec, p)
	}
	replicas := int32(1)
	if p.Desired == api.PodDesiredStopped {
		replicas = 0
	}
	hash, err := podSpecHash(replicas, tmpl, svcPorts)
	if err != nil {
		return nil, err
	}

	var out []keyedObject
	add := func(kind, name string, v any) error {
		raw, err := json.Marshal(v)
		if err != nil {
			return fmt.Errorf("encode %s %s: %w", kind, name, err)
		}
		out = append(out, keyedObject{kind, ns, name, raw})
		return nil
	}
	if err := add("PersistentVolumeClaim", PodPVCName(p.ID), pvc{
		typeMeta: typeMeta{APIVersion: "v1", Kind: "PersistentVolumeClaim"},
		Metadata: objectMeta{Name: PodPVCName(p.ID), Namespace: ns, Labels: lbl},
		Spec: pvcSpec{
			AccessModes:      []string{"ReadWriteOnce"},
			Resources:        resources{Requests: map[string]string{"storage": strconv.Itoa(p.DiskGiB) + "Gi"}},
			StorageClassName: p.StorageClass,
		},
	}); err != nil {
		return nil, err
	}
	if err := add("StatefulSet", p.ID, statefulSet{
		typeMeta: typeMeta{APIVersion: "apps/v1", Kind: "StatefulSet"},
		Metadata: objectMeta{Name: p.ID, Namespace: ns, Labels: lbl, Annotations: map[string]string{AnnotationSpecHash: hash}},
		Spec: statefulSetSpec{
			Replicas:    replicas,
			ServiceName: p.ID,
			Selector:    labelSelector{MatchLabels: sel},
			Template:    tmpl,
		},
	}); err != nil {
		return nil, err
	}
	if len(svcPorts) > 0 {
		if err := add("Service", p.ID, gpuService{
			typeMeta: typeMeta{APIVersion: "v1", Kind: "Service"},
			Metadata: objectMeta{Name: p.ID, Namespace: ns, Labels: lbl},
			Spec:     gpuServiceSpec{Type: "ClusterIP", Selector: sel, Ports: svcPorts},
		}); err != nil {
			return nil, err
		}
	}
	return out, nil
}

// podArgs is the pod's args plus, for Jupyter with browser links on, the
// base path, the pods origin (the kernel WebSocket's Origin) and trust in
// the hub's X-Forwarded-* headers (spec 13 §10.2 item 5). Changing
// HUB_PODS_PUBLIC_URL restarts Jupyter pods once.
func (c Catalog) podArgs(tpl api.PodTemplate, p Pod) []string {
	if !tpl.Jupyter || c.podsPublicURL == "" {
		return p.Args
	}
	return append(slices.Clone(p.Args),
		"--ServerApp.base_url=/p/"+p.ID+"/8888/",
		"--ServerApp.allow_origin="+c.podsPublicURL,
		"--ServerApp.trust_xheaders=True")
}

// Pod tools (spec 13 §10.4): what HUB_POD_TOOLS_IMAGE adds to a GPU pod.
const (
	podToolsContainer = "hub-tools"
	podToolsBinDir    = "/hub/bin" // dropbear, dropbearkey, busybox, start-sshd; read-only in the main container
	podToolsSSHDir    = "/hub/ssh" // the authorized_keys dir (u/), the pid file and, without a writable /workspace, the host key
	podToolsSSHPort   = "hub-ssh"  // the container port's name
)

// addPodTools adds the pod tools: the hub-tools init container copies the
// static binaries into the hub-bin emptyDir, and a postStart hook runs
// start-sshd, which starts dropbear on api.SSHPort as the image's user.
// start-sshd always exits 0, so SSH trouble never stops the pod. The init
// container also makes /hub/ssh sticky when it can, so no other user in the
// pod can replace the pod user's keys directory. The SSH port is not in the
// Service: it is reached only by port-forward.
func (c Catalog) addPodTools(spec *gpuPodSpec, p Pod) {
	main := &spec.Containers[0]
	spec.InitContainers = []gpuContainer{{
		Name:            podToolsContainer,
		Image:           c.podToolsImage,
		ImagePullPolicy: "IfNotPresent",
		Command: []string{"/podtools/busybox", "sh", "-c",
			"/podtools/busybox cp -p /podtools/* " + podToolsBinDir + "/ && { /podtools/busybox chmod 1777 " + podToolsSSHDir + " 2>/dev/null; true; }"},
		Resources: resources{
			Requests: map[string]string{"cpu": "10m", "memory": "16Mi"},
			Limits:   map[string]string{"memory": "64Mi"},
		},
		VolumeMounts:    []volumeMount{{Name: "hub-bin", MountPath: podToolsBinDir}, {Name: "hub-ssh", MountPath: podToolsSSHDir}},
		SecurityContext: main.SecurityContext,
	}}
	main.VolumeMounts = append(main.VolumeMounts,
		volumeMount{Name: "hub-bin", MountPath: podToolsBinDir, ReadOnly: true},
		volumeMount{Name: "hub-ssh", MountPath: podToolsSSHDir})
	main.Lifecycle = &lifecycle{PostStart: &lifecycleHandler{Exec: execAction{
		Command: []string{podToolsBinDir + "/busybox", "sh", podToolsBinDir + "/start-sshd"}}}}
	// A pod made before port 2222 was reserved may declare it: then its app
	// owns the port and dropbear simply fails to bind.
	declared, named := false, false
	for _, pp := range p.Ports {
		declared = declared || pp.Port == api.SSHPort
		named = named || pp.Name == podToolsSSHPort
	}
	if !declared {
		port := containerPort{Name: podToolsSSHPort, ContainerPort: api.SSHPort, Protocol: "TCP"}
		if named {
			port.Name = "" // the name is optional; a user port already has it
		}
		main.Ports = append(main.Ports, port)
	}
	spec.Volumes = append(spec.Volumes,
		gpuVolume{Name: "hub-bin", EmptyDir: &emptyDir{SizeLimit: "32Mi"}},
		gpuVolume{Name: "hub-ssh", EmptyDir: &emptyDir{SizeLimit: "1Mi"}})
}

// PodPVCName is the name of a pod's disk: <podId>-data.
func PodPVCName(podID string) string { return podID + "-data" }

// podEnv is the container env, sorted: the template's, then the cluster's
// proxy settings, then the pod's own, then JUPYTER_TOKEN for Jupyter
// templates (which no user value overrides).
func podEnv(tpl api.PodTemplate, p Pod, s api.ClusterPodSettings) []envVar {
	merged := map[string]string{}
	for k, v := range tpl.Env {
		merged[k] = v
	}
	for _, kv := range [][2]string{{"HTTP_PROXY", s.HTTPProxy}, {"HTTPS_PROXY", s.HTTPSProxy}, {"NO_PROXY", s.NoProxy}} {
		if kv[1] != "" {
			merged[kv[0]] = kv[1]
			merged[toLower(kv[0])] = kv[1]
		}
	}
	for k, v := range p.Env {
		merged[k] = v
	}
	if tpl.Jupyter && p.JupyterToken != "" {
		merged[JupyterTokenEnv] = p.JupyterToken
	}
	return mergeEnv(nil, merged)
}

func toLower(s string) string {
	b := []byte(s)
	for i, c := range b {
		if 'A' <= c && c <= 'Z' {
			b[i] = c + 'a' - 'A'
		}
	}
	return string(b)
}

// parseMemory reads a "<n>Mi" or "<n>Gi" quantity, as the hub stores pod memory.
func parseMemory(q string) (int64, bool) {
	if len(q) < 3 {
		return 0, false
	}
	n, err := strconv.ParseInt(q[:len(q)-2], 10, 64)
	if err != nil || n <= 0 {
		return 0, false
	}
	switch q[len(q)-2:] {
	case "Gi":
		return n << 30, true
	case "Mi":
		return n << 20, true
	}
	return 0, false
}

// podLabels are the labels on every object of a pod and on its pod template.
func podLabels(p Pod) map[string]string {
	return map[string]string{
		LabelManaged:   "true",
		LabelPodID:     p.ID,
		LabelOwner:     p.OwnerID,
		LabelAppName:   podAppName,
		LabelManagedBy: "hub",
	}
}

// checkPod guards against rows that could never have passed create: they
// would render broken objects.
func checkPod(p Pod) error {
	var problems []error
	if !ids.IsPodID(p.ID) {
		problems = append(problems, errors.New("malformed pod ID"))
	}
	if !ids.IsUserID(p.OwnerID) {
		problems = append(problems, errors.New("malformed owner ID"))
	}
	if p.OwnerProvider == "" || p.OwnerName == "" {
		problems = append(problems, errors.New("owner provider or username is empty"))
	}
	if p.Image == "" {
		problems = append(problems, errors.New("image is empty"))
	}
	if p.GPUProduct == "" {
		problems = append(problems, errors.New("GPU product is empty"))
	}
	if p.GPUs < 1 || p.GPUs > api.MaxPodGPUs {
		problems = append(problems, fmt.Errorf("gpus %d out of range", p.GPUs))
	}
	if p.DiskGiB < api.MinPodDiskGiB || p.DiskGiB > api.MaxPodDiskGiB {
		problems = append(problems, fmt.Errorf("disk %d GiB out of range", p.DiskGiB))
	}
	if p.CPU == "" {
		problems = append(problems, errors.New("cpu is empty"))
	}
	return errors.Join(problems...)
}

type podHashInput struct {
	Replicas     int32              `json:"replicas"`
	Template     gpuPodTemplateSpec `json:"template"`
	ServicePorts []gpuServicePort   `json:"servicePorts"`
}

func podSpecHash(replicas int32, tmpl gpuPodTemplateSpec, ports []gpuServicePort) (string, error) {
	b, err := json.Marshal(podHashInput{Replicas: replicas, Template: tmpl, ServicePorts: ports})
	if err != nil {
		return "", fmt.Errorf("encode spec for hash: %w", err)
	}
	return hashHex(b), nil
}
