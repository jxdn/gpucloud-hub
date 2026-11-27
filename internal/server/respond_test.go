package server

import (
	"net/http"
	"net/http/httptest"
	"strings"
	"testing"

	"github.com/stretchr/testify/require"
)

func TestDecodeJSON(t *testing.T) {
	type body struct {
		Name  string `json:"name"`
		Count int    `json:"count"`
	}
	tests := []struct {
		name       string
		in         string
		wantOK     bool
		wantStatus int
		wantMsg    string
	}{
		{"valid", `{"name":"edge-1","count":2}`, true, 0, ""},
		{"unknown fields allowed", `{"name":"edge-1","future":true}`, true, 0, ""},
		{"trailing whitespace", "{\"name\":\"x\"}\n\n", true, 0, ""},
		{"empty", ``, false, 400, "empty"},
		{"not json", `name=edge-1`, false, 400, "not valid JSON"},
		{"truncated", `{"name":"edge`, false, 400, "not valid JSON"},
		{"wrong type", `{"count":"two"}`, false, 400, "count\\\" must be int"},
		{"two values", `{"name":"a"}{"name":"b"}`, false, 400, "unexpected data"},
		{"trailing junk", `{"name":"a"} x`, false, 400, "unexpected data"},
		{"too large", `{"name":"` + strings.Repeat("a", maxBodyBytes) + `"}`, false, 413, "at most"},
	}
	for _, tt := range tests {
		t.Run(tt.name, func(t *testing.T) {
			rec := httptest.NewRecorder()
			req := httptest.NewRequest(http.MethodPost, "/", strings.NewReader(tt.in))
			var b body
			ok := decodeJSON(rec, req, &b)
			require.Equal(t, tt.wantOK, ok)
			if tt.wantOK {
				return
			}
			require.Equal(t, tt.wantStatus, rec.Code)
			require.Contains(t, rec.Body.String(), tt.wantMsg)
			require.Equal(t, "application/json; charset=utf-8", rec.Header().Get("Content-Type"))
			require.Equal(t, "nosniff", rec.Header().Get("X-Content-Type-Options"))
		})
	}
}
