package server

import (
	"encoding/csv"
	"net/http"
	"net/url"
	"strconv"
	"testing"
	"time"

	"github.com/jxdn/gpucloud-api/api"
	"github.com/stretchr/testify/require"

	"github.com/jxdn/gpucloud-hub/internal/litellm"
	"github.com/jxdn/gpucloud-hub/internal/store"
)

const (
	uAlice = "u-aaaaaaaaaa"
	uBob   = "u-bbbbbbbbbb"
	tAlice = "t-aaaaaaaaaa"
	tBob   = "t-bbbbbbbbbb"
	epOne  = "ep-2222222222"
	epTwo  = "ep-3333333333"
	epGone = "ep-7777777777"
)

func m(req, failed, prompt, completion int64) litellm.Metrics {
	return litellm.Metrics{APIRequests: req, SuccessfulRequests: req - failed, FailedRequests: failed,
		PromptTokens: prompt, CompletionTokens: completion, TotalTokens: prompt + completion}
}

func keys(entries map[string]litellm.Metrics) map[string]litellm.KeyEntry {
	out := map[string]litellm.KeyEntry{}
	for h, mm := range entries {
		out[h] = litellm.KeyEntry{Metrics: mm}
	}
	return out
}

// usageDays is LiteLLM-shaped activity for two days: alice calls epOne with
// her token and from the portal, bob calls epTwo with his token, and a
// deleted endpoint and an unrouted call show up on day one.
func usageDays() []litellm.Day {
	aliceTok := litellm.KeyMetadata{KeyAlias: tAlice, UserID: uAlice}
	alicePortal := litellm.KeyMetadata{KeyAlias: "portal:" + uAlice, UserID: uAlice}
	bobTok := litellm.KeyMetadata{KeyAlias: tBob, UserID: uBob}
	return []litellm.Day{
		{Date: "2026-11-27", Metrics: m(100, 0, 1, 1)}, // before the range
		{
			Date:    "2026-11-28",
			Metrics: m(6, 1, 60, 30),
			Breakdown: litellm.Breakdown{
				ModelGroups: map[string]litellm.BreakdownEntry{
					epOne:  {Metrics: m(3, 0, 30, 15), Keys: keys(map[string]litellm.Metrics{"hA": m(2, 0, 20, 10), "hP": m(1, 0, 10, 5)})},
					epTwo:  {Metrics: m(2, 1, 20, 10), Keys: keys(map[string]litellm.Metrics{"hB": m(2, 1, 20, 10)})},
					epGone: {Metrics: m(1, 0, 10, 5), Keys: keys(map[string]litellm.Metrics{"hB": m(1, 0, 10, 5)})},
				},
				Models: map[string]litellm.BreakdownEntry{
					"openai/one": {Metrics: m(3, 0, 30, 15)},
					"openai/two": {Metrics: m(1, 0, 20, 10)},
					epTwo:        {Metrics: m(1, 1, 0, 0)}, // failed before routing: under the model_name
					"openai/old": {Metrics: m(1, 0, 10, 5)},
				},
				APIKeys: map[string]litellm.BreakdownEntry{
					"hA": {Metrics: m(2, 0, 20, 10), Metadata: aliceTok},
					"hP": {Metrics: m(1, 0, 10, 5), Metadata: alicePortal},
					"hB": {Metrics: m(3, 1, 30, 15), Metadata: bobTok},
				},
				Entities: map[string]litellm.BreakdownEntry{
					uAlice:       {Metrics: m(3, 0, 30, 15)},
					uBob:         {Metrics: m(3, 1, 30, 15)},
					"Unassigned": {Metrics: m(0, 0, 0, 0)},
				},
			},
		},
		{
			Date:    "2026-11-29",
			Metrics: m(1, 0, 4, 2),
			Breakdown: litellm.Breakdown{
				ModelGroups: map[string]litellm.BreakdownEntry{epOne: {Metrics: m(1, 0, 4, 2), Keys: keys(map[string]litellm.Metrics{"hA": m(1, 0, 4, 2)})}},
				Models:      map[string]litellm.BreakdownEntry{"openai/one": {Metrics: m(1, 0, 4, 2)}},
				APIKeys:     map[string]litellm.BreakdownEntry{"hA": {Metrics: m(1, 0, 4, 2), Metadata: aliceTok}},
				Entities:    map[string]litellm.BreakdownEntry{uAlice: {Metrics: m(1, 0, 4, 2)}},
			},
		},
	}
}

