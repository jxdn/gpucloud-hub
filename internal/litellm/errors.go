package litellm

import (
	"bytes"
	"encoding/json"
	"net/http"
	"regexp"
	"strings"
)

// MaxErrorBody is the largest LiteLLM error body CleanError rewrites;
// larger ones pass through.
const MaxErrorBody = 1 << 20

// Patterns of LiteLLM's error wording (seen on the pinned 1.108.9).
var (
	// Leading exception names: "litellm.BadRequestError: ",
	// "ContextWindowExceededError: ", "OpenAIException - ", repeated.
	errPrefix = regexp.MustCompile(`^(?:litellm\.[A-Za-z]+:\s*|[A-Za-z]+(?:Error|Exception)(?::\s*|\s+-\s+))`)
	// The upstream answer in Python repr: "Error code: 400 - {...}".
	errCodePrefix = regexp.MustCompile(`^Error code: \d{3} - `)
	reprMessage   = regexp.MustCompile(`'message': (?:"((?:[^"\\]|\\.)*)"|'((?:[^'\\]|\\.)*)')`)
	reprError     = regexp.MustCompile(`'error': (?:"((?:[^"\\]|\\.)*)"|'((?:[^'\\]|\\.)*)')`)
	// Routing lines LiteLLM appends.
	errRoutingLine = regexp.MustCompile(`^(?:model=\S+\. .*fallbacks=|Set 'context_window_fallback'|LiteLLM: |Received Model Group=|Available Model Group Fallbacks=)`)
	// All deployments of the model are cooling down.
	errCooldown   = regexp.MustCompile(`No deployments available for selected model(?:, [Tt]ry again in (\d+) seconds)?`)
	errNoSuchName = regexp.MustCompile(`Invalid model name passed in model=`)
)

// IsAuthError reports whether a 401 body is LiteLLM refusing the virtual
// key itself ("Authentication Error, ..."), as opposed to an upstream 401
// it passes on.
func IsAuthError(body []byte) bool {
	var e struct {
		Error struct {
			Message string `json:"message"`
		} `json:"error"`
	}
	return json.Unmarshal(body, &e) == nil && strings.HasPrefix(e.Error.Message, "Authentication Error")
}

// CleanError rewrites a LiteLLM error body for the client (spec 12 §3.4):
// it keeps the OpenAI format and every field but provider_specific_fields
// (a copy of the raw message), and reduces error.message to what the model
// server said, without LiteLLM's exception names, model groups,
// deployments, fallbacks or cooldowns, and with the endpoint ID replaced by
// the served model name. A cooldown's type becomes rate_limit_error.
// ok is false (pass the body through) when it isn't an OpenAI error object.
func CleanError(body []byte, endpointID, servedName string, status int) (out []byte, ok bool) {
	if len(body) > MaxErrorBody {
		return nil, false
	}
	var outer map[string]json.RawMessage
	if json.Unmarshal(body, &outer) != nil {
		return nil, false
	}
	var inner map[string]json.RawMessage
	if json.Unmarshal(outer["error"], &inner) != nil || inner == nil {
		return nil, false
	}
	var msg string
	if json.Unmarshal(inner["message"], &msg) != nil {
		return nil, false
	}
	var typ string
	_ = json.Unmarshal(inner["type"], &typ)

	msg, cooldown := cleanMessage(msg, endpointID, servedName)
	if msg == "" {
		msg = http.StatusText(status)
	}
	if cooldown {
		typ = "rate_limit_error"
	}
	set := func(k string, v any) {
		inner[k], _ = marshal(v)
	}
	set("message", msg)
	if typ != "" {
		set("type", typ)
	}
	delete(inner, "provider_specific_fields")
	var err error
	if outer["error"], err = marshal(inner); err != nil {
		return nil, false
	}
	if out, err = marshal(outer); err != nil {
		return nil, false
	}
	return out, true
}

// marshal is json.Marshal without escaping <, > and & (as Python's json does
// not, so messages stay readable).
func marshal(v any) ([]byte, error) {
	var buf bytes.Buffer
	enc := json.NewEncoder(&buf)
	enc.SetEscapeHTML(false)
	if err := enc.Encode(v); err != nil {
		return nil, err
	}
	return bytes.TrimRight(buf.Bytes(), "\n"), nil
}

// cleanMessage is CleanError's message rewrite; cooldown reports a cooldown.
func cleanMessage(msg, endpointID, servedName string) (string, bool) {
	if m := errCooldown.FindStringSubmatch(msg); m != nil {
		wait := "shortly"
		if m[1] != "" {
			wait = "in " + m[1] + " seconds"
		}
		return "the model server is temporarily unavailable after errors; try again " + wait, true
	}
	if errNoSuchName.MatchString(msg) {
		return "this endpoint's model is not registered with the metering add-on yet; try again shortly", false
	}

	var kept []string
	for line := range strings.SplitSeq(msg, "\n") {
		line = strings.TrimSpace(line)
		if line == "" || errRoutingLine.MatchString(line) {
			continue
		}
		kept = append(kept, line)
	}
	msg = strings.Join(kept, " ")
	for {
		next := errPrefix.ReplaceAllString(msg, "")
		if next == msg {
			break
		}
		msg = next
	}
	if rest, ok := strings.CutPrefix(msg, errCodePrefix.FindString(msg)); ok && rest != msg {
		msg = fromRepr(rest)
	}
	if endpointID != "" && servedName != "" {
		msg = strings.ReplaceAll(msg, endpointID, servedName)
	}
	return strings.TrimSpace(msg), false
}

// fromRepr picks the message out of the upstream's error body as LiteLLM
// prints it (a Python dict repr), or returns s when it finds none.
func fromRepr(s string) string {
	for _, re := range []*regexp.Regexp{reprMessage, reprError} {
		if m := re.FindStringSubmatch(s); m != nil {
			v := m[1] + m[2]
			return strings.NewReplacer(`\"`, `"`, `\'`, `'`, `\\`, `\`).Replace(v)
		}
	}
	return s
}
