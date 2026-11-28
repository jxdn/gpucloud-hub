package desired

import (
	"bytes"
	"encoding/json"
	"flag"
	"os"
	"path/filepath"
	"testing"
	"time"

	"github.com/jxdn/gpucloud-api/api"
	"github.com/stretchr/testify/require"
)

var update = flag.Bool("update", false, "rewrite the golden files in testdata/")

// Fixed fake values for stable golden files.
const (
	fakeMockImage = "hub-mockllm:v0.0.0-test"
	fakeClusterID = "c-abcdefghij"
	fakeEPID      = "ep-abcdefghij"
)

func testCatalog(t *testing.T) Catalog {
	t.Helper()
	c, err := NewCatalog(fakeMockImage)
	require.NoError(t, err)
	return c
}

// fakeEndpoint is a live endpoint with the runtime's default model, GPUs and
// one replica, plus status fields that rendering must ignore.
func fakeEndpoint(t *testing.T, c Catalog, runtime string) api.InferenceEndpoint {
	t.Helper()
	rt, ok := c.Lookup(runtime)
	require.True(t, ok, runtime)
	ts := time.Date(2026, 11, 28, 10, 0, 0, 0, time.UTC)
	return api.InferenceEndpoint{
		ID:          fakeEPID,
		ClusterID:   fakeClusterID,
		ClusterName: "dev",
		Name:        "demo",
		Runtime:     runtime,
		Model:       rt.ModelHint,
		GPUs:        rt.DefaultGPUs,
		Replicas:    1,
		Phase:       api.PhaseReady,
		URL:         "https://hub.example.test/ep/" + fakeEPID + "/v1",
		CreatedAt:   ts,
		UpdatedAt:   ts,
	}
}

// pretty renders ep and returns its objects as an indented JSON array.
func pretty(t *testing.T, objs []json.RawMessage) []byte {
	t.Helper()
	raw, err := json.Marshal(objs)
	require.NoError(t, err)
	var b bytes.Buffer
	require.NoError(t, json.Indent(&b, raw, "", "  "))
	b.WriteByte('\n')
	return b.Bytes()
}

func checkGolden(t *testing.T, name string, got []byte) {
	t.Helper()
	path := filepath.Join("testdata", name)
	if *update {
		require.NoError(t, os.WriteFile(path, got, 0o644))
	}
	want, err := os.ReadFile(path)
	require.NoError(t, err, "run go test ./internal/desired -update to create it")
	require.Equal(t, string(want), string(got), "rendered objects differ from %s (regenerate with -update)", path)
}

// decode parses one rendered object into a generic map.
func decode(t *testing.T, raw json.RawMessage) map[string]any {
	t.Helper()
	var m map[string]any
	require.NoError(t, json.Unmarshal(raw, &m))
	return m
}

// dig walks nested maps and lists: string keys for maps, ints for lists.
func dig(t *testing.T, v any, path ...any) any {
	t.Helper()
	for _, p := range path {
		switch k := p.(type) {
		case string:
			m, ok := v.(map[string]any)
			require.True(t, ok, "want a map at %v, got %T", p, v)
			v = m[k]
		case int:
			l, ok := v.([]any)
			require.True(t, ok, "want a list at %v, got %T", p, v)
			require.Less(t, k, len(l))
			v = l[k]
		}
	}
	return v
}
