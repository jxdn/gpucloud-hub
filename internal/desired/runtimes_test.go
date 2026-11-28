package desired

import (
	"regexp"
	"testing"

	"github.com/jxdn/gpucloud-api/api"
	"github.com/stretchr/testify/require"
)

func runtimeIDs(rts []api.Runtime) []string {
	out := make([]string, len(rts))
	for i, rt := range rts {
		out[i] = rt.ID
	}
	return out
}

func TestNewCatalogNeedsMockImage(t *testing.T) {
	_, err := NewCatalog("")
	require.Error(t, err)
}

func TestRuntimesHidesMockUnlessEnabled(t *testing.T) {
	c := testCatalog(t)
	require.Equal(t, []string{"vllm", "llamacpp"}, runtimeIDs(c.Runtimes(false)))
	require.Equal(t, []string{"vllm", "llamacpp", "mock"}, runtimeIDs(c.Runtimes(true)))

	// Lookup finds mock either way, so existing mock endpoints keep rendering.
	rt, ok := c.Lookup(api.RuntimeMock)
	require.True(t, ok)
	require.Equal(t, fakeMockImage, rt.Image)
	_, ok = c.Lookup("tgi")
	require.False(t, ok)
}

func TestRuntimesReturnsACopy(t *testing.T) {
	c := testCatalog(t)
	rts := c.Runtimes(true)
	rts[0].Image = "changed"
	rt, _ := c.Lookup(rts[0].ID)
	require.Equal(t, VLLMImage, rt.Image)
}

func TestCatalogValues(t *testing.T) {
	// The table in spec 09 §8.1.
	c := testCatalog(t)
	want := []api.Runtime{
		{ID: "vllm", DisplayName: "vLLM (GPU)", Image: VLLMImage, ModelHint: "Qwen/Qwen2.5-1.5B-Instruct",
			DefaultGPUs: 1, RequiresGPU: true, DefaultCPU: "4", DefaultMemory: "16Gi"},
		{ID: "llamacpp", DisplayName: "llama.cpp (CPU)", Image: LlamaCPPImage,
			ModelHint:   "Qwen/Qwen2.5-0.5B-Instruct-GGUF:qwen2.5-0.5b-instruct-q4_k_m.gguf",
			DefaultGPUs: 0, RequiresGPU: false, DefaultCPU: "1", DefaultMemory: "2Gi"},
		{ID: "mock", DisplayName: "Mock (testing)", Image: fakeMockImage, ModelHint: "anything",
			DefaultGPUs: 0, RequiresGPU: false, DefaultCPU: "50m", DefaultMemory: "32Mi"},
	}
	got := c.Runtimes(true)
	require.Len(t, got, len(want))
	for i := range want {
		require.NotEmpty(t, got[i].Description, got[i].ID)
		got[i].Description = ""
		require.Equal(t, want[i], got[i])
	}
	ports := map[string]int32{}
	for _, d := range c.defs {
		ports[d.ID] = d.port
	}
	require.Equal(t, map[string]int32{"vllm": 8000, "llamacpp": 8080, "mock": 8000}, ports)
}

// request is a create request with the runtime's hint as model and nil GPUs,
// so the runtime defaults apply.
func request(rt api.Runtime) api.CreateInferenceRequest {
	return api.CreateInferenceRequest{
		ClusterID: fakeClusterID,
		Name:      "demo",
		Runtime:   rt.ID,
		Model:     rt.ModelHint,
	}
}

// toEndpoint applies defaults the way the hub stores a validated request.
func toEndpoint(req api.CreateInferenceRequest, rt api.Runtime) api.InferenceEndpoint {
	return api.InferenceEndpoint{
		ID: fakeEPID, ClusterID: req.ClusterID, Name: req.Name, Runtime: req.Runtime, Model: req.Model,
		GPUs: req.EffectiveGPUs(rt), Replicas: req.EffectiveReplicas(), CPU: req.CPU, Memory: req.Memory,
		ExtraArgs: req.ExtraArgs, Env: req.Env,
	}
}

func TestCatalogAgreesWithValidation(t *testing.T) {
	c := testCatalog(t)
	for _, rt := range c.Runtimes(true) {
		t.Run(rt.ID, func(t *testing.T) {
			// The hint, defaults and default resources are a valid request...
			req := request(rt)
			req.CPU, req.Memory = rt.DefaultCPU, rt.DefaultMemory
			require.NoError(t, req.Validate(c.Runtimes(true)))
			// ...that renders.
			_, err := c.Render(toEndpoint(req, rt))
			require.NoError(t, err)

			// Default GPUs satisfy RequiresGPU, and explicit 0 is refused exactly when required.
			if rt.RequiresGPU {
				require.GreaterOrEqual(t, rt.DefaultGPUs, 1)
			}
			zero := 0
			req.GPUs = &zero
			err = req.Validate(c.Runtimes(true))
			if rt.RequiresGPU {
				require.ErrorContains(t, err, "gpus")
			} else {
				require.NoError(t, err)
				_, err = c.Render(toEndpoint(req, rt))
				require.NoError(t, err)
			}

			// The maximum GPUs and replicas validation allows also render.
			maxGPUs, maxReplicas := api.MaxGPUs, api.MaxReplicas
			req.GPUs, req.Replicas = &maxGPUs, &maxReplicas
			require.NoError(t, req.Validate(c.Runtimes(true)))
			_, err = c.Render(toEndpoint(req, rt))
			require.NoError(t, err)
		})
	}
}

func TestMockRejectedByValidationUnlessEnabled(t *testing.T) {
	c := testCatalog(t)
	rt, _ := c.Lookup(api.RuntimeMock)
	req := request(rt)
	require.ErrorContains(t, req.Validate(c.Runtimes(false)), "runtime")
	require.NoError(t, req.Validate(c.Runtimes(true)))
}

func TestValidationRuntimeIDsAreInCatalog(t *testing.T) {
	c := testCatalog(t)
	for _, id := range []string{api.RuntimeVLLM, api.RuntimeLlamaCPP, api.RuntimeMock} {
		_, ok := c.Lookup(id)
		require.True(t, ok, id)
	}
}

func TestValidLlamaCPPModelsRender(t *testing.T) {
	// Every model that passes validation for llamacpp also renders, and the
	// ones validation refuses would fail to render too.
	c := testCatalog(t)
	rt, _ := c.Lookup(api.RuntimeLlamaCPP)
	for _, model := range []string{
		"Qwen/Qwen2.5-0.5B-Instruct-GGUF:qwen2.5-0.5b-instruct-q4_k_m.gguf",
		"owner/repo:file.GGUF",
		"bartowski/Llama-3.2-1B-Instruct-GGUF:Llama-3.2-1B-Instruct-Q4_K_M.gguf",
		"owner/repo",
		"repo:file.gguf",
		"owner/repo:file.bin",
		"owner/repo:.gguf",
	} {
		req := request(rt)
		req.Model = model
		verr := req.Validate(c.Runtimes(false))
		_, rerr := c.Render(toEndpoint(req, rt))
		require.Equal(t, verr == nil, rerr == nil, "model %q: validate=%v render=%v", model, verr, rerr)
	}
}

func TestImagesPinnedByTagAndDigest(t *testing.T) {
	re := regexp.MustCompile(`^[a-z0-9./-]+:[A-Za-z0-9._-]+@sha256:[0-9a-f]{64}$`)
	for _, img := range []string{VLLMImage, LlamaCPPImage} {
		require.Regexp(t, re, img)
	}
}
