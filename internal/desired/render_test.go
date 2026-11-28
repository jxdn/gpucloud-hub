package desired

import (
	"strconv"
	"testing"

	"github.com/jxdn/gpucloud-api/api"
	"github.com/stretchr/testify/require"
)

// goldenCases cover every runtime with its defaults and with GPUs, extra args,
// env (including one that overrides a runtime variable), CPU, memory and replicas.
func goldenCases(t *testing.T, c Catalog) map[string]api.InferenceEndpoint {
	t.Helper()
	cases := map[string]api.InferenceEndpoint{}

	cases["vllm"] = fakeEndpoint(t, c, api.RuntimeVLLM)

	e := fakeEndpoint(t, c, api.RuntimeVLLM)
	e.Name, e.GPUs, e.Replicas, e.CPU, e.Memory = "qwen-big", 2, 2, "8", "32Gi"
	e.ExtraArgs = []string{"--max-model-len", "8192", "--tensor-parallel-size", "2"}
	e.Env = map[string]string{"VLLM_LOGGING_LEVEL": "DEBUG", "HF_HUB_OFFLINE": "0"}
	cases["vllm-extra"] = e

	cases["llamacpp"] = fakeEndpoint(t, c, api.RuntimeLlamaCPP)

	e = fakeEndpoint(t, c, api.RuntimeLlamaCPP)
	e.GPUs, e.Memory = 1, "4Gi"
	e.ExtraArgs = []string{"--n-gpu-layers", "99"}
	e.Env = map[string]string{"LLAMA_ARG_THREADS": "4", "LLAMA_CACHE": "/models/custom"}
	cases["llamacpp-gpu-extra"] = e

	cases["mock"] = fakeEndpoint(t, c, api.RuntimeMock)

	e = fakeEndpoint(t, c, api.RuntimeMock)
	e.GPUs, e.Replicas, e.CPU = 1, 3, "100m"
	e.ExtraArgs = []string{"--model-name", "override"}
	e.Env = map[string]string{"B_VAR": "2", "A_VAR": "1"}
	cases["mock-gpu-extra"] = e

	return cases
}

func TestRenderGolden(t *testing.T) {
	c := testCatalog(t)
	for name, ep := range goldenCases(t, c) {
		t.Run(name, func(t *testing.T) {
			objs, err := c.Render(ep)
			require.NoError(t, err)
			checkGolden(t, name+".golden.json", pretty(t, objs))
		})
	}
}

func TestRenderIsDeterministic(t *testing.T) {
	c := testCatalog(t)
	ep := goldenCases(t, c)["vllm-extra"]
	ep.Env = map[string]string{}
	for _, k := range []string{"Z", "Y", "X", "W", "V", "U", "T", "S", "R", "Q"} {
		ep.Env[k] = k + "-value"
	}
	first, err := c.Render(ep)
	require.NoError(t, err)
	for range 20 {
		again, err := c.Render(ep)
		require.NoError(t, err)
		require.Equal(t, pretty(t, first), pretty(t, again))
	}
	env := dig(t, decode(t, first[0]), "spec", "template", "spec", "containers", 0, "env").([]any)
	require.Len(t, env, 10)
	require.Equal(t, "Q", dig(t, env[0], "name"))
	require.Equal(t, "Z", dig(t, env[9], "name"))
}

