package server

import (
	"context"
	"encoding/base64"
	"net/http"
	"net/http/httptest"
	"net/url"
	"strconv"
	"strings"
	"sync"
	"testing"
	"time"

	"github.com/coder/websocket"
	"github.com/stretchr/testify/require"

	"github.com/jxdn/gpucloud-api/api"
	"github.com/jxdn/gpucloud-api/ids"

	"github.com/jxdn/gpucloud-hub/internal/config"
	"github.com/jxdn/gpucloud-hub/internal/store"
)

const podsOrigin = "https://localhost:8444" // the main origin is https://localhost:8443

// podApp is the fake agent's /svc: it records requests and answers with
// headers a pod app might send.
type podApp struct {
	mu   sync.Mutex
	reqs []*http.Request
}

func (a *podApp) ServeHTTP(w http.ResponseWriter, r *http.Request) {
	if strings.HasSuffix(r.URL.Path, "/ws") {
		c, err := websocket.Accept(w, r, nil)
		if err != nil {
			return
		}
		defer func() { _ = c.CloseNow() }()
		typ, msg, err := c.Read(r.Context())
		if err == nil {
			_ = c.Write(r.Context(), typ, append([]byte("echo "), msg...))
		}
		return
	}
	a.mu.Lock()
	a.reqs = append(a.reqs, r.Clone(context.Background()))
	a.mu.Unlock()
	w.Header().Add("Set-Cookie", "hub_session=evil; Path=/")
	w.Header().Add("Set-Cookie", "hubpod_x_1=evil")
	w.Header().Add("Set-Cookie", "_xsrf=new; Path=/")
	if strings.HasSuffix(r.URL.Path, "/redirect") {
		w.Header().Set("Location", "/login")
		w.WriteHeader(http.StatusFound)
		return
	}
	_, _ = w.Write([]byte("hello from the pod"))
}

func (a *podApp) last(t *testing.T) *http.Request {
	t.Helper()
	a.mu.Lock()
	defer a.mu.Unlock()
	require.NotEmpty(t, a.reqs)
	return a.reqs[len(a.reqs)-1]
}

type linkHub struct {
	*testHub
	app          *podApp
	pods         *httptest.Server // the pods listener
	alice, bob   store.User
	aliceTok     string
	bobTok       string
	pod, bobPod  store.Pod
	clusterID    string
	noRedirect   *http.Client
	aliceSession string // the Cookie header value
}

func withLinks(c *config.Config) {
	c.PodsListenAddr, c.PodsPublicURL = ":0", podsOrigin
}

func newLinkHub(t *testing.T) *linkHub {
	t.Helper()
	h := &linkHub{testHub: newTestHub(t, withLinks), app: &podApp{}}
	h.pods = httptest.NewServer(h.srv.PodsHandler())
	t.Cleanup(h.pods.Close)
	h.clusterID = h.connectedCluster(t, "edge-1", h.app)
	h.alice = h.addUser(t, "alice", api.RoleUser)
	h.bob = h.addUser(t, "bob", api.RoleUser)
	h.aliceTok, h.bobTok = h.newToken(t, h.alice.ID, "t"), h.newToken(t, h.bob.ID, "t")
	h.aliceSession = h.newSession(t, h.alice.ID)
	h.pod = h.runningPod(t, "pod-aaaaaaaaaa", h.alice, "pytorch", []api.PodPort{{Port: 8080}, {Port: 9090, PathMode: api.PathKeep}})
	h.bobPod = h.runningPod(t, "pod-bbbbbbbbbb", h.bob, "pytorch", []api.PodPort{{Port: 8080}})
	h.noRedirect = &http.Client{CheckRedirect: func(*http.Request, []*http.Request) error { return http.ErrUseLastResponse }}
	return h
}

func (h *linkHub) runningPod(t *testing.T, id string, owner store.User, template string, ports []api.PodPort) store.Pod {
	t.Helper()
	ctx := context.Background()
	_, err := h.st.CreatePod(ctx, store.NewPod{
		ID: id, OwnerID: owner.ID, OwnerProvider: "local", OwnerUsername: owner.Username, ClusterID: h.clusterID, Name: "app-" + id[4:6],
		Template: template, Image: "img", Model: api.GPUModelA40, GPUProduct: "NVIDIA-A40", GPUs: 1, DiskGiB: 20,
		StorageClass: "local-path", CPU: "8", Memory: "64Gi", Ports: ports, JupyterToken: "0123456789abcdef0123456789abcdef",
	})
	require.NoError(t, err)
	require.NoError(t, h.st.UpdatePodStatus(ctx, id, store.PodStatusUpdate{Phase: api.PodRunning}))
	p, err := h.st.GetPod(ctx, id)
	require.NoError(t, err)
	return p
}

