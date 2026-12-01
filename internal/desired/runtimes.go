// Package desired holds the inference runtime catalog and renders the
// Kubernetes objects the agent applies (spec 09 §8): one Deployment and one
// Service per endpoint, collected into a cluster's desired state (§8.3, §9.2).
//
// Rendering is pure: functions over plain values, no store or HTTP access.
// Notifier (notifier.go) wakes the long-polls when a cluster's state changes.
package desired

import (
	"errors"
	"fmt"
	"strings"

	"github.com/jxdn/gpucloud-api/api"
)

// Pinned third-party runtime images (spec 09 §3, §8.1), by tag and digest
// (multi-arch index). Their entrypoints and flags were verified in T12 against
// the upstream sources at these exact versions (ADR 0002, "Container images");
// re-verify and record there whenever a pin changes. Rendering sets only the
// container args, so each image's ENTRYPOINT runs them:
//   - vLLM: ENTRYPOINT ["vllm", "serve"] (docker/Dockerfile, target vllm-openai).
//     The model is the first positional argument; `--model` is deprecated for
//     `vllm serve` and hidden from its --help.
//   - llama.cpp: ENTRYPOINT ["/app/llama-server"] (.devops/cpu.Dockerfile,
//     target server); flags from common/arg.cpp.
const (
	// VLLMImage: vLLM v0.33.0, pushed 2026-11-02.
	VLLMImage = "vllm/vllm-openai:v0.33.0@sha256:d825baf9ce4b1b6bfc5ecc7b79880c7e6748c65a72d697ce3d47607aafa84c6e"
	// LlamaCPPImage: llama.cpp release v1.0.0 (build b12359), CPU server image, released 2026-11-13.
	LlamaCPPImage = "ghcr.io/ggml-org/llama.cpp:server-v1.0.0-b12359-b1b770d@sha256:e3032ea0712da96dec820c770626385de4322dd06619fb5829256a504bbc9375"
)

// HealthPath is the HTTP path every runtime answers health checks on.
const HealthPath = "/health"

// runtimeDef is a catalog entry: the public api.Runtime plus what rendering needs.
type runtimeDef struct {
	api.Runtime
	port    int32                                            // container port, named "http"
	args    func(ep api.InferenceEndpoint) ([]string, error) // runtime args, before ExtraArgs
	env     map[string]string                                // runtime env; endpoint env wins on the same key
	volumes []runtimeVolume
}

// runtimeVolume is an emptyDir volume mounted into the server container.
type runtimeVolume struct {
	name      string
	mountPath string
	medium    string // "" (node disk) or "Memory"
	sizeLimit string // K8s quantity, "" for none
}

// Catalog is the hub's runtime catalog (spec 09 §8.1). Build it with NewCatalog.
type Catalog struct {
	defs []runtimeDef      // in display order: vllm, llamacpp, mock
	pods []api.PodTemplate // GPU pod templates (podtemplates.go), in display order

	podsPublicURL string // HUB_PODS_PUBLIC_URL; "" = browser links off (spec 13 §10.2)
	podToolsImage string // HUB_POD_TOOLS_IMAGE; "" = no SSH server in pods (spec 13 §10.4)
}

// WithPodLinks returns the catalog rendering Jupyter pods for browser links
// on the pods origin publicURL (HUB_PODS_PUBLIC_URL; "" = off).
func (c Catalog) WithPodLinks(publicURL string) Catalog {
	c.podsPublicURL = publicURL
	return c
}

// WithPodTools returns the catalog rendering GPU pods with the pod tools
// image (HUB_POD_TOOLS_IMAGE; "" = off): an init container copies dropbear
// and busybox into the pod and a postStart hook starts SSH on
// api.SSHPort (spec 13 §10.4).
func (c Catalog) WithPodTools(image string) Catalog {
	c.podToolsImage = image
	return c
}