func TestRenderShape(t *testing.T) {
	c := testCatalog(t)
	for name, ep := range goldenCases(t, c) {
		t.Run(name, func(t *testing.T) {
			objs, err := c.Render(ep)
			require.NoError(t, err)
			require.Len(t, objs, 2)
			dep, svc := decode(t, objs[0]), decode(t, objs[1])

			wantLabels := map[string]any{
				"hub.local/managed":            "true",
				"hub.local/endpoint-id":        ep.ID,
				"hub.local/endpoint-name":      ep.Name,
				"app.kubernetes.io/name":       "inference",
				"app.kubernetes.io/managed-by": "hub",
			}
			wantSelector := map[string]any{"hub.local/endpoint-id": ep.ID}

			// TypeMeta is required by server-side apply (spec 09 §14).
			require.Equal(t, "apps/v1", dep["apiVersion"])
			require.Equal(t, "Deployment", dep["kind"])
			require.Equal(t, "v1", svc["apiVersion"])
			require.Equal(t, "Service", svc["kind"])

			for _, obj := range []map[string]any{dep, svc} {
				require.Equal(t, "inf-"+ep.Name, dig(t, obj, "metadata", "name"))
				require.Equal(t, "hub-workloads", dig(t, obj, "metadata", "namespace"))
				require.Equal(t, wantLabels, dig(t, obj, "metadata", "labels"))
			}
			require.Equal(t, wantLabels, dig(t, dep, "spec", "template", "metadata", "labels"))
			require.Equal(t, wantSelector, dig(t, dep, "spec", "selector", "matchLabels"))
			require.Equal(t, wantSelector, dig(t, svc, "spec", "selector"))
			require.Equal(t, hashOf(t, c, ep), dig(t, dep, "metadata", "annotations", "hub.local/spec-hash"))
			require.EqualValues(t, ep.Replicas, dig(t, dep, "spec", "replicas"))

			ctr := dig(t, dep, "spec", "template", "spec", "containers", 0)
			res := dig(t, ctr, "resources").(map[string]any)
			tol := dig(t, dep, "spec", "template", "spec", "tolerations")
			if ep.GPUs > 0 {
				require.Equal(t, map[string]any{"nvidia.com/gpu": strconv.Itoa(ep.GPUs)}, res["limits"])
				require.Equal(t, strconv.Itoa(ep.GPUs), dig(t, res, "requests", "nvidia.com/gpu"))
				require.Equal(t, []any{map[string]any{"key": "nvidia.com/gpu", "operator": "Exists", "effect": "NoSchedule"}}, tol)
			} else {
				require.NotContains(t, res, "limits")
				require.NotContains(t, res["requests"], "nvidia.com/gpu")
				require.Nil(t, tol)
			}

			require.Equal(t, map[string]any{"name": "http", "port": float64(8000), "targetPort": "http", "protocol": "TCP"},
				dig(t, svc, "spec", "ports", 0))
			require.Equal(t, "ClusterIP", dig(t, svc, "spec", "type"))
		})
	}
}

func TestRenderDefaultsAndOverrides(t *testing.T) {
	c := testCatalog(t)
	ep := fakeEndpoint(t, c, api.RuntimeLlamaCPP)
	objs, err := c.Render(ep)
	require.NoError(t, err)
	ctr := dig(t, decode(t, objs[0]), "spec", "template", "spec", "containers", 0)
	require.Equal(t, map[string]any{"cpu": "1", "memory": "2Gi"}, dig(t, ctr, "resources", "requests"))
	require.Equal(t, LlamaCPPImage, dig(t, ctr, "image"))
	require.Equal(t, float64(8080), dig(t, ctr, "ports", 0, "containerPort"))
	require.Equal(t, []any{map[string]any{"name": "LLAMA_CACHE", "value": "/models"}}, dig(t, ctr, "env"))

	ep.CPU, ep.Memory = "2", "3Gi"
	ep.Env = map[string]string{"LLAMA_CACHE": "/elsewhere"}
	objs, err = c.Render(ep)
	require.NoError(t, err)
	ctr = dig(t, decode(t, objs[0]), "spec", "template", "spec", "containers", 0)
	require.Equal(t, map[string]any{"cpu": "2", "memory": "3Gi"}, dig(t, ctr, "resources", "requests"))
	require.Equal(t, []any{map[string]any{"name": "LLAMA_CACHE", "value": "/elsewhere"}}, dig(t, ctr, "env"))
}

func TestRenderArgs(t *testing.T) {
	c := testCatalog(t)
	tests := []struct {
		runtime string
		want    []any
	}{
		{api.RuntimeVLLM, []any{"Qwen/Qwen2.5-1.5B-Instruct", "--served-model-name", "demo",
			"--host", "0.0.0.0", "--port", "8000", "--extra"}},
		{api.RuntimeLlamaCPP, []any{"--hf-repo", "Qwen/Qwen2.5-0.5B-Instruct-GGUF", "--hf-file", "qwen2.5-0.5b-instruct-q4_k_m.gguf",
			"--alias", "demo", "--host", "0.0.0.0", "--port", "8080", "--ctx-size", "4096", "--extra"}},
		{api.RuntimeMock, []any{"--model-name", "demo", "--port", "8000", "--extra"}},
	}
	for _, tc := range tests {
		t.Run(tc.runtime, func(t *testing.T) {
			ep := fakeEndpoint(t, c, tc.runtime)
			ep.ExtraArgs = []string{"--extra"}
			objs, err := c.Render(ep)
			require.NoError(t, err)
			require.Equal(t, tc.want, dig(t, decode(t, objs[0]), "spec", "template", "spec", "containers", 0, "args"))
		})
	}
}

