package common

import (
	"github.com/MoeForge/moego/ojson"
	"github.com/QuantumNous/new-api/relaykit/dto"
)

// ClaudeRefusalState records only upstream protocol evidence for one attempt.
// A missing frame or any content (including hidden thinking) fails closed.
type ClaudeRefusalState uint8

const (
	refusalInitial ClaudeRefusalState = iota
	refusalEmptyStart
	refusalAwaitingStop
	refusalConfirmed
	refusalIneligible
)

// Observe uses the wire counters, before local estimates or stream completion
// can turn an omitted output count into zero. Never infer billing from logs.
func (s *ClaudeRefusalState) Observe(event *dto.ClaudeResponse, usage, details ojson.Result, stream bool) {
	if *s == refusalIneligible {
		return
	}
	prev := *s
	*s = refusalIneligible
	if event.Completion != "" || event.ContentBlock != nil || len(event.Content) != 0 {
		return
	}
	if event.Message != nil && event.Type != "message_start" {
		return
	}
	if stream {
		switch event.Type {
		case "ping":
			if event.Delta == nil && event.Usage == nil && event.StopReason == "" {
				*s = prev
			}
			return
		case "message_start":
			if prev != refusalInitial || event.Message == nil || event.Delta != nil || event.Usage != nil || event.StopReason != "" {
				return
			}
			content, ok := event.Message.Content.([]any)
			if !ok || len(content) != 0 || hasClaudePayload(event.Message) || event.Message.StopReason != nil {
				return
			}
			if output := usage.Get("output_tokens"); output.Exists() && output.Raw != "0" {
				return
			}
			if validRefusalUsage(event.Message.Usage, usage) {
				*s = refusalEmptyStart
			}
			return
		case "message_delta":
			if prev != refusalEmptyStart || event.Delta == nil || event.Delta.StopReason == nil || *event.Delta.StopReason != "refusal" ||
				event.Delta.Type != "" || event.Delta.Content != nil || event.Delta.Usage != nil || hasClaudePayload(event.Delta) ||
				(event.StopReason != "" && event.StopReason != "refusal") {
				return
			}
		case "message_stop":
			if prev == refusalAwaitingStop && event.Delta == nil && event.Usage == nil && event.StopReason == "" {
				*s = refusalConfirmed
			}
			return
		default:
			return
		}
	} else if prev != refusalInitial || event.Type != "message" || event.Content == nil || event.StopReason != "refusal" || event.Delta != nil {
		return
	}
	if usage.Get("output_tokens").Raw != "0" || !validRefusalUsage(event.Usage, usage) || details.Get("type").Str != "refusal" {
		return
	}

	// https://platform.claude.com/docs/en/build-with-claude/refusals-and-fallback
	// An explicit null category is documented. Missing and unrecognized
	// categories are not evidence of an unbilled refusal.
	category := details.Get("category")
	if category.Type == ojson.String {
		switch category.Str {
		case "cyber", "cryptanalysis", "general_harms":
		default:
			return
		}
	} else if category.Raw != "null" {
		return
	}
	if stream {
		*s = refusalAwaitingStop
	} else {
		*s = refusalConfirmed
	}
}

// Neither the opening message nor the terminal delta should carry a payload.
func hasClaudePayload(m *dto.ClaudeMediaMessage) bool {
	return m.GetText() != "" || m.Thinking != nil || m.PartialJson != nil ||
		m.Signature != "" || m.Data != "" || m.Delta != "" || m.Input != nil || m.ToolUseId != ""
}

func validRefusalUsage(u *dto.ClaudeUsage, raw ojson.Result) bool {
	if !noClaudeOutput(u, raw) {
		return false
	}
	if bill := u.BillingUsage; bill != nil {
		// A separate provider snapshot must independently report no output.
		nested := raw.Get("billing_usage.claude_usage")
		return !bill.Estimated && bill.OpenAIUsage == nil && bill.GeminiUsageMetadata == nil &&
			(bill.Source == "" || bill.Source == dto.BillingUsageSourceClaudeMessages) &&
			(bill.Semantic == "" || bill.Semantic == dto.BillingUsageSemanticAnthropic) &&
			nested.Get("output_tokens").Raw == "0" && noClaudeOutput(bill.ClaudeUsage, nested) &&
			bill.ClaudeUsage.BillingUsage == nil
	}
	return true
}

func noClaudeOutput(u *dto.ClaudeUsage, raw ojson.Result) bool {
	// A populated list can include billable fallback attempts. An absent,
	// null or empty list has no additional attempts to reconcile.
	iterations := raw.Get("iterations")
	return u != nil && u.OutputTokens == 0 &&
		(iterations.Type == ojson.Null || (iterations.IsArray() && !iterations.Get("0").Exists())) &&
		(u.OutputTokensDetails == nil || u.OutputTokensDetails.ThinkingTokens == 0) &&
		(u.ServerToolUse == nil || *u.ServerToolUse == (dto.ClaudeServerToolUse{}))
}

func (s ClaudeRefusalState) ConfirmedBeforeOutput() bool {
	return s == refusalConfirmed
}
