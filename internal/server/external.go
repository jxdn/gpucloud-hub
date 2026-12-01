package server

import (
	"context"
	"errors"
	"fmt"
	"io"
	"net"
	"net/http"
	"net/netip"
	"net/url"
	"path"
	"strings"
	"sync"
	"syscall"
	"time"

	"github.com/go-chi/chi/v5"
	"github.com/jxdn/gpucloud-api/api"
	"github.com/jxdn/gpucloud-api/ids"

	"github.com/jxdn/gpucloud-hub/internal/auth"
	"github.com/jxdn/gpucloud-hub/internal/litellm"
	"github.com/jxdn/gpucloud-hub/internal/proxy"
	"github.com/jxdn/gpucloud-hub/internal/store"
)

// External endpoints (spec 12 §8): OpenAI-compatible servers outside the
// platform's clusters. Admins register them; everyone who may call
// inference calls them at /ep/{ext-id}/v1 like any endpoint. Calls go only
// through LiteLLM, which meters them and calls the upstream itself; the hub
// talks to the upstream only for its health check.

// Health check timing (spec 12 §8.4).
const (
	externalHealthInterval = 60 * time.Second
	externalHealthTimeout  = 5 * time.Second
	externalHealthMaxBody  = 1 << 20
	externalResolveTimeout = 5 * time.Second
)

// externalModelsPaths are answered by the hub itself for an external endpoint.
var externalModelsPaths = map[string]bool{"/v1/models": true, "/models": true}

// externalMeterEndpoint is the LiteLLM model of an external endpoint: it
// calls the upstream directly and is always Ready.
func externalMeterEndpoint(e store.ExternalEndpoint) litellm.Endpoint {
	return litellm.Endpoint{
		ID: e.ID, Name: e.Model, Ready: true,
		APIBase: strings.TrimRight(e.UpstreamURL, "/"), APIKey: e.APIKey, Label: e.Name,
	}
}

// externalView is the admin view of an external endpoint: no API key.
func (s *Server) externalView(e store.ExternalEndpoint) api.ExternalEndpoint {
	h := s.extHealth.get(e.ID)
	return api.ExternalEndpoint{
		ID: e.ID, Name: e.Name, DisplayName: e.DisplayName, UpstreamURL: e.UpstreamURL, Model: e.Model,
		HasAPIKey: e.APIKey != "", URL: s.cfg.PublicURL + epPrefix + e.ID + "/v1",
		Health: h.State, HealthMessage: h.Message, CheckedAt: h.CheckedAt, CreatedAt: e.CreatedAt,
	}
}

// ---------- API ----------

func (s *Server) listExternal(w http.ResponseWriter, r *http.Request) {
	s.writeExternalList(w, r, func(e api.ExternalEndpoint) any { return e })
}

func (s *Server) listExternalSummary(w http.ResponseWriter, r *http.Request) {
	s.writeExternalList(w, r, func(e api.ExternalEndpoint) any { return e.Summary() })
}

func (s *Server) writeExternalList(w http.ResponseWriter, r *http.Request, view func(api.ExternalEndpoint) any) {
	exts, err := s.store.ListExternalEndpoints(r.Context())
	if err != nil {
		s.internalError(w, r, err)
		return
	}
	out := make([]any, len(exts))
	for i, e := range exts {
		out[i] = view(s.externalView(e))
	}
	writeJSON(w, http.StatusOK, out)
}

func (s *Server) getExternal(w http.ResponseWriter, r *http.Request) {
	s.writeExternal(w, r, func(e api.ExternalEndpoint) any { return e })
}

func (s *Server) getExternalSummary(w http.ResponseWriter, r *http.Request) {
	s.writeExternal(w, r, func(e api.ExternalEndpoint) any { return e.Summary() })
}

func (s *Server) writeExternal(w http.ResponseWriter, r *http.Request, view func(api.ExternalEndpoint) any) {
	id := chi.URLParam(r, "id")
	e, err := s.store.GetExternalEndpoint(r.Context(), id)
	switch {
	case errors.Is(err, store.ErrNotFound):
		writeError(w, http.StatusNotFound, api.CodeNotFound, fmt.Sprintf("external endpoint %q not found", id))
	case err != nil:
		s.internalError(w, r, err)
	default:
		writeJSON(w, http.StatusOK, view(s.externalView(e)))
	}
}

