package auth

import "github.com/jxdn/gpucloud-api/api"

// roleRank orders the roles (doc 10 §2): each role can do everything the
// roles below it can. Unknown roles rank 0 and can do nothing.
func roleRank(r api.Role) int {
	switch r {
	case api.RoleAdmin:
		return 3
	case api.RoleOperator:
		return 2
	case api.RoleViewer:
		return 1
	}
	return 0
}

// AtLeast reports whether a user with role have may do what needs role need.
// An unknown role on either side is never enough.
func AtLeast(have, need api.Role) bool {
	return roleRank(need) > 0 && roleRank(have) >= roleRank(need)
}

// SeesAllEvents reports whether a role may see every event type and the
// client IP of events (doc 10 §14: admin only; other roles see only cluster
// and endpoint events). Handlers that shape their output by role call this,
// so the rule lives next to the role order, not in handlers.
func SeesAllEvents(r api.Role) bool { return AtLeast(r, api.RoleAdmin) }
