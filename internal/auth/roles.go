package auth

import (
	"slices"

	"github.com/jxdn/gpucloud-api/api"
)

// Action is something a route lets a caller do (doc 10 §2). The roles are
// not a ladder: a user calls models and manages their own account (and,
// with spec 13, their own pods) but sees no infrastructure, so less than a
// viewer. Routes name the action they need; Can is the one place that says
// which roles may do it.
type Action string

// The actions of doc 10 §2.
const (
	// ActionSelf: your own account. GET /auth/me, your API tokens, your
	// password, your token usage, the hub's system status and CA.
	ActionSelf Action = "self"
	// ActionCallInference: call endpoints through /ep/*, and find them:
	// GET /inference returns users the endpoint summary only.
	ActionCallInference Action = "call inference endpoints"
	// ActionView: see the infrastructure. Clusters, inference endpoints in
	// full, events, runtimes.
	ActionView Action = "view clusters and endpoints"
	// ActionKubectl: /k8s/* through the hub, as the role's Kubernetes group
	// (api.KubeGroupForRole).
	ActionKubectl Action = "use kubectl"
	// ActionDeploy: deploy and delete inference endpoints.
	ActionDeploy Action = "deploy inference endpoints"
	// ActionAdmin: clusters, users, every token, the web terminal, every
	// user's usage, every event.
	ActionAdmin Action = "administer the hub"
)

// can lists the roles allowed each action (doc 10 §2 table).
var can = map[Action][]api.Role{
	ActionSelf:          {api.RoleAdmin, api.RoleOperator, api.RoleUser, api.RoleViewer},
	ActionCallInference: {api.RoleAdmin, api.RoleOperator, api.RoleUser, api.RoleViewer},
	ActionView:          {api.RoleAdmin, api.RoleOperator, api.RoleViewer},
	ActionKubectl:       {api.RoleAdmin, api.RoleOperator, api.RoleViewer},
	ActionDeploy:        {api.RoleAdmin, api.RoleOperator},
	ActionAdmin:         {api.RoleAdmin},
}

// Can reports whether a user with role r may do a. Unknown roles and
// actions can do nothing.
func Can(r api.Role, a Action) bool {
	return r.Valid() && slices.Contains(can[a], r)
}

// SeesAllEvents reports whether a role may see every event type and the
// client IP of events (doc 10 §14: admin only; other roles see only cluster
// and endpoint events). Handlers that shape their output by role call this,
// so the rule lives next to the role table, not in handlers.
func SeesAllEvents(r api.Role) bool { return Can(r, ActionAdmin) }
