// Package proxy builds the hub's inference proxy (spec 09 §7.4): requests to
// /ep/{endpointId}/* go through the cluster's tunnel to the agent's
// /svc/{namespace}/{service}/{port}/*, which forwards them to the model
// server's Service. The server package looks up the endpoint, authenticates
// the caller and answers the error cases; this package only rewrites and
// streams.
package proxy

import (
	"log"
	"net/http"
	"net/http/httputil"
	"strconv"
	"strings"
)

// EndpointPrefix is where the hub serves inference endpoints: /ep/{endpointId}/...
const EndpointPrefix = "/ep/"

// svcPrefix is the agent's service proxy (gpucloud-agent internal/handler/svc.go).
const svcPrefix = "/svc/"

// UpstreamPrefix is where the hub's internal upstream listener serves
// endpoints to LiteLLM: /upstream/{endpointId}/... (spec 12 §3.5).
const UpstreamPrefix = "/upstream/"

// Target is the in-cluster Service behind one inference endpoint.
type Target struct {
	Prefix     string // the incoming path prefix before {endpointId}; empty means EndpointPrefix
	EndpointID string // the {endpointId} in the incoming path
	Namespace  string // always hub-workloads; the agent refuses anything else
	Service    string // inf-{name}
	Port       int    // the Service port (8000 for every runtime)
}

// agentPath is the agent's path for the Service: /svc/{ns}/{svc}/{port}.
func (t Target) agentPath() string {
	return svcPrefix + t.Namespace + "/" + t.Service + "/" + strconv.Itoa(t.Port)
}

// Rest is what follows {prefix}{endpointId} in p, at least "/".
func (t Target) Rest(p string) string {
	prefix := t.Prefix
	if prefix == "" {
		prefix = EndpointPrefix
	}
	r, ok := strings.CutPrefix(p, prefix+t.EndpointID)
	if !ok || r == "" {
		return "/"
	}
	return r
}

// Rewrite maps {prefix}{endpointId}/<rest>?<query> to
// http://agent/svc/{ns}/{svc}/{port}/<rest>?<query>, keeping the escaped
// form of <rest>, and removes the caller's credentials and every X-Hub-*
// header: the model server must never see a hub token or session, nor a
// header the hub or agent would trust. Hop-by-hop and X-Forwarded-*
// headers are handled by httputil.ReverseProxy itself.
func (t Target) Rewrite(pr *httputil.ProxyRequest) {
	base := t.agentPath()
	pr.Out.URL.Scheme = "http"
	pr.Out.URL.Host = "agent"
	pr.Out.URL.Path = base + t.Rest(pr.In.URL.Path)
	pr.Out.URL.RawPath = ""
	if pr.In.URL.RawPath != "" {
		pr.Out.URL.RawPath = base + t.Rest(pr.In.URL.RawPath)
	}
	pr.Out.Host = ""
	StripCredentials(pr.Out.Header)
}

// StripCredentials removes Authorization, Cookie and every X-Hub-* header.
func StripCredentials(h http.Header) {
	for k := range h {
		ck := http.CanonicalHeaderKey(k)
		if ck == "Authorization" || ck == "Cookie" || strings.HasPrefix(ck, "X-Hub-") {
			delete(h, k)
		}
	}
}

// HasDotSegment reports whether the decoded path p has a "." or ".."
// segment. Such a path would leave the Service's prefix once the agent's
// router cleans it, so the hub refuses it instead of forwarding it.
func HasDotSegment(p string) bool {
	for seg := range strings.SplitSeq(p, "/") {
		if seg == "." || seg == ".." {
			return true
		}
	}
	return false
}

// New returns a reverse proxy for one request to t through transport (the
// cluster's tunnel). It flushes every write at once, so server-sent token
// streams reach the client as the model generates them (spec 09 §14), and
// passes responses through unchanged except for the headers HardenResponse
// sets. onError answers transport failures.
func New(t Target, transport http.RoundTripper, errLog *log.Logger,
	onError func(http.ResponseWriter, *http.Request, error)) *httputil.ReverseProxy {
	return &httputil.ReverseProxy{
		Rewrite:        t.Rewrite,
		Transport:      transport,
		FlushInterval:  -1,
		ErrorLog:       errLog,
		ErrorHandler:   onError,
		ModifyResponse: HardenResponse,
	}
}

// HardenResponse keeps a model server's response from acting on the hub's
// origin. /ep accepts the session cookie and is served on the same origin as
// the portal, so a model server's HTML (llama.cpp's built-in web UI, or a
// swapped image) must not run script as the visitor nor set cookies there:
// it drops Set-Cookie, replaces any Content-Security-Policy with "sandbox"
// (a unique opaque origin, no scripts, forms or popups) and sets
// X-Content-Type-Options: nosniff so a JSON or text body is never sniffed as
// HTML. ReverseProxy calls it before it writes the header, so streamed (SSE)
// responses get the same headers before their first flush.
func HardenResponse(resp *http.Response) error {
	resp.Header.Del("Set-Cookie")
	resp.Header.Set("Content-Security-Policy", "sandbox")
	resp.Header.Set("X-Content-Type-Options", "nosniff")
	return nil
}
