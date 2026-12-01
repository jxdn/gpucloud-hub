package server

import (
	"context"
	"crypto/rand"
	"encoding/hex"
	"errors"
	"fmt"
	"net/http"

	"github.com/go-chi/chi/v5"
	"github.com/jxdn/gpucloud-api/api"
	"github.com/jxdn/gpucloud-api/ids"

	"github.com/jxdn/gpucloud-hub/internal/auth"
	"github.com/jxdn/gpucloud-hub/internal/desired"
	"github.com/jxdn/gpucloud-hub/internal/pods"
	"github.com/jxdn/gpucloud-hub/internal/store"
)

// GPU pods API (spec 13 §5.5). Who may do what is decided in middleware:
// requireAction on each route, podOwnerOrAdmin for /pods/{id}, podListScope
// for ?all=true and podImagePolicy for custom images. Handlers never check roles.

type podCtxKey struct{}

// podAccess is the pod a /pods/{id} request is about, loaded by podOwnerOrAdmin.
type podAccess struct {
	pod store.Pod
	// adminAccess: the caller is an admin who doesn't own the pod; exec,
	// logs and port-forward record pod.admin_access (spec 13 D7).
	adminAccess bool
}

func podFrom(ctx context.Context) podAccess {
	a, _ := ctx.Value(podCtxKey{}).(podAccess)
	return a
}

type customImagesKey struct{}

// mayUseCustomImages reports what podImagePolicy decided for this request.
func mayUseCustomImages(ctx context.Context) bool {
	ok, _ := ctx.Value(customImagesKey{}).(bool)
	return ok
}

// podImagePolicy records whether the caller may use custom images (spec 13
// D3): operators and admins, when HUB_PODS_ALLOW_CUSTOM_IMAGES is on.
func (s *Server) podImagePolicy(next http.Handler) http.Handler {
	return http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		p := auth.PrincipalFrom(r.Context())
		ok := p != nil && s.cfg.PodsAllowCustomImages && auth.MayUseCustomImages(p.Role)
		next.ServeHTTP(w, r.WithContext(context.WithValue(r.Context(), customImagesKey{}, ok)))
	})
}

// podOwnerOrAdmin loads the pod of /pods/{id}. A caller who is neither its
// owner nor an admin gets the same 404 as for a pod that doesn't exist, so
// pod IDs can't be probed (spec 13 §5.5).
func (s *Server) podOwnerOrAdmin(next http.Handler) http.Handler {
	return http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		p := auth.PrincipalFrom(r.Context())
		if p == nil {
			writeError(w, http.StatusUnauthorized, api.CodeUnauthenticated, "authentication required")
			return
		}
		id := chi.URLParam(r, "id")
		pod, err := s.store.GetPod(r.Context(), id)
		owner := err == nil && pod.OwnerID == p.UserID
		admin := auth.Can(p.Role, auth.ActionAdmin)
		switch {
		case errors.Is(err, store.ErrNotFound), err == nil && !owner && !admin:
			writeError(w, http.StatusNotFound, api.CodeNotFound, fmt.Sprintf("pod %q not found", id))
		case err != nil:
			s.internalError(w, r, err)
		default:
			ctx := context.WithValue(r.Context(), podCtxKey{}, podAccess{pod: pod, adminAccess: !owner})
			next.ServeHTTP(w, r.WithContext(ctx))
		}
	})
}

type allPodsKey struct{}

// podListScope lets GET /pods?all=true through for admins only; below admin
// it is 403. Without all=true everyone lists their own pods.
func (s *Server) podListScope(next http.Handler) http.Handler {
	return http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		p := auth.PrincipalFrom(r.Context())
		if p == nil {
			writeError(w, http.StatusUnauthorized, api.CodeUnauthenticated, "authentication required")
			return
		}
		all := false
		switch v := r.URL.Query().Get("all"); v {
		case "", "false":
		case "true":
			if !auth.Can(p.Role, auth.ActionAdmin) {
				writeError(w, http.StatusForbidden, api.CodeForbidden, "only admins can list every user's pods")
				return
			}
			all = true
		default:
			writeError(w, http.StatusBadRequest, api.CodeValidation, `all: must be "true" or "false"`)
			return
		}
		next.ServeHTTP(w, r.WithContext(context.WithValue(r.Context(), allPodsKey{}, all)))
	})
}

