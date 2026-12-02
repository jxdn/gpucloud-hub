package auth

import (
	"slices"
	"testing"

	"github.com/jxdn/gpucloud-api/api"
	"github.com/stretchr/testify/require"

	"github.com/jxdn/gpucloud-hub/internal/store"
)

// The doc 10 §2 table, row by row.
func TestCan(t *testing.T) {
	admin, op, user, viewer := api.RoleAdmin, api.RoleOperator, api.RoleUser, api.RoleViewer
	want := map[Action][]api.Role{
		ActionSelf:          {admin, op, user, viewer},
		ActionCallInference: {admin, op, user, viewer},
		ActionView:          {admin, op, viewer},
		ActionKubectl:       {admin, op, viewer},
		ActionClusterView:   {admin, op},
		ActionDeploy:        {admin, op},
		ActionPods:          {admin, op, user},
		ActionAdmin:         {admin},
	}
	for a, allowed := range want {
		for _, r := range api.Roles {
			require.Equal(t, slices.Contains(allowed, r), Can(r, a), "Can(%s, %s)", r, a)
		}
		for _, r := range []api.Role{"", "root", "Admin", "users"} {
			require.False(t, Can(r, a), "unknown role %q may not %s", r, a)
		}
	}
	require.Len(t, can, len(want), "every action is in the table test")
	for _, r := range api.Roles {
		require.False(t, Can(r, "fly"), "unknown action")
	}
}

func TestSeesAllEvents(t *testing.T) {
	require.True(t, SeesAllEvents(api.RoleAdmin))
	for _, r := range []api.Role{api.RoleOperator, api.RoleUser, api.RoleViewer, "", "root"} {
		require.False(t, SeesAllEvents(r), r)
	}
}

func TestPodRoles(t *testing.T) {
	for _, r := range []api.Role{api.RoleAdmin, api.RoleOperator} {
		require.True(t, MayUseCustomImages(r), r)
	}
	for _, r := range []api.Role{api.RoleUser, api.RoleViewer, "", "root"} {
		require.False(t, MayUseCustomImages(r), r)
	}
	// The store orphans the pods of a user whose role can't own them (spec 13
	// D8); it can't import this package, so check both say the same.
	for _, r := range append(slices.Clone(api.Roles), "", "root") {
		require.Equal(t, !OwnsPods(r), store.OrphansPods(r), "role %q", r)
	}
	require.True(t, store.OrphansPods(api.RoleViewer))
}
