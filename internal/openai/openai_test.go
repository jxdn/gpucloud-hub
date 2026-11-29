package openai

import (
	"encoding/json"
	"errors"
	"io"
	"net/http"
	"strconv"
	"strings"
	"testing"
	"testing/iotest"

	"github.com/stretchr/testify/require"
)

func TestSetModel(t *testing.T) {
	tests := []struct{ name, in, want string }{
		{"replace", `{"model":"tiny", "messages":[{"role":"user","content":"a  b"}],"temperature":0.70}`,
			`{"model":"ep-aaaaaaaaaa", "messages":[{"role":"user","content":"a  b"}],"temperature":0.70}`},
		{"whitespace kept", "\n { \"stream\" : true , \"model\" : \"x\" }\n",
			"\n { \"stream\" : true , \"model\" : \"ep-aaaaaaaaaa\" }\n"},
		{"missing", `{"prompt":"hi"}`, `{"prompt":"hi","model":"ep-aaaaaaaaaa"}`},
		{"empty object", `{}`, `{"model":"ep-aaaaaaaaaa"}`},
		{"not a string", `{"model":42,"seed":12345678901234567890}`, `{"model":"ep-aaaaaaaaaa","seed":12345678901234567890}`},
		{"last duplicate", `{"model":"a","model":"b"}`, `{"model":"a","model":"ep-aaaaaaaaaa"}`},
		{"nested model untouched", `{"x":{"model":"keep"},"model":"m"}`, `{"x":{"model":"keep"},"model":"ep-aaaaaaaaaa"}`},
	}
	for _, tt := range tests {
		t.Run(tt.name, func(t *testing.T) {
			out, err := SetModel([]byte(tt.in), "ep-aaaaaaaaaa")
			require.NoError(t, err)
			require.Equal(t, tt.want, string(out))
			require.True(t, json.Valid(out))
		})
	}
	for _, bad := range []string{``, `[]`, `"x"`, `{"model":"a"} x`, `{"model":`, `{}{}`, `model=a`} {
		_, err := SetModel([]byte(bad), "ep-aaaaaaaaaa")
		require.ErrorIs(t, err, ErrNotObject, "%q", bad)
	}
}

func respond(t *testing.T, status int, ctype string, body io.Reader) (*http.Response, string) {
	t.Helper()
	resp := &http.Response{StatusCode: status, Header: http.Header{"Content-Type": {ctype}}, Body: io.NopCloser(body), ContentLength: -1}
	require.NoError(t, RestoreModel(resp, "ep-aaaaaaaaaa", "tiny"))
	b, err := io.ReadAll(resp.Body)
	require.NoError(t, err)
	require.NoError(t, resp.Body.Close())
	return resp, string(b)
}

func TestRestoreModelJSON(t *testing.T) {
	in := `{"id":"x","created":1,"model":"ep-aaaaaaaaaa","choices":[{"message":{"content":"ep-aaaaaaaaaa"}}],"usage":{"prompt_tokens":1}}`
	resp, got := respond(t, 200, "application/json", iotest.OneByteReader(strings.NewReader(in)))
	require.Equal(t, strings.Replace(in, `"model":"ep-aaaaaaaaaa"`, `"model":"tiny"`, 1), got, "only the top-level model changes")
	require.Equal(t, int64(len(got)), resp.ContentLength)
	require.Equal(t, strconv.Itoa(len(got)), resp.Header.Get("Content-Length"))

	for name, body := range map[string]string{
		"other model":   `{"model":"someone-else"}`,
		"no model":      `{"object":"list"}`,
		"not json":      `oops`,
		"model numeric": `{"model":1}`,
	} {
		_, got := respond(t, 200, "application/json; charset=utf-8", strings.NewReader(body))
		require.Equal(t, body, got, name)
	}

	// Errors and other types pass through.
	errBody := `{"error":{"message":"model ep-aaaaaaaaaa failed"},"model":"ep-aaaaaaaaaa"}`
	_, got = respond(t, 400, "application/json", strings.NewReader(errBody))
	require.Equal(t, errBody, got)
	_, got = respond(t, 200, "text/plain", strings.NewReader(`{"model":"ep-aaaaaaaaaa"}`))
	require.Equal(t, `{"model":"ep-aaaaaaaaaa"}`, got)
}

func TestRestoreModelLargeJSONPassesThrough(t *testing.T) {
	big := `{"model":"ep-aaaaaaaaaa","data":"` + strings.Repeat("x", MaxJSONRewrite) + `"}`
	_, got := respond(t, 200, "application/json", strings.NewReader(big))
	require.Equal(t, len(big), len(got))
	require.True(t, strings.HasPrefix(got, `{"model":"ep-aaaaaaaaaa"`))
}

func TestRestoreModelJSONReadError(t *testing.T) {
	resp := &http.Response{StatusCode: 200, Header: http.Header{"Content-Type": {"application/json"}},
		Body: io.NopCloser(iotest.ErrReader(errors.New("tunnel closed")))}
	require.Error(t, RestoreModel(resp, "a", "b"))
	require.NoError(t, RestoreModel(&http.Response{StatusCode: 200, Header: http.Header{"Content-Type": {"application/json"}}}, "same", "same"))
}

