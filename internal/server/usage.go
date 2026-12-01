package server

import (
	"cmp"
	"context"
	"encoding/csv"
	"errors"
	"fmt"
	"net/http"
	"slices"
	"strconv"
	"strings"
	"time"

	"github.com/jxdn/gpucloud-api/api"
	"github.com/jxdn/gpucloud-api/ids"

	"github.com/jxdn/gpucloud-hub/internal/auth"
	"github.com/jxdn/gpucloud-hub/internal/litellm"
	"github.com/jxdn/gpucloud-hub/internal/store"
)

// Token usage API (spec 12 §4): GET /api/v1/usage and
// /api/v1/usage/export.csv, read from LiteLLM's daily activity
// (/user/daily/activity), per UTC day:
//   - endpoint: the model_groups breakdown (LiteLLM's model_name is the endpoint ID);
//   - model: the models breakdown ("openai/<served name>", prefix stripped);
//   - user: the entities breakdown (LiteLLM's user_id is the hub user ID);
//   - token: the api_keys breakdown; the key alias is the token ID, or
//     portal:<userId> for portal calls (tokenId empty). LiteLLM keeps the
//     alias of a deleted key, so revoked tokens keep their usage.
//
// An endpointId filter selects that endpoint's model_groups entry in the
// hub; model and userId filters go to LiteLLM. Counts include failed calls
// (errors), which LiteLLM records with an estimated prompt token count.
// LiteLLM writes spend in batches: a call shows up about 10 s later.
//
// usageScope decides whose usage a caller sees; the handlers only query.

// MaxUsageRows bounds one usage answer; more is a 400 asking for a shorter
// range or fewer dimensions.
const MaxUsageRows = 50_000

// usageTimeout bounds the LiteLLM query of one usage request.
const usageTimeout = 30 * time.Second

var errTooManyUsageRows = errors.New("too many usage rows")

// usageScope limits everyone but admins to their own usage (spec 12 §4):
// it forces userId to the caller and answers 403 when the query names
// another user. Admins see everyone's.
func (s *Server) usageScope(next http.Handler) http.Handler {
	return http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		p := auth.PrincipalFrom(r.Context())
		if p == nil {
			writeError(w, http.StatusUnauthorized, api.CodeUnauthenticated, "authentication required")
			return
		}
		if auth.Can(p.Role, auth.ActionAdmin) {
			next.ServeHTTP(w, r)
			return
		}
		q := r.URL.Query()
		for _, id := range q["userId"] {
			if id != p.UserID {
				writeError(w, http.StatusForbidden, api.CodeForbidden, "only admins can see other users' usage")
				return
			}
		}
		q.Set("userId", p.UserID)
		r2 := r.Clone(r.Context())
		r2.URL.RawQuery = q.Encode()
		next.ServeHTTP(w, r2)
	})
}

// queryUsage parses the query and reads the usage, answering errors itself.
func (s *Server) queryUsage(w http.ResponseWriter, r *http.Request) (api.UsageQuery, []api.UsageRow, api.UsageCounters, bool) {
	q, err := api.ParseUsageQuery(r.URL.Query(), time.Now())
	if err != nil {
		writeError(w, http.StatusBadRequest, api.CodeValidation, err.Error())
		return q, nil, api.UsageCounters{}, false
	}
	if s.meter == nil {
		writeError(w, http.StatusServiceUnavailable, api.CodeMeteringUnavailable,
			"usage metering is not enabled: the hub runs without the LiteLLM add-on (HUB_LITELLM_URL)")
		return q, nil, api.UsageCounters{}, false
	}
	ctx, cancel := context.WithTimeout(r.Context(), usageTimeout)
	defer cancel()
	aq := litellm.ActivityQuery{From: q.From, To: q.To.AddDate(0, 0, -1), UserID: q.UserID}
	if q.Model != "" {
		aq.Model = litellm.ModelName(q.Model)
	}
	days, err := s.meter.Client().DailyActivity(ctx, aq)
	if err != nil {
		s.log.WarnContext(r.Context(), "reading usage from LiteLLM failed",
			"request_id", RequestID(r.Context()), "error", err)
		writeError(w, http.StatusServiceUnavailable, api.CodeMeteringUnavailable,
			"usage can't be read: LiteLLM is not available; try again shortly or ask an administrator to check the add-on")
		return q, nil, api.UsageCounters{}, false
	}
	names, err := s.usageNames(ctx)
	if err != nil {
		s.internalError(w, r, err)
		return q, nil, api.UsageCounters{}, false
	}
	rows, totals, err := buildUsage(q, days, names)
	if errors.Is(err, errTooManyUsageRows) {
		writeError(w, http.StatusBadRequest, api.CodeValidation,
			fmt.Sprintf("the result has more than %d rows: use a shorter range or group by day only", MaxUsageRows))
		return q, nil, api.UsageCounters{}, false
	}
	return q, rows, totals, true
}

