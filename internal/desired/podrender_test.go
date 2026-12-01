package desired

import (
	"bytes"
	"encoding/json"
	"strings"
	"testing"
	"time"

	"github.com/jxdn/gpucloud-api/api"
	"github.com/stretchr/testify/require"
)

const (
	fakeAlice = "u-aaaaaaaaaa"
	fakeBob   = "u-bbbbbbbbbb"
)

// fakePod is a live 1-GPU pytorch pod of alice, with status fields that
// rendering must ignore.
func fakePod(id, owner, username, template string) Pod {
	ts := time.Date(2026, 11, 30, 9, 0, 0, 0, time.UTC)
	return Pod{
		Pod: api.Pod{
			ID: id, OwnerID: owner, OwnerName: username, ClusterID: fakeClusterID, ClusterName: "dev",
			Name: "box", Template: template, Image: PyTorchImage, Model: api.GPUModelH100,
			GPUProduct: "NVIDIA-H100-80GB-HBM3", GPUs: 1, DiskGiB: 50, CPU: "7200m", Memory: "58982Mi",
			Command: []string{"sleep", "infinity"}, Desired: api.PodDesiredRunning, Phase: api.PodRunning,
			Node: "gpu-1", GPUSeconds: 99, CreatedAt: ts, UpdatedAt: ts,
		},
		OwnerProvider: "local", UID: "uid-1", StorageClass: "local-path",
	}
}

func jupyterPod() Pod {
	p := fakePod("pod-aaaaaaaaaa", fakeAlice, "alice", TemplateJupyterPyTorch)
	p.Image, p.Command = JupyterPyTorchImage, nil
	p.Args = []string{"start-notebook.py", "--ServerApp.root_dir=/workspace"}
	p.Ports = []api.PodPort{{Port: 8888, Name: "jupyter"}}
	p.Env = map[string]string{"JUPYTER_TOKEN": "user-value", "B": "2", "A": "1"}
	p.JupyterToken = "0123456789abcdef0123456789abcdef"
	p.GPUs, p.CPU, p.Memory = 2, "14400m", "117964Mi"
	return p
}

func podGoldenCases(t *testing.T, c Catalog) map[string]struct {
	eps  []Endpoint
	pods Pods
} {
	t.Helper()
	type tc = struct {
		eps  []Endpoint
		pods Pods
	}
	cases := map[string]tc{}
	defaults := api.ClusterPodSettings{MaxDiskGiB: api.DefaultPodMaxDiskGiB}

	cases["pods-jupyter"] = tc{pods: Pods{Pods: []Pod{jupyterPod()}, Settings: defaults}} // browser links on
	cases["pods-jupyter-links-off"] = tc{pods: Pods{Pods: []Pod{jupyterPod()}, Settings: defaults}}
	// Pod tools on (spec 13 §10.4): with links too for Jupyter.
	cases["pods-tools-jupyter"] = tc{pods: Pods{Pods: []Pod{jupyterPod()}, Settings: defaults}}
	mock := fakePod("pod-ffffffffff", fakeAlice, "alice", TemplateMock)
	mock.Image, mock.Ports = PodMockImage, []api.PodPort{{Port: 8080, Name: "hub-ssh"}} // the user port has the name: ours goes unnamed
	cases["pods-tools-mock"] = tc{pods: Pods{Pods: []Pod{mock}, Settings: defaults}}

	stopped := fakePod("pod-bbbbbbbbbb", fakeAlice, "alice", TemplatePyTorch)
	stopped.Desired, stopped.Phase = api.PodDesiredStopped, api.PodStopped
	cases["pods-pytorch-stopped"] = tc{pods: Pods{Pods: []Pod{stopped}, Settings: defaults}}

	bobs := fakePod("pod-cccccccccc", fakeBob, "bob", TemplateCUDABase)
	bobs.Image, bobs.StorageClass = CUDABaseImage, "ceph"
	cases["pods-two-users"] = tc{pods: Pods{Pods: []Pod{bobs, fakePod("pod-bbbbbbbbbb", fakeAlice, "alice", TemplatePyTorch)}, Settings: defaults}}

	cases["pods-settings"] = tc{pods: Pods{Pods: []Pod{jupyterPod()}, Settings: api.ClusterPodSettings{
		MaxDiskGiB: 500, RuntimeClassName: "nvidia", PodEgressAllowCIDRs: []string{"10.20.0.0/16", "192.168.5.10/32"},
		HTTPProxy: "http://proxy.campus.example:3128", HTTPSProxy: "http://proxy.campus.example:3128", NoProxy: ".svc,.cluster.local",
	}}}

	gone := fakePod("pod-dddddddddd", fakeBob, "bob", TemplatePyTorch)
	gone.Deleting, gone.Phase = true, api.PodDeleting
	cases["pods-destroyed"] = tc{pods: Pods{
		Pods: []Pod{gone, fakePod("pod-bbbbbbbbbb", fakeAlice, "alice", TemplatePyTorch)}, Settings: defaults,
		DeletePVCs:       []api.ObjectRef{{Namespace: "hub-" + fakeBob, Name: "pod-dddddddddd-data"}, {Namespace: "hub-" + fakeAlice, Name: "pod-eeeeeeeeee-data"}},
		DeleteNamespaces: []string{"hub-" + fakeBob},
		RestartPods:      []api.RestartRef{{Namespace: "hub-" + fakeAlice, PodID: "pod-bbbbbbbbbb", UID: "uid-1"}},
	}}

	orphan := fakePod("pod-bbbbbbbbbb", fakeAlice, "alice", TemplatePyTorch)
	orphan.Orphaned, orphan.Desired = true, api.PodDesiredStopped
	cases["pods-orphaned"] = tc{pods: Pods{Pods: []Pod{orphan}, Settings: defaults}}

	cases["pods-with-endpoints"] = tc{
		eps: []Endpoint{
			liveEndpoint(t, c, "ep-aaaaaaaaaa", "alpha", api.RuntimeLlamaCPP),
			liveEndpoint(t, c, "ep-bbbbbbbbbb", "zeta", api.RuntimeMock),
		},
		pods: Pods{Pods: []Pod{fakePod("pod-bbbbbbbbbb", fakeAlice, "alice", TemplatePyTorch)}, Settings: defaults},
	}
	return cases
}