func usageNamesForTest() usageNameTables {
	ep := func(id, name string) store.Endpoint {
		var e store.Endpoint
		e.ID, e.Name, e.ClusterID, e.ClusterName = id, name, "c-aaaaaaaaaa", "edge-1"
		return e
	}
	return usageNameTables{
		endpoints: map[string]store.Endpoint{epOne: ep(epOne, "one"), epTwo: ep(epTwo, "two")},
		users:     map[string]string{uAlice: "local:alice", uBob: "local:bob"},
		tokens:    map[string]string{tAlice: "laptop"}, // bob's token was revoked
	}
}

func usageQ(t *testing.T, raw string) api.UsageQuery {
	t.Helper()
	v, err := url.ParseQuery("from=2026-11-28&to=2026-11-30&" + raw)
	require.NoError(t, err)
	q, err := api.ParseUsageQuery(v, time.Date(2026, 11, 29, 12, 0, 0, 0, time.UTC))
	require.NoError(t, err)
	return q
}

func build(t *testing.T, raw string) ([]api.UsageRow, api.UsageCounters) {
	t.Helper()
	rows, totals, err := buildUsage(usageQ(t, raw), usageDays(), usageNamesForTest())
	require.NoError(t, err)
	return rows, totals
}

func counters(req, failed, prompt, completion int64) api.UsageCounters {
	return api.UsageCounters{Requests: req, Errors: failed, PromptTokens: prompt, CompletionTokens: completion, TotalTokens: prompt + completion}
}

func TestBuildUsageByDay(t *testing.T) {
	rows, totals := build(t, "")
	require.Equal(t, []api.UsageRow{
		{Day: "2026-11-28", UsageCounters: counters(6, 1, 60, 30)},
		{Day: "2026-11-29", UsageCounters: counters(1, 0, 4, 2)},
	}, rows, "days outside the range are dropped")
	require.Equal(t, counters(7, 1, 64, 32), totals)
}

func TestBuildUsageByEndpoint(t *testing.T) {
	rows, totals := build(t, "groupBy=endpoint")
	require.Equal(t, []api.UsageRow{
		{EndpointID: epOne, EndpointName: "one", ClusterID: "c-aaaaaaaaaa", ClusterName: "edge-1", UsageCounters: counters(4, 0, 34, 17)},
		{EndpointID: epTwo, EndpointName: "two", ClusterID: "c-aaaaaaaaaa", ClusterName: "edge-1", UsageCounters: counters(2, 1, 20, 10)},
		{EndpointID: epGone, UsageCounters: counters(1, 0, 10, 5)}, // deleted: no names
	}, sortByEndpoint(rows))
	require.Equal(t, counters(7, 1, 64, 32), totals)
}

func sortByEndpoint(rows []api.UsageRow) []api.UsageRow {
	order := map[string]int{epOne: 0, epTwo: 1, epGone: 2}
	out := make([]api.UsageRow, len(rows))
	for _, r := range rows {
		out[order[r.EndpointID]] = r
	}
	return out
}

func TestBuildUsageByModel(t *testing.T) {
	rows, _ := build(t, "groupBy=model")
	require.Equal(t, []api.UsageRow{
		{Model: "old", UsageCounters: counters(1, 0, 10, 5)},
		{Model: "one", UsageCounters: counters(4, 0, 34, 17)},
		{Model: "two", UsageCounters: counters(2, 1, 20, 10)}, // "openai/two" plus the unrouted call under epTwo
	}, rows)
}

func TestBuildUsageByUserAndToken(t *testing.T) {
	rows, _ := build(t, "groupBy=day,user")
	require.Equal(t, []api.UsageRow{
		{Day: "2026-11-28", UsageCounters: counters(0, 0, 0, 0)}, // LiteLLM's "Unassigned"
		{Day: "2026-11-28", UserID: uAlice, Username: "local:alice", UsageCounters: counters(3, 0, 30, 15)},
		{Day: "2026-11-28", UserID: uBob, Username: "local:bob", UsageCounters: counters(3, 1, 30, 15)},
		{Day: "2026-11-29", UserID: uAlice, Username: "local:alice", UsageCounters: counters(1, 0, 4, 2)},
	}, rows)

	rows, _ = build(t, "groupBy=token")
	require.Equal(t, []api.UsageRow{
		{UserID: uAlice, Username: "local:alice", UsageCounters: counters(1, 0, 10, 5)}, // portal calls: no token
		{UserID: uAlice, Username: "local:alice", TokenID: tAlice, TokenName: "laptop", UsageCounters: counters(3, 0, 24, 12)},
		{UserID: uBob, Username: "local:bob", TokenID: tBob, UsageCounters: counters(3, 1, 30, 15)}, // revoked: no name
	}, rows)
}