func (s *Server) listUsage(w http.ResponseWriter, r *http.Request) {
	q, rows, totals, ok := s.queryUsage(w, r)
	if !ok {
		return
	}
	writeJSON(w, http.StatusOK, api.UsageResponse{From: q.From, To: q.To, GroupBy: q.GroupBy, Rows: rows, Totals: totals})
}

// exportUsage answers the same rows as CSV: the group columns of the
// requested dimensions, then the counters. There is no totals row.
func (s *Server) exportUsage(w http.ResponseWriter, r *http.Request) {
	q, rows, _, ok := s.queryUsage(w, r)
	if !ok {
		return
	}
	cols := usageCSVColumns(q)
	h := w.Header()
	h.Set("Content-Type", "text/csv; charset=utf-8")
	h.Set("Content-Disposition", fmt.Sprintf(`attachment; filename="usage-%s-%s.csv"`,
		q.From.Format("20060102"), q.To.AddDate(0, 0, -1).Format("20060102")))
	h.Set("Cache-Control", "no-store")
	h.Set("X-Content-Type-Options", "nosniff")
	w.WriteHeader(http.StatusOK)

	cw := csv.NewWriter(w)
	_ = cw.Write(cols)
	rec := make([]string, len(cols))
	for _, row := range rows {
		for i, c := range cols {
			rec[i] = usageCSVValue(row, c)
		}
		_ = cw.Write(rec)
	}
	cw.Flush()
}

// usageNameTables resolve IDs to the names usage rows show, for objects
// that still exist.
type usageNameTables struct {
	endpoints map[string]store.Endpoint
	external  map[string]store.ExternalEndpoint // spec 12 §8.3
	users     map[string]string                 // ID -> "<provider>:<username>"
	tokens    map[string]string                 // ID -> name
}

func (s *Server) usageNames(ctx context.Context) (usageNameTables, error) {
	n := usageNameTables{endpoints: map[string]store.Endpoint{}, external: map[string]store.ExternalEndpoint{},
		users: map[string]string{}, tokens: map[string]string{}}
	eps, err := s.store.ListEndpoints(ctx, "")
	if err != nil {
		return n, err
	}
	for _, e := range eps {
		n.endpoints[e.ID] = e
	}
	exts, err := s.store.ListExternalEndpoints(ctx)
	if err != nil {
		return n, err
	}
	for _, e := range exts {
		n.external[e.ID] = e
	}
	users, err := s.store.ListUsers(ctx)
	if err != nil {
		return n, err
	}
	for _, u := range users {
		n.users[u.ID] = store.UserActor(u.ProviderID, u.Username)
	}
	toks, err := s.store.ListAPITokens(ctx, "")
	if err != nil {
		return n, err
	}
	for _, t := range toks {
		n.tokens[t.ID] = t.Name
	}
	return n, nil
}

// usageKey is one usage row's group: the fields of the requested dimensions.
type usageKey struct {
	day, endpointID, model, userID, tokenID string
}

type usageEntry struct {
	key usageKey
	m   litellm.Metrics
}