func prettyState(t *testing.T, st api.DesiredState) []byte {
	t.Helper()
	raw, err := json.Marshal(st)
	require.NoError(t, err)
	var b bytes.Buffer
	require.NoError(t, json.Indent(&b, raw, "", "  "))
	b.WriteByte('\n')
	return b.Bytes()
}

func TestPodStateGolden(t *testing.T) {
	c := testCatalog(t)
	for name, tc := range podGoldenCases(t, c) {
		t.Run(name, func(t *testing.T) {
			c := c
			if name == "pods-jupyter" || name == "pods-tools-jupyter" {
				c = c.WithPodLinks("https://hub.example.test:8444")
			}
			if strings.HasPrefix(name, "pods-tools-") {
				c = c.WithPodTools("gpucloud-podtools:v0.1.0@sha256:" + strings.Repeat("ab", 32))
			}
			st, err := c.State(5, tc.eps, tc.pods)
			require.NoError(t, err)
			checkGolden(t, name+".golden.json", prettyState(t, st))
		})
	}
}

func objectKeys(t *testing.T, st api.DesiredState) []string {
	t.Helper()
	var out []string
	for _, o := range st.Objects {
		m := decode(t, o)
		ns, _ := dig(t, m, "metadata", "namespace").(string)
		out = append(out, m["kind"].(string)+" "+ns+"/"+dig(t, m, "metadata", "name").(string))
	}
	return out
}

