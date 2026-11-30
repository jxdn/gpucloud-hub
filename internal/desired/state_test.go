package desired

import (
	"encoding/json"
	"testing"

	"github.com/jxdn/gpucloud-api/api"
	"github.com/stretchr/testify/require"
)

func liveEndpoint(t *testing.T, c Catalog, id, name, runtime string) Endpoint {
	t.Helper()
	ep := fakeEndpoint(t, c, runtime)
	ep.ID, ep.Name = id, name
	return Endpoint{InferenceEndpoint: ep}
}

func kindName(t *testing.T, raw json.RawMessage) string {
	t.Helper()
	m := decode(t, raw)
	return m["kind"].(string) + "/" + dig(t, m, "metadata", "name").(string)
}

func TestStateExcludesDeletingAndSorts(t *testing.T) {
	c := testCatalog(t)
	gone := liveEndpoint(t, c, "ep-cccccccccc", "aaa-gone", api.RuntimeMock)
	gone.Deleting = true
	gone.Phase = api.PhaseDeleting
	eps := []Endpoint{
		liveEndpoint(t, c, "ep-bbbbbbbbbb", "zeta", api.RuntimeMock),
		gone,
		liveEndpoint(t, c, "ep-aaaaaaaaaa", "alpha", api.RuntimeLlamaCPP),
	}

	st, err := c.State(42, eps, Pods{})
	require.NoError(t, err)
	require.Equal(t, int64(42), st.Revision)
	require.Equal(t, "hub-workloads", st.Namespace)

	var got []string
	for _, o := range st.Objects {
		got = append(got, kindName(t, o))
	}
	require.Equal(t, []string{"Deployment/inf-alpha", "Deployment/inf-zeta", "Service/inf-alpha", "Service/inf-zeta"}, got)

	// The objects are exactly what Render produces.
	want, err := c.Render(eps[2].InferenceEndpoint)
	require.NoError(t, err)
	require.JSONEq(t, string(want[0]), string(st.Objects[0]))
	require.JSONEq(t, string(want[1]), string(st.Objects[2]))
}

func TestStateEmpty(t *testing.T) {
	c := testCatalog(t)
	gone := liveEndpoint(t, c, fakeEPID, "demo", api.RuntimeMock)
	gone.Deleting = true
	for _, eps := range [][]Endpoint{nil, {gone}} {
		st, err := c.State(7, eps, Pods{})
		require.NoError(t, err)
		b, err := json.Marshal(st)
		require.NoError(t, err)
		require.JSONEq(t, `{"revision":7,"namespace":"hub-workloads","objects":[],"namespaces":["hub-workloads"]}`, string(b))
	}
}

func TestStateCarriesRevisionUnchangedForSameEndpoints(t *testing.T) {
	c := testCatalog(t)
	eps := []Endpoint{liveEndpoint(t, c, fakeEPID, "demo", api.RuntimeVLLM)}
	a, err := c.State(1, eps, Pods{})
	require.NoError(t, err)
	b, err := c.State(2, eps, Pods{})
	require.NoError(t, err)
	require.Equal(t, int64(1), a.Revision)
	require.Equal(t, int64(2), b.Revision)
	require.Equal(t, a.Objects, b.Objects)
}

func TestStateErrors(t *testing.T) {
	c := testCatalog(t)

	other := liveEndpoint(t, c, "ep-bbbbbbbbbb", "two", api.RuntimeMock)
	other.ClusterID = "c-bbbbbbbbbb"
	_, err := c.State(1, []Endpoint{liveEndpoint(t, c, fakeEPID, "one", api.RuntimeMock), other}, Pods{})
	require.ErrorContains(t, err, "clusters")

	_, err = c.State(1, []Endpoint{
		liveEndpoint(t, c, "ep-aaaaaaaaaa", "same", api.RuntimeMock),
		liveEndpoint(t, c, "ep-bbbbbbbbbb", "same", api.RuntimeMock),
	}, Pods{})
	require.ErrorContains(t, err, "inf-same")

	// A deleting endpoint may share its name with a live one: only the live one renders.
	old := liveEndpoint(t, c, "ep-aaaaaaaaaa", "same", api.RuntimeMock)
	old.Deleting = true
	st, err := c.State(1, []Endpoint{old, liveEndpoint(t, c, "ep-bbbbbbbbbb", "same", api.RuntimeMock)}, Pods{})
	require.NoError(t, err)
	require.Len(t, st.Objects, 2)
	require.Equal(t, "ep-bbbbbbbbbb", dig(t, decode(t, st.Objects[0]), "metadata", "labels", "hub.local/endpoint-id"))

	// One broken endpoint fails the whole state instead of being pruned.
	bad := liveEndpoint(t, c, "ep-bbbbbbbbbb", "bad", api.RuntimeMock)
	bad.Runtime = "tgi"
	_, err = c.State(1, []Endpoint{liveEndpoint(t, c, fakeEPID, "good", api.RuntimeMock), bad}, Pods{})
	require.ErrorContains(t, err, "unknown runtime")

	// A broken endpoint that is being deleted doesn't matter.
	bad.Deleting = true
	_, err = c.State(1, []Endpoint{liveEndpoint(t, c, fakeEPID, "good", api.RuntimeMock), bad}, Pods{})
	require.NoError(t, err)
}