// createExternal handles POST /api/v1/external-endpoints (admin): it
// validates the request and the upstream's addresses (spec 12 §8.5), stores
// the endpoint, and asks the reconciler and the health check to run.
func (s *Server) createExternal(w http.ResponseWriter, r *http.Request) {
	var req api.CreateExternalEndpointRequest
	if !decodeJSON(w, r, &req) {
		return
	}
	if err := req.Validate(s.extraBlockedHosts()...); err != nil {
		writeError(w, http.StatusBadRequest, api.CodeValidation, err.Error())
		return
	}
	if why := s.checkUpstreamAddrs(r.Context(), req.UpstreamURL); why != "" {
		writeError(w, http.StatusBadRequest, api.CodeValidation, "upstreamURL: "+why)
		return
	}
	var e store.ExternalEndpoint
	err := s.store.InTx(r.Context(), func(tx *store.Tx) error {
		var err error
		e, err = tx.CreateExternalEndpoint(r.Context(), store.ExternalEndpoint{
			ID: ids.NewExternalEndpointID(), Name: req.Name, DisplayName: req.DisplayName,
			UpstreamURL: req.UpstreamURL, Model: req.Model, APIKey: req.APIKey,
		})
		if err != nil {
			return err
		}
		_, err = tx.AddEvent(r.Context(), api.Event{
			EndpointID: e.ID, Type: store.EventExternalCreated,
			Message: fmt.Sprintf("external endpoint %q created (upstream %s, model %s)", e.Name, e.UpstreamURL, e.Model),
			Actor:   auth.PrincipalFrom(r.Context()).Actor(), IP: s.clientIP(r),
		})
		return err
	})
	switch {
	case errors.Is(err, store.ErrConflict):
		writeError(w, http.StatusConflict, api.CodeConflict, fmt.Sprintf("an external endpoint named %q already exists", req.Name))
		return
	case err != nil:
		s.internalError(w, r, err)
		return
	}
	s.meter.Kick()
	s.extHealth.kickNow()
	w.Header().Set("Location", apiPrefix+"/external-endpoints/"+e.ID)
	writeJSON(w, http.StatusCreated, s.externalView(e))
}

// deleteExternal handles DELETE /api/v1/external-endpoints/{id} (admin):
// 204. The reconciler then deletes its LiteLLM model; usage history stays.
func (s *Server) deleteExternal(w http.ResponseWriter, r *http.Request) {
	id := chi.URLParam(r, "id")
	err := s.store.InTx(r.Context(), func(tx *store.Tx) error {
		e, err := tx.GetExternalEndpoint(r.Context(), id)
		if err != nil {
			return err
		}
		if err := tx.DeleteExternalEndpoint(r.Context(), id); err != nil {
			return err
		}
		_, err = tx.AddEvent(r.Context(), api.Event{
			EndpointID: e.ID, Type: store.EventExternalDeleted,
			Message: fmt.Sprintf("external endpoint %q deleted", e.Name),
			Actor:   auth.PrincipalFrom(r.Context()).Actor(), IP: s.clientIP(r),
		})
		return err
	})
	switch {
	case errors.Is(err, store.ErrNotFound):
		writeError(w, http.StatusNotFound, api.CodeNotFound, fmt.Sprintf("external endpoint %q not found", id))
		return
	case err != nil:
		s.internalError(w, r, err)
		return
	}
	s.extHealth.forget(id)
	s.meter.Kick()
	w.WriteHeader(http.StatusNoContent)
}

// ---------- Calls ----------

// externalProxy handles /ep/{ext-id}/*: the metered POSTs go through
// LiteLLM (503 metering_unavailable when the add-on is off: never
// unmetered), /v1/models is answered here, and anything else is a 404.
func (s *Server) externalProxy(w http.ResponseWriter, r *http.Request, id string) {
	e, err := s.store.GetExternalEndpoint(r.Context(), id)
	if errors.Is(err, store.ErrNotFound) {
		writeError(w, http.StatusNotFound, api.CodeNotFound, fmt.Sprintf("inference endpoint %q not found", id))
		return
	}
	if err != nil {
		s.internalError(w, r, err)
		return
	}
	if proxy.HasDotSegment(r.URL.Path) {
		writeError(w, http.StatusBadRequest, codeBadRequest, "the path must not contain . or .. segments")
		return
	}
	rest := proxy.Target{Prefix: epPrefix, EndpointID: id}.Rest(r.URL.Path)
	if litellmPath, metered := meteredPath(r.Method, rest); metered {
		if s.meter == nil {
			writeOpenAIError(w, http.StatusServiceUnavailable, "server_error", api.CodeMeteringUnavailable,
				"external endpoints are served only with usage metering, which is not enabled on this hub; ask an administrator to turn on the LiteLLM add-on")
			return
		}
		s.meteredProxy(w, r, externalMeterEndpoint(e), litellmPath)
		return
	}
	if externalModelsPaths[path.Clean(rest)] && (r.Method == http.MethodGet || r.Method == http.MethodHead) {
		writeJSON(w, http.StatusOK, map[string]any{
			"object": "list",
			"data": []map[string]any{{
				"id": e.Model, "object": "model", "created": e.CreatedAt.Unix(), "owned_by": "external",
			}},
		})
		return
	}
	writeOpenAIError(w, http.StatusNotFound, "invalid_request_error", api.CodeNotFound,
		fmt.Sprintf("external endpoint %q serves only POST /v1/chat/completions, /v1/completions and /v1/embeddings, and GET /v1/models", e.Name))
}