func (h *linkHub) link(t *testing.T, tok, podID string, port int) *http.Response {
	t.Helper()
	return h.send(t, http.MethodPost, "/api/v1/pods/"+podID+"/links", `{"port":`+itoa(port)+`}`, "Authorization", "Bearer "+tok)
}

func itoa(n int) string { return strconv.Itoa(n) }

// openLink gets a link and follows its ticket; it returns the pod cookie.
func (h *linkHub) openLink(t *testing.T, podID string, port int) *http.Cookie {
	t.Helper()
	resp := h.link(t, h.aliceTok, podID, port)
	require.Equal(t, http.StatusCreated, resp.StatusCode)
	l := decode[api.PodLink](t, resp)
	resp = h.podsGet(t, h.ticketPath(t, l.URL))
	require.Equal(t, http.StatusSeeOther, resp.StatusCode)
	for _, c := range resp.Cookies() {
		if c.Name == podLinkCookieName(podID, port) {
			return c
		}
	}
	t.Fatal("no pod cookie")
	return nil
}

func (h *linkHub) ticketPath(t *testing.T, link string) string {
	t.Helper()
	require.True(t, strings.HasPrefix(link, podsOrigin+"/p/"), link)
	return strings.TrimPrefix(link, podsOrigin)
}

func (h *linkHub) podsGet(t *testing.T, path string, hdr ...string) *http.Response {
	t.Helper()
	req, err := http.NewRequest(http.MethodGet, h.pods.URL+path, nil)
	require.NoError(t, err)
	for i := 0; i+1 < len(hdr); i += 2 {
		req.Header.Add(hdr[i], hdr[i+1])
	}
	resp, err := h.noRedirect.Do(req)
	require.NoError(t, err)
	t.Cleanup(func() { _ = resp.Body.Close() })
	return resp
}

func cookieHdr(c *http.Cookie) string { return c.Name + "=" + c.Value }

func TestPodLinksDisabled(t *testing.T) {
	h := newPodHub(t)
	require.Nil(t, h.srv.PodsHandler())
	pod := h.createPod(t, "alice", h.podReq("train", "pytorch"))
	resp := h.as(t, "alice", http.MethodPost, "/api/v1/pods/"+pod.ID+"/links", `{"port":8888}`)
	require.Equal(t, http.StatusNotFound, resp.StatusCode)
	require.Equal(t, api.CodeLinksDisabled, readAPIError(t, resp).Code)
}

