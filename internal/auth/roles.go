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
