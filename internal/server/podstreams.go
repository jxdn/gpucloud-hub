package server

import (
	"context"
	"encoding/json"
	"errors"
	"fmt"
	"io"
	"log/slog"
	"net/http"
	"net/http/httputil"
	"net/url"
	"slices"
	"strconv"
	"strings"
	"time"
	"unicode/utf8"

	"github.com/coder/websocket"
	"github.com/jxdn/gpucloud-api/api"

	"github.com/jxdn/gpucloud-hub/internal/auth"
	"github.com/jxdn/gpucloud-hub/internal/desired"
	"github.com/jxdn/gpucloud-hub/internal/podexec"
	"github.com/jxdn/gpucloud-hub/internal/store"
)

// Pod streams (spec 13 §5.5): logs, port-forward, exec and events. Each
// goes through the cluster's tunnel to the agent's kube proxy, with the
// caller's identity: user kubeUser(caller), group api.PodIdentityGroup(role),
// so Kubernetes RBAC checks the owner's RoleBinding (or admin) a second time.
// The Kubernetes path is always built from the pod row, never from the
// request. podOwnerOrAdmin has already answered 404 to anyone else.

const (
	podTailLinesMax      = 10000
	podEventsMax         = 200
	podK8sEventsTimeout  = 10 * time.Second
	podK8sEventsMaxBytes = 4 << 20
	podExecRetryAfter    = 30 * time.Second
	podExecCleanupTime   = 5 * time.Second
	podExecCloseTimeout  = 10 * time.Second
	podUpstreamMsgBytes  = 64 << 10

	// The command the terminal runs (spec 13 §5.5): bash if the image has it.
	podExecShell = "command -v bash >/dev/null && exec bash -l || exec sh"
)

// podK8sName is the Kubernetes pod of a GPU pod: its StatefulSet's only replica.
func podK8sName(p store.Pod) string { return p.ID + "-0" }

// podK8sPath is the agent path of a subresource of the pod ("" for the pod).
func podK8sPath(p store.Pod, sub string) string {
	path := k8sPrefix + "/api/v1/namespaces/" + p.Namespace() + "/pods/" + podK8sName(p)
	if sub != "" {
		path += "/" + sub
	}
	return path
}

// podIdentity is the caller's identity on pod streams.
func podIdentity(p *auth.Principal) (user, group string) {
	return kubeUser(p), api.PodIdentityGroup(p.Role)
}

// podStream checks what every streaming pod endpoint needs: the pod is in
// one of phases (else 409 pod_not_running) and its cluster has a tunnel
// (else 503 cluster_not_connected).
func (s *Server) podStream(w http.ResponseWriter, r *http.Request, phases ...api.PodPhase) (podAccess, http.RoundTripper, bool) {
	a := podFrom(r.Context())
	if a.pod.Deleting || !slices.Contains(phases, a.pod.Phase) {
		want := "running"
		if len(phases) > 1 {
			want = "running or failed"
		}
		writeError(w, http.StatusConflict, api.CodePodNotRunning,
			fmt.Sprintf("pod %q is %s: it must be %s", a.pod.Name, a.pod.Phase, want))
		return a, nil, false
	}
	tr, ok := s.tunnels.Transport(a.pod.ClusterID)
	if !ok {
		writeError(w, http.StatusServiceUnavailable, api.CodeClusterNotConnected,
			fmt.Sprintf("the pod's cluster %q is not connected: its agent has no tunnel to the hub", a.pod.ClusterID))
		return a, nil, false
	}
	return a, tr, true
}

// recordAdminAccess writes pod.admin_access when an admin who isn't the
// owner uses a stream (spec 13 D7). It fails closed: access that can't be
// recorded doesn't happen.
func (s *Server) recordAdminAccess(ctx context.Context, r *http.Request, a podAccess, what string) error {
	if !a.adminAccess {
		return nil
	}
	actor := auth.PrincipalFrom(r.Context()).Actor()
	_, err := s.store.AddPodEvent(ctx, a.pod.ID, api.Event{
		ClusterID: a.pod.ClusterID, Type: store.EventPodAdminAccess, Actor: actor, IP: s.clientIP(r),
		Message: fmt.Sprintf("admin %s opened %s of pod %q", actor, what, a.pod.Name),
	})
	return err
}