func TestPodLinkTicket(t *testing.T) {
	h := newLinkHub(t)

	resp := h.link(t, h.adminToken, h.pod.ID, 8080)
	require.Equal(t, http.StatusForbidden, resp.StatusCode, "admins don't get links to others' pods")
	require.Equal(t, "browser links are owner-only; use port-forward", readAPIError(t, resp).Error)
	require.Equal(t, http.StatusNotFound, h.link(t, h.bobTok, h.pod.ID, 8080).StatusCode)
	require.Equal(t, http.StatusBadRequest, h.link(t, h.aliceTok, h.pod.ID, 7777).StatusCode, "undeclared")
	require.Equal(t, http.StatusBadRequest, h.link(t, h.aliceTok, h.pod.ID, 0).StatusCode)

	resp = h.link(t, h.aliceTok, h.pod.ID, 8080)
	require.Equal(t, http.StatusCreated, resp.StatusCode)
	l := decode[api.PodLink](t, resp)
	require.Regexp(t, `^https://localhost:8444/p/pod-aaaaaaaaaa/8080/_hub/auth\?ticket=[A-Za-z0-9_-]{43}$`, l.URL)
	require.WithinDuration(t, time.Now().Add(time.Minute), l.ExpiresAt, 5*time.Second)
	evs := h.events(t, store.EventPodLinkOpened)
	require.Len(t, evs, 1)
	require.Equal(t, "local:alice", evs[0].Actor)
	require.Contains(t, evs[0].Message, "port 8080")

	// The ticket: wrong port or pod burns it; it works once.
	path := h.ticketPath(t, l.URL)
	require.Equal(t, http.StatusNotFound, h.podsGet(t, strings.Replace(path, "/8080/", "/9090/", 1)).StatusCode)
	require.Equal(t, http.StatusNotFound, h.podsGet(t, path).StatusCode, "a mismatched try uses it up")

	l = decode[api.PodLink](t, h.link(t, h.aliceTok, h.pod.ID, 8080))
	resp = h.podsGet(t, h.ticketPath(t, l.URL))
	require.Equal(t, http.StatusSeeOther, resp.StatusCode)
	require.Equal(t, "/p/pod-aaaaaaaaaa/8080/", resp.Header.Get("Location"))
	require.Equal(t, "no-referrer", resp.Header.Get("Referrer-Policy"))
	sc := resp.Header.Get("Set-Cookie")
	require.Contains(t, sc, "hubpod_pod-aaaaaaaaaa_8080=")
	for _, attr := range []string{"Path=/p/pod-aaaaaaaaaa/8080/", "HttpOnly", "Secure", "SameSite=Lax", "Max-Age=43200"} {
		require.Contains(t, sc, attr)
	}
	require.Equal(t, http.StatusNotFound, h.podsGet(t, h.ticketPath(t, l.URL)).StatusCode, "single use")

	// An expired ticket.
	tok := h.srv.links.issue(podTicket{userID: h.alice.ID, podID: h.pod.ID, port: 8080, exp: time.Now().Add(-time.Second)}, time.Now().Add(-time.Minute))
	require.Equal(t, http.StatusNotFound, h.podsGet(t, "/p/pod-aaaaaaaaaa/8080/_hub/auth?ticket="+tok).StatusCode)
	require.Equal(t, http.StatusNotFound, h.podsGet(t, "/p/pod-aaaaaaaaaa/8080/_hub/auth").StatusCode)

	// Not running: 409.
	require.NoError(t, h.st.UpdatePodStatus(context.Background(), h.pod.ID, store.PodStatusUpdate{Phase: api.PodStopped}))
	resp = h.link(t, h.aliceTok, h.pod.ID, 8080)
	require.Equal(t, http.StatusConflict, resp.StatusCode)
	require.Equal(t, api.CodePodNotRunning, readAPIError(t, resp).Code)
}