// An endpointId filter picks the endpoint's model_groups entry in the hub.
func TestBuildUsageEndpointFilter(t *testing.T) {
	rows, totals := build(t, "endpointId="+epOne)
	require.Equal(t, []api.UsageRow{
		{Day: "2026-11-28", UsageCounters: counters(3, 0, 30, 15)},
		{Day: "2026-11-29", UsageCounters: counters(1, 0, 4, 2)},
	}, rows)
	require.Equal(t, counters(4, 0, 34, 17), totals)

	rows, _ = build(t, "endpointId="+epOne+"&groupBy=token")
	require.Equal(t, []api.UsageRow{
		{UserID: uAlice, Username: "local:alice", UsageCounters: counters(1, 0, 10, 5)},
		{UserID: uAlice, Username: "local:alice", TokenID: tAlice, TokenName: "laptop", UsageCounters: counters(3, 0, 24, 12)},
	}, rows)

	rows, _ = build(t, "endpointId="+epOne+"&groupBy=model")
	require.Equal(t, []api.UsageRow{{Model: "one", UsageCounters: counters(4, 0, 34, 17)}}, rows)
	rows, _ = build(t, "endpointId="+epGone+"&groupBy=model")
	require.Equal(t, []api.UsageRow{{Model: epGone, UsageCounters: counters(1, 0, 10, 5)}}, rows, "a deleted endpoint's ID stands in")
	rows, _ = build(t, "endpointId="+epTwo+"&groupBy=endpoint")
	require.Len(t, rows, 1)
	require.Equal(t, "two", rows[0].EndpointName)
	rows, _ = build(t, "endpointId="+epOne+"&groupBy=user")
	require.Equal(t, []api.UsageRow{{UserID: uAlice, Username: "local:alice", UsageCounters: counters(4, 0, 34, 17)}}, rows)

	rows, totals = build(t, "endpointId=ep-zzzzzzzzzz")
	require.Empty(t, rows)
	require.Zero(t, totals)
}

func TestBuildUsageRowCap(t *testing.T) {
	d := litellm.Day{Date: "2026-11-28", Breakdown: litellm.Breakdown{APIKeys: map[string]litellm.BreakdownEntry{}}}
	for i := range MaxUsageRows + 1 {
		d.Breakdown.APIKeys[strconv.Itoa(i)] = litellm.BreakdownEntry{Metadata: litellm.KeyMetadata{KeyAlias: tokenIDFor(i)}}
	}
	_, _, err := buildUsage(usageQ(t, "groupBy=token"), []litellm.Day{d}, usageNamesForTest())
	require.ErrorIs(t, err, errTooManyUsageRows)
}

// tokenIDFor returns a distinct valid token ID for i.
func tokenIDFor(i int) string {
	const alphabet = "abcdefghijklmnopqrstuvwxyz234567"
	b := []byte("t-aaaaaaaaaa")
	for p := len(b) - 1; i > 0; p-- {
		b[p] = alphabet[i%32]
		i /= 32
	}
	return string(b)
}

func TestUsageCSVText(t *testing.T) {
	for in, want := range map[string]string{
		"": "", "laptop": "laptop", "=1+2": "'=1+2", "+x": "'+x", "-x": "'-x", "@SUM(A1)": "'@SUM(A1)",
		"\tx": "'\tx", "\rx": "'\rx", "a=b": "a=b",
	} {
		require.Equal(t, want, csvText(in), in)
	}
}

// ---------- HTTP ----------

func TestUsageOff(t *testing.T) {
	h := newTestHub(t)
	resp := h.do(t, http.MethodGet, "/api/v1/usage", "")
	require.Equal(t, http.StatusServiceUnavailable, resp.StatusCode)
	require.Equal(t, api.CodeMeteringUnavailable, readAPIError(t, resp).Code)
	resp = h.do(t, http.MethodGet, "/api/v1/usage?groupBy=hour", "")
	require.Equal(t, http.StatusBadRequest, resp.StatusCode, "the query is checked first")
}