// podUpstreamError is a non-success answer from the cluster, read by
// podProxy's ModifyResponse and answered by its ErrorHandler.
type podUpstreamError struct {
	status  int
	message string
}

func (e *podUpstreamError) Error() string {
	return fmt.Sprintf("the cluster answered %d: %s", e.status, e.message)
}

// readUpstreamError reads a failed answer's Kubernetes Status message.
func readUpstreamError(resp *http.Response) error {
	defer func() { _ = resp.Body.Close() }()
	var st struct {
		Message string `json:"message"`
	}
	b, _ := io.ReadAll(io.LimitReader(resp.Body, podUpstreamMsgBytes))
	if json.Unmarshal(b, &st) != nil || st.Message == "" {
		st.Message = http.StatusText(resp.StatusCode)
	}
	return &podUpstreamError{status: resp.StatusCode, message: truncateUTF8(st.Message, 300)}
}

// podProxy is a streaming reverse proxy to a subresource of the pod with
// query q. modify sees successful answers; failed ones are answered by the
// hub: 400 and 404 (the container isn't there yet, or is waiting) as 409
// pod_not_running, the rest as 502.
func (s *Server) podProxy(r *http.Request, a podAccess, tr http.RoundTripper, sub string, q url.Values, modify func(*http.Response)) *httputil.ReverseProxy {
	user, group := podIdentity(auth.PrincipalFrom(r.Context()))
	target := &url.URL{Scheme: "http", Host: "agent", Path: podK8sPath(a.pod, sub), RawQuery: q.Encode()}
	return &httputil.ReverseProxy{
		Rewrite: func(pr *httputil.ProxyRequest) {
			u := *target
			pr.Out.URL = &u
			pr.Out.Host = ""
			setHubIdentity(pr.Out.Header, user, group)
		},
		Transport:     tr,
		FlushInterval: -1, // logs -f must stream
		ErrorLog:      slog.NewLogLogger(s.log.Handler(), slog.LevelWarn),
		ModifyResponse: func(resp *http.Response) error {
			if resp.StatusCode >= 300 && resp.StatusCode != http.StatusSwitchingProtocols {
				return readUpstreamError(resp)
			}
			if modify != nil {
				modify(resp)
			}
			return nil
		},
		ErrorHandler: func(w http.ResponseWriter, r *http.Request, err error) {
			var uerr *podUpstreamError
			if errors.As(err, &uerr) {
				switch uerr.status {
				case http.StatusBadRequest, http.StatusNotFound:
					writeError(w, http.StatusConflict, api.CodePodNotRunning, "the pod's container is not ready: "+uerr.message)
				default:
					writeError(w, http.StatusBadGateway, codeBadGateway, uerr.Error())
				}
				return
			}
			var urlErr *url.Error
			if errors.As(err, &urlErr) {
				err = urlErr.Err // the URL is fixed, but keep the log free of queries
			}
			s.log.WarnContext(r.Context(), "pod proxy failed", slog.String("request_id", RequestID(r.Context())),
				slog.String("pod_id", a.pod.ID), slog.Any("error", err))
			writeError(w, http.StatusBadGateway, codeBadGateway, fmt.Sprintf("the pod's cluster did not answer: %v", err))
		},
	}
}