func TestPodLinkProxy(t *testing.T) {
	h := newLinkHub(t)
	c := h.openLink(t, h.pod.ID, 8080)

	resp := h.podsGet(t, "/p/pod-aaaaaaaaaa/8080/a%2Fb/c?x=1&y=%2F", "Cookie", cookieHdr(c),
		"Cookie", h.aliceSession+"; _xsrf=abc; hubpod_pod-bbbbbbbbbb_8080=zz; username-x=1",
		"Authorization", "Bearer "+h.aliceTok, "X-Hub-Identity-User", "hub:local:mallory", "Impersonate-User", "root",
		"X-Forwarded-Host", "evil.example", "X-Forwarded-Prefix", "/evil")
	require.Equal(t, http.StatusOK, resp.StatusCode)
	got := h.app.last(t)
	require.Equal(t, "/svc/"+ids.PodNamespace(h.alice.ID)+"/pod-aaaaaaaaaa/8080/a%2Fb/c", got.URL.EscapedPath())
	require.Equal(t, "x=1&y=%2F", got.URL.RawQuery)
	require.Equal(t, "_xsrf=abc; username-x=1", got.Header.Get("Cookie"), "the app's cookies pass, the hub's don't")
	require.Empty(t, got.Header.Values("Authorization"))
	require.Empty(t, got.Header.Values("X-Hub-Identity-User"))
	require.Empty(t, got.Header.Values("Impersonate-User"))
	require.Equal(t, "localhost:8444", got.Header.Get("X-Forwarded-Host"))
	require.Equal(t, "https", got.Header.Get("X-Forwarded-Proto"))
	require.Equal(t, "/p/pod-aaaaaaaaaa/8080", got.Header.Get("X-Forwarded-Prefix"))
	require.Equal(t, []string{"_xsrf=new; Path=/"}, resp.Header.Values("Set-Cookie"), "hub cookie names are dropped")

	// Another Authorization scheme is the app's.
	h.podsGet(t, "/p/pod-aaaaaaaaaa/8080/", "Cookie", cookieHdr(c), "Authorization", "Basic YTpi")
	require.Equal(t, "Basic YTpi", h.app.last(t).Header.Get("Authorization"))

	// strip: Location gets the prefix.
	resp = h.podsGet(t, "/p/pod-aaaaaaaaaa/8080/redirect", "Cookie", cookieHdr(c))
	require.Equal(t, http.StatusFound, resp.StatusCode)
	require.Equal(t, "/p/pod-aaaaaaaaaa/8080/login", resp.Header.Get("Location"))

	// keep: the whole path; Location unchanged.
	k := h.openLink(t, h.pod.ID, 9090)
	resp = h.podsGet(t, "/p/pod-aaaaaaaaaa/9090/redirect", "Cookie", cookieHdr(k))
	require.Equal(t, "/svc/"+ids.PodNamespace(h.alice.ID)+"/pod-aaaaaaaaaa/9090/p/pod-aaaaaaaaaa/9090/redirect", h.app.last(t).URL.Path)
	require.Equal(t, "/login", resp.Header.Get("Location"))

	require.Equal(t, http.StatusBadRequest, h.podsGet(t, "/p/pod-aaaaaaaaaa/8080/a/%2e%2e/b", "Cookie", cookieHdr(c)).StatusCode)
	require.Equal(t, http.StatusPermanentRedirect, h.podsGet(t, "/p/pod-aaaaaaaaaa/8080").StatusCode)

	// The main origin never serves /p/.
	require.Equal(t, http.StatusNotFound, h.send(t, http.MethodGet, "/p/pod-aaaaaaaaaa/8080/", "", "Cookie", cookieHdr(c)).StatusCode)
	// The pods listener serves nothing else.
	for _, p := range []string{"/api/v1/auth/me", "/", "/ep/x/v1/models", "/agent/v1/desired"} {
		require.Equal(t, http.StatusNotFound, h.podsGet(t, p, "Authorization", "Bearer "+h.aliceTok).StatusCode, p)
	}
	require.Equal(t, http.StatusOK, h.podsGet(t, "/healthz").StatusCode)

	// Stopped: a 409 page.
	require.NoError(t, h.st.UpdatePodStatus(context.Background(), h.pod.ID, store.PodStatusUpdate{Phase: api.PodStopped}))
	resp = h.podsGet(t, "/p/pod-aaaaaaaaaa/8080/", "Cookie", cookieHdr(c))
	require.Equal(t, http.StatusConflict, resp.StatusCode)
	require.Contains(t, resp.Header.Get("Content-Type"), "text/html")
}

func TestPodLinkCookieChecks(t *testing.T) {
	h := newLinkHub(t)
	c := h.openLink(t, h.pod.ID, 8080)
	key, err := h.srv.podLinkKey(context.Background())
	require.NoError(t, err)
	get := func(path, cookie string) int {
		hdr := []string{}
		if cookie != "" {
			hdr = append(hdr, "Cookie", cookie)
		}
		return h.podsGet(t, path, hdr...).StatusCode
	}
	a := "/p/pod-aaaaaaaaaa/8080/"
	require.Equal(t, http.StatusOK, get(a, cookieHdr(c)))
	require.Equal(t, http.StatusNotFound, get(a, ""), "no cookie")
	require.Equal(t, http.StatusNotFound, get(a, h.aliceSession), "never a hub session")
	require.Equal(t, http.StatusNotFound, get(a, cookieHdr(c)+"x"), "tampered")
	p64, sig, _ := strings.Cut(c.Value, ".")
	forged := base64.RawURLEncoding.EncodeToString([]byte(h.bob.ID + "|" + h.pod.ID + "|8080|9999999999"))
	require.NotEqual(t, p64, forged)
	require.Equal(t, http.StatusNotFound, get(a, c.Name+"="+forged+"."+sig), "tampered payload")
	// Pod A's cookie under pod B's name, and for another port.
	require.Equal(t, http.StatusNotFound, get("/p/pod-bbbbbbbbbb/8080/", "hubpod_pod-bbbbbbbbbb_8080="+c.Value))
	require.Equal(t, http.StatusNotFound, get("/p/pod-aaaaaaaaaa/9090/", "hubpod_pod-aaaaaaaaaa_9090="+c.Value))
	// Another user's genuine cookie (bob signed for alice's pod): not the owner.
	bobs := signCookie(key, h.bob.ID, h.pod.ID, 8080, time.Now().Add(time.Hour))
	require.Equal(t, http.StatusNotFound, get(a, c.Name+"="+bobs))
	// Expired.
	old := signCookie(key, h.alice.ID, h.pod.ID, 8080, time.Now().Add(-time.Second))
	require.Equal(t, http.StatusNotFound, get(a, c.Name+"="+old))
	// The owner disabled: the cookie stops working.
	_, err = h.st.DisableUser(context.Background(), h.alice.ID)
	require.NoError(t, err)
	require.Equal(t, http.StatusNotFound, get(a, cookieHdr(c)))
}