// ---------- SSRF guard (spec 12 §8.5) ----------

// extraBlockedHosts are the hosts of the hub's own URLs: LiteLLM, the
// upstream listener and the public URL.
func (s *Server) extraBlockedHosts() []string {
	var out []string
	for _, raw := range []string{s.cfg.LiteLLMURL, s.cfg.UpstreamURL, s.cfg.PublicURL} {
		if u, err := url.Parse(raw); err == nil && u.Hostname() != "" {
			out = append(out, strings.ToLower(u.Hostname()))
		}
	}
	return out
}

// lookupIP resolves a host name; tests replace it.
type lookupIPFunc func(ctx context.Context, host string) ([]netip.Addr, error)

func defaultLookupIP(ctx context.Context, host string) ([]netip.Addr, error) {
	return net.DefaultResolver.LookupNetIP(ctx, "ip", host)
}

// checkUpstreamAddrs resolves the upstream's host and refuses addresses
// that BlockedUpstreamIP refuses, that a blocked host name resolves to
// (the hub's compose neighbours), or that belong to the hub itself. It
// returns the problem, or "".
func (s *Server) checkUpstreamAddrs(ctx context.Context, raw string) string {
	u, err := url.Parse(raw)
	if err != nil {
		return "is not a valid URL"
	}
	host := u.Hostname()
	var addrs []netip.Addr
	if ip, err := netip.ParseAddr(host); err == nil {
		addrs = []netip.Addr{ip}
	} else {
		lctx, cancel := context.WithTimeout(ctx, externalResolveTimeout)
		addrs, err = s.lookupIP(lctx, host)
		cancel()
		if err != nil || len(addrs) == 0 {
			return fmt.Sprintf("host %q could not be resolved by the hub", host)
		}
	}
	internal := s.internalAddrs(ctx)
	for _, a := range addrs {
		a = a.Unmap()
		if why := api.BlockedUpstreamIP(a); why != "" {
			return fmt.Sprintf("host resolves to %s, which %s", a, why)
		}
		if name, ok := internal[a]; ok {
			return fmt.Sprintf("host resolves to %s, an address of %s", a, name)
		}
	}
	return ""
}

// internalAddrs are the addresses of the blocked host names and of the
// hub's own interfaces, best-effort.
func (s *Server) internalAddrs(ctx context.Context) map[netip.Addr]string {
	out := map[netip.Addr]string{}
	if ifs, err := net.InterfaceAddrs(); err == nil {
		for _, a := range ifs {
			if p, err := netip.ParsePrefix(a.String()); err == nil {
				out[p.Addr().Unmap()] = "the hub"
			}
		}
	}
	ctx, cancel := context.WithTimeout(ctx, externalResolveTimeout)
	defer cancel()
	for _, name := range append(append([]string(nil), api.BlockedUpstreamHosts...), s.extraBlockedHosts()...) {
		if name == "localhost" {
			continue
		}
		if ip, err := netip.ParseAddr(name); err == nil {
			out[ip.Unmap()] = name
			continue
		}
		addrs, _ := s.lookupIP(ctx, name)
		for _, a := range addrs {
			out[a.Unmap()] = name
		}
	}
	return out
}

// ---------- Health (spec 12 §8.4) ----------

// externalHealthState is one endpoint's latest health check.
type externalHealthState struct {
	State     api.ExternalHealth
	Message   string
	CheckedAt *time.Time
}

