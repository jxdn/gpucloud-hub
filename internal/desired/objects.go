package desired

// The structs below are the subset of the Kubernetes apps/v1 Deployment and
// core/v1 Service JSON that the hub renders. Field names and shapes match
// k8s.io/api so the agent can apply the JSON with server-side apply. JSON field
// order follows struct order; maps are written with sorted keys, so the output
// is byte-for-byte stable.

type typeMeta struct {
	APIVersion string `json:"apiVersion"`
	Kind       string `json:"kind"`
}

type objectMeta struct {
	Name        string            `json:"name,omitempty"`
	Namespace   string            `json:"namespace,omitempty"`
	Labels      map[string]string `json:"labels,omitempty"`
	Annotations map[string]string `json:"annotations,omitempty"`
}

type deployment struct {
	typeMeta
	Metadata objectMeta     `json:"metadata"`
	Spec     deploymentSpec `json:"spec"`
}

type deploymentSpec struct {
	Replicas int32           `json:"replicas"`
	Selector labelSelector   `json:"selector"`
	Template podTemplateSpec `json:"template"`
}

type labelSelector struct {
	MatchLabels map[string]string `json:"matchLabels"`
}

type podTemplateSpec struct {
	Metadata objectMeta `json:"metadata"`
	Spec     podSpec    `json:"spec"`
}

type podSpec struct {
	TerminationGracePeriodSeconds int64        `json:"terminationGracePeriodSeconds"`
	Containers                    []container  `json:"containers"`
	Tolerations                   []toleration `json:"tolerations,omitempty"`
	Volumes                       []volume     `json:"volumes,omitempty"`
}

type container struct {
	Name           string          `json:"name"`
	Image          string          `json:"image"`
	Args           []string        `json:"args,omitempty"`
	Env            []envVar        `json:"env,omitempty"`
	Ports          []containerPort `json:"ports"`
	Resources      resources       `json:"resources"`
	VolumeMounts   []volumeMount   `json:"volumeMounts,omitempty"`
	StartupProbe   *probe          `json:"startupProbe,omitempty"`
	ReadinessProbe *probe          `json:"readinessProbe,omitempty"`
	LivenessProbe  *probe          `json:"livenessProbe,omitempty"`
}

type envVar struct {
	Name  string `json:"name"`
	Value string `json:"value"`
}

type containerPort struct {
	Name          string `json:"name"`
	ContainerPort int32  `json:"containerPort"`
	Protocol      string `json:"protocol"`
}

// resources holds quantities as strings, the way Kubernetes writes them.
type resources struct {
	Requests map[string]string `json:"requests,omitempty"`
	Limits   map[string]string `json:"limits,omitempty"`
}

type volumeMount struct {
	Name      string `json:"name"`
	MountPath string `json:"mountPath"`
	ReadOnly  bool   `json:"readOnly,omitempty"`
}

type probe struct {
	HTTPGet          httpGetAction `json:"httpGet"`
	PeriodSeconds    int32         `json:"periodSeconds"`
	FailureThreshold int32         `json:"failureThreshold"`
}

// httpGetAction targets a named port (an IntOrString holding a string).
type httpGetAction struct {
	Path string `json:"path"`
	Port string `json:"port"`
}

type toleration struct {
	Key      string `json:"key"`
	Operator string `json:"operator"`
	Effect   string `json:"effect"`
}

type volume struct {
	Name     string   `json:"name"`
	EmptyDir emptyDir `json:"emptyDir"`
}

type emptyDir struct {
	Medium    string `json:"medium,omitempty"`
	SizeLimit string `json:"sizeLimit,omitempty"`
}

type service struct {
	typeMeta
	Metadata objectMeta  `json:"metadata"`
	Spec     serviceSpec `json:"spec"`
}

type serviceSpec struct {
	Type     string            `json:"type"`
	Selector map[string]string `json:"selector"`
	Ports    []servicePort     `json:"ports"`
}

// servicePort's TargetPort is a named port (an IntOrString holding a string).
type servicePort struct {
	Name       string `json:"name"`
	Port       int32  `json:"port"`
	TargetPort string `json:"targetPort"`
	Protocol   string `json:"protocol"`
}