// NewCatalog returns the catalog. mockImage is HUB_MOCK_IMAGE and must not be empty.
func NewCatalog(mockImage string) (Catalog, error) {
	if mockImage == "" {
		return Catalog{}, errors.New("desired: mock image is required")
	}
	return Catalog{pods: podTemplates(), defs: []runtimeDef{
		{
			Runtime: api.Runtime{
				ID:            api.RuntimeVLLM,
				DisplayName:   "vLLM (GPU)",
				Description:   "High-throughput serving of Hugging Face models on NVIDIA GPUs.",
				Image:         VLLMImage,
				ModelHint:     "Qwen/Qwen2.5-1.5B-Instruct",
				DefaultGPUs:   1,
				RequiresGPU:   true,
				DefaultCPU:    "4",
				DefaultMemory: "16Gi",
			},
			port: 8000,
			args: func(ep api.InferenceEndpoint) ([]string, error) {
				// `vllm serve [model_tag] [options]`: a leading "-" would be read
				// as an option and vLLM would silently serve its default model.
				if strings.HasPrefix(ep.Model, "-") {
					return nil, fmt.Errorf("model %q must not start with \"-\"", ep.Model)
				}
				return []string{ep.Model, "--served-model-name", ep.Name, "--host", "0.0.0.0", "--port", "8000"}, nil
			},
			volumes: []runtimeVolume{
				{name: "dshm", mountPath: "/dev/shm", medium: "Memory", sizeLimit: "8Gi"},
				{name: "hf-cache", mountPath: "/root/.cache/huggingface"},
			},
		},
		{
			Runtime: api.Runtime{
				ID:            api.RuntimeLlamaCPP,
				DisplayName:   "llama.cpp (CPU)",
				Description:   "Small GGUF models from Hugging Face on CPU. Good for laptops and demos.",
				Image:         LlamaCPPImage,
				ModelHint:     "Qwen/Qwen2.5-0.5B-Instruct-GGUF:qwen2.5-0.5b-instruct-q4_k_m.gguf",
				DefaultGPUs:   0,
				RequiresGPU:   false,
				DefaultCPU:    "1",
				DefaultMemory: "2Gi",
			},
			port: 8080,
			args: func(ep api.InferenceEndpoint) ([]string, error) {
				repo, file, ok := api.SplitLlamaCPPModel(ep.Model)
				if !ok {
					return nil, fmt.Errorf("model %q is not <owner>/<repo>:<file.gguf>", ep.Model)
				}
				return []string{"--hf-repo", repo, "--hf-file", file, "--alias", ep.Name,
					"--host", "0.0.0.0", "--port", "8080", "--ctx-size", "4096"}, nil
			},
			env:     map[string]string{"LLAMA_CACHE": "/models"},
			volumes: []runtimeVolume{{name: "models", mountPath: "/models"}},
		},
		{
			Runtime: api.Runtime{
				ID:            api.RuntimeMock,
				DisplayName:   "Mock (testing)",
				Description:   "Fake OpenAI-compatible server that echoes prompts. For tests and demos.",
				Image:         mockImage,
				ModelHint:     "anything",
				DefaultGPUs:   0,
				RequiresGPU:   false,
				DefaultCPU:    "50m",
				DefaultMemory: "32Mi",
			},
			port: 8000,
			args: func(ep api.InferenceEndpoint) ([]string, error) {
				return []string{"--model-name", ep.Name, "--port", "8000"}, nil
			},
		},
	}}, nil
}

// Runtimes returns the runtimes users may deploy, for GET /api/v1/runtimes and
// api.CreateInferenceRequest.Validate. "mock" is left out unless enableMock
// (HUB_ENABLE_MOCK_RUNTIME) is true. The slice is a fresh copy.
func (c Catalog) Runtimes(enableMock bool) []api.Runtime {
	out := make([]api.Runtime, 0, len(c.defs))
	for _, d := range c.defs {
		if d.ID == api.RuntimeMock && !enableMock {
			continue
		}
		out = append(out, d.Runtime)
	}
	return out
}

// Lookup returns the catalog entry for id, mock included whether or not it is
// enabled (endpoints created while it was enabled must still render).
func (c Catalog) Lookup(id string) (api.Runtime, bool) {
	d, ok := c.def(id)
	return d.Runtime, ok
}

func (c Catalog) def(id string) (runtimeDef, bool) {
	for _, d := range c.defs {
		if d.ID == id {
			return d, true
		}
	}
	return runtimeDef{}, false
}