// externalHealth checks every external endpoint's GET {upstream}/models
// periodically and keeps the results in memory.
type externalHealth struct {
	client *http.Client
	kick   chan struct{}

	mu    sync.Mutex
	state map[string]externalHealthState
}

// newExternalHealth returns a checker whose dialer refuses addresses that
// blocked refuses (api.BlockedUpstreamIP; tests allow loopback), against DNS
// rebinding, and which follows no redirects.
func newExternalHealth(blocked func(netip.Addr) string) *externalHealth {
	d := &net.Dialer{Timeout: externalHealthTimeout, Control: func(_, address string, _ syscall.RawConn) error {
		ap, err := netip.ParseAddrPort(address)
		if err != nil {
			return err
		}
		if why := blocked(ap.Addr()); why != "" {
			return fmt.Errorf("refused to connect to %s: it %s", ap.Addr(), why)
		}
		return nil
	}}
	tr := &http.Transport{
		Proxy:                 nil,
		DialContext:           d.DialContext,
		TLSHandshakeTimeout:   externalHealthTimeout,
		ResponseHeaderTimeout: externalHealthTimeout,
		DisableKeepAlives:     true,
	}
	return &externalHealth{
		client: &http.Client{Transport: tr, Timeout: externalHealthTimeout,
			CheckRedirect: func(*http.Request, []*http.Request) error { return http.ErrUseLastResponse }},
		kick:  make(chan struct{}, 1),
		state: map[string]externalHealthState{},
	}
}

func (h *externalHealth) get(id string) externalHealthState {
	h.mu.Lock()
	defer h.mu.Unlock()
	if st, ok := h.state[id]; ok {
		return st
	}
	return externalHealthState{State: api.ExternalHealthUnknown}
}

func (h *externalHealth) forget(id string) {
	h.mu.Lock()
	delete(h.state, id)
	h.mu.Unlock()
}

func (h *externalHealth) kickNow() {
	select {
	case h.kick <- struct{}{}:
	default:
	}
}

// check runs one health check of e.
func (h *externalHealth) check(ctx context.Context, e store.ExternalEndpoint) externalHealthState {
	now := time.Now().UTC()
	st := externalHealthState{State: api.ExternalHealthUnreachable, CheckedAt: &now}
	req, err := http.NewRequestWithContext(ctx, http.MethodGet, strings.TrimRight(e.UpstreamURL, "/")+"/models", nil)
	if err != nil {
		st.Message = "invalid upstream URL"
		return st
	}
	if e.APIKey != "" {
		req.Header.Set("Authorization", "Bearer "+e.APIKey)
	}
	resp, err := h.client.Do(req)
	if err != nil {
		var uerr *url.Error
		if errors.As(err, &uerr) {
			err = uerr.Err // not the URL
		}
		st.Message = err.Error()
		return st
	}
	_, _ = io.Copy(io.Discard, io.LimitReader(resp.Body, externalHealthMaxBody))
	_ = resp.Body.Close()
	if resp.StatusCode < 200 || resp.StatusCode > 299 {
		st.Message = fmt.Sprintf("GET /models answered HTTP %d", resp.StatusCode)
		return st
	}
	st.State = api.ExternalHealthReachable
	return st
}

// checkAll checks every endpoint concurrently and drops the state of
// endpoints that are gone.
func (h *externalHealth) checkAll(ctx context.Context, exts []store.ExternalEndpoint) {
	var wg sync.WaitGroup
	results := make([]externalHealthState, len(exts))
	for i, e := range exts {
		wg.Add(1)
		go func() {
			defer wg.Done()
			results[i] = h.check(ctx, e)
		}()
	}
	wg.Wait()
	next := make(map[string]externalHealthState, len(exts))
	for i, e := range exts {
		next[e.ID] = results[i]
	}
	h.mu.Lock()
	h.state = next
	h.mu.Unlock()
}

// RunExternalHealth checks the external endpoints at start, after each
// create and every minute, until ctx ends. It runs whether or not the
// LiteLLM add-on is on.
func (s *Server) RunExternalHealth(ctx context.Context) {
	t := time.NewTicker(externalHealthInterval)
	defer t.Stop()
	for {
		exts, err := s.store.ListExternalEndpoints(ctx)
		if err == nil {
			s.extHealth.checkAll(ctx, exts)
		} else if ctx.Err() == nil {
			s.log.Warn("external endpoint health check: listing failed", "error", err)
		}
		select {
		case <-ctx.Done():
			return
		case <-t.C:
		case <-s.extHealth.kick:
		}
	}
}
