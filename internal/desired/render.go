package desired

import (
	"crypto/sha256"
	"encoding/hex"
	"encoding/json"
	"errors"
	"fmt"
	"sort"
	"strconv"

	"github.com/jxdn/gpucloud-api/api"
	"github.com/jxdn/gpucloud-api/ids"
)

// Names of the namespace, labels and annotations on rendered objects (spec 09 §2.4, §8.2).
const (
	Namespace = "hub-workloads"

	LabelManaged      = "hub.local/managed"
	LabelEndpointID   = "hub.local/endpoint-id"
	LabelEndpointName = "hub.local/endpoint-name"
	LabelAppName      = "app.kubernetes.io/name"
	LabelManagedBy    = "app.kubernetes.io/managed-by"

	AnnotationSpecHash = "hub.local/spec-hash"

	// GPUResource is the extended resource requested for GPUs.
	GPUResource = "nvidia.com/gpu"
	// ServicePort is the port every inference Service listens on.
	ServicePort = 8000
	// ObjectPrefix starts the Deployment and Service names: inf-{endpoint name}.
	ObjectPrefix = "inf-"

	portName      = "http"
	containerName = "server"
)

// ObjectName is the name of an endpoint's Deployment and Service.
func ObjectName(endpointName string) string { return ObjectPrefix + endpointName }

// Render returns the endpoint's Deployment and Service (in that order) as
// compact JSON, ready for api.DesiredState.Objects (spec 09 §8.2). The output
// is deterministic. It fails for an unknown runtime or a malformed endpoint;
// deleting endpoints are the caller's business (State skips them).
func (c Catalog) Render(ep api.InferenceEndpoint) ([]json.RawMessage, error) {
	d, err := c.renderDeployment(ep)
	if err != nil {
		return nil, fmt.Errorf("desired: render endpoint %s: %w", ep.ID, err)
	}
	dj, err := json.Marshal(d)
	if err != nil {
		return nil, fmt.Errorf("desired: encode deployment %s: %w", d.Metadata.Name, err)
	}
	s := renderService(ep)
	sj, err := json.Marshal(s)
	if err != nil {
		return nil, fmt.Errorf("desired: encode service %s: %w", s.Metadata.Name, err)
	}
	return []json.RawMessage{dj, sj}, nil
}

func (c Catalog) renderDeployment(ep api.InferenceEndpoint) (deployment, error) {
	if err := checkEndpoint(ep); err != nil {
		return deployment{}, err
	}
	rt, ok := c.def(ep.Runtime)
	if !ok {
		return deployment{}, fmt.Errorf("unknown runtime %q", ep.Runtime)
	}
	args, err := rt.args(ep)
	if err != nil {
		return deployment{}, err
	}
	args = append(args, ep.ExtraArgs...)

	requests := map[string]string{
		"cpu":    orDefault(ep.CPU, rt.DefaultCPU),
		"memory": orDefault(ep.Memory, rt.DefaultMemory),
	}
	var limits map[string]string
	var tolerations []toleration
	if ep.GPUs > 0 {
		gpus := strconv.Itoa(ep.GPUs)
		requests[GPUResource] = gpus
		limits = map[string]string{GPUResource: gpus}
		tolerations = []toleration{{Key: GPUResource, Operator: "Exists", Effect: "NoSchedule"}}
	}

	var volumes []volume
	var mounts []volumeMount
	for _, v := range rt.volumes {
		volumes = append(volumes, volume{Name: v.name, EmptyDir: emptyDir{Medium: v.medium, SizeLimit: v.sizeLimit}})
		mounts = append(mounts, volumeMount{Name: v.name, MountPath: v.mountPath})
	}

	health := httpGetAction{Path: HealthPath, Port: portName}
	tmpl := podTemplateSpec{
		Metadata: objectMeta{Labels: labels(ep)},
		Spec: podSpec{
			TerminationGracePeriodSeconds: 30,
			Containers: []container{{
				Name:           containerName,
				Image:          rt.Image,
				Args:           args,
				Env:            mergeEnv(rt.env, ep.Env),
				Ports:          []containerPort{{Name: portName, ContainerPort: rt.port, Protocol: "TCP"}},
				Resources:      resources{Requests: requests, Limits: limits},
				VolumeMounts:   mounts,
				StartupProbe:   &probe{HTTPGet: health, PeriodSeconds: 10, FailureThreshold: 180},
				ReadinessProbe: &probe{HTTPGet: health, PeriodSeconds: 10, FailureThreshold: 3},
				LivenessProbe:  &probe{HTTPGet: health, PeriodSeconds: 20, FailureThreshold: 6},
			}},
			Tolerations: tolerations,
			Volumes:     volumes,
		},
	}
	replicas := int32(ep.Replicas)
	hash, err := specHash(replicas, tmpl, renderService(ep).Spec.Ports)
	if err != nil {
		return deployment{}, err
	}
	return deployment{
		typeMeta: typeMeta{APIVersion: "apps/v1", Kind: "Deployment"},
		Metadata: objectMeta{
			Name:        ObjectName(ep.Name),
			Namespace:   Namespace,
			Labels:      labels(ep),
			Annotations: map[string]string{AnnotationSpecHash: hash},
		},
		Spec: deploymentSpec{
			Replicas: replicas,
			Selector: labelSelector{MatchLabels: selector(ep)},
			Template: tmpl,
		},
	}, nil
}

