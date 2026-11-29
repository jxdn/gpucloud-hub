package litellm

import (
	"encoding/json"
	"os"
	"path/filepath"
	"strings"
	"testing"
)

// The bodies in testdata/errors were captured from LiteLLM 1.108.9 (the
// pinned image) in front of a fake model server, one per kind of failure.
func readErrorBody(t *testing.T, name string) []byte {
	t.Helper()
	b, err := os.ReadFile(filepath.Join("testdata", "errors", name+".json"))
	if err != nil {
		t.Fatal(err)
	}
	return []byte(strings.TrimSpace(string(b)))
}

type openAIError struct {
	Error map[string]any `json:"error"`
}

func TestCleanErrorCaptured(t *testing.T) {
	cases := []struct {
		file, endpointID, served string
		status                   int
		msg, typ, code           string
	}{
		{
			file: "context-window", endpointID: "ep-bbbbbbbbbb", served: "qwen-small", status: 400,
			msg: "This model's maximum context length is 2048 tokens. However, you requested 4000 tokens.",
			typ: "invalid_request_error", code: "400",
		},
		{ // the model server's body, as LiteLLM prints it with Python repr
			file: "context-window-repr", endpointID: "ep-bbbbbbbbbb", served: "qwen-small", status: 400,
			msg: "This model's maximum context length is 2048 tokens. However, you requested 4000 tokens.",
			typ: "invalid_request_error", code: "400",
		},
		{ // the hub's own 503 through the upstream listener: the ID becomes the served name
			file: "upstream-503", endpointID: "ep-aaaaaaaaaa", served: "qwen-small", status: 503,
			msg: `inference endpoint "qwen-small" is not ready: phase Deploying`,
			typ: "internal_server_error", code: "503",
		},
		{
			file: "upstream-500", endpointID: "ep-iiiiiiiiii", served: "qwen-small", status: 500,
			msg: "internal error", typ: "internal_server_error", code: "500",
		},
		{ // LiteLLM could not reach the upstream listener
			file: "connection-error", endpointID: "ep-dddddddddd", served: "qwen-small", status: 500,
			msg: "Connection error.", typ: "internal_server_error", code: "500",
		},
		{
			file: "unknown-model", endpointID: "ep-zzzzzzzzzz", served: "qwen-small", status: 400,
			msg: "this endpoint's model is not registered with the metering add-on yet; try again shortly",
			typ: "invalid_request_error", code: "400",
		},
		{
			file: "cooldown", endpointID: "ep-kkkkkkkkkk", served: "qwen-small", status: 429,
			msg: "the model server is temporarily unavailable after errors; try again in 5 seconds",
			typ: "rate_limit_error", code: "429",
		},
	}
	for _, c := range cases {
		t.Run(c.file, func(t *testing.T) {
			in := readErrorBody(t, c.file)
			out, ok := CleanError(in, c.endpointID, c.served, c.status)
			if !ok {
				t.Fatalf("CleanError(%s) not ok", in)
			}
			var got openAIError
			if err := json.Unmarshal(out, &got); err != nil {
				t.Fatalf("output %s: %v", out, err)
			}
			if got.Error["message"] != c.msg {
				t.Errorf("message = %q, want %q", got.Error["message"], c.msg)
			}
			if got.Error["type"] != c.typ || got.Error["code"] != c.code {
				t.Errorf("type, code = %v, %v; want %s, %s", got.Error["type"], got.Error["code"], c.typ, c.code)
			}
			if v, ok := got.Error["param"]; !ok || v != nil {
				t.Errorf("param = %v (present %v), want null", v, ok)
			}
			if _, ok := got.Error["provider_specific_fields"]; ok {
				t.Error("provider_specific_fields kept")
			}
			for _, leak := range []string{"litellm", "LiteLLM", "model group", "deployment", "cooldown", "fallback", c.endpointID} {
				if strings.Contains(string(out), leak) {
					t.Errorf("output %s contains %q", out, leak)
				}
			}
		})
	}
}

func TestCleanErrorPassThrough(t *testing.T) {
	for name, body := range map[string]string{
		"not JSON":     "upstream connect error or disconnect/reset before headers",
		"no error":     `{"detail":"Not Found"}`,
		"error string": `{"error":"boom"}`,
		"no message":   `{"error":{"type":"x"}}`,
		"array":        `[1,2]`,
		"too large":    `{"error":{"message":"` + strings.Repeat("x", MaxErrorBody) + `"}}`,
	} {
		if out, ok := CleanError([]byte(body), "ep-aaaaaaaaaa", "m", 500); ok {
			t.Errorf("%s: rewritten to %s", name, out)
		}
	}
}

func TestCleanErrorKeepsFields(t *testing.T) {
	in := `{"error":{"message":"litellm.BadRequestError: OpenAIException - bad <input> for ep-aaaaaaaaaa","type":"invalid_request_error","param":"messages","code":"400","extra":1},"other":true}`
	out, ok := CleanError([]byte(in), "ep-aaaaaaaaaa", "qwen-small", 400)
	if !ok {
		t.Fatal("not ok")
	}
	want := `{"error":{"code":"400","extra":1,"message":"bad <input> for qwen-small","param":"messages","type":"invalid_request_error"},"other":true}`
	if string(out) != want {
		t.Errorf("got  %s\nwant %s", out, want)
	}
	// An empty message after cleaning falls back to the status text.
	out, _ = CleanError([]byte(`{"error":{"message":"litellm.InternalServerError: "}}`), "", "", 502)
	if !strings.Contains(string(out), `"message":"Bad Gateway"`) {
		t.Errorf("empty message: %s", out)
	}
}

func TestIsAuthError(t *testing.T) {
	if !IsAuthError(readErrorBody(t, "bad-key")) {
		t.Error("LiteLLM's invalid-key 401 not recognized")
	}
	if IsAuthError(readErrorBody(t, "upstream-listener-401")) {
		t.Error("a 401 passed on from upstream taken for LiteLLM's own")
	}
	if IsAuthError([]byte("Authentication Error")) {
		t.Error("non-JSON body recognized")
	}
}