// podLogQuery validates the logs query: only follow, previous (true or
// false) and tailLines (1 to 10000) are passed on, with container=main.
func podLogQuery(in url.Values) (url.Values, *api.ValidationError) {
	out := url.Values{"container": {desired.PodContainerName}}
	var verr api.ValidationError
	for _, name := range []string{"follow", "previous"} {
		switch v := in.Get(name); v {
		case "":
		case "true", "false":
			out.Set(name, v)
		default:
			verr.Fields = append(verr.Fields, api.FieldError{Field: name, Message: `must be "true" or "false"`})
		}
	}
	if v := in.Get("tailLines"); v != "" {
		n, err := strconv.Atoi(v)
		if err != nil || n < 1 || n > podTailLinesMax {
			verr.Fields = append(verr.Fields, api.FieldError{Field: "tailLines",
				Message: fmt.Sprintf("must be a whole number between 1 and %d", podTailLinesMax)})
		} else {
			out.Set("tailLines", strconv.Itoa(n))
		}
	}
	if len(verr.Fields) > 0 {
		return nil, &verr
	}
	return out, nil
}

// podLogs handles GET /api/v1/pods/{id}/logs?follow=&tailLines=&previous=:
// the main container's log as text/plain, streamed.
func (s *Server) podLogs(w http.ResponseWriter, r *http.Request) {
	q, verr := podLogQuery(r.URL.Query())
	if verr != nil {
		writeError(w, http.StatusBadRequest, api.CodeValidation, verr.Error())
		return
	}
	a, tr, ok := s.podStream(w, r, api.PodRunning, api.PodFailed)
	if !ok {
		return
	}
	if err := s.recordAdminAccess(r.Context(), r, a, "the logs"); err != nil {
		s.internalError(w, r, err)
		return
	}
	s.podProxy(r, a, tr, "log", q, func(resp *http.Response) {
		resp.Header.Set("Content-Type", "text/plain; charset=utf-8")
		resp.Header.Set("X-Content-Type-Options", "nosniff")
		resp.Header.Set("Cache-Control", "no-store")
	}).ServeHTTP(w, r)
}

// podForwardPorts validates ?ports= (repeated or comma-separated): every
// port must be one the pod declares, or api.SSHPort when the hub runs SSH
// in pods (ssh: HUB_POD_TOOLS_IMAGE is set; spec 13 §10.4).
func podForwardPorts(p store.Pod, in url.Values, ssh bool) ([]string, *api.ValidationError) {
	declared := make([]string, 0, len(p.Ports)+1)
	for _, pp := range p.Ports {
		declared = append(declared, strconv.Itoa(pp.Port))
	}
	if sshPort := strconv.Itoa(api.SSHPort); ssh && !slices.Contains(declared, sshPort) {
		declared = append(declared, sshPort)
	}
	var out []string
	for _, v := range in["ports"] {
		for _, part := range strings.Split(v, ",") {
			n, err := strconv.Atoi(strings.TrimSpace(part))
			port := strconv.Itoa(n)
			if err != nil || !slices.Contains(declared, port) {
				return nil, &api.ValidationError{Fields: []api.FieldError{{Field: "ports",
					Message: podPortsHint(declared, truncateUTF8(part, 16))}}}
			}
			if !slices.Contains(out, port) {
				out = append(out, port)
			}
		}
	}
	if len(out) == 0 {
		return nil, &api.ValidationError{Fields: []api.FieldError{{Field: "ports", Message: podPortsHint(declared, "")}}}
	}
	return out, nil
}

func podPortsHint(declared []string, bad string) string {
	msg := "the pod declares no ports"
	if len(declared) > 0 {
		msg = "must be among the pod's ports: " + strings.Join(declared, ", ")
	}
	if bad != "" {
		msg = fmt.Sprintf("%q is not a declared port; %s", bad, msg)
	}
	return msg
}

// podPortForward handles GET|POST /api/v1/pods/{id}/portforward?ports=N:
// an upgrade-aware reverse proxy (WebSocket or SPDY, as the client chooses)
// to the pod's portforward subresource. Only declared ports are passed on.
func (s *Server) podPortForward(w http.ResponseWriter, r *http.Request) {
	ports, verr := podForwardPorts(podFrom(r.Context()).pod, r.URL.Query(), s.cfg.PodToolsImage != "")
	if verr != nil {
		writeError(w, http.StatusBadRequest, api.CodeValidation, verr.Error())
		return
	}
	a, tr, ok := s.podStream(w, r, api.PodRunning)
	if !ok {
		return
	}
	if err := s.recordAdminAccess(r.Context(), r, a, "a port-forward to port "+strings.Join(ports, ",")); err != nil {
		s.internalError(w, r, err)
		return
	}
	s.podProxy(r, a, tr, "portforward", url.Values{"ports": ports}, nil).ServeHTTP(w, r)
}

