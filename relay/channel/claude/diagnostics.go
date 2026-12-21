package claude

import (
	"strings"

	"github.com/MoeForge/moego/ojson"
	"github.com/QuantumNous/new-api/common"
	"github.com/QuantumNous/new-api/constant"
	relaycommon "github.com/QuantumNous/new-api/relay/common"
	"github.com/QuantumNous/new-api/relaykit/dto"
	"github.com/QuantumNous/new-api/service"
	"github.com/gin-gonic/gin"
)

// Use the actual stopping event, before downstream conversion or usage
// estimation. A thinking block or an empty response alone proves neither a
// refusal nor exhaustion of the output budget.
func observeClaudeResponse(c *gin.Context, info *relaycommon.RelayInfo, event *dto.ClaudeResponse, rawUsage ojson.Result, frame string, body []byte) {
	if service.ClaudeTransferActive(c) {
		if body != nil {
			service.ObserveClaudeTransformations(c, ojson.GetBytesNoCopy(body, "input_transformations"))
		} else if event.Type == "message_start" || event.Type == "message_delta" || event.Type == "message_stop" {
			service.ObserveClaudeTransformations(c, ojson.Get(frame, "message.input_transformations"))
			service.ObserveClaudeTransformations(c, ojson.Get(frame, "input_transformations"))
		}
	}
	if info.ClaudeDiagnostics == nil {
		info.ClaudeDiagnostics = &relaycommon.ClaudeDiagnostics{}
	}
	d := info.ClaudeDiagnostics
	if event.Type == "message_start" {
		*d = relaycommon.ClaudeDiagnostics{Request: d.Request, ToolContinuation: d.ToolContinuation}
	}
	observeBlock := func(b *dto.ClaudeMediaMessage) {
		if b == nil {
			return
		}
		switch b.Type {
		case "thinking", "redacted_thinking", "thinking_delta", "signature_delta":
		case "", "text", "text_delta":
			d.OtherOutput = d.OtherOutput || b.GetText() != ""
		default:
			d.OtherOutput = true
			if body != nil && b.Type == "tool_use" {
				service.ObserveClaudeToolCall(c, info, b.Id)
			}
		}
	}
	for i := range event.Content {
		observeBlock(&event.Content[i])
	}
	observeBlock(event.ContentBlock)
	observeBlock(event.Delta)

	if event.Completion != "" {
		d.OtherOutput = true
	}
	reason := event.StopReason
	if event.Delta != nil && event.Delta.StopReason != nil && *event.Delta.StopReason != "" && !strings.EqualFold(reason, "refusal") {
		reason = *event.Delta.StopReason
	}
	var details ojson.Result
	if strings.EqualFold(reason, "refusal") {
		info.PerformanceBusinessRejection = true
		if c != nil {
			common.SetContextKey(c, constant.ContextKeyAdminRejectReason, "claude_stop_reason=refusal")
		}
		d.StopReason, d.Outcome = "refusal", "refusal"
		if body != nil {
			details = ojson.GetBytesNoCopy(body, "stop_details")
		} else {
			details = ojson.Get(frame, "delta.stop_details")
			if !details.IsObject() {
				details = ojson.Get(frame, "stop_details")
			}
		}
		if details.IsObject() {
			d.StopDetails = &relaycommon.ClaudeStopDetails{
				Type:     relaycommon.ClaudeEnum(details.Get("type").Str, "refusal"),
				Category: relaycommon.ClaudeEnum(details.Get("category").Str, "cyber", "cryptanalysis", "bio", "frontier_llm", "reasoning_extraction", "general_harms"),
			}
		}
	} else if reason != "" && d.StopReason != "refusal" {
		d.StopReason = relaycommon.ClaudeEnum(reason, "end_turn", "max_tokens", "stop_sequence", "tool_use", "pause_turn", "model_context_window_exceeded")
		d.Outcome = d.StopReason
	}
	if info.GetChannelType() == constant.ChannelTypeAnthropic {
		// Log the preferred detail as usual, but do not grant an exemption
		// when two upstream refusal descriptions disagree.
		if body == nil && details.IsObject() {
			if top := ojson.Get(frame, "stop_details"); top.IsObject() &&
				(top.Get("category").Raw != details.Get("category").Raw || top.Get("type").Str != details.Get("type").Str) {
				details = ojson.Result{}
			}
		}
		info.ClaudeRefusal.Observe(event, rawUsage, details, body == nil)
	}
	u := event.Usage
	if event.Type == "message_start" && event.Message != nil {
		u = event.Message.Usage
	}
	if u != nil {
		observeClaudeUsage(d, u, rawUsage)
	}
	if d.StopReason == "max_tokens" && d.OtherOutput {
		d.Outcome = "max_tokens"
	}
	if body != nil || event.Type == "message_stop" {
		service.CompleteClaudeToolCalls(info)
	}
}

// A missing counter differs from an explicit zero. Retain the reconciled
// cache counters, but never use a clamped reasoning count as proof that all
// output tokens went to thinking.
func observeClaudeUsage(d *relaycommon.ClaudeDiagnostics, u *dto.ClaudeUsage, raw ojson.Result) {
	if raw.Get("cache_read_input_tokens").Type == ojson.Number {
		d.CacheRead = common.GetPointer(u.CacheReadInputTokens)
	}
	for _, field := range [...]string{
		"cache_creation_input_tokens", "cache_creation.ephemeral_5m_input_tokens", "cache_creation.ephemeral_1h_input_tokens",
		"claude_cache_creation_5_m_tokens", "claude_cache_creation_1_h_tokens",
	} {
		if raw.Get(field).Type == ojson.Number {
			d.CacheWrite = common.GetPointer(u.CacheCreationInputTokens)
			break
		}
	}

	output := raw.Get("output_tokens")
	thinking := raw.Get("output_tokens_details.thinking_tokens")
	if output.Type == ojson.Number && output.Int() == int64(u.OutputTokens) && u.OutputTokens >= 0 {
		d.OutputTokens = common.GetPointer(u.OutputTokens)
	}
	if details := u.OutputTokensDetails; details != nil {
		d.ThinkingTokens = nil
		if details.ThinkingTokens >= 0 && thinking.Type == ojson.Number {
			d.ThinkingTokens = common.GetPointer(details.ThinkingTokens)
		}
	}
	if u.BillingUsage != nil {
		d.Estimated = u.BillingUsage.Estimated
	}
	if d.StopReason != "max_tokens" || (!output.Exists() && !thinking.Exists() && !d.Estimated) {
		return
	}

	// A later usage correction can invalidate the original stopping delta.
	// Require both counts in the same upstream snapshot to promote it.
	d.Outcome = "max_tokens"
	if d.Estimated || d.OtherOutput || u.OutputTokens <= 0 || output.Type != ojson.Number || output.Int() != int64(u.OutputTokens) {
		return
	}
	if d.Request != nil && d.Request.MaxTokens > 0 && d.Request.MaxTokens != u.OutputTokens {
		return
	}
	if thinking.Type == ojson.Number && thinking.Int() == int64(u.OutputTokens) {
		d.Outcome = "thinking_only_max_tokens"
	}
}