// listPodTemplates handles GET /api/v1/pods/templates.
func (s *Server) listPodTemplates(w http.ResponseWriter, r *http.Request) {
	writeJSON(w, http.StatusOK, s.catalog.PodTemplates(s.cfg.EnableMockRuntime, mayUseCustomImages(r.Context())))
}

// podClusters reads every cluster with its pod inventory and settings, for
// offers. Inventories are read whatever the cluster status; Offers skips
// disconnected clusters.
func (s *Server) podClusters(ctx context.Context) ([]pods.Cluster, []pods.Waiting, error) {
	var (
		out     []pods.Cluster
		waiting []pods.Waiting
	)
	err := s.store.InTx(ctx, func(tx *store.Tx) error {
		cs, err := tx.ListClusters(ctx)
		if err != nil {
			return err
		}
		for _, c := range cs {
			pc, err := podCluster(ctx, tx, c)
			if err != nil {
				return err
			}
			out = append(out, pc)
		}
		all, err := tx.ListPods(ctx, store.PodFilter{})
		if err != nil {
			return err
		}
		for _, p := range all {
			if !p.Deleting && p.Desired == api.PodDesiredRunning && p.ScheduledAt == nil {
				waiting = append(waiting, pods.Waiting{ClusterID: p.ClusterID, GPUProduct: p.GPUProduct, GPUs: p.GPUs})
			}
		}
		return nil
	})
	return out, waiting, err
}

func podCluster(ctx context.Context, tx *store.Tx, c store.Cluster) (pods.Cluster, error) {
	inv, err := tx.GetPodInventory(ctx, c.ID)
	if err != nil {
		return pods.Cluster{}, err
	}
	settings, err := tx.GetPodSettings(ctx, c.ID)
	if err != nil {
		return pods.Cluster{}, err
	}
	return pods.Cluster{
		ID: c.ID, Name: c.Name, Connected: c.Status == api.ClusterConnected,
		PodsSupported: inv.PodsSupported, Nodes: inv.Nodes, StorageClasses: inv.StorageClasses, Settings: settings,
	}, nil
}

// listPodOffers handles GET /api/v1/pods/offers (spec 13 §5.3).
func (s *Server) listPodOffers(w http.ResponseWriter, r *http.Request) {
	q, err := api.ParseOfferQuery(r.URL.Query())
	if err != nil {
		writeError(w, http.StatusBadRequest, api.CodeValidation, err.Error())
		return
	}
	cs, waiting, err := s.podClusters(r.Context())
	if err != nil {
		s.internalError(w, r, err)
		return
	}
	offers := pods.Offers(cs, waiting, q)
	s.offerPrices(r.Context(), offers)
	writeJSON(w, http.StatusOK, offers)
}

// newJupyterToken returns 16 random bytes as 32 lowercase hex characters.
func newJupyterToken() string {
	b := make([]byte, 16)
	_, _ = rand.Read(b) // never fails (Go 1.24+)
	return hex.EncodeToString(b)
}