// Spec 12 §4: viewers and operators see their own usage only; admins see everyone's.
func TestUsageScope(t *testing.T) {
	h := newMeteredHub(t, newFakeOpenAI())
	h.litellm.activity = usageDays()
	viewer := h.addUser(t, "vera", api.RoleViewer)
	vtok := h.newToken(t, viewer.ID, "v")
	operator := h.addUser(t, "otto", api.RoleOperator)
	otok := h.newToken(t, operator.ID, "o")

	for _, tok := range []string{vtok, otok} {
		resp := h.send(t, http.MethodGet, "/api/v1/usage?userId="+h.admin.ID, "", "Authorization", "Bearer "+tok)
		require.Equal(t, http.StatusForbidden, resp.StatusCode)
		require.Equal(t, api.CodeForbidden, readAPIError(t, resp).Code)
		resp = h.send(t, http.MethodGet, "/api/v1/usage/export.csv?userId="+h.admin.ID, "", "Authorization", "Bearer "+tok)
		require.Equal(t, http.StatusForbidden, resp.StatusCode)
	}

	resp := h.send(t, http.MethodGet, "/api/v1/usage?groupBy=day,user", "", "Authorization", "Bearer "+vtok)
	require.Equal(t, http.StatusOK, resp.StatusCode)
	_ = decode[api.UsageResponse](t, resp)
	require.Equal(t, viewer.ID, h.litellm.activityQuery["user_id"], "forced to the caller")

	resp = h.send(t, http.MethodGet, "/api/v1/usage?userId="+viewer.ID, "", "Authorization", "Bearer "+vtok)
	require.Equal(t, http.StatusOK, resp.StatusCode, "naming yourself is fine")
	require.Equal(t, viewer.ID, h.litellm.activityQuery["user_id"])

	resp = h.do(t, http.MethodGet, "/api/v1/usage?from=2026-11-28&to=2026-11-30&model=tiny", "")
	require.Equal(t, http.StatusOK, resp.StatusCode)
	require.NotContains(t, h.litellm.activityQuery, "user_id", "admins see everyone")
	require.Equal(t, "openai/tiny", h.litellm.activityQuery["model"])
	require.Equal(t, "2026-11-28", h.litellm.activityQuery["start_date"])
	require.Equal(t, "2026-11-29", h.litellm.activityQuery["end_date"], "to is inclusive in LiteLLM, exclusive here")

	resp = h.do(t, http.MethodGet, "/api/v1/usage?from=2026-11-28&to=2026-11-30&userId="+uBob, "")
	got := decode[api.UsageResponse](t, resp)
	require.Equal(t, uBob, h.litellm.activityQuery["user_id"])
	require.Equal(t, time.Date(2026, 11, 28, 0, 0, 0, 0, time.UTC), got.From)
	require.Equal(t, time.Date(2026, 11, 30, 0, 0, 0, 0, time.UTC), got.To)
	require.Equal(t, []api.UsageGroupBy{api.UsageByDay}, got.GroupBy)
	require.Len(t, got.Rows, 2)
	require.Equal(t, counters(7, 1, 64, 32), got.Totals)
}

func TestUsageCSV(t *testing.T) {
	h := newMeteredHub(t, newFakeOpenAI())
	h.litellm.activity = usageDays()
	tok := h.newToken(t, h.admin.ID, "=HYPERLINK(evil)")
	h.litellm.activity[1].Breakdown.APIKeys["hA"] = litellm.BreakdownEntry{Metrics: m(2, 0, 20, 10),
		Metadata: litellm.KeyMetadata{KeyAlias: tokenIDOf(t, h.testHub, tok), UserID: h.admin.ID}}

	resp := h.do(t, http.MethodGet, "/api/v1/usage/export.csv?from=2026-11-28&to=2026-11-29&groupBy=day,token", "")
	require.Equal(t, http.StatusOK, resp.StatusCode)
	require.Equal(t, "text/csv; charset=utf-8", resp.Header.Get("Content-Type"))
	require.Equal(t, `attachment; filename="usage-20261128-20261128.csv"`, resp.Header.Get("Content-Disposition"))
	recs, err := csv.NewReader(resp.Body).ReadAll()
	require.NoError(t, err)
	require.Equal(t, []string{"day", "userId", "username", "tokenId", "tokenName",
		"requests", "errors", "promptTokens", "completionTokens", "totalTokens"}, recs[0])
	require.Len(t, recs, 4)
	var found bool
	for _, r := range recs[1:] {
		if r[3] == tokenIDOf(t, h.testHub, tok) {
			found = true
			require.Equal(t, "'=HYPERLINK(evil)", r[4], "escaped against CSV injection")
			require.Equal(t, []string{"2", "0", "20", "10", "30"}, r[5:])
		}
	}
	require.True(t, found)

	resp = h.do(t, http.MethodGet, "/api/v1/usage/export.csv?groupBy=endpoint", "")
	recs, err = csv.NewReader(resp.Body).ReadAll()
	require.NoError(t, err)
	require.Equal(t, []string{"endpointId", "endpointName", "clusterId", "clusterName",
		"requests", "errors", "promptTokens", "completionTokens", "totalTokens"}, recs[0])
}

func TestUsageLiteLLMDown(t *testing.T) {
	h := newMeteredHub(t, newFakeOpenAI())
	h.litellm.srv.Close()
	resp := h.do(t, http.MethodGet, "/api/v1/usage", "")
	require.Equal(t, http.StatusServiceUnavailable, resp.StatusCode)
	require.Equal(t, api.CodeMeteringUnavailable, readAPIError(t, resp).Code)
	require.NotContains(t, h.logs.String(), testMasterKey)
}
