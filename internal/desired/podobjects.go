package desired

// The structs below are the subset of the Kubernetes Namespace,
// NetworkPolicy, RoleBinding, PersistentVolumeClaim, StatefulSet and Service
// JSON that GPU pods render (spec 13 §3.1). As in objects.go, field names and
// shapes match k8s.io/api, struct order fixes the JSON field order and maps
// are written with sorted keys. They are separate from the endpoint structs
// so endpoint output can't change when pods do.

type namespaceObj struct {
	typeMeta
	Metadata objectMeta `json:"metadata"`
}

type networkPolicy struct {
	typeMeta
	Metadata objectMeta        `json:"metadata"`
	Spec     networkPolicySpec `json:"spec"`
}

type networkPolicySpec struct {
	PodSelector struct{}            `json:"podSelector"`
	PolicyTypes []string            `json:"policyTypes"`
	Ingress     []networkPolicyRule `json:"ingress"`
	Egress      []networkPolicyRule `json:"egress"`
}

// networkPolicyRule is an ingress (From) or egress (To) rule.
type networkPolicyRule struct {
	From  []networkPolicyPeer `json:"from,omitempty"`
	To    []networkPolicyPeer `json:"to,omitempty"`
	Ports []networkPolicyPort `json:"ports,omitempty"`
}

type networkPolicyPeer struct {
	NamespaceSelector *labelSelector `json:"namespaceSelector,omitempty"`
	IPBlock           *ipBlock       `json:"ipBlock,omitempty"`
}

type ipBlock struct {
	CIDR   string   `json:"cidr"`
	Except []string `json:"except,omitempty"`
}

type networkPolicyPort struct {
	Protocol string `json:"protocol"`
	Port     int32  `json:"port"`
}

type roleBinding struct {
	typeMeta
	Metadata objectMeta `json:"metadata"`
	RoleRef  roleRef    `json:"roleRef"`
	Subjects []subject  `json:"subjects"`
}

type roleRef struct {
	APIGroup string `json:"apiGroup"`
	Kind     string `json:"kind"`
	Name     string `json:"name"`
}

type subject struct {
	Kind     string `json:"kind"`
	APIGroup string `json:"apiGroup"`
	Name     string `json:"name"`
}

type pvc struct {
	typeMeta
	Metadata objectMeta `json:"metadata"`
	Spec     pvcSpec    `json:"spec"`
}

type pvcSpec struct {
	AccessModes      []string  `json:"accessModes"`
	Resources        resources `json:"resources"`
	StorageClassName string    `json:"storageClassName,omitempty"`
}

type statefulSet struct {
	typeMeta
	Metadata objectMeta      `json:"metadata"`
	Spec     statefulSetSpec `json:"spec"`
}

type statefulSetSpec struct {
	Replicas    int32              `json:"replicas"`
	ServiceName string             `json:"serviceName"`
	Selector    labelSelector      `json:"selector"`
	Template    gpuPodTemplateSpec `json:"template"`
}

type gpuPodTemplateSpec struct {
	Metadata objectMeta `json:"metadata"`
	Spec     gpuPodSpec `json:"spec"`
}

type gpuPodSpec struct {
	AutomountServiceAccountToken  bool                `json:"automountServiceAccountToken"`
	EnableServiceLinks            bool                `json:"enableServiceLinks"`
	TerminationGracePeriodSeconds int64               `json:"terminationGracePeriodSeconds"`
	RuntimeClassName              string              `json:"runtimeClassName,omitempty"`
	NodeSelector                  map[string]string   `json:"nodeSelector"`
	Tolerations                   []toleration        `json:"tolerations"`
	SecurityContext               *podSecurityContext `json:"securityContext,omitempty"`
	InitContainers                []gpuContainer      `json:"initContainers,omitempty"`
	Containers                    []gpuContainer      `json:"containers"`
	Volumes                       []gpuVolume         `json:"volumes"`
}

type podSecurityContext struct {
	FSGroup *int64 `json:"fsGroup,omitempty"`
}

type gpuContainer struct {
	Name            string                   `json:"name"`
	Image           string                   `json:"image"`
	ImagePullPolicy string                   `json:"imagePullPolicy"`
	Command         []string                 `json:"command,omitempty"`
	Args            []string                 `json:"args,omitempty"`
	Env             []envVar                 `json:"env,omitempty"`
	Ports           []containerPort          `json:"ports,omitempty"`
	Resources       resources                `json:"resources"`
	VolumeMounts    []volumeMount            `json:"volumeMounts"`
	SecurityContext containerSecurityContext `json:"securityContext"`
	Lifecycle       *lifecycle               `json:"lifecycle,omitempty"`
}

type lifecycle struct {
	PostStart *lifecycleHandler `json:"postStart,omitempty"`
}

type lifecycleHandler struct {
	Exec execAction `json:"exec"`
}

type execAction struct {
	Command []string `json:"command"`
}

type containerSecurityContext struct {
	AllowPrivilegeEscalation bool           `json:"allowPrivilegeEscalation"`
	Capabilities             capabilities   `json:"capabilities"`
	SeccompProfile           seccompProfile `json:"seccompProfile"`
}

type capabilities struct {
	Drop []string `json:"drop"`
}

type seccompProfile struct {
	Type string `json:"type"`
}

type gpuVolume struct {
	Name                  string     `json:"name"`
	PersistentVolumeClaim *pvcSource `json:"persistentVolumeClaim,omitempty"`
	EmptyDir              *emptyDir  `json:"emptyDir,omitempty"`
}

type pvcSource struct {
	ClaimName string `json:"claimName"`
}

// gpuServicePort's TargetPort is a port number (an IntOrString holding an int).
type gpuServicePort struct {
	Name       string `json:"name"`
	Port       int32  `json:"port"`
	TargetPort int32  `json:"targetPort"`
	Protocol   string `json:"protocol"`
}

type gpuService struct {
	typeMeta
	Metadata objectMeta     `json:"metadata"`
	Spec     gpuServiceSpec `json:"spec"`
}

type gpuServiceSpec struct {
	Type     string            `json:"type"`
	Selector map[string]string `json:"selector"`
	Ports    []gpuServicePort  `json:"ports"`
}