// createPod handles POST /api/v1/pods (spec 13 §5.5): validation against the
// template, then the cluster checks against its last inventory, then the
// pod is stored in phase Pending and the cluster's desired revision bumped.
// A disconnected cluster is fine: the pod waits for it.
func (s *Server) createPod(w http.ResponseWriter, r *http.Request) {
	p := auth.PrincipalFrom(r.Context())
	var req api.CreatePodRequest
	if !decodeJSON(w, r, &req) {
		return
	}
	tpl, ok := s.catalog.PodTemplate(req.Template)
	if !ok || (tpl.Hidden && !s.cfg.EnableMockRuntime) {
		tpl = api.PodTemplate{ID: req.Template}
		if req.Template != "" {
			verr := &api.ValidationError{Fields: []api.FieldError{{Field: "template", Message: fmt.Sprintf("unknown template %q", req.Template)}}}
			writeError(w, http.StatusBadRequest, api.CodeValidation, verr.Error())
			return
		}
	}
	if err := req.Validate(tpl, mayUseCustomImages(r.Context())); err != nil {
		writeError(w, http.StatusBadRequest, api.CodeValidation, err.Error())
		return
	}

	var (
		c        store.Cluster
		cluster  pods.Cluster
		settings api.ClusterPodSettings
	)
	err := s.store.InTx(r.Context(), func(tx *store.Tx) error {
		var err error
		if c, err = tx.GetCluster(r.Context(), req.ClusterID); err != nil {
			return err
		}
		if cluster, err = podCluster(r.Context(), tx, c); err != nil {
			return err
		}
		settings = cluster.Settings
		return nil
	})
	switch {
	case errors.Is(err, store.ErrNotFound):
		writeError(w, http.StatusNotFound, api.CodeNotFound, fmt.Sprintf("cluster %q not found", req.ClusterID))
		return
	case err != nil:
		s.internalError(w, r, err)
		return
	}
	place, err := pods.Place(cluster, req.GPUProduct, tpl, req.GPUs, req.DiskGiB)
	if err != nil {
		writeError(w, http.StatusBadRequest, api.CodeValidation, err.Error())
		return
	}

	np := store.NewPod{
		ID: ids.NewPodID(), OwnerID: p.UserID, OwnerProvider: p.ProviderID, OwnerUsername: p.Username,
		ClusterID: c.ID, Name: req.Name, Template: tpl.ID, Image: tpl.Image,
		Model: place.Model, GPUProduct: req.GPUProduct, GPUs: req.GPUs, DiskGiB: req.DiskGiB,
		StorageClass: place.StorageClass, CPU: place.CPU, Memory: place.Memory,
		Env: req.Env, Ports: tpl.Ports, Command: tpl.Command, Args: tpl.Args,
	}
	if tpl.Custom {
		np.Image = req.Image
	}
	if req.Ports != nil {
		np.Ports = req.Ports
	}
	if req.Command != nil {
		np.Command = req.Command
	}
	if req.Args != nil {
		np.Args = req.Args
	}
	if tpl.Jupyter {
		np.JupyterToken = newJupyterToken()
	}
	// Render before storing: one pod that can't render would fail its
	// cluster's whole desired state (desired.Catalog.State).
	if _, err := s.catalog.RenderPod(desired.Pod{
		Pod: api.Pod{
			ID: np.ID, OwnerID: np.OwnerID, OwnerName: np.OwnerUsername, ClusterID: np.ClusterID, Name: np.Name,
			Template: np.Template, Image: np.Image, Model: np.Model, GPUProduct: np.GPUProduct, GPUs: np.GPUs,
			DiskGiB: np.DiskGiB, CPU: np.CPU, Memory: np.Memory, Env: np.Env, Ports: np.Ports, Command: np.Command,
			Args: np.Args, Desired: api.PodDesiredRunning, JupyterToken: np.JupyterToken,
		},
		OwnerProvider: np.OwnerProvider, StorageClass: np.StorageClass,
	}, settings); err != nil {
		writeError(w, http.StatusBadRequest, api.CodeValidation, err.Error())
		return
	}

	var pod store.Pod
	err = s.store.InTx(r.Context(), func(tx *store.Tx) error {
		var err error
		if pod, err = tx.CreatePod(r.Context(), np); err != nil {
			return err
		}
		_, err = tx.AddPodEvent(r.Context(), pod.ID, api.Event{
			ClusterID: pod.ClusterID, Type: store.EventPodCreated, Actor: p.Actor(), IP: s.clientIP(r),
			Message: fmt.Sprintf("pod %q created (template %s, %d × %s)", pod.Name, pod.Template, pod.GPUs, pod.GPUProduct),
		})
		return err
	})
	switch {
	case errors.Is(err, store.ErrNotFound):
		writeError(w, http.StatusNotFound, api.CodeNotFound, fmt.Sprintf("cluster %q not found", req.ClusterID))
		return
	case errors.Is(err, store.ErrConflict):
		writeError(w, http.StatusConflict, api.CodeConflict, fmt.Sprintf("you already have a pod named %q", req.Name))
		return
	case err != nil:
		s.internalError(w, r, err)
		return
	}
	w.Header().Set("Location", apiPrefix+"/pods/"+pod.ID)
	writeJSON(w, http.StatusCreated, pod.Pod)
}