// newPodExecManager builds the pod terminal limiter from the configuration.
func (s *Server) newPodExecManager() *podexec.Manager {
	return podexec.NewManager(s.cfg.PodExecMaxSessions, s.log)
}

// podExecURL is the exec WebSocket of the pod's main container, running
// podExecShell, with a TTY or (piped input) without one and with stderr:
// Kubernetes refuses stderr with a TTY, where it is part of stdout.
func podExecURL(p store.Pod, tty bool) string {
	q := url.Values{
		"container": {desired.PodContainerName},
		"stdin":     {"true"}, "stdout": {"true"}, "tty": {strconv.FormatBool(tty)},
		"command": {"sh", "-c", podExecShell},
	}
	if !tty {
		q.Set("stderr", "true")
	}
	return "ws://agent" + podK8sPath(p, "exec") + "?" + q.Encode()
}

// podExec handles GET (WebSocket) /api/v1/pods/{id}/exec: the pod's
// terminal (spec 13 §5.5). The route middleware has checked the Origin of a
// cookie-authenticated upgrade.
//
// ?tty=false (default true; spec 13 §10) runs it without a TTY, for piped
// input: stdout and stderr merged, no resize, and stdin ended by the
// {"type":"stdin_eof"} control message.
//
// Before upgrading: 400 for a bad tty, 426 for a plain GET, 409 pod_not_running, 503 without a
// tunnel, 429 at HUB_POD_EXEC_MAX_SESSIONS. Then it records pod.admin_access
// if due, opens the exec stream (a refusal closes the browser socket with a
// short reason), records pod.exec_opened, bridges until the session ends and
// records pod.exec_closed. The handler blocks for the whole session.
func (s *Server) podExec(w http.ResponseWriter, r *http.Request) {
	tty := true
	switch v := r.URL.Query().Get("tty"); v {
	case "", "true":
	case "false":
		tty = false
	default:
		writeError(w, http.StatusBadRequest, api.CodeValidation, `tty: must be "true" or "false"`)
		return
	}
	if !isWebSocketUpgrade(r) {
		w.Header().Set("Upgrade", "websocket")
		writeError(w, http.StatusUpgradeRequired, codeUpgradeMissing, "the pod terminal is a WebSocket: connect with ws:// or wss://")
		return
	}
	a, tr, ok := s.podStream(w, r, api.PodRunning)
	if !ok {
		return
	}
	ctx, release, ok := s.podExecs.Acquire(r.Context())
	if !ok {
		w.Header().Set("Retry-After", strconv.Itoa(int(podExecRetryAfter/time.Second)))
		writeError(w, http.StatusTooManyRequests, api.CodeTooManySessions,
			fmt.Sprintf("too many pod terminals are open (the limit is %d); close one and try again", s.podExecs.MaxSessions()))
		return
	}
	defer release()
	if err := s.recordAdminAccess(ctx, r, a, "the terminal"); err != nil {
		s.internalError(w, r, err)
		return
	}

	conn, err := websocket.Accept(w, r, &websocket.AcceptOptions{OriginPatterns: s.originPatterns()})
	if err != nil {
		s.log.WarnContext(ctx, "pod terminal: upgrade failed", slog.String("pod_id", a.pod.ID), slog.Any("error", err))
		return
	}
	log := s.log.With(slog.String("pod_id", a.pod.ID), slog.String("cluster_id", a.pod.ClusterID),
		slog.String("request_id", RequestID(r.Context())))

	p := auth.PrincipalFrom(r.Context())
	user, group := podIdentity(p)
	hdr := http.Header{}
	setHubIdentity(hdr, user, group)
	up, err := podexec.Dial(ctx, tr, podExecURL(a.pod, tty), hdr)
	if err != nil {
		var derr *podexec.DialError
		msg := "could not reach the pod"
		if errors.As(err, &derr) {
			msg = derr.Error()
		}
		log.Warn("pod terminal: exec failed", slog.Any("error", err))
		closeBrowser(conn, websocket.StatusInternalError, msg)
		return
	}

	ip, actor := s.clientIP(r), p.Actor()
	if _, err := s.store.AddPodEvent(ctx, a.pod.ID, api.Event{
		ClusterID: a.pod.ClusterID, Type: store.EventPodExecOpened, Actor: actor, IP: ip,
		Message: fmt.Sprintf("terminal of pod %q opened by %s", a.pod.Name, actor),
	}); err != nil {
		log.Error("pod terminal: recording pod.exec_opened failed", slog.Any("error", err))
		_ = up.CloseNow()
		closeBrowser(conn, websocket.StatusInternalError, "could not record the session")
		return
	}
	log.Info("pod terminal opened", slog.String("actor", actor))
	start := time.Now()

	reason := podexec.Session{
		Browser: conn, Upstream: up, Pod: a.pod.Name, IdleTimeout: s.cfg.PodExecIdleTimeout, NoTTY: !tty, Log: log,
	}.Run(ctx)

	took := time.Since(start).Round(time.Second)
	log.Info("pod terminal closed", slog.String("actor", actor), slog.String("reason", string(reason)), slog.Duration("duration", took))
	cctx, cancel := context.WithTimeout(context.WithoutCancel(ctx), podExecCleanupTime)
	defer cancel()
	if _, err := s.store.AddPodEvent(cctx, a.pod.ID, api.Event{
		ClusterID: a.pod.ClusterID, Type: store.EventPodExecClosed, Actor: actor, IP: ip,
		Message: fmt.Sprintf("terminal of pod %q closed after %s: %s", a.pod.Name, took, reason),
	}); err != nil {
		log.Error("pod terminal: recording pod.exec_closed failed", slog.Any("error", err))
	}
}