func TestPodStateShape(t *testing.T) {
	c := testCatalog(t)
	cases := podGoldenCases(t, c)
	nsA, nsB := "hub-"+fakeAlice, "hub-"+fakeBob

	st, err := c.State(5, nil, cases["pods-jupyter"].pods)
	require.NoError(t, err)
	require.Equal(t, []string{"hub-workloads", nsA}, st.Namespaces)
	require.Equal(t, []string{
		"Namespace /" + nsA,
		"NetworkPolicy " + nsA + "/hub-pods-default",
		"PersistentVolumeClaim " + nsA + "/pod-aaaaaaaaaa-data",
		"RoleBinding " + nsA + "/hub-pod-user",
		"Service " + nsA + "/pod-aaaaaaaaaa",
		"StatefulSet " + nsA + "/pod-aaaaaaaaaa",
	}, objectKeys(t, st))
	sts := decode(t, st.Objects[5])
	spec := dig(t, sts, "spec", "template", "spec")
	require.EqualValues(t, 1, dig(t, sts, "spec", "replicas"))
	require.EqualValues(t, 100, dig(t, spec, "securityContext", "fsGroup"))
	env := dig(t, spec, "containers", 0, "env").([]any)
	require.Equal(t, map[string]any{"name": "JUPYTER_TOKEN", "value": "0123456789abcdef0123456789abcdef"}, env[2],
		"the hub's token wins over a user value")
	require.Equal(t, "58982Mi", dig(t, spec, "volumes", 1, "emptyDir", "sizeLimit"), "half of 117964Mi")
	require.Equal(t, "50Gi", dig(t, spec, "containers", 0, "resources", "limits", "ephemeral-storage"))
	require.Nil(t, dig(t, spec, "containers", 0, "resources", "limits", "cpu"), "no CPU limit")
	require.Nil(t, dig(t, spec, "runtimeClassName"))
	require.NotEmpty(t, dig(t, sts, "metadata", "annotations", AnnotationSpecHash))

	// Stopped: replicas 0, no Service, no fsGroup for pytorch.
	st, err = c.State(5, nil, cases["pods-pytorch-stopped"].pods)
	require.NoError(t, err)
	require.NotContains(t, objectKeys(t, st), "Service "+nsA+"/pod-bbbbbbbbbb")
	sts = decode(t, st.Objects[len(st.Objects)-1])
	require.EqualValues(t, 0, dig(t, sts, "spec", "replicas"))
	require.Nil(t, dig(t, sts, "spec", "template", "spec", "securityContext"))

	// Two users: two namespaces, each with its RoleBinding for its owner.
	st, err = c.State(5, nil, cases["pods-two-users"].pods)
	require.NoError(t, err)
	require.Equal(t, []string{"hub-workloads", nsA, nsB}, st.Namespaces)
	keys := objectKeys(t, st)
	require.Contains(t, keys, "RoleBinding "+nsB+"/hub-pod-user")
	for _, o := range st.Objects {
		m := decode(t, o)
		if m["kind"] == "RoleBinding" && dig(t, m, "metadata", "namespace") == nsB {
			require.Equal(t, "hub:local:bob", dig(t, m, "subjects", 0, "name"))
		}
	}

	// Settings: runtime class, proxies in both cases, the extra egress rule.
	st, err = c.State(5, nil, cases["pods-settings"].pods)
	require.NoError(t, err)
	for _, o := range st.Objects {
		m := decode(t, o)
		switch m["kind"] {
		case "StatefulSet":
			spec := dig(t, m, "spec", "template", "spec")
			require.Equal(t, "nvidia", dig(t, spec, "runtimeClassName"))
			var names []string
			for _, e := range dig(t, spec, "containers", 0, "env").([]any) {
				names = append(names, e.(map[string]any)["name"].(string))
			}
			require.Subset(t, names, []string{"HTTP_PROXY", "http_proxy", "HTTPS_PROXY", "https_proxy", "NO_PROXY", "no_proxy"})
		case "NetworkPolicy":
			require.Len(t, dig(t, m, "spec", "egress").([]any), 3)
			require.Equal(t, "192.168.5.10/32", dig(t, m, "spec", "egress", 2, "to", 1, "ipBlock", "cidr"))
		}
	}

	// Destroyed: its objects are gone, its namespace too; tombstones sorted.
	st, err = c.State(5, nil, cases["pods-destroyed"].pods)
	require.NoError(t, err)
	require.Equal(t, []string{"hub-workloads", nsA}, st.Namespaces)
	for _, k := range objectKeys(t, st) {
		require.NotContains(t, k, "pod-dddddddddd")
		require.NotContains(t, k, nsB)
	}
	require.Equal(t, nsA, st.DeletePVCs[0].Namespace, "sorted")
	require.Equal(t, []string{nsB}, st.DeleteNamespaces)
	require.Len(t, st.RestartPods, 1)

	// Orphaned: no RoleBinding.
	st, err = c.State(5, nil, cases["pods-orphaned"].pods)
	require.NoError(t, err)
	require.NotContains(t, objectKeys(t, st), "RoleBinding "+nsA+"/hub-pod-user")
	require.Contains(t, objectKeys(t, st), "NetworkPolicy "+nsA+"/hub-pods-default")

	// With endpoints: the endpoint objects are byte for byte what Render gives.
	tc := cases["pods-with-endpoints"]
	st, err = c.State(5, tc.eps, tc.pods)
	require.NoError(t, err)
	want, err := c.Render(tc.eps[0].InferenceEndpoint)
	require.NoError(t, err)
	require.Equal(t, string(want[0]), string(st.Objects[0]), "Deployment inf-alpha first")
	onlyEPs, err := c.State(5, tc.eps, Pods{})
	require.NoError(t, err)
	var epObjs []string
	for _, o := range st.Objects {
		if k := decode(t, o)["kind"]; k == "Deployment" || dig(t, decode(t, o), "metadata", "namespace") == Namespace {
			epObjs = append(epObjs, string(o))
		}
	}
	var wantObjs []string
	for _, o := range onlyEPs.Objects {
		wantObjs = append(wantObjs, string(o))
	}
	require.Equal(t, wantObjs, epObjs)
}

