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

// Doc 10 §14: below admin, only cluster and endpoint events, and no client
// IPs. The allowlist is in the query, so limit counts only visible events.
func TestListEventsVisibility(t *testing.T) {
	h := newTestHub(t)
	ctx := context.Background()
	c := h.createCluster(t, "alpha") // cluster.created by local:admin from 127.0.0.1
	_, err := h.st.AddEvent(ctx, api.Event{ClusterID: c.Cluster.ID, EndpointID: "ep-abcdefghij", Type: store.EventEndpointCreated, Message: "ep", Actor: "local:admin", IP: "192.0.2.4"})
	require.NoError(t, err)
	hidden := []string{store.EventAuthLoginFailed, store.EventShellOpened, store.EventK8sRequest, "future.thing"}
	for _, typ := range hidden {
		_, err := h.st.AddEvent(ctx, api.Event{ClusterID: c.Cluster.ID, Type: typ, Message: typ, Actor: "local:admin", IP: "198.51.100.9"})
		require.NoError(t, err)
	}

	for _, role := range []api.Role{api.RoleViewer, api.RoleOperator} {
		u := h.addUser(t, string(role), role)
		token := h.newToken(t, u.ID, "cli")
		get := func(path string) []api.Event {
			resp := h.send(t, http.MethodGet, path, "", "Authorization", "Bearer "+token)
			require.Equal(t, http.StatusOK, resp.StatusCode)
			return decode[[]api.Event](t, resp)
		}
		evs := get("/api/v1/events")
		require.Len(t, evs, 2, role)
		require.Equal(t, store.EventEndpointCreated, evs[0].Type)
		require.Equal(t, store.EventClusterCreated, evs[1].Type)
		for _, e := range evs {
			require.Equal(t, "local:admin", e.Actor, "actors stay visible")
			require.Empty(t, e.IP, "IPs are admin-only")
		}
		limited := get("/api/v1/events?limit=1")
		require.Len(t, limited, 1, "the hidden events don't use up the limit")
		require.Equal(t, store.EventEndpointCreated, limited[0].Type)
		require.Len(t, get("/api/v1/events?clusterId="+c.Cluster.ID), 2)
		for _, typ := range hidden {
			require.Empty(t, get("/api/v1/events?type="+typ), "%s: asking by type doesn't reveal it", typ)
		}
		require.Len(t, get("/api/v1/events?type="+store.EventClusterCreated), 1)
	}

	all := decode[[]api.Event](t, h.get(t, "/api/v1/events"))
	require.Len(t, all, 6, "admins see everything")
	var types []string
	for _, e := range all {
		types = append(types, e.Type)
	}
	require.Subset(t, types, hidden)
	require.Equal(t, "198.51.100.9", all[0].IP)
	require.Equal(t, "127.0.0.1", all[5].IP)

	for _, typ := range hidden {
		require.Len(t, decode[[]api.Event](t, h.get(t, "/api/v1/events?type="+typ)), 1, typ)
	}
	byActor := decode[[]api.Event](t, h.get(t, "/api/v1/events?actor=local:admin"))
	require.Len(t, byActor, 6)
}

// Cluster create and delete record the caller as actor, with the client IP.
func TestClusterEventsActorAndIP(t *testing.T) {
	h := newTestHub(t)
	c := h.createCluster(t, "alpha")
	require.Equal(t, http.StatusNoContent, h.do(t, http.MethodDelete, "/api/v1/clusters/"+c.Cluster.ID, "").StatusCode)
	evs, err := h.st.ListEvents(context.Background(), store.EventFilter{ClusterID: c.Cluster.ID})
	require.NoError(t, err)
	require.Len(t, evs, 2)
	for _, e := range evs {
		require.Equal(t, "local:admin", e.Actor, e.Type)
		require.Equal(t, "127.0.0.1", e.IP, e.Type)
	}
}
