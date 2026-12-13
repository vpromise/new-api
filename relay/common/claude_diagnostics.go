package common

// ClaudeDiagnostics is local to one channel attempt. Only the tagged fields
// are copied into admin_info. It is never a source of routing or billing data.
type ClaudeDiagnostics struct {
	Request          *ClaudeRequestSummary   `json:"request,omitempty"`
	StopReason       string                  `json:"stop_reason,omitempty"`
	Outcome          string                  `json:"outcome,omitempty"`
	StopDetails      *ClaudeStopDetails      `json:"stop_details,omitempty"`
	OutputTokens     *int                    `json:"output_tokens,omitempty"`
	ThinkingTokens   *int                    `json:"thinking_tokens,omitempty"`
	CacheRead        *int                    `json:"cache_read_input_tokens,omitempty"`
	CacheWrite       *int                    `json:"cache_creation_input_tokens,omitempty"`
	ToolContinuation *ClaudeToolContinuation `json:"tool_continuation,omitempty"`

	Estimated bool `json:"estimated,omitempty"`

	OtherOutput     bool     `json:"-"`
	PendingToolKeys []string `json:"-"`
}

type ClaudeToolContinuation struct {
	Baseline           string                `json:"baseline"`
	ChangedFields      *[]string             `json:"changed_fields,omitempty"`
	PreviousRequest    *ClaudeRequestSummary `json:"previous_request,omitempty"`
	PreviousCacheRead  *int                  `json:"previous_cache_read_input_tokens,omitempty"`
	PreviousCacheWrite *int                  `json:"previous_cache_creation_input_tokens,omitempty"`
}

type ClaudeStopDetails struct {
	Type     string `json:"type,omitempty"`
	Category string `json:"category,omitempty"`
}

type ClaudeRequestSummary struct {
	MaxTokens      int                     `json:"max_tokens,omitempty"`
	ToolChoice     string                  `json:"tool_choice"`
	Thinking       string                  `json:"thinking"`
	ThinkingBudget int                     `json:"thinking_budget,omitempty"`
	Effort         string                  `json:"effort"`
	Breakpoints    []ClaudeCacheBreakpoint `json:"cache_control,omitempty"`
	Partial        bool                    `json:"partial,omitempty"`
}

type ClaudeCacheBreakpoint struct {
	Scope   string `json:"scope"`
	Message int    `json:"message,omitempty"`
	Block   int    `json:"block,omitempty"`
	TTL     string `json:"ttl"`
}

// ClaudeEnum returns only constants, never a substring backed by a body buffer.
func ClaudeEnum(value string, allowed ...string) string {
	if value == "" {
		return ""
	}
	for _, v := range allowed {
		if value == v {
			return v
		}
	}
	return "other"
}