func sse(sep string, data ...string) string {
	var b strings.Builder
	for _, d := range data {
		b.WriteString("data: " + d + sep + sep)
	}
	return b.String()
}

const (
	chunkIn  = `{"id":"c","object":"chat.completion.chunk","model":"ep-aaaaaaaaaa","choices":[{"index":0,"delta":{"content":"Hi"}}]}`
	chunkOut = `{"id":"c","object":"chat.completion.chunk","model":"tiny","choices":[{"index":0,"delta":{"content":"Hi"}}]}`
)

func TestRestoreModelSSE(t *testing.T) {
	for _, sep := range []string{"\n", "\r\n", "\r"} {
		in := sse(sep, chunkIn, chunkIn, "[DONE]")
		want := sse(sep, chunkOut, chunkOut, "[DONE]")
		for name, r := range map[string]io.Reader{
			"whole":    strings.NewReader(in),
			"one byte": iotest.OneByteReader(strings.NewReader(in)),
			"half":     iotest.HalfReader(strings.NewReader(in)),
		} {
			resp, got := respond(t, 200, "text/event-stream", r)
			require.Equal(t, want, got, "%s %q", name, sep)
			require.Equal(t, int64(-1), resp.ContentLength)
		}
	}
}

func TestRestoreModelSSEOtherEvents(t *testing.T) {
	in := ": keep-alive\n\n" +
		"event: message\nid: 1\ndata:" + chunkIn + "\n\n" + // no space after data:
		"retry: 100\n\n" +
		"data: {\"model\":\"ep-aaaaaaaaaa\",\ndata: \"x\":1}\n\n" + // two data lines: left alone
		"data: {\"model\":\"other\"}\n\n" +
		"data: not json\n\n" +
		"data: " + chunkIn // unfinished last event: passes through
	want := ": keep-alive\n\n" +
		"event: message\nid: 1\ndata:" + chunkOut + "\n\n" +
		"retry: 100\n\n" +
		"data: {\"model\":\"ep-aaaaaaaaaa\",\ndata: \"x\":1}\n\n" +
		"data: {\"model\":\"other\"}\n\n" +
		"data: not json\n\n" +
		"data: " + chunkIn
	_, got := respond(t, 200, "text/event-stream", strings.NewReader(in))
	require.Equal(t, want, got)
}

func TestRestoreModelSSEOverlongEvent(t *testing.T) {
	long := "data: " + strings.Repeat("x", 2*maxSSEEvent)
	in := long + "\n\n" + sse("\n", chunkIn)
	_, got := respond(t, 200, "text/event-stream", strings.NewReader(in))
	require.Equal(t, in, got, "after an overlong event everything passes through")
}

// stepReader hands out one chunk per Read and blocks until the test sends the next.
type stepReader struct{ chunks chan string }

func (s *stepReader) Read(p []byte) (int, error) {
	c, ok := <-s.chunks
	if !ok {
		return 0, io.EOF
	}
	return copy(p, c), nil
}

func (s *stepReader) Close() error { return nil }

func TestRestoreModelSSEHandsOutEachEventAtOnce(t *testing.T) {
	src := &stepReader{chunks: make(chan string)}
	resp := &http.Response{StatusCode: 200, Header: http.Header{"Content-Type": {"text/event-stream"}}, Body: src}
	require.NoError(t, RestoreModel(resp, "ep-aaaaaaaaaa", "tiny"))
	reads := make(chan string)
	go func() {
		buf := make([]byte, 64<<10)
		for {
			n, err := resp.Body.Read(buf)
			if n > 0 {
				reads <- string(buf[:n])
			}
			if err != nil {
				close(reads)
				return
			}
		}
	}()
	src.chunks <- "data: " + chunkIn + "\n\n"
	require.Equal(t, "data: "+chunkOut+"\n\n", <-reads, "a complete event goes out without waiting for more")
	src.chunks <- "data: " + chunkIn // half an event: held back
	src.chunks <- "\n\n"
	require.Equal(t, "data: "+chunkOut+"\n\n", <-reads)
	close(src.chunks)
	_, open := <-reads
	require.False(t, open)
	require.NoError(t, resp.Body.Close())
}

func TestEventLen(t *testing.T) {
	tests := []struct {
		in    string
		atEOF bool
		want  int
	}{
		{"", false, 0},
		{"data: x", false, 0},
		{"data: x\n", false, 0},
		{"data: x\n\n", false, 9},
		{"data: x\r\n\r\nrest", false, 11},
		{"data: x\r\r", false, 0},
		{"data: x\r\r", true, 9},
		{"data: x\r\rz", false, 9},
		{"\n", false, 1},
		{"a\nb\n\n", false, 5},
	}
	for _, tt := range tests {
		require.Equal(t, tt.want, eventLen([]byte(tt.in), tt.atEOF), "%q", tt.in)
	}
}