// closeBrowser prints msg in the terminal and closes the socket with code.
func closeBrowser(conn *websocket.Conn, code websocket.StatusCode, msg string) {
	ctx, cancel := context.WithTimeout(context.Background(), 2*time.Second)
	defer cancel()
	_ = conn.Write(ctx, websocket.MessageBinary, []byte("\r\n[pod terminal error: "+msg+"]\r\n"))
	_ = conn.Close(code, truncateUTF8(msg, 120))
}

// podEvents handles GET /api/v1/pods/{id}/events: the pod's hub events and
// the Kubernetes events of its pod and PVC, newest first, at most 200.
func (s *Server) podEvents(w http.ResponseWriter, r *http.Request) {
	a := podFrom(r.Context())
	p := auth.PrincipalFrom(r.Context())
	hub, err := s.store.ListEvents(r.Context(), store.EventFilter{PodID: a.pod.ID, Limit: podEventsMax})
	if err != nil {
		s.internalError(w, r, err)
		return
	}
	out := api.PodEventList{Items: make([]api.PodEvent, 0, len(hub)), KubernetesEvents: api.KubernetesEventsUnavailable}
	for _, e := range hub {
		out.Items = append(out.Items, api.PodEvent{Source: api.PodEventSourceHub, Time: e.CreatedAt, Type: e.Type, Message: e.Message, Actor: e.Actor})
	}
	if tr, ok := s.tunnels.Transport(a.pod.ClusterID); ok {
		k8s, err := s.kubePodEvents(r.Context(), tr, a.pod, p)
		if err != nil {
			s.log.WarnContext(r.Context(), "pod events: reading Kubernetes events failed",
				slog.String("request_id", RequestID(r.Context())), slog.String("pod_id", a.pod.ID), slog.Any("error", err))
		} else {
			out.Items = append(out.Items, k8s...)
			out.KubernetesEvents = api.KubernetesEventsAvailable
		}
	}
	slices.SortStableFunc(out.Items, func(x, y api.PodEvent) int { return y.Time.Compare(x.Time) })
	if len(out.Items) > podEventsMax {
		out.Items = out.Items[:podEventsMax]
	}
	writeJSON(w, http.StatusOK, out)
}

