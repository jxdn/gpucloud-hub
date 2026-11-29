package litellm

import (
	"context"
	"net/http"
	"net/url"
	"strconv"
	"time"
)

// ActivityQuery filters LiteLLM's daily activity (GET /user/daily/activity).
type ActivityQuery struct {
	From, To time.Time // UTC days, both inclusive
	UserID   string    // optional
	Model    string    // optional: LiteLLM's model, "openai/<served model name>"
}

// Metrics are the counters of one daily activity entry.
type Metrics struct {
	PromptTokens       int64 `json:"prompt_tokens"`
	CompletionTokens   int64 `json:"completion_tokens"`
	TotalTokens        int64 `json:"total_tokens"`
	APIRequests        int64 `json:"api_requests"`
	SuccessfulRequests int64 `json:"successful_requests"`
	FailedRequests     int64 `json:"failed_requests"`
}

// Add adds o to m.
func (m *Metrics) Add(o Metrics) {
	m.PromptTokens += o.PromptTokens
	m.CompletionTokens += o.CompletionTokens
	m.TotalTokens += o.TotalTokens
	m.APIRequests += o.APIRequests
	m.SuccessfulRequests += o.SuccessfulRequests
	m.FailedRequests += o.FailedRequests
}

// KeyMetadata is what LiteLLM knows about a key or user in a breakdown.
// LiteLLM keeps the alias of a deleted key, so a revoked token's usage is
// still attributed to it.
type KeyMetadata struct {
	KeyAlias  string `json:"key_alias"`
	UserID    string `json:"user_id"`
	UserAlias string `json:"user_alias"`
}

// KeyEntry is one key in a breakdown.
type KeyEntry struct {
	Metrics  Metrics     `json:"metrics"`
	Metadata KeyMetadata `json:"metadata"`
}

// BreakdownEntry is one model, model group, key or user of a day, with its
// keys.
type BreakdownEntry struct {
	Metrics  Metrics             `json:"metrics"`
	Metadata KeyMetadata         `json:"metadata"`
	Keys     map[string]KeyEntry `json:"api_key_breakdown"` // by key hash
}

// Breakdown splits a day's activity.
type Breakdown struct {
	Models      map[string]BreakdownEntry `json:"models"`       // by LiteLLM model ("openai/<name>")
	ModelGroups map[string]BreakdownEntry `json:"model_groups"` // by model_name: the endpoint ID
	APIKeys     map[string]BreakdownEntry `json:"api_keys"`     // by key hash (sha256 hex)
	Entities    map[string]BreakdownEntry `json:"entities"`     // by user ID
}

// Day is one UTC day of activity.
type Day struct {
	Date      string    `json:"date"` // 2006-01-02
	Metrics   Metrics   `json:"metrics"`
	Breakdown Breakdown `json:"breakdown"`
}

// DailyActivity returns LiteLLM's daily activity for q, all pages. A day may
// appear more than once across pages; callers add the entries up.
func (c *Client) DailyActivity(ctx context.Context, q ActivityQuery) ([]Day, error) {
	var days []Day
	for page := 1; ; page++ {
		v := url.Values{
			"start_date": {q.From.UTC().Format(time.DateOnly)},
			"end_date":   {q.To.UTC().Format(time.DateOnly)},
			"page":       {strconv.Itoa(page)},
			"page_size":  {strconv.Itoa(activityPageSz)},
		}
		if q.UserID != "" {
			v.Set("user_id", q.UserID)
		}
		if q.Model != "" {
			v.Set("model", q.Model)
		}
		var r struct {
			Results  []Day `json:"results"`
			Metadata struct {
				TotalPages int  `json:"total_pages"`
				HasMore    bool `json:"has_more"`
			} `json:"metadata"`
		}
		if err := c.do(ctx, http.MethodGet, "/user/daily/activity", v, nil, &r); err != nil {
			return nil, err
		}
		days = append(days, r.Results...)
		if (!r.Metadata.HasMore && page >= r.Metadata.TotalPages) || len(r.Results) == 0 {
			return days, nil
		}
	}
}
