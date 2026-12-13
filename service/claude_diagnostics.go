package service

import (
	"cmp"
	"slices"
	"time"

	"github.com/MoeForge/moego/ojson"
	"github.com/QuantumNous/new-api/common"
	"github.com/QuantumNous/new-api/constant"
	relaycommon "github.com/QuantumNous/new-api/relay/common"
	"github.com/gin-gonic/gin"
	"github.com/samber/hot"
)

// Keep the comparison independent of channel affinity. Expiration, eviction
// and a continuation on another gateway all mean "baseline unavailable".
type claudeToolBaseline struct {
	request     relaycommon.ClaudeRequestSummary
	channel     int
	read, write *int
}

var claudeToolBaselines = hot.NewHotCache[string, claudeToolBaseline](hot.LRU, 8192).
	WithTTL(time.Hour).Build()

var claudeDiagnosticFields = []string{
	"max_tokens", "tool_choice.type", "thinking.type", "thinking.budget_tokens", "output_config.effort",
	"cache_control", "tools", "system", "messages",
}

// Avoid loading an entire large disk-backed prompt just for diagnostics.
func ObserveClaudeStoredRequest(c *gin.Context, info *relaycommon.RelayInfo, storage common.BodyStorage) {
	if !storage.IsDisk() {
		if data, err := storage.Bytes(); err == nil {
			ObserveClaudeRequest(c, info, data)
		}
		return
	}
	paths := claudeDiagnosticFields
	if storage.Size() > 4<<20 {
		paths = paths[:5]
	}
	if fields, err := common.ReadBodyJSONFields(storage, paths...); err == nil {
		observeClaudeFields(c, info, fields)
	}
}

func ObserveClaudeRequest(c *gin.Context, info *relaycommon.RelayInfo, data []byte) {
	observeClaudeFields(c, info, ojson.GetManyBytesNoCopy(nil, data, claudeDiagnosticFields...))
}

func observeClaudeFields(c *gin.Context, info *relaycommon.RelayInfo, fields []ojson.Result) {
	enum := relaycommon.ClaudeEnum
	req := &relaycommon.ClaudeRequestSummary{
		MaxTokens:      max(0, int(fields[0].Int())),
		ToolChoice:     cmp.Or(enum(fields[1].Str, "tool", "any", "auto", "none"), "omitted"),
		Thinking:       cmp.Or(enum(fields[2].Str, "adaptive", "enabled", "disabled"), "omitted"),
		ThinkingBudget: max(0, int(fields[3].Int())),
		Effort:         cmp.Or(enum(fields[4].Str, "low", "medium", "high", "xhigh", "max"), "omitted"),
	}
	d := &relaycommon.ClaudeDiagnostics{Request: req}
	info.ClaudeDiagnostics = d
	if len(fields) < len(claudeDiagnosticFields) {
		req.Partial = true
		return
	}

	// Positions are one-based. Only inspect protocol blocks, never schema
	// properties or user text which may also contain "cache_control".
	mark := func(control ojson.Result, scope string, message, block int) {
		if control.Get("type").Str != "ephemeral" {
			return
		}
		if len(req.Breakpoints) >= 8 {
			req.Partial = true
			return
		}
		ttl := cmp.Or(enum(control.Get("ttl").Str, "5m", "1h"), "5m")
		req.Breakpoints = append(req.Breakpoints, relaycommon.ClaudeCacheBreakpoint{Scope: scope, Message: message, Block: block, TTL: ttl})
	}
	blocks := func(list ojson.Result, scope string, message int) {
		if !list.IsArray() {
			return
		}
		index := 0
		list.ForEach(func(_, b ojson.Result) bool {
			index++
			mark(b.Get("cache_control"), scope, message, index)
			return !req.Partial
		})
	}
	mark(fields[5], "automatic", 0, 0)
	blocks(fields[6], "tools", 0)
	blocks(fields[7], "system", 0)
	var tail [2]ojson.Result
	count := 0
	fields[8].ForEach(func(_, message ojson.Result) bool {
		count++
		tail[0], tail[1] = tail[1], message
		blocks(message.Get("content"), "messages", count)
		return true
	})
	id := claudeReturnedToolID(tail[:])
	if id == "" {
		return
	}
	comparison := &relaycommon.ClaudeToolContinuation{Baseline: "unavailable"}
	d.ToolContinuation = comparison
	key := claudeDiagnosticToolKey(c, info, id)
	if key == "" || req.Partial {
		return
	}
	prev, ok, err := claudeToolBaselines.Get(key)
	if err != nil || !ok {
		return
	}
	changes := []string{}
	for _, v := range []struct {
		name    string
		changed bool
	}{
		{"channel", prev.channel != info.GetChannelID()},
		{"tool_choice", prev.request.ToolChoice != req.ToolChoice},
		{"thinking", prev.request.Thinking != req.Thinking},
		{"thinking_budget", prev.request.ThinkingBudget != req.ThinkingBudget},
		{"effort", prev.request.Effort != req.Effort},
		{"max_tokens", prev.request.MaxTokens != req.MaxTokens},
		{"cache_control", !slices.Equal(prev.request.Breakpoints, req.Breakpoints)},
	} {
		if v.changed {
			changes = append(changes, v.name)
		}
	}
	comparison.Baseline = "matched"
	comparison.ChangedFields = &changes
	comparison.PreviousRequest = &prev.request
	comparison.PreviousCacheWrite = prev.write
	comparison.PreviousCacheRead = prev.read
}

func claudeDiagnosticToolKey(c *gin.Context, info *relaycommon.RelayInfo, id string) string {
	if id == "" || len(id) > 512 || info.UsingGroup == "" || info.OriginModelName == "" ||
		common.GetContextKeyInt(c, constant.ContextKeyUserId) <= 0 || common.GetContextKeyInt(c, constant.ContextKeyTokenId) <= 0 {
		return ""
	}
	return claudeRouteDigest(c, info.OriginModelName, info.UsingGroup, "diagnostic_tool", id)
}

// Buffer only scoped digests until the response is complete. A partial stream
// must never provide a baseline for a later tool result.
func ObserveClaudeToolCall(c *gin.Context, info *relaycommon.RelayInfo, id string) {
	d := info.ClaudeDiagnostics
	if d == nil || d.Request == nil || d.Request.Partial || len(d.PendingToolKeys) >= 32 {
		return
	}
	if key := claudeDiagnosticToolKey(c, info, id); key != "" {
		d.PendingToolKeys = append(d.PendingToolKeys, key)
	}
}

func CompleteClaudeToolCalls(info *relaycommon.RelayInfo) {
	d := info.ClaudeDiagnostics
	if d.StopReason == "tool_use" && d.Request != nil {
		for _, key := range d.PendingToolKeys {
			claudeToolBaselines.Set(key, claudeToolBaseline{*d.Request, info.GetChannelID(), d.CacheRead, d.CacheWrite})
		}
	}
	d.PendingToolKeys = nil
}