// listPods handles GET /api/v1/pods: the caller's pods, or with all=true
// (admins; podListScope) every pod, orphaned ones included.
func (s *Server) listPods(w http.ResponseWriter, r *http.Request) {
	f := store.PodFilter{OwnerID: auth.PrincipalFrom(r.Context()).UserID}
	if all, _ := r.Context().Value(allPodsKey{}).(bool); all {
		f.OwnerID = ""
	}
	list, err := s.store.ListPods(r.Context(), f)
	if err != nil {
		s.internalError(w, r, err)
		return
	}
	out := make([]api.Pod, len(list))
	for i, p := range list {
		out[i] = p.Pod
	}
	s.podCosts(r.Context(), out)
	writeJSON(w, http.StatusOK, out)
}

// getPod handles GET /api/v1/pods/{id}. Every caller who gets here owns the
// pod or is an admin, so the Jupyter token is included.
func (s *Server) getPod(w http.ResponseWriter, r *http.Request) {
	out := []api.Pod{podFrom(r.Context()).pod.Pod}
	s.podCosts(r.Context(), out)
	writeJSON(w, http.StatusOK, out[0])
}

// stopPod and startPod handle POST /api/v1/pods/{id}/stop and /start:
// idempotent, 200 with the pod.
func (s *Server) stopPod(w http.ResponseWriter, r *http.Request) {
	s.setPodDesired(w, r, api.PodDesiredStopped, store.EventPodStopped, "stopped")
}

func (s *Server) startPod(w http.ResponseWriter, r *http.Request) {
	s.setPodDesired(w, r, api.PodDesiredRunning, store.EventPodStarted, "started")
}

func (s *Server) setPodDesired(w http.ResponseWriter, r *http.Request, d api.PodDesired, eventType, verb string) {
	id := podFrom(r.Context()).pod.ID
	p := auth.PrincipalFrom(r.Context())
	var pod store.Pod
	err := s.store.InTx(r.Context(), func(tx *store.Tx) error {
		var (
			changed bool
			err     error
		)
		if pod, changed, err = tx.SetPodDesired(r.Context(), id, d); err != nil || !changed {
			return err
		}
		_, err = tx.AddPodEvent(r.Context(), pod.ID, api.Event{
			ClusterID: pod.ClusterID, Type: eventType, Actor: p.Actor(), IP: s.clientIP(r),
			Message: fmt.Sprintf("pod %q %s", pod.Name, verb),
		})
		return err
	})
	if s.writePodError(w, r, id, err) {
		return
	}
	writeJSON(w, http.StatusOK, pod.Pod)
}

// restartPod handles POST /api/v1/pods/{id}/restart: the agent deletes the
// Kubernetes pod once and its StatefulSet recreates it, on the same node.
func (s *Server) restartPod(w http.ResponseWriter, r *http.Request) {
	id := podFrom(r.Context()).pod.ID
	p := auth.PrincipalFrom(r.Context())
	var pod store.Pod
	err := s.store.InTx(r.Context(), func(tx *store.Tx) error {
		var err error
		if pod, err = tx.RestartPod(r.Context(), id); err != nil {
			return err
		}
		_, err = tx.AddPodEvent(r.Context(), pod.ID, api.Event{
			ClusterID: pod.ClusterID, Type: store.EventPodRestarted, Actor: p.Actor(), IP: s.clientIP(r),
			Message: fmt.Sprintf("restart of pod %q requested", pod.Name),
		})
		return err
	})
	if s.writePodError(w, r, id, err) {
		return
	}
	writeJSON(w, http.StatusOK, pod.Pod)
}

