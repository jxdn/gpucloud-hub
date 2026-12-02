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
	// ActionClusterView: a cluster's nodes, resources and pods, read from
	// the cluster as the caller (CV-1). Not viewers or users: users must not
	// see other users' pods.
	ActionClusterView Action = "view cluster resources and pods"
	// ActionDeploy: deploy and delete inference endpoints.
	ActionDeploy Action = "deploy inference endpoints"
	// ActionPods: create and manage your own GPU pods (spec 13 §1.1, D2).
	// Admins act on any pod through ActionAdmin. Offers and templates need
	// only ActionSelf (all four roles).
	ActionPods Action = "manage own GPU pods"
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
	ActionClusterView:   {api.RoleAdmin, api.RoleOperator},
	ActionDeploy:        {api.RoleAdmin, api.RoleOperator},
	ActionPods:          {api.RoleAdmin, api.RoleOperator, api.RoleUser},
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

// MayUseCustomImages reports whether a role may create GPU pods from a
// custom image, when the admin switch HUB_PODS_ALLOW_CUSTOM_IMAGES is on
// (spec 13 D3): operators and admins.
func MayUseCustomImages(r api.Role) bool { return Can(r, ActionDeploy) }

// OwnsPods reports whether a user with role r may own GPU pods. A user whose
// role loses it (changed to viewer) has their pods stopped and orphaned, as
// when they are disabled or deleted (spec 13 D8).
func OwnsPods(r api.Role) bool { return Can(r, ActionPods) }