// buildUsage turns LiteLLM's daily activity into usage rows for q (see the
// top of this file), with names from the hub, sorted by the group fields
// in api.UsageGroupBys order.
func buildUsage(q api.UsageQuery, days []litellm.Day, names usageNameTables) ([]api.UsageRow, api.UsageCounters, error) {
	sums := map[usageKey]*litellm.Metrics{}
	for _, d := range days {
		t, err := time.Parse(time.DateOnly, d.Date)
		if err != nil || t.Before(q.From) || !t.Before(q.To) {
			continue
		}
		for _, e := range usageEntries(q, d, names) {
			if q.Has(api.UsageByDay) {
				e.key.day = d.Date
			}
			m := sums[e.key]
			if m == nil {
				if len(sums) >= MaxUsageRows {
					return nil, api.UsageCounters{}, errTooManyUsageRows
				}
				m = &litellm.Metrics{}
				sums[e.key] = m
			}
			m.Add(e.m)
		}
	}

	rows := make([]api.UsageRow, 0, len(sums))
	var totals api.UsageCounters
	for k, m := range sums {
		row := api.UsageRow{Day: k.day, EndpointID: k.endpointID, Model: k.model, UserID: k.userID, TokenID: k.tokenID,
			UsageCounters: api.UsageCounters{
				Requests: m.APIRequests, Errors: m.FailedRequests,
				PromptTokens: m.PromptTokens, CompletionTokens: m.CompletionTokens, TotalTokens: m.TotalTokens,
			}}
		if e, ok := names.external[k.endpointID]; ok {
			row.EndpointName, row.ClusterName = e.Name, externalClusterName
		}
		if e, ok := names.endpoints[k.endpointID]; ok {
			row.EndpointName, row.ClusterID, row.ClusterName = e.Name, e.ClusterID, e.ClusterName
		}
		row.Username = names.users[k.userID]
		row.TokenName = names.tokens[k.tokenID]
		rows = append(rows, row)
		addCounters(&totals, row.UsageCounters)
	}
	slices.SortFunc(rows, func(a, b api.UsageRow) int {
		return cmp.Or(cmp.Compare(a.Day, b.Day), cmp.Compare(a.EndpointID, b.EndpointID), cmp.Compare(a.Model, b.Model),
			cmp.Compare(a.UserID, b.UserID), cmp.Compare(a.TokenID, b.TokenID))
	})
	return rows, totals, nil
}

func addCounters(t *api.UsageCounters, c api.UsageCounters) {
	t.Requests += c.Requests
	t.Errors += c.Errors
	t.PromptTokens += c.PromptTokens
	t.CompletionTokens += c.CompletionTokens
	t.TotalTokens += c.TotalTokens
}

// usageEntries splits one day by q's dimension (other than day).
func usageEntries(q api.UsageQuery, d litellm.Day, names usageNameTables) []usageEntry {
	b := d.Breakdown
	dim := q.Dimension()
	if q.EndpointID != "" {
		g, ok := b.ModelGroups[q.EndpointID]
		if !ok {
			return nil
		}
		switch dim {
		case api.UsageByEndpoint:
			return []usageEntry{{usageKey{endpointID: q.EndpointID}, g.Metrics}}
		case api.UsageByModel: // one endpoint serves one model name
			return []usageEntry{{usageKey{model: servedModel(q.EndpointID, names)}, g.Metrics}}
		case api.UsageByUser, api.UsageByToken:
			out := make([]usageEntry, 0, len(g.Keys))
			for hash, k := range g.Keys {
				meta := k.Metadata
				if top, ok := b.APIKeys[hash]; ok {
					meta = top.Metadata
				}
				out = append(out, usageEntry{keyOf(dim, meta), k.Metrics})
			}
			return out
		default:
			return []usageEntry{{usageKey{}, g.Metrics}}
		}
	}
	var out []usageEntry
	switch dim {
	case api.UsageByEndpoint:
		for id, g := range b.ModelGroups {
			out = append(out, usageEntry{usageKey{endpointID: id}, g.Metrics})
		}
	case api.UsageByModel:
		for name, g := range b.Models {
			out = append(out, usageEntry{usageKey{model: modelOf(name, names)}, g.Metrics})
		}
	case api.UsageByUser:
		for id, g := range b.Entities {
			if !ids.IsUserID(id) {
				id = "" // LiteLLM's "Unassigned"
			}
			out = append(out, usageEntry{usageKey{userID: id}, g.Metrics})
		}
	case api.UsageByToken:
		for _, g := range b.APIKeys {
			out = append(out, usageEntry{keyOf(dim, g.Metadata), g.Metrics})
		}
	default:
		out = append(out, usageEntry{usageKey{}, d.Metrics})
	}
	return out
}