func TestRenderErrors(t *testing.T) {
	c := testCatalog(t)
	tests := map[string]func(*api.InferenceEndpoint){
		"unknown runtime":     func(e *api.InferenceEndpoint) { e.Runtime = "tgi" },
		"bad llamacpp model":  func(e *api.InferenceEndpoint) { e.Runtime, e.Model = api.RuntimeLlamaCPP, "Qwen/Qwen2.5-1.5B-Instruct" },
		"malformed id":        func(e *api.InferenceEndpoint) { e.ID = "ep-NOPE" },
		"invalid name":        func(e *api.InferenceEndpoint) { e.Name = "Not_A_Label" },
		"empty model":         func(e *api.InferenceEndpoint) { e.Model = "" },
		"vllm model as flag":  func(e *api.InferenceEndpoint) { e.Model = "--enforce-eager" },
		"zero replicas":       func(e *api.InferenceEndpoint) { e.Replicas = 0 },
		"too many replicas":   func(e *api.InferenceEndpoint) { e.Replicas = api.MaxReplicas + 1 },
		"negative gpus":       func(e *api.InferenceEndpoint) { e.GPUs = -1 },
		"too many gpus":       func(e *api.InferenceEndpoint) { e.GPUs = api.MaxGPUs + 1 },
		"no fields at all":    func(e *api.InferenceEndpoint) { *e = api.InferenceEndpoint{} },
		"empty runtime field": func(e *api.InferenceEndpoint) { e.Runtime = "" },
	}
	for name, mutate := range tests {
		t.Run(name, func(t *testing.T) {
			ep := fakeEndpoint(t, c, api.RuntimeVLLM)
			mutate(&ep)
			objs, err := c.Render(ep)
			require.Error(t, err)
			require.Nil(t, objs)
			require.Contains(t, err.Error(), "desired: render endpoint")
		})
	}
}

func hashOf(t *testing.T, c Catalog, ep api.InferenceEndpoint) string {
	t.Helper()
	h, err := c.SpecHash(ep)
	require.NoError(t, err)
	require.Len(t, h, 64)
	return h
}

// withRuntime returns a copy of c with one runtime entry changed.
func withRuntime(c Catalog, id string, change func(*runtimeDef)) Catalog {
	defs := append([]runtimeDef(nil), c.defs...)
	for i := range defs {
		if defs[i].ID == id {
			change(&defs[i])
		}
	}
	return Catalog{defs: defs}
}

func TestSpecHashStable(t *testing.T) {
	c := testCatalog(t)
	base := goldenCases(t, c)["vllm-extra"]
	h := hashOf(t, c, base)

	// Same env built in a different insertion order.
	same := base
	same.Env = map[string]string{}
	same.Env["HF_HUB_OFFLINE"] = "0"
	same.Env["VLLM_LOGGING_LEVEL"] = "DEBUG"
	same.ExtraArgs = append([]string(nil), base.ExtraArgs...)
	require.Equal(t, h, hashOf(t, c, same))

	// Status, display and timestamp fields don't count.
	status := base
	status.Phase, status.Message, status.ReadyReplicas = api.PhaseFailed, "boom", 2
	status.ClusterName, status.URL = "other", "https://elsewhere.example.test"
	status.CreatedAt, status.UpdatedAt = status.CreatedAt.AddDate(0, 0, 1), status.UpdatedAt.AddDate(0, 0, 2)
	require.Equal(t, h, hashOf(t, c, status))

	// nil and empty lists and maps hash the same.
	a, b := fakeEndpoint(t, c, api.RuntimeMock), fakeEndpoint(t, c, api.RuntimeMock)
	b.ExtraArgs, b.Env = []string{}, map[string]string{}
	require.Equal(t, hashOf(t, c, a), hashOf(t, c, b))

	// The hash is of what is rendered: an explicit default equals an empty field.
	b.CPU, b.Memory = "50m", "32Mi"
	require.Equal(t, hashOf(t, c, a), hashOf(t, c, b))

	// A different but equal catalog gives the same hash.
	c2, err := NewCatalog(fakeMockImage)
	require.NoError(t, err)
	require.Equal(t, hashOf(t, c, a), hashOf(t, c2, a))

	// Many keys, many times: map iteration order never leaks into the hash.
	many := base
	many.Env = map[string]string{}
	for i := range 26 {
		many.Env[string(rune('A'+i))] = "v"
	}
	mh := hashOf(t, c, many)
	for range 50 {
		require.Equal(t, mh, hashOf(t, c, many))
	}
}