// deletePod handles DELETE /api/v1/pods/{id} (spec 13 §3.2, D4): 202 with
// the pod in phase Deleting. Its objects leave the desired state, its disk
// gets a tombstone, and the row goes when the agent reports it all gone.
// Deleting a pod already being deleted answers the same and records nothing.
func (s *Server) deletePod(w http.ResponseWriter, r *http.Request) {
	id := podFrom(r.Context()).pod.ID
	p := auth.PrincipalFrom(r.Context())
	var pod store.Pod
	err := s.store.InTx(r.Context(), func(tx *store.Tx) error {
		var (
			already, hard bool
			err           error
		)
		if pod, already, hard, err = tx.DestroyPod(r.Context(), id); err != nil || already {
			return err
		}
		ev := api.Event{
			ClusterID: pod.ClusterID, Type: store.EventPodDeleteRequested, Actor: p.Actor(), IP: s.clientIP(r),
			Message: fmt.Sprintf("deletion of pod %q requested", pod.Name),
		}
		if _, err := tx.AddPodEvent(r.Context(), pod.ID, ev); err != nil || !hard {
			return err
		}
		ev.Type = store.EventPodDeleted
		ev.Message = fmt.Sprintf("pod %q deleted (the cluster never connected, so nothing was deployed)", pod.Name)
		_, err = tx.AddPodEvent(r.Context(), pod.ID, ev)
		return err
	})
	if s.writePodError(w, r, id, err) {
		return
	}
	writeJSON(w, http.StatusAccepted, pod.Pod)
}

// writePodError answers a pod lifecycle error and reports whether there was one.
func (s *Server) writePodError(w http.ResponseWriter, r *http.Request, id string, err error) bool {
	switch {
	case err == nil:
		return false
	case errors.Is(err, store.ErrNotFound):
		writeError(w, http.StatusNotFound, api.CodeNotFound, fmt.Sprintf("pod %q not found", id))
	case errors.Is(err, store.ErrPodDeleting):
		writeError(w, http.StatusConflict, api.CodeConflict, fmt.Sprintf("pod %q is being deleted", id))
	case errors.Is(err, store.ErrPodOrphaned):
		writeError(w, http.StatusConflict, api.CodeConflict,
			fmt.Sprintf("pod %q is orphaned: its owner is disabled, deleted or may no longer own pods; it can only be deleted", id))
	case errors.Is(err, store.ErrPodNotRunning):
		writeError(w, http.StatusConflict, api.CodePodNotRunning, fmt.Sprintf("pod %q is not running", id))
	default:
		s.internalError(w, r, err)
	}
	return true
}

// getPodSettings handles GET /api/v1/clusters/{id}/pod-settings.
func (s *Server) getPodSettings(w http.ResponseWriter, r *http.Request) {
	id := chi.URLParam(r, "id")
	settings, err := s.store.GetPodSettings(r.Context(), id)
	switch {
	case errors.Is(err, store.ErrNotFound):
		writeError(w, http.StatusNotFound, api.CodeNotFound, fmt.Sprintf("cluster %q not found", id))
	case err != nil:
		s.internalError(w, r, err)
	default:
		writeJSON(w, http.StatusOK, settings)
	}
}

// putPodSettings handles PUT /api/v1/clusters/{id}/pod-settings: the whole
// api.ClusterPodSettings, validated. It bumps the cluster's desired revision,
// since settings change rendered objects. A changed StorageClass applies to
// new pods only: each PVC keeps the class it was created with.
func (s *Server) putPodSettings(w http.ResponseWriter, r *http.Request) {
	id := chi.URLParam(r, "id")
	var req api.ClusterPodSettings
	if !decodeJSON(w, r, &req) {
		return
	}
	if err := req.Validate(); err != nil {
		writeError(w, http.StatusBadRequest, api.CodeValidation, err.Error())
		return
	}
	p := auth.PrincipalFrom(r.Context())
	settings, _, err := s.store.SetPodSettings(r.Context(), id, req, api.Event{Actor: p.Actor(), IP: s.clientIP(r)})
	switch {
	case errors.Is(err, store.ErrNotFound):
		writeError(w, http.StatusNotFound, api.CodeNotFound, fmt.Sprintf("cluster %q not found", id))
	case err != nil:
		s.internalError(w, r, err)
	default:
		writeJSON(w, http.StatusOK, settings)
	}
}
