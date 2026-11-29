package openai

import (
	"bytes"
	"io"
	"mime"
	"net/http"
	"strconv"
	"strings"
)

// Response limits.
const (
	// MaxJSONRewrite is the largest JSON response whose model is restored.
	// A larger one (big embeddings) passes through unchanged.
	MaxJSONRewrite = 4 << 20

	// maxSSEEvent bounds one server-sent event held back until it is
	// complete. A longer event (no model server sends one) ends rewriting
	// for the rest of the stream, which then passes through.
	maxSSEEvent = 1 << 20
)

// RestoreModel makes a 2xx response say model to instead of from in its
// top-level "model" field (spec 12 §3.4): LiteLLM answers with its model
// name, the endpoint ID, and clients expect the served model name. JSON
// bodies up to MaxJSONRewrite are rewritten whole; event streams event by
// event, each handed on as soon as it is complete, so tokens still stream.
// Anything else passes through unchanged. It is a ReverseProxy
// ModifyResponse step.
func RestoreModel(resp *http.Response, from, to string) error {
	if resp.StatusCode < 200 || resp.StatusCode > 299 || from == to {
		return nil
	}
	ct, _, _ := mime.ParseMediaType(resp.Header.Get("Content-Type"))
	switch {
	case ct == "text/event-stream":
		resp.Body = &sseRewriter{rc: resp.Body, from: from, to: to, scratch: make([]byte, 32<<10)}
		resp.ContentLength = -1
		resp.Header.Del("Content-Length")
	case ct == "application/json" || strings.HasSuffix(ct, "+json"):
		return restoreJSON(resp, from, to)
	}
	return nil
}

func restoreJSON(resp *http.Response, from, to string) error {
	head, err := io.ReadAll(io.LimitReader(resp.Body, MaxJSONRewrite+1))
	if err != nil {
		return err
	}
	if len(head) > MaxJSONRewrite {
		resp.Body = readCloser{io.MultiReader(bytes.NewReader(head), resp.Body), resp.Body}
		return nil
	}
	_ = resp.Body.Close()
	if out, ok := replaceModel(head, from, to); ok {
		head = out
	}
	resp.Body = io.NopCloser(bytes.NewReader(head))
	resp.ContentLength = int64(len(head))
	resp.Header.Set("Content-Length", strconv.Itoa(len(head)))
	return nil
}

type readCloser struct {
	io.Reader
	io.Closer
}

// sseRewriter passes an event stream through event by event, restoring the
// model in each event's JSON data.
type sseRewriter struct {
	rc       io.ReadCloser
	from, to string

	in       []byte // read, not yet split into events
	out      []byte // ready for the client
	scratch  []byte
	readErr  error // from rc, returned once out is empty
	passthru bool  // an event was too long: stop rewriting
}

func (s *sseRewriter) Read(p []byte) (int, error) {
	for len(s.out) == 0 {
		if s.readErr != nil {
			return 0, s.readErr
		}
		n, err := s.rc.Read(s.scratch)
		if s.passthru {
			s.out = append(s.out, s.scratch[:n]...)
		} else {
			s.in = append(s.in, s.scratch[:n]...)
			s.split(err != nil)
		}
		s.readErr = err
	}
	n := copy(p, s.out)
	s.out = s.out[n:]
	if len(s.out) == 0 {
		s.out = s.out[:0:0] // let a large backing array go
	}
	return n, nil
}

func (s *sseRewriter) Close() error { return s.rc.Close() }

// split moves every complete event from in to out, rewritten. At the end of
// the stream an unfinished event goes out as it is.
func (s *sseRewriter) split(atEOF bool) {
	for {
		n := eventLen(s.in, atEOF)
		if n == 0 {
			break
		}
		s.out = append(s.out, s.rewrite(s.in[:n])...)
		s.in = s.in[n:]
	}
	switch {
	case atEOF && len(s.in) > 0:
		s.out = append(s.out, s.in...)
		s.in = nil
	case len(s.in) > maxSSEEvent:
		s.out = append(s.out, s.in...)
		s.in = nil
		s.passthru = true
	case len(s.in) == 0:
		s.in = s.in[:0:0]
	}
}

// rewrite restores the model in an event with one data line holding a
// JSON object (what OpenAI-compatible servers send). Other events are
// returned unchanged.
func (s *sseRewriter) rewrite(ev []byte) []byte {
	start, end, lines := -1, -1, 0
	for pos := 0; pos < len(ev); {
		i := bytes.IndexAny(ev[pos:], "\r\n")
		lineEnd := len(ev)
		if i >= 0 {
			lineEnd = pos + i
		}
		if v, ok := bytes.CutPrefix(ev[pos:lineEnd], []byte("data:")); ok {
			lines++
			start, end = lineEnd-len(v), lineEnd
			if start < end && ev[start] == ' ' {
				start++
			}
		}
		if i < 0 {
			break
		}
		pos = lineEnd + 1
		if ev[lineEnd] == '\r' && pos < len(ev) && ev[pos] == '\n' {
			pos++
		}
	}
	if lines != 1 || !bytes.Contains(ev[start:end], []byte(`"model"`)) {
		return ev
	}
	out, ok := replaceModel(ev[start:end], s.from, s.to)
	if !ok {
		return ev
	}
	return splice(ev, start, end, out)
}

// eventLen returns the length of the first complete event in buf, through
// the blank line that ends it, or 0. Lines end with CRLF, LF or CR (the SSE
// spec); a CR at the end of buf may be the start of a CRLF, so it ends a
// line only at EOF.
func eventLen(buf []byte, atEOF bool) int {
	pos := 0
	for {
		i := bytes.IndexAny(buf[pos:], "\r\n")
		if i < 0 {
			return 0
		}
		i += pos
		next := i + 1
		if buf[i] == '\r' {
			switch {
			case i+1 < len(buf) && buf[i+1] == '\n':
				next = i + 2
			case i+1 == len(buf) && !atEOF:
				return 0
			}
		}
		if i == pos { // blank line: the event ends here
			return next
		}
		pos = next
	}
}