func TestSpecHashChangesWithSpec(t *testing.T) {
	c := testCatalog(t)
	base := goldenCases(t, c)["vllm-extra"]
	h := hashOf(t, c, base)
	changes := map[string]func(*api.InferenceEndpoint){
		"id":       func(e *api.InferenceEndpoint) { e.ID = "ep-bbbbbbbbbb" },
		"name":     func(e *api.InferenceEndpoint) { e.Name = "other" },
		"runtime":  func(e *api.InferenceEndpoint) { e.Runtime = api.RuntimeMock },
		"model":    func(e *api.InferenceEndpoint) { e.Model = "Qwen/Qwen2.5-7B-Instruct" },
		"gpus":     func(e *api.InferenceEndpoint) { e.GPUs = 4 },
		"replicas": func(e *api.InferenceEndpoint) { e.Replicas = 1 },
		"cpu":      func(e *api.InferenceEndpoint) { e.CPU = "" },
		"memory":   func(e *api.InferenceEndpoint) { e.Memory = "64Gi" },
		"extra arg value": func(e *api.InferenceEndpoint) {
			e.ExtraArgs = []string{"--max-model-len", "4096", "--tensor-parallel-size", "2"}
		},
		"extra arg order": func(e *api.InferenceEndpoint) {
			e.ExtraArgs = []string{"--tensor-parallel-size", "2", "--max-model-len", "8192"}
		},
		"extra args gone": func(e *api.InferenceEndpoint) { e.ExtraArgs = nil },
		"env value": func(e *api.InferenceEndpoint) {
			e.Env = map[string]string{"VLLM_LOGGING_LEVEL": "INFO", "HF_HUB_OFFLINE": "0"}
		},
		"env key": func(e *api.InferenceEndpoint) {
			e.Env = map[string]string{"VLLM_LOGGING_LEVEL": "DEBUG", "HF_HUB_OFFLINE2": "0"}
		},
		"env added": func(e *api.InferenceEndpoint) {
			e.Env = map[string]string{"VLLM_LOGGING_LEVEL": "DEBUG", "HF_HUB_OFFLINE": "0", "X": ""}
		},
		// Moving text between fields must not collide.
		"cpu into memory": func(e *api.InferenceEndpoint) { e.CPU, e.Memory = "", "8"+e.Memory },
	}
	seen := map[string]string{h: "base"}
	for name, mutate := range changes {
		ep := base
		mutate(&ep)
		got := hashOf(t, c, ep)
		require.NotEqual(t, h, got, name)
		require.NotContains(t, seen, got, "%s collides with %s", name, seen[got])
		seen[got] = name

		// The annotation is the hash.
		objs, err := c.Render(ep)
		require.NoError(t, err, name)
		require.Equal(t, got, dig(t, decode(t, objs[0]), "metadata", "annotations", "hub.local/spec-hash"), name)
	}
}

func TestSpecHashChangesWithCatalog(t *testing.T) {
	c := testCatalog(t)
	vllm := goldenCases(t, c)["vllm"]
	mock := fakeEndpoint(t, c, api.RuntimeMock)
	llama := fakeEndpoint(t, c, api.RuntimeLlamaCPP)

	tests := map[string]struct {
		cat Catalog
		ep  api.InferenceEndpoint
	}{
		"vllm image pin": {withRuntime(c, api.RuntimeVLLM, func(d *runtimeDef) {
			d.Image = "vllm/vllm-openai:v0.32.0"
		}), vllm},
		"vllm default cpu": {withRuntime(c, api.RuntimeVLLM, func(d *runtimeDef) { d.DefaultCPU = "6" }), vllm},
		"vllm volume size": {withRuntime(c, api.RuntimeVLLM, func(d *runtimeDef) {
			d.volumes = append([]runtimeVolume(nil), d.volumes...)
			d.volumes[0].sizeLimit = "16Gi"
		}), vllm},
		"llamacpp runtime env": {withRuntime(c, api.RuntimeLlamaCPP, func(d *runtimeDef) {
			d.env = map[string]string{"LLAMA_CACHE": "/cache"}
		}), llama},
		"mock image (HUB_MOCK_IMAGE)": {func() Catalog {
			c2, err := NewCatalog("hub-mockllm:v0.0.1-test")
			require.NoError(t, err)
			return c2
		}(), mock},
	}
	for name, tc := range tests {
		t.Run(name, func(t *testing.T) {
			require.NotEqual(t, hashOf(t, c, tc.ep), hashOf(t, tc.cat, tc.ep))
		})
	}
	// An unrelated runtime's change leaves the hash alone.
	other := withRuntime(c, api.RuntimeVLLM, func(d *runtimeDef) { d.Image = "vllm/vllm-openai:v0.32.0" })
	require.Equal(t, hashOf(t, c, mock), hashOf(t, other, mock))
}

func TestSpecHashErrors(t *testing.T) {
	c := testCatalog(t)
	ep := fakeEndpoint(t, c, api.RuntimeVLLM)
	ep.Runtime = "tgi"
	_, err := c.SpecHash(ep)
	require.ErrorContains(t, err, "unknown runtime")
}
