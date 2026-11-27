package auth

import (
	"testing"

	"github.com/jxdn/gpucloud-api/api"
	"github.com/stretchr/testify/require"
)

func TestAtLeast(t *testing.T) {
	admin, op, viewer := api.RoleAdmin, api.RoleOperator, api.RoleViewer
	tests := []struct {
		have, need api.Role
		want       bool
	}{
		{admin, admin, true}, {admin, op, true}, {admin, viewer, true},
		{op, admin, false}, {op, op, true}, {op, viewer, true},
		{viewer, admin, false}, {viewer, op, false}, {viewer, viewer, true},
		{"", viewer, false}, {"root", viewer, false},
		{admin, "", false}, {admin, "root", false}, {"", "", false},
	}
	for _, tt := range tests {
		require.Equal(t, tt.want, AtLeast(tt.have, tt.need), "AtLeast(%q, %q)", tt.have, tt.need)
	}
}

func TestSeesAllEvents(t *testing.T) {
	require.True(t, SeesAllEvents(api.RoleAdmin))
	for _, r := range []api.Role{api.RoleOperator, api.RoleViewer, "", "root"} {
		require.False(t, SeesAllEvents(r), r)
	}
}