// keyOf is the user or token group of a LiteLLM key from its metadata.
func keyOf(dim api.UsageGroupBy, meta litellm.KeyMetadata) usageKey {
	userID, tokenID := meta.UserID, ""
	switch alias := meta.KeyAlias; {
	case strings.HasPrefix(alias, litellm.PortalAliasPrefix):
		if userID == "" {
			userID = strings.TrimPrefix(alias, litellm.PortalAliasPrefix)
		}
	case ids.IsAPITokenID(alias):
		tokenID = alias
	}
	if !ids.IsUserID(userID) {
		userID = ""
	}
	if dim == api.UsageByToken {
		return usageKey{userID: userID, tokenID: tokenID}
	}
	return usageKey{userID: userID}
}

// modelOf is the served model name of a models-breakdown key:
// "openai/<name>" normally; calls LiteLLM couldn't route are under the
// model_name (the endpoint ID).
func modelOf(key string, names usageNameTables) string {
	if name, ok := strings.CutPrefix(key, "openai/"); ok {
		return name
	}
	return servedModel(key, names)
}

// externalClusterName is the cluster name usage rows show for an external
// endpoint (spec 12 §8.3).
const externalClusterName = "external"

// servedModel is the model name an endpoint serves: its name, or an
// external endpoint's upstream model. For an endpoint that no longer
// exists, the ID stands in.
func servedModel(endpointID string, names usageNameTables) string {
	if e, ok := names.endpoints[endpointID]; ok {
		return e.Name
	}
	if e, ok := names.external[endpointID]; ok {
		return e.Model
	}
	return endpointID
}

// usageCSVCounters are the counter columns, after the group columns.
var usageCSVCounters = []string{"requests", "errors", "promptTokens", "completionTokens", "totalTokens"}

// usageCSVColumns lists the CSV columns for q: per dimension, in
// api.UsageGroupBys order, the fields the API sets for it (JSON names),
// each once; then the counters.
func usageCSVColumns(q api.UsageQuery) []string {
	byDim := map[api.UsageGroupBy][]string{
		api.UsageByDay:      {"day"},
		api.UsageByEndpoint: {"endpointId", "endpointName", "clusterId", "clusterName"},
		api.UsageByModel:    {"model"},
		api.UsageByUser:     {"userId", "username"},
		api.UsageByToken:    {"userId", "username", "tokenId", "tokenName"},
	}
	var cols []string
	for _, g := range api.UsageGroupBys {
		if !q.Has(g) {
			continue
		}
		for _, c := range byDim[g] {
			if !slices.Contains(cols, c) {
				cols = append(cols, c)
			}
		}
	}
	return append(cols, usageCSVCounters...)
}

func usageCSVValue(r api.UsageRow, col string) string {
	var n int64
	switch col {
	case "day":
		return csvText(r.Day)
	case "endpointId":
		return csvText(r.EndpointID)
	case "endpointName":
		return csvText(r.EndpointName)
	case "clusterId":
		return csvText(r.ClusterID)
	case "clusterName":
		return csvText(r.ClusterName)
	case "model":
		return csvText(r.Model)
	case "userId":
		return csvText(r.UserID)
	case "username":
		return csvText(r.Username)
	case "tokenId":
		return csvText(r.TokenID)
	case "tokenName":
		return csvText(r.TokenName)
	case "requests":
		n = r.Requests
	case "errors":
		n = r.Errors
	case "promptTokens":
		n = r.PromptTokens
	case "completionTokens":
		n = r.CompletionTokens
	case "totalTokens":
		n = r.TotalTokens
	}
	return strconv.FormatInt(n, 10)
}

// csvText keeps a spreadsheet from running a text value as a formula: a
// token name is chosen by its user, so one starting with = + - @ or a tab
// or CR gets a leading apostrophe (the OWASP CSV injection advice).
func csvText(s string) string {
	if s != "" && strings.ContainsRune("=+-@\t\r", rune(s[0])) {
		return "'" + s
	}
	return s
}