func TestPodStateErrors(t *testing.T) {
	c := testCatalog(t)
	defaults := api.ClusterPodSettings{}
	bad := fakePod("pod-bbbbbbbbbb", fakeAlice, "alice", "nope")
	_, err := c.State(1, nil, Pods{Pods: []Pod{bad}, Settings: defaults})
	require.ErrorContains(t, err, `unknown template "nope"`)

	bad = fakePod("pod-bbbbbbbbbb", fakeAlice, "alice", TemplatePyTorch)
	bad.Memory = "64G"
	_, err = c.State(1, nil, Pods{Pods: []Pod{bad}})
	require.ErrorContains(t, err, "memory")

	bad = fakePod("bad", fakeAlice, "alice", TemplatePyTorch)
	bad.GPUs = 9
	_, err = c.State(1, nil, Pods{Pods: []Pod{bad}})
	require.ErrorContains(t, err, "malformed pod ID")
	require.ErrorContains(t, err, "gpus 9")

	p := fakePod("pod-bbbbbbbbbb", fakeAlice, "alice", TemplatePyTorch)
	_, err = c.State(1, nil, Pods{Pods: []Pod{p, p}})
	require.ErrorContains(t, err, "twice")

	other := p
	other.ClusterID = "c-zzzzzzzzzz"
	_, err = c.State(1, []Endpoint{liveEndpoint(t, c, fakeEPID, "one", api.RuntimeMock)}, Pods{Pods: []Pod{other}})
	require.ErrorContains(t, err, "clusters")

	// A deleting pod is skipped, even a malformed one.
	bad.Deleting = true
	_, err = c.State(1, nil, Pods{Pods: []Pod{bad}})
	require.NoError(t, err)

	// RenderPod gives PVC, StatefulSet, then Service.
	objs, err := c.RenderPod(jupyterPod(), defaults)
	require.NoError(t, err)
	require.Len(t, objs, 3)
	require.Equal(t, "PersistentVolumeClaim", decode(t, objs[0])["kind"])
}

func TestPodTemplates(t *testing.T) {
	c := testCatalog(t)
	ids := func(ts []api.PodTemplate) []string {
		var out []string
		for _, tpl := range ts {
			out = append(out, tpl.ID)
		}
		return out
	}
	require.Equal(t, []string{"cuda-base", "pytorch", "jupyter-pytorch", "vllm"}, ids(c.PodTemplates(false, false)))
	require.Equal(t, []string{"cuda-base", "pytorch", "jupyter-pytorch", "vllm", "mock", "custom"}, ids(c.PodTemplates(true, true)))
	mock, ok := c.PodTemplate(TemplateMock)
	require.True(t, ok, "hidden templates still look up")
	require.Equal(t, PodMockImage, mock.Image, "pods use busybox, not the endpoint mock image")
	require.NotEqual(t, fakeMockImage, mock.Image)
	require.Equal(t, []string{"sleep", "infinity"}, mock.Command, "busybox has no long-running default command")
	require.Empty(t, mock.Ports, "nothing listens: no httpd needed")
	require.True(t, api.ValidImageRef(PodMockImage))
	require.Contains(t, PodMockImage, "@sha256:", "pinned by digest")
	for _, tpl := range c.PodTemplates(false, true) {
		if tpl.Custom {
			require.Empty(t, tpl.Image)
			continue
		}
		require.True(t, api.ValidImageRef(tpl.Image), tpl.ID)
		require.Contains(t, tpl.Image, "@sha256:", "%s is pinned by digest", tpl.ID)
		require.True(t, tpl.MinCUDA.AtLeast(api.CUDAVersion{Major: 12, Minor: 8}), "%s supports CUDA 12.8", tpl.ID)
		require.GreaterOrEqual(t, tpl.DefaultDiskGiB, tpl.MinDiskGiB)
		require.GreaterOrEqual(t, tpl.MinDiskGiB, api.MinPodDiskGiB)
	}
}
