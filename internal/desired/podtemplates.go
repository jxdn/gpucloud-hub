package desired

import (
	"github.com/jxdn/gpucloud-api/api"
)

// Pinned GPU pod template images (spec 13 §5.4), by tag and digest,
// verified with `docker buildx imagetools inspect` in P1-3 (ADR 0002,
// "Container images"); re-verify and record there whenever a pin changes.
// Each supports CUDA 12.8 (Blackwell).
const (
	// CUDABaseImage: CUDA 12.8.2 base on Ubuntu 24.04 (multi-arch index), built 2026-04-27.
	CUDABaseImage = "nvidia/cuda:12.8.2-base-ubuntu24.04@sha256:b382332b575435b081b805b15b3aa1779a350a4e513f4d0449b4d7ad098e94ff"
	// PyTorchImage: PyTorch 2.11.0, CUDA 12.8, cuDNN 9 runtime (linux/amd64), built 2026-03-23.
	PyTorchImage = "pytorch/pytorch:2.11.0-cuda12.8-cudnn9-runtime@sha256:eee11b3b3872a8c838e35ef48f08b2d5def2080902c7f666831310ca1a0ef2be"
	// JupyterPyTorchImage: Jupyter docker-stacks pytorch-notebook, CUDA 12
	// variant of 2026-11-15 (multi-arch index). ENTRYPOINT
	// ["tini","-g","--","start.sh"], CMD ["start-notebook.py"], user 1000
	// (jovyan), group 100.
	JupyterPyTorchImage = "quay.io/jupyter/pytorch-notebook:cuda12-2026-11-15@sha256:a927b8d2f8e243ea88453f118712b2d825280f065a7ed23b444c6faae249f905"
	// PodMockImage: the hidden mock template's image, busybox 1.37.0
	// (multi-arch index incl. amd64 and arm64), built 2026-09-08. It has a
	// shell, so the e2e can exec into it; the mockllm image is distroless.
	// No GPU software.
	PodMockImage = "busybox:1.37.0@sha256:a7dbc319b1438115a207e11930dc4bb3e643dcb3ec0bdd694bb36cd8fad289ec"
)

// Template IDs (spec 13 §5.4).
const (
	TemplateCUDABase       = "cuda-base"
	TemplatePyTorch        = "pytorch"
	TemplateJupyterPyTorch = "jupyter-pytorch"
	TemplateVLLM           = "vllm"
	TemplateMock           = "mock"
	TemplateCustom         = "custom"
)

// Defaults for pod templates that leave them unset (spec 13 §3.1).
const (
	DefaultPodEphemeralStorage = "50Gi"
	JupyterTokenEnv            = "JUPYTER_TOKEN"
)

func int64p(v int64) *int64 { return &v }

// podTemplates builds the catalog's pod templates, in display order.
func podTemplates() []api.PodTemplate {
	sleep := []string{"sleep", "infinity"}
	return []api.PodTemplate{
		{
			ID: TemplateCUDABase, DisplayName: "CUDA base (Ubuntu 24.04)",
			Description: "A plain CUDA 12.8 runtime on Ubuntu. Install what you need.",
			Image:       CUDABaseImage, MinCUDA: api.CUDAVersion{Major: 12, Minor: 8},
			DefaultDiskGiB: 20, MinDiskGiB: 10, Command: sleep, User: "root",
		},
		{
			ID: TemplatePyTorch, DisplayName: "PyTorch",
			Description: "PyTorch 2.11 with CUDA 12.8 and cuDNN 9. Open a terminal to work.",
			Image:       PyTorchImage, MinCUDA: api.CUDAVersion{Major: 12, Minor: 8},
			DefaultDiskGiB: 50, MinDiskGiB: 20, Command: sleep, User: "root",
		},
		{
			ID: TemplateJupyterPyTorch, DisplayName: "Jupyter + PyTorch",
			Description: "JupyterLab with PyTorch on port 8888. Connect with hubctl port-forward.",
			Image:       JupyterPyTorchImage, MinCUDA: api.CUDAVersion{Major: 12, Minor: 8},
			DefaultDiskGiB: 50, MinDiskGiB: 20,
			// keep: Jupyter gets --ServerApp.base_url when browser links are on.
			Ports: []api.PodPort{{Port: 8888, Name: "jupyter", PathMode: api.PathKeep}},
			// The token comes from the JUPYTER_TOKEN env (Jupyter Server reads
			// it), not from an argument a process listing would show.
			Args:    []string{"start-notebook.py", "--ServerApp.root_dir=/workspace"},
			FSGroup: int64p(100), Jupyter: true, User: "jovyan",
		},
		{
			ID: TemplateVLLM, DisplayName: "vLLM dev box",
			Description: "The vLLM serving image, idle, for experiments. Run vllm serve yourself.",
			Image:       VLLMImage, MinCUDA: api.CUDAVersion{Major: 12, Minor: 8},
			DefaultDiskGiB: 100, MinDiskGiB: 50, Command: sleep, User: "root",
			Ports: []api.PodPort{{Port: 8000, Name: "http"}},
		},
		{
			ID: TemplateMock, DisplayName: "Mock (testing)",
			Description: "A tiny image for tests and demos. No GPU software.",
			Image:       PodMockImage, DefaultDiskGiB: 10, MinDiskGiB: 10, Command: sleep, Hidden: true, User: "root",
		},
		{
			ID: TemplateCustom, DisplayName: "Custom image",
			Description:    "Your own image. Operators and admins only, when the admin allows it.",
			MinCUDA:        api.CUDAVersion{Major: 12, Minor: 4},
			DefaultDiskGiB: 50, MinDiskGiB: 10, Custom: true,
		},
	}
}

// PodTemplates returns the templates a caller may pick (spec 13 §5.4):
// mock only with enableMock (HUB_ENABLE_MOCK_RUNTIME), custom only with
// allowCustom (operator or admin, and HUB_PODS_ALLOW_CUSTOM_IMAGES). The
// slice is a fresh copy.
func (c Catalog) PodTemplates(enableMock, allowCustom bool) []api.PodTemplate {
	out := make([]api.PodTemplate, 0, len(c.pods))
	for _, t := range c.pods {
		if (t.Hidden && !enableMock) || (t.Custom && !allowCustom) {
			continue
		}
		out = append(out, t)
	}
	return out
}

// PodTemplate returns a template by ID, hidden and custom ones included
// (pods created from them must still render).
func (c Catalog) PodTemplate(id string) (api.PodTemplate, bool) {
	for _, t := range c.pods {
		if t.ID == id {
			return t, true
		}
	}
	return api.PodTemplate{}, false
}