// k8sEventList is the part of a Kubernetes core/v1 EventList the hub reads.
type k8sEventList struct {
	Items []struct {
		Metadata struct {
			CreationTimestamp *time.Time `json:"creationTimestamp"`
		} `json:"metadata"`
		InvolvedObject struct {
			Kind string `json:"kind"`
			Name string `json:"name"`
		} `json:"involvedObject"`
		Type           string     `json:"type"`
		Reason         string     `json:"reason"`
		Message        string     `json:"message"`
		Count          int        `json:"count"`
		FirstTimestamp *time.Time `json:"firstTimestamp"`
		LastTimestamp  *time.Time `json:"lastTimestamp"`
		EventTime      *time.Time `json:"eventTime"`
	} `json:"items"`
}

// kubePodEvents reads the Kubernetes events of the pod and of its PVC, as
// the caller.
func (s *Server) kubePodEvents(ctx context.Context, tr http.RoundTripper, pod store.Pod, p *auth.Principal) ([]api.PodEvent, error) {
	ctx, cancel := context.WithTimeout(ctx, podK8sEventsTimeout)
	defer cancel()
	user, group := podIdentity(p)
	client := &http.Client{Transport: tr}
	var out []api.PodEvent
	for _, name := range []string{podK8sName(pod), desired.PodPVCName(pod.ID)} {
		u := url.URL{Scheme: "http", Host: "agent", Path: k8sPrefix + "/api/v1/namespaces/" + pod.Namespace() + "/events",
			RawQuery: url.Values{"fieldSelector": {"involvedObject.name=" + name}}.Encode()}
		req, err := http.NewRequestWithContext(ctx, http.MethodGet, u.String(), nil)
		if err != nil {
			return nil, err
		}
		req.Header.Set("Accept", "application/json")
		setHubIdentity(req.Header, user, group)
		resp, err := client.Do(req)
		if err != nil {
			var urlErr *url.Error
			if errors.As(err, &urlErr) {
				err = urlErr.Err
			}
			return nil, err
		}
		if resp.StatusCode != http.StatusOK {
			return nil, readUpstreamError(resp)
		}
		var list k8sEventList
		err = json.NewDecoder(io.LimitReader(resp.Body, podK8sEventsMaxBytes)).Decode(&list)
		_ = resp.Body.Close()
		if err != nil {
			return nil, fmt.Errorf("decode the event list: %w", err)
		}
		for _, e := range list.Items {
			t := firstTime(e.LastTimestamp, e.EventTime, e.FirstTimestamp, e.Metadata.CreationTimestamp)
			out = append(out, api.PodEvent{
				Source: api.PodEventSourceKubernetes, Time: t, Type: e.Type, Reason: e.Reason,
				Message: truncateUTF8(e.Message, 1000), Object: e.InvolvedObject.Kind + "/" + e.InvolvedObject.Name, Count: e.Count,
			})
		}
	}
	return out, nil
}

// firstTime is the first of ts that is set and not zero.
func firstTime(ts ...*time.Time) time.Time {
	for _, t := range ts {
		if t != nil && !t.IsZero() {
			return t.UTC()
		}
	}
	return time.Time{}
}

// truncateUTF8 cuts s to at most n bytes without splitting a character.
func truncateUTF8(s string, n int) string {
	if len(s) <= n {
		return s
	}
	for n > 0 && !utf8.RuneStart(s[n]) { // s[n] is the first byte cut off
		n--
	}
	return s[:n]
}