func renderService(ep api.InferenceEndpoint) service {
	return service{
		typeMeta: typeMeta{APIVersion: "v1", Kind: "Service"},
		Metadata: objectMeta{Name: ObjectName(ep.Name), Namespace: Namespace, Labels: labels(ep)},
		Spec: serviceSpec{
			Type:     "ClusterIP",
			Selector: selector(ep),
			Ports:    []servicePort{{Name: portName, Port: ServicePort, TargetPort: portName, Protocol: "TCP"}},
		},
	}
}

// checkEndpoint guards against rows that could never have passed
// api.CreateInferenceRequest.Validate: they would render broken objects.
func checkEndpoint(ep api.InferenceEndpoint) error {
	var problems []error
	if !ids.IsEndpointID(ep.ID) {
		problems = append(problems, errors.New("malformed endpoint ID"))
	}
	if !api.ValidName(ep.Name) {
		problems = append(problems, fmt.Errorf("invalid name %q", ep.Name))
	}
	if ep.Model == "" {
		problems = append(problems, errors.New("model is empty"))
	}
	if ep.GPUs < 0 || ep.GPUs > api.MaxGPUs {
		problems = append(problems, fmt.Errorf("gpus %d out of range", ep.GPUs))
	}
	if ep.Replicas < api.MinReplicas || ep.Replicas > api.MaxReplicas {
		problems = append(problems, fmt.Errorf("replicas %d out of range", ep.Replicas))
	}
	return errors.Join(problems...)
}

// labels are the common labels on the Deployment, the Service and the pod template.
func labels(ep api.InferenceEndpoint) map[string]string {
	return map[string]string{
		LabelManaged:      "true",
		LabelEndpointID:   ep.ID,
		LabelEndpointName: ep.Name,
		LabelAppName:      "inference",
		LabelManagedBy:    "hub",
	}
}

func selector(ep api.InferenceEndpoint) map[string]string {
	return map[string]string{LabelEndpointID: ep.ID}
}

// mergeEnv returns the runtime env overlaid with the endpoint env, sorted by name.
func mergeEnv(runtime, endpoint map[string]string) []envVar {
	merged := make(map[string]string, len(runtime)+len(endpoint))
	for k, v := range runtime {
		merged[k] = v
	}
	for k, v := range endpoint {
		merged[k] = v
	}
	if len(merged) == 0 {
		return nil
	}
	out := make([]envVar, 0, len(merged))
	for k, v := range merged {
		out = append(out, envVar{Name: k, Value: v})
	}
	sort.Slice(out, func(i, j int) bool { return out[i].Name < out[j].Name })
	return out
}

func orDefault(v, def string) string {
	if v == "" {
		return def
	}
	return v
}

// hashInput is what the spec hash covers: everything rendered that decides
// what runs and how it is reached. The annotation itself is on the
// Deployment's metadata, outside the template, so it is never part of it.
type hashInput struct {
	Replicas     int32           `json:"replicas"`
	Template     podTemplateSpec `json:"template"`
	ServicePorts []servicePort   `json:"servicePorts"`
}

// specHash is the hex SHA-256 of the canonical JSON of the rendered pod
// template, replica count and Service ports (spec 09 §8.2, as decided in T11).
// encoding/json writes struct fields in order and map keys sorted, so the hash
// is stable; it changes with any rendered change, including an image pin or a
// runtime default, which also rolls the pods.
func specHash(replicas int32, tmpl podTemplateSpec, ports []servicePort) (string, error) {
	b, err := json.Marshal(hashInput{Replicas: replicas, Template: tmpl, ServicePorts: ports})
	if err != nil {
		return "", fmt.Errorf("encode spec for hash: %w", err)
	}
	return hashHex(b), nil
}

// hashHex is the lowercase hex SHA-256 of b.
func hashHex(b []byte) string {
	sum := sha256.Sum256(b)
	return hex.EncodeToString(sum[:])
}

// SpecHash returns the value of the endpoint's hub.local/spec-hash annotation:
// the hash of its rendered pod template, replicas and Service ports. It fails
// where Render fails.
func (c Catalog) SpecHash(ep api.InferenceEndpoint) (string, error) {
	d, err := c.renderDeployment(ep)
	if err != nil {
		return "", fmt.Errorf("desired: spec hash for endpoint %s: %w", ep.ID, err)
	}
	return d.Metadata.Annotations[AnnotationSpecHash], nil
}
