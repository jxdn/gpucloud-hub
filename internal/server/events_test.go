package server

import (
	"context"
	"fmt"
	"io"
	"net/http"
	"testing"

	"github.com/jxdn/gpucloud-api/api"
	"github.com/stretchr/testify/require"

	"github.com/jxdn/gpucloud-hub/internal/store"
)

func TestListEvents(t *testing.T) {
	h := newTestHub(t)
	ctx := context.Background()

	resp := h.get(t, "/api/v1/events")
	require.Equal(t, http.StatusOK, resp.StatusCode)
	body, _ := io.ReadAll(resp.Body)
	require.Equal(t, "[]\n", string(body), "an empty list is [], not null")

	a := h.createCluster(t, "alpha")
	b := h.createCluster(t, "beta")
	_, err := h.st.AddEvent(ctx, api.Event{ClusterID: a.Cluster.ID, EndpointID: "ep-abcdefghij", Type: store.EventEndpointCreated, Message: "x"})
	require.NoError(t, err)

	all := decode[[]api.Event](t, h.get(t, "/api/v1/events"))
	require.Len(t, all, 3)
	require.Equal(t, store.EventEndpointCreated, all[0].Type, "newest first")
	require.Equal(t, b.Cluster.ID, all[1].ClusterID)
	require.Equal(t, a.Cluster.ID, all[2].ClusterID)
	require.Greater(t, all[0].ID, all[1].ID)

	byCluster := decode[[]api.Event](t, h.get(t, "/api/v1/events?clusterId="+a.Cluster.ID))
	require.Len(t, byCluster, 2)
	for _, e := range byCluster {
		require.Equal(t, a.Cluster.ID, e.ClusterID)
	}

	byEndpoint := decode[[]api.Event](t, h.get(t, "/api/v1/events?endpointId=ep-abcdefghij"))
	require.Len(t, byEndpoint, 1)
	both := decode[[]api.Event](t, h.get(t, "/api/v1/events?endpointId=ep-abcdefghij&clusterId="+b.Cluster.ID))
	require.Empty(t, both)

	limited := decode[[]api.Event](t, h.get(t, "/api/v1/events?limit=1"))
	require.Len(t, limited, 1)
	require.Equal(t, all[0].ID, limited[0].ID)
}

func TestListEventsLimits(t *testing.T) {
	h := newTestHub(t)
	ctx := context.Background()
	for i := range store.MaxEventLimit + 1 {
		_, err := h.st.AddEvent(ctx, api.Event{Type: store.EventShellOpened, Message: fmt.Sprint(i)})
		require.NoError(t, err)
	}

	require.Len(t, decode[[]api.Event](t, h.get(t, "/api/v1/events")), store.DefaultEventLimit)
	require.Len(t, decode[[]api.Event](t, h.get(t, "/api/v1/events?limit=")), store.DefaultEventLimit)
	require.Len(t, decode[[]api.Event](t, h.get(t, "/api/v1/events?limit=500")), store.MaxEventLimit)

	for _, v := range []string{"0", "-1", "501", "abc", "1.5", "100000000000000000000"} {
		resp := h.get(t, "/api/v1/events?limit="+v)
		require.Equal(t, http.StatusBadRequest, resp.StatusCode, v)
		e := readAPIError(t, resp)
		require.Equal(t, api.CodeValidation, e.Code, v)
		require.Equal(t, "limit: must be a whole number between 1 and 500", e.Error)
	}
}