func TestPodLinkJupyterAndWebSocket(t *testing.T) {
	h := newLinkHub(t)
	jup := h.runningPod(t, "pod-cccccccccc", h.alice, "jupyter-pytorch", []api.PodPort{{Port: 8888, Name: "jupyter"}})
	l := decode[api.PodLink](t, h.link(t, h.aliceTok, jup.ID, 8888))
	resp := h.podsGet(t, h.ticketPath(t, l.URL))
	require.Equal(t, http.StatusSeeOther, resp.StatusCode)
	require.Equal(t, "/p/pod-cccccccccc/8888/lab?token=0123456789abcdef0123456789abcdef", resp.Header.Get("Location"))
	jc := resp.Cookies()[0]
	h.podsGet(t, "/p/pod-cccccccccc/8888/lab", "Cookie", cookieHdr(jc))
	require.Equal(t, "/svc/"+ids.PodNamespace(h.alice.ID)+"/pod-cccccccccc/8888/p/pod-cccccccccc/8888/lab", h.app.last(t).URL.Path,
		"Jupyter's port is keep even when the stored port predates pathMode")

	c := h.openLink(t, h.pod.ID, 8080)
	ctx, cancel := context.WithTimeout(context.Background(), 5*time.Second)
	defer cancel()
	u, _ := url.Parse(h.pods.URL)
	conn, _, err := websocket.Dial(ctx, "ws://"+u.Host+"/p/pod-aaaaaaaaaa/8080/ws", &websocket.DialOptions{
		HTTPHeader: http.Header{"Cookie": {cookieHdr(c)}},
	})
	require.NoError(t, err)
	defer func() { _ = conn.CloseNow() }()
	require.NoError(t, conn.Write(ctx, websocket.MessageText, []byte("hi")))
	_, msg, err := conn.Read(ctx)
	require.NoError(t, err)
	require.Equal(t, "echo hi", string(msg))
}

// Spec 13 §10.2 item 1: a pod page (Origin https://<host>:8444) can't use the
// owner's session on the main origin.
func TestPodsOriginRejectedOnMainOrigin(t *testing.T) {
	h := newLinkHub(t)
	cookie := h.aliceSession
	resp := h.send(t, http.MethodPost, "/api/v1/pods/"+h.pod.ID+"/links", `{"port":8080}`,
		"Cookie", cookie, "Origin", podsOrigin, "Content-Type", "application/json")
	require.Equal(t, http.StatusForbidden, resp.StatusCode)
	resp = h.send(t, http.MethodPost, "/api/v1/pods/"+h.pod.ID+"/links", `{"port":8080}`,
		"Cookie", cookie, "Sec-Fetch-Site", "same-site", "Content-Type", "application/json")
	require.Equal(t, http.StatusForbidden, resp.StatusCode)
	resp = h.send(t, http.MethodGet, "/api/v1/pods/"+h.pod.ID+"/exec", "",
		"Cookie", cookie, "Origin", podsOrigin, "Connection", "Upgrade", "Upgrade", "websocket",
		"Sec-WebSocket-Version", "13", "Sec-WebSocket-Key", "dGhlIHNhbXBsZSBub25jZQ==")
	require.Equal(t, http.StatusForbidden, resp.StatusCode)
	// The same POST from the main origin works.
	resp = h.send(t, http.MethodPost, "/api/v1/pods/"+h.pod.ID+"/links", `{"port":8080}`,
		"Cookie", cookie, "Origin", "https://localhost:8443", "Content-Type", "application/json")
	require.Equal(t, http.StatusCreated, resp.StatusCode)
}
