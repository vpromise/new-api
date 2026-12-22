package claude

import (
	"cmp"
	"crypto/sha256"
	"errors"
	"fmt"
	"hash"
	"io"
	"math"
	"net/http"
	"strings"
	"time"

	"github.com/MoeForge/moego/ojson"
	"github.com/QuantumNous/new-api/common"
	"github.com/QuantumNous/new-api/constant"
	"github.com/QuantumNous/new-api/i18n"
	"github.com/QuantumNous/new-api/logger"
	relaycommon "github.com/QuantumNous/new-api/relay/common"
	"github.com/QuantumNous/new-api/relay/helper"
	"github.com/QuantumNous/new-api/relaykit/dto"
	"github.com/QuantumNous/new-api/relaykit/relayconvert"
	"github.com/QuantumNous/new-api/relaykit/types"
	"github.com/QuantumNous/new-api/service"
	"github.com/QuantumNous/new-api/setting/model_setting"

	"github.com/gin-gonic/gin"
)

func stopReasonClaude2OpenAI(reason string) string {
	return relayconvert.StopReasonClaudeToOpenAI(reason)
}

func StreamResponseClaude2OpenAI(claudeResponse *dto.ClaudeResponse) *dto.ChatCompletionsStreamResponse {
	return relayconvert.StreamResponseClaude2OpenAI(claudeResponse)
}

func ResponseClaude2OpenAI(claudeResponse *dto.ClaudeResponse) *dto.OpenAITextResponse {
	return relayconvert.ResponseClaude2OpenAI(claudeResponse)
}

type ClaudeResponseInfo = relayconvert.ClaudeResponseInfo

func cacheCreationTokensForOpenAIUsage(usage *dto.Usage) int {
	if usage == nil {
		return 0
	}
	openAIUsage := relayconvert.UsageFromClaudeUsage(usage)
	if openAIUsage == nil {
		return 0
	}
	return openAIUsage.PromptTokens - usage.PromptTokens - usage.PromptTokensDetails.CachedTokens
}

func buildOpenAIStyleUsageFromClaudeUsage(usage *dto.Usage) dto.Usage {
	mapped := relayconvert.UsageFromClaudeUsage(usage)
	if mapped == nil {
		return dto.Usage{}
	}
	return *mapped
}

func buildMessageDeltaPatchUsage(claudeResponse *dto.ClaudeResponse, claudeInfo *ClaudeResponseInfo) *dto.ClaudeUsage {
	return relayconvert.BuildMessageDeltaPatchUsage(claudeResponse, claudeInfo)
}

func shouldSkipClaudeMessageDeltaUsagePatch(info *relaycommon.RelayInfo) bool {
	if model_setting.GetGlobalSettings().PassThroughRequestEnabled {
		return true
	}
	if info == nil || info.ChannelMeta == nil {
		return false
	}
	// Preserve the upstream usage event on native Anthropic channels. The
	// relay still accumulates usage from both events for internal accounting.
	return info.ChannelType == constant.ChannelTypeAnthropic || info.ChannelSetting.PassThroughBodyEnabled
}

func patchClaudeMessageDeltaUsageData(data string, usage *dto.ClaudeUsage) string {
	return relayconvert.PatchClaudeMessageDeltaUsageData(data, usage)
}

func FormatClaudeResponseInfo(claudeResponse *dto.ClaudeResponse, oaiResponse *dto.ChatCompletionsStreamResponse, claudeInfo *ClaudeResponseInfo) bool {
	return relayconvert.FormatClaudeResponseInfo(claudeResponse, oaiResponse, claudeInfo)
}

// Stream tracks what reached the client separately from the upstream usage
// estimate. A converter can buffer or drop a whole Claude content block.
type Stream struct {
	*ClaudeResponseInfo
	reported  *nativeStreamUsage
	started   bool
	hasOutput bool
}

func NewStream(c *gin.Context, info *relaycommon.RelayInfo) *Stream {
	return &Stream{ClaudeResponseInfo: &ClaudeResponseInfo{
		ResponseId: helper.GetResponseID(c),
		Created:    common.GetTimestamp(),
		Model:      info.UpstreamModelName,
		Usage:      &dto.Usage{},
	}}
}

func (s *Stream) HandleData(c *gin.Context, info *relaycommon.RelayInfo, data string) *types.NewAPIError {
	reported := s.reported
	var claudeResponse dto.ClaudeResponse
	err := common.UnmarshalJsonStr(data, &claudeResponse)
	if reported != nil && reported.delivery != nil {
		d := reported.delivery
		elapsed := max(int64(0), reported.receivedAt.Sub(info.StartTime).Milliseconds())
		if d.FirstFrameMS == nil {
			d.FirstFrameMS = &elapsed
		}
		if d.LastFrameMS != nil {
			d.MaxGapMS = max(d.MaxGapMS, elapsed-*d.LastFrameMS)
		}
		d.LastFrameMS = &elapsed
		if err == nil {
			d.UpstreamStop = claudeResponse.Type == "message_stop"
			block, delta := claudeResponse.ContentBlock, claudeResponse.Delta
			if d.FirstTextMS == nil && ((block != nil && block.Type == "text" && block.GetText() != "") || (delta != nil && delta.Type == "text_delta" && delta.GetText() != "")) {
				d.FirstTextMS = &elapsed
			}
		}
	}
	if err != nil {
		common.SysLog(common.LogText("error unmarshalling stream response: %s", err.Error()))
		return types.NewError(err, types.ErrorCodeBadResponseBody)
	}
	if claudeError := claudeResponse.GetClaudeError(); claudeError != nil && claudeError.Type != "" {
		if reported != nil && reported.delivery != nil {
			reported.delivery.UpstreamError = true
		}
		return types.WithClaudeError(*claudeError, http.StatusInternalServerError)
	}
	rawUsage := mergeClaudeStreamCounters(info, &claudeResponse, data, s.Usage)
	if reported != nil {
		reported.observe(&claudeResponse, rawUsage)
		if claudeResponse.Type == "message_stop" && reported.delivery != nil {
			// Do not forward a successful terminator or estimate a missing delta.
			if reason := reported.incompleteReason(); reason != "" {
				reported.delivery.ProtocolError = reason
				// Do not promote an input-only report on EOF or a downstream
				// write error. Only message_stop confirms the end of this turn.
				if reason == "missing_final_usage" {
					reported.confirmed = reported.inputOnly
				}
				return types.NewErrorWithStatusCode(errors.New(i18n.T(c, i18n.MsgRelayClaudeStreamMalformed)), types.ErrorCodeBadResponseBody, http.StatusBadGateway, types.ErrOptionWithSkipRetry())
			}
		}
		switch claudeResponse.Type {
		case "content_block_start":
			reported.toolID = ""
			if block := claudeResponse.ContentBlock; block != nil && block.Type == "tool_use" && claudeResponse.Index != nil && len(block.Id) <= 512 {
				reported.toolID, reported.toolIndex = block.Id, *claudeResponse.Index
			}
		case "content_block_stop":
			if reported.toolID != "" && claudeResponse.Index != nil && *claudeResponse.Index == reported.toolIndex {
				service.ObserveClaudeToolCall(c, info, reported.toolID)
				if reported.signatures != nil {
					service.RememberClaudeToolUse(c, info.OriginModelName, info.GetChannelID(), reported.toolID)
				}
				reported.toolID = ""
			}
		}
		if reported.signatures != nil {
			if digest, complete := reported.signatures.observe(&claudeResponse); complete {
				service.RememberClaudeSignature(c, info.OriginModelName, info.GetChannelID(), digest)
			}
		}
	}
	if claudeResponse.Type == "message_start" && claudeResponse.Message != nil {
		info.ObserveResponseModel(claudeResponse.Message.Model)
	}
	observeClaudeResponse(c, info, &claudeResponse, rawUsage, data, nil)
	if claudeResponse.Type == "message_stop" && info.RelayFormat != types.RelayFormatClaude {
		info.StreamStatus.MarkCompleted()
	}
	if info.RelayFormat == types.RelayFormatClaude {
		FormatClaudeResponseInfo(&claudeResponse, nil, s.ClaudeResponseInfo)

		if claudeResponse.Type == "message_start" {
			// message_start, 获取usage
			if claudeResponse.Message != nil {
				info.UpstreamModelName = claudeResponse.Message.Model
			}
		} else if claudeResponse.Type == "message_delta" {
			// 确保 message_delta 的 usage 包含完整的 input_tokens 和 cache 相关字段
			// 解决 AWS Bedrock 等上游返回的 message_delta 缺少这些字段的问题
			if !shouldSkipClaudeMessageDeltaUsagePatch(info) {
				data = patchClaudeMessageDeltaUsageData(data, buildMessageDeltaPatchUsage(&claudeResponse, s.ClaudeResponseInfo))
			}
		}
		countClaudeStreamBillableTools(info, &claudeResponse)
		if writeErr := helper.ClaudeChunkData(c, claudeResponse, data); writeErr != nil {
			if reported != nil && reported.delivery != nil {
				d := reported.delivery
				switch {
				case c.Request.Context().Err() != nil:
					d.Gateway = "cancelled"
					d.Disconnected = true
				case errors.Is(writeErr, helper.ErrClaudeFlush):
					d.Gateway = "flush_failed"
				default:
					d.Gateway = "write_failed"
				}
			}
			return types.NewErrorWithStatusCode(writeErr, types.ErrorCodeBadResponseBody, 499, types.ErrOptionWithSkipRetry())
		}
		if claudeResponse.Type == "message_stop" {
			if reported != nil && reported.delivery != nil {
				reported.delivery.Gateway = "flushed"
			}
			info.StreamStatus.MarkCompleted()
		}
		s.started = true
		// In the native format the entire block is forwarded, including
		// server-side tool calls that are hidden in Chat Completions.
		s.hasOutput = s.hasOutput || s.ResponseText.Len() > 0
		if block := claudeResponse.ContentBlock; block != nil {
			switch block.Type {
			case "tool_use", "server_tool_use", "mcp_tool_use":
				s.hasOutput = s.hasOutput || block.Name != ""
			case "redacted_thinking":
				s.hasOutput = s.hasOutput || block.Data != ""
			}
		}
	} else if info.RelayFormat == types.RelayFormatOpenAI {
		state, err := claudeToChatStreamState(info)
		if err != nil {
			return types.NewError(err, types.ErrorCodeBadResponseBody)
		}
		response, err := state.ConvertChunk(&claudeResponse)
		if err != nil {
			return types.NewError(err, types.ErrorCodeBadResponseBody)
		}

		if !FormatClaudeResponseInfo(&claudeResponse, response, s.ClaudeResponseInfo) {
			return nil
		}

		countClaudeStreamBillableTools(info, &claudeResponse)

		if response == nil {
			return nil
		}
		if err := helper.ObjectData(c, response); err != nil {
			return types.NewError(err, types.ErrorCodeBadResponse, types.ErrOptionWithSkipRetry())
		}
		s.started = true
		for _, choice := range response.Choices {
			delta := choice.Delta
			if delta.GetContentString() != "" || delta.GetReasoningContent() != "" || len(delta.ToolCalls) > 0 {
				s.hasOutput = true
			}
		}
	} else if info.RelayFormat == types.RelayFormatGemini {
		state, err := claudeToGeminiStreamState(info)
		if err != nil {
			return types.NewError(err, types.ErrorCodeBadResponseBody)
		}
		results, err := service.ConvertStreamResponseChunk(c, info, state, &claudeResponse)
		if err != nil {
			return types.NewError(err, types.ErrorCodeBadResponseBody)
		}
		if !FormatClaudeResponseInfo(&claudeResponse, nil, s.ClaudeResponseInfo) {
			return nil
		}
		countClaudeStreamBillableTools(info, &claudeResponse)
		return s.sendGeminiStreamResults(c, results)
	}
	return nil
}

func claudeToChatStreamState(info *relaycommon.RelayInfo) (*relayconvert.ClaudeToChatStreamState, error) {
	if info != nil && info.ClaudeToChatStreamState != nil {
		state, ok := info.ClaudeToChatStreamState.(*relayconvert.ClaudeToChatStreamState)
		if !ok || state == nil {
			return nil, fmt.Errorf("invalid Claude-to-Chat stream state %T", info.ClaudeToChatStreamState)
		}
		return state, nil
	}

	state := relayconvert.NewClaudeToChatStreamState()
	if info != nil {
		info.ClaudeToChatStreamState = state
	}
	return state, nil
}

func claudeToGeminiStreamState(info *relaycommon.RelayInfo) (*relayconvert.ResponseStreamState, error) {
	if info != nil && info.ChatToGeminiStreamState != nil {
		state, ok := info.ChatToGeminiStreamState.(*relayconvert.ResponseStreamState)
		if !ok || state == nil {
			return nil, fmt.Errorf("invalid Claude-to-Gemini stream state %T", info.ChatToGeminiStreamState)
		}
		return state, nil
	}

	state, err := relayconvert.NewResponseStreamState(types.RelayFormatClaude, types.RelayFormatGemini, relayconvert.ResponseStreamOptions{})
	if err != nil {
		return nil, err
	}
	if info != nil {
		info.ChatToGeminiStreamState = state
	}
	return state, nil
}

func (s *Stream) sendGeminiStreamResults(c *gin.Context, results []relayconvert.ResponseResult) *types.NewAPIError {
	for _, result := range results {
		geminiResponse, ok := result.Value.(*dto.GeminiChatResponse)
		if !ok {
			return types.NewError(fmt.Errorf("expected Gemini stream response, got %T", result.Value), types.ErrorCodeBadResponseBody)
		}
		if geminiResponse == nil {
			continue
		}
		data, err := common.Marshal(geminiResponse)
		if err != nil {
			return types.NewError(err, types.ErrorCodeBadResponseBody)
		}
		if err := helper.StringData(c, string(data)); err != nil {
			return types.NewError(err, types.ErrorCodeBadResponse, types.ErrOptionWithSkipRetry())
		}
		s.started = true
		for _, candidate := range geminiResponse.Candidates {
			if len(candidate.Content.Parts) > 0 {
				s.hasOutput = true
			}
		}
	}
	return nil
}

func countClaudeStreamBillableTools(info *relaycommon.RelayInfo, claudeResponse *dto.ClaudeResponse) {
	if claudeResponse == nil {
		return
	}
	if claudeResponse.Type == "content_block_start" && claudeResponse.ContentBlock != nil {
		countClaudeContentBlockTools(info, claudeResponse.ContentBlock)
	}
	if claudeResponse.Type == "message_delta" && claudeResponse.Usage != nil {
		// message_delta usage is cumulative, so the last report wins.
		recordClaudeServerToolUse(info, claudeResponse.Usage.ServerToolUse)
	}
}

// countClaudeContentBlockTools counts the billable tool calls of one content
// block. On a channel whose upstream prices search itself
// (WebSearchBillingKey), every web_search_tool_result that carries results
// bills one search: usage.server_tool_use replaces that count when reported,
// and it stands when a stream ends before message_delta.
func countClaudeContentBlockTools(info *relaycommon.RelayInfo, block *dto.ClaudeMediaMessage) {
	switch block.Type {
	case "tool_use":
		info.CountBillableToolCall(dto.BuildInCallToolUse, block.Name)
	case "web_search_tool_result":
		if _, delivered := block.Content.([]any); delivered && info.WebSearchBillingKey != "" {
			info.CountBillableToolCall(dto.BuildInCallWebSearchCall, "")
		}
	}
}

// recordClaudeServerToolUse bills the server tool requests Anthropic reports
// in usage.server_tool_use. Searches and fetches use the channel's own keys
// when its adaptor sets them; otherwise web_fetch, code_execution, and
// tool_search have no built-in price and bill only once an operator prices
// them.
func recordClaudeServerToolUse(info *relaycommon.RelayInfo, serverToolUse *dto.ClaudeServerToolUse) {
	if info == nil || serverToolUse == nil {
		return
	}
	for name, count := range map[string]int{
		cmp.Or(info.WebSearchBillingKey, dto.BuildInToolWebSearch): serverToolUse.WebSearchRequests,
		cmp.Or(info.WebFetchBillingKey, "web_fetch"):               serverToolUse.WebFetchRequests,
		"code_execution": serverToolUse.CodeExecutionRequests,
		"tool_search":    serverToolUse.ToolSearchRequests,
	} {
		if count > 0 {
			info.SetBillableToolCount(name, count)
		}
	}
}

// Finish handles a Claude or Bedrock stream exactly once. Once an event
// reaches the client, retrying would splice a second message into the first.
func (s *Stream) Finish(c *gin.Context, info *relaycommon.RelayInfo, streamErr *types.NewAPIError) (*dto.Usage, *types.NewAPIError) {
	if streamErr != nil {
		if !s.started {
			return nil, streamErr
		}
		if !s.hasOutput {
			types.ErrOptionWithSkipRetry()(streamErr)
			return nil, streamErr
		}
		common.SetContextKey(c, constant.ContextKeyResponseStreamStatus, info.StreamStatus)
		helper.StreamErrorData(c, info.RelayFormat, streamErr)
		completeClaudeStreamUsage(c, info, s.ClaudeResponseInfo)
		return s.Usage, nil
	}
	completeClaudeStreamUsage(c, info, s.ClaudeResponseInfo)

	switch info.RelayFormat {
	case types.RelayFormatOpenAI:
		if info.ShouldIncludeUsage {
			openAIUsage := buildOpenAIStyleUsageFromClaudeUsage(s.Usage)
			response := helper.GenerateFinalUsageResponse(s.ResponseId, s.Created, info.UpstreamModelName, openAIUsage)
			err := helper.ObjectData(c, response)
			if err != nil {
				common.SysLog(common.LogText("send final response failed: %s", err.Error()))
			}
		}
		helper.Done(c)
	case types.RelayFormatGemini:
		state, err := claudeToGeminiStreamState(info)
		if err != nil {
			common.SysLog(common.LogText("error creating Gemini stream state: %s", err.Error()))
			break
		}
		results, err := service.FinalizeStreamResponse(c, info, state)
		if err != nil {
			common.SysLog(common.LogText("error finalizing Gemini stream response: %s", err.Error()))
			break
		}
		if sendErr := s.sendGeminiStreamResults(c, results); sendErr != nil {
			common.SysLog(common.LogText("send final Gemini stream response failed: %s", sendErr.Error()))
		}
	}
	return s.Usage, nil
}

// completeClaudeStreamUsage fills the usage a stream left unreported from the
// streamed content and finalizes its billing usage.
func completeClaudeStreamUsage(c *gin.Context, info *relaycommon.RelayInfo, claudeInfo *ClaudeResponseInfo) {
	// Claude input_tokens excludes cache reads and writes, so a fully cached
	// prompt reports zero input; the prompt is uncounted only when the total
	// with cache is zero as well. Zero output is uncounted only when content
	// was streamed, so a refusal before any output keeps its zeros.
	totalInput := buildOpenAIStyleUsageFromClaudeUsage(claudeInfo.Usage).PromptTokens
	missingInputUsage := totalInput == 0
	missingOutputUsage := claudeInfo.Usage.CompletionTokens == 0 && claudeInfo.ResponseText.Len() > 0
	if missingInputUsage || missingOutputUsage || !claudeInfo.Done {
		if common.DebugEnabled {
			common.SysLog(common.LogText("claude response usage is not complete, maybe upstream error"))
		}
		// 只补缺失字段，不整份覆盖——保留 message_start 已拿到的 cache 字段
		fallback := service.ResponseText2Usage(c, claudeInfo.ResponseText.String(), info.UpstreamModelName, info.GetEstimatePromptTokens())
		// Each tool_use block costs about 40 output tokens beyond its name and JSON
		// input (measured on Claude Haiku 4.5 and Sonnet 5 agent turns).
		if fallback.CompletionTokens >= 0 && claudeInfo.ToolUseCount <= (math.MaxInt-fallback.CompletionTokens)/40 {
			fallback.CompletionTokens += claudeInfo.ToolUseCount * 40
		}
		// An estimate must not invalidate a measured snapshot. Account for
		// cache reads and writes in the converted input total as well.
		estimateOutput := missingOutputUsage || (!claudeInfo.Done && fallback.CompletionTokens > claudeInfo.Usage.CompletionTokens)
		if estimateOutput && fallback.CompletionTokens >= 0 && totalInput <= math.MaxInt-fallback.CompletionTokens {
			claudeInfo.Usage.CompletionTokens = fallback.CompletionTokens
		}
		if missingInputUsage && fallback.PromptTokens >= 0 && claudeInfo.Usage.CompletionTokens <= math.MaxInt-fallback.PromptTokens {
			claudeInfo.Usage.PromptTokens = fallback.PromptTokens
		}
		claudeInfo.Usage.TotalTokens = claudeInfo.Usage.PromptTokens + claudeInfo.Usage.CompletionTokens
	}
	if claudeInfo.Usage != nil {
		claudeInfo.Usage.UsageSemantic = "anthropic"
	}
	relayconvert.FinalizeClaudeStreamBillingUsage(claudeInfo)
}

// The stream sends one content block at a time. Hash signature fragments as
// they arrive and publish only on a matching block stop.
type thinkingSignatureStream struct {
	index    int
	digest   hash.Hash
	nonempty bool
}

func (s *thinkingSignatureStream) observe(event *dto.ClaudeResponse) (digest [sha256.Size]byte, complete bool) {
	if event.Index == nil {
		return
	}
	switch event.Type {
	case "content_block_start":
		*s = thinkingSignatureStream{index: *event.Index}
		if block := event.ContentBlock; block != nil && block.Type == "thinking" {
			s.digest = sha256.New()
			if block.Signature != "" {
				io.WriteString(s.digest, block.Signature)
				s.nonempty = true
			}
		}
	case "content_block_delta":
		if s.digest != nil && s.index == *event.Index && event.Delta != nil && event.Delta.Type == "signature_delta" && event.Delta.Signature != "" {
			io.WriteString(s.digest, event.Delta.Signature)
			s.nonempty = true
		}
	case "content_block_stop":
		if s.digest != nil && s.index == *event.Index {
			if s.nonempty {
				copy(digest[:], s.digest.Sum(nil))
				complete = true
			}
			*s = thinkingSignatureStream{}
		}
	}
	return
}

func applyClaudeCacheUsage(dst *dto.Usage, src *dto.ClaudeUsage) {
	dst.PromptTokensDetails.CachedTokens = src.CacheReadInputTokens
	dst.PromptTokensDetails.CachedCreationTokens = src.GetCacheCreationTotalTokens()
	dst.ClaudeCacheCreation5mTokens = src.GetCacheCreation5mTokens()
	dst.ClaudeCacheCreation1hTokens = src.GetCacheCreation1hTokens()
}

// Track only confirmed terminal usage for an interrupted native stream.
type nativeStreamUsage struct {
	started              bool
	terminalDelta        bool
	finalOutput          bool
	delivery             *service.StreamDelivery
	receivedAt           time.Time
	toolID               string
	toolIndex            int
	signatures           *thinkingSignatureStream
	thinking             *dto.ClaudeOutputTokensDetails
	confirmed            *dto.Usage
	inputOnly            *dto.Usage
	needsBillingSnapshot bool
}

func (u *nativeStreamUsage) incompleteReason() string {
	switch {
	case !u.started:
		return "missing_message_start"
	case !u.terminalDelta:
		return "missing_terminal_delta"
	case !u.finalOutput:
		return "missing_final_usage"
	default:
		return ""
	}
}

func (u *nativeStreamUsage) observe(event *dto.ClaudeResponse, raw ojson.Result) {
	switch event.Type {
	case "message_start":
		*u = nativeStreamUsage{started: event.Message != nil, signatures: u.signatures, delivery: u.delivery, receivedAt: u.receivedAt}
		if event.Message != nil && event.Message.Usage != nil {
			u.thinking = event.Message.Usage.OutputTokensDetails
			u.needsBillingSnapshot = event.Message.Usage.BillingUsage != nil
		}
	case "message_delta":
		if !u.started {
			return
		}
		stopping := event.Delta != nil && event.Delta.StopReason != nil && *event.Delta.StopReason != ""
		if stopping || event.Usage != nil {
			u.confirmed, u.inputOnly = nil, nil
		}
		if stopping {
			u.terminalDelta = true
			u.finalOutput = false
		}
		if event.Usage == nil {
			return
		}
		// A provider billing snapshot belongs to its own event. Once the
		// stream uses these snapshots, require one on the stopping delta.
		u.needsBillingSnapshot = u.needsBillingSnapshot || event.Usage.BillingUsage != nil
		if event.Usage.OutputTokensDetails != nil {
			u.thinking = event.Usage.OutputTokensDetails
		}
		if !stopping {
			return
		}
		output := raw.Get("output_tokens")
		u.finalOutput = output.Type == ojson.Number && output.Int() >= 0 && output.Int() == int64(event.Usage.OutputTokens)
		if !u.finalOutput {
			// A final delta may explicitly report just the input. Retain only that
			// measured usage, never a starting output placeholder or a local estimate.
			input := raw.Get("input_tokens")
			if output.Exists() || input.Type != ojson.Number || input.Int() <= 0 || input.Int() != int64(event.Usage.InputTokens) || u.needsBillingSnapshot {
				return
			}
			snapshot := *event.Usage
			snapshot.OutputTokens = 0
			snapshot.OutputTokensDetails = nil
			if billing := dto.NewClaudeMessagesBillingUsage(&snapshot); billing != nil {
				u.inputOnly, _ = billing.CanonicalUsage()
			}
			return
		}
		billing := event.Usage.BillingUsage
		if billing == nil {
			if u.needsBillingSnapshot {
				return
			}
			snapshot := *event.Usage
			snapshot.OutputTokensDetails = u.thinking
			billing = dto.NewClaudeMessagesBillingUsage(&snapshot)
		}
		if billing != nil && !billing.Estimated {
			usage, ok := billing.CanonicalUsage()
			if ok && min(usage.PromptTokens, usage.CompletionTokens, usage.TotalTokens, usage.InputTokens, usage.PromptTokensDetails.CachedTokens, usage.PromptTokensDetails.CachedCreationTokens, usage.ClaudeCacheCreation5mTokens, usage.ClaudeCacheCreation1hTokens) >= 0 {
				u.confirmed = usage
			}
		}
	}
}

func ClaudeStreamHandler(c *gin.Context, resp *http.Response, info *relaycommon.RelayInfo) (*dto.Usage, *types.NewAPIError) {
	stream := NewStream(c, info)
	native := info.ChannelType == constant.ChannelTypeAnthropic && info.RelayFormat == types.RelayFormatClaude
	var reported *nativeStreamUsage
	if native {
		reported = &nativeStreamUsage{delivery: &service.StreamDelivery{Gateway: "incomplete"}}
		if req, ok := info.Request.(*dto.ClaudeRequest); ok && req != nil && req.Thinking != nil {
			switch req.Thinking.Display {
			case "omitted", "summarized":
				reported.delivery.Display = req.Thinking.Display
			}
		}
		if service.ClaudeNativeRouteEnabled(c, info.OriginModelName) {
			reported.signatures = &thinkingSignatureStream{}
		}
	}
	stream.reported = reported
	var err *types.NewAPIError
	helper.StreamScannerHandler(c, resp, info, func(data string, sr *helper.StreamResult) {
		if native {
			reported.receivedAt = sr.ReceivedAt
		}
		err = stream.HandleData(c, info, data)
		if err != nil {
			sr.Stop(err)
			return
		}
		if native && info.StreamStatus.ResponseOutcome() == string(relaycommon.ResponseOutcomeCompleted) {
			sr.Done()
		}
	})
	if native {
		d := reported.delivery
		if info.StreamStatus.EndReason == relaycommon.StreamEndReasonClientGone {
			d.Disconnected = true
		}
		common.SetContextKey(c, constant.ContextKeyStreamDelivery, d)
		common.SetContextKey(c, constant.ContextKeyResponseStreamStatus, info.StreamStatus)
	}
	info.StreamStatus.RequireTerminal()
	if native && info.StreamStatus.ResponseOutcome() != string(relaycommon.ResponseOutcomeCompleted) {
		if err == nil {
			status := http.StatusBadGateway
			if info.StreamStatus.EndReason == relaycommon.StreamEndReasonClientGone {
				status = 499
			}
			err = types.NewErrorWithStatusCode(errors.New(i18n.T(c, i18n.MsgRelayClaudeStreamInterrupted)), types.ErrorCodeBadResponseBody, status)
		}
		// Even an empty 200 stream may have started generation upstream.
		types.ErrOptionWithSkipRetry()(err)
		info.StreamStatus.MarkFailed(string(err.GetErrorCode()), "", err.StatusCode)
		return reported.confirmed, err
	}
	return stream.Finish(c, info, err)
}

func HandleClaudeResponseData(c *gin.Context, info *relaycommon.RelayInfo, claudeInfo *ClaudeResponseInfo, httpResp *http.Response, data []byte) *types.NewAPIError {
	var claudeResponse dto.ClaudeResponse
	err := common.Unmarshal(data, &claudeResponse)
	if err != nil {
		return types.NewError(err, types.ErrorCodeBadResponseBody)
	}
	if claudeError := claudeResponse.GetClaudeError(); claudeError != nil && claudeError.Type != "" {
		return types.WithClaudeError(*claudeError, http.StatusInternalServerError)
	}
	info.ObserveResponseModel(claudeResponse.Model)
	rawUsage := ojson.GetBytesNoCopy(data, "usage")
	if claudeInfo.Usage == nil {
		claudeInfo.Usage = &dto.Usage{}
	}
	if claudeResponse.Usage != nil {
		if info.GetChannelType() == constant.ChannelTypeAnthropic {
			mergeClaudeCounters(claudeResponse.Usage, rawUsage, nil)
		}
		claudeInfo.Usage.PromptTokens = claudeResponse.Usage.InputTokens
		claudeInfo.Usage.CompletionTokens = claudeResponse.Usage.OutputTokens
		claudeInfo.Usage.TotalTokens = claudeResponse.Usage.InputTokens + claudeResponse.Usage.OutputTokens
		claudeInfo.Usage.UsageSemantic = "anthropic"
		claudeInfo.Usage.BillingUsage = dto.CloneBillingUsage(claudeResponse.Usage.BillingUsage)
		if claudeInfo.Usage.BillingUsage == nil {
			claudeInfo.Usage.BillingUsage = dto.NewClaudeMessagesBillingUsage(claudeResponse.Usage)
		}
		applyClaudeCacheUsage(claudeInfo.Usage, claudeResponse.Usage)
		claudeInfo.Usage.CompletionTokenDetails.ReasoningTokens = claudeResponse.Usage.GetThinkingTokens()
	}
	observeClaudeResponse(c, info, &claudeResponse, rawUsage, "", data)
	var responseData []byte
	switch info.RelayFormat {
	case types.RelayFormatOpenAI:
		openaiResponse := ResponseClaude2OpenAI(&claudeResponse)
		openaiResponse.Usage = buildOpenAIStyleUsageFromClaudeUsage(claudeInfo.Usage)
		responseData, err = common.Marshal(openaiResponse)
		if err != nil {
			return types.NewError(err, types.ErrorCodeBadResponseBody)
		}
	case types.RelayFormatOpenAIResponses:
		convertResult, err := service.ConvertResponse(c, info, types.RelayFormatOpenAIResponses, &claudeResponse)
		if err != nil {
			return types.NewError(err, types.ErrorCodeBadResponseBody)
		}
		responsesResponse, ok := convertResult.Value.(*dto.OpenAIResponsesResponse)
		if !ok {
			return types.NewError(fmt.Errorf("expected OpenAI Responses response, got %T", convertResult.Value), types.ErrorCodeBadResponseBody)
		}
		if responseID := helper.GetResponseID(c); responseID != "" {
			responsesResponse.ID = responseID
		}
		responseData, err = common.Marshal(responsesResponse)
		if err != nil {
			return types.NewError(err, types.ErrorCodeBadResponseBody)
		}
	case types.RelayFormatClaude:
		if info.GetChannelType() == constant.ChannelTypeAnthropic && service.ClaudeNativeRouteEnabled(c, info.OriginModelName) {
			for _, block := range claudeResponse.Content {
				if block.Type == "tool_use" {
					service.RememberClaudeToolUse(c, info.OriginModelName, info.GetChannelID(), block.Id)
				}
				if block.Type == "thinking" && block.Signature != "" {
					service.RememberClaudeSignature(c, info.OriginModelName, info.GetChannelID(), sha256.Sum256([]byte(block.Signature)))
				}
			}
		}
		responseData = data
	case types.RelayFormatGemini:
		{
			convertResult, convertErr := service.ConvertResponse(c, info, types.RelayFormatGemini, &claudeResponse)
			if convertErr != nil {
				return types.NewError(convertErr, types.ErrorCodeBadResponseBody)
			}
			geminiResponse, ok := convertResult.Value.(*dto.GeminiChatResponse)
			if !ok {
				return types.NewError(fmt.Errorf("expected Gemini generateContent response, got %T", convertResult.Value), types.ErrorCodeBadResponseBody)
			}
			responseData, err = common.Marshal(geminiResponse)
			if err != nil {
				return types.NewError(err, types.ErrorCodeBadResponseBody)
			}
		}
	}

	for i := range claudeResponse.Content {
		countClaudeContentBlockTools(info, &claudeResponse.Content[i])
	}
	if claudeResponse.Usage != nil {
		recordClaudeServerToolUse(info, claudeResponse.Usage.ServerToolUse)
	}

	service.IOCopyBytesGracefully(c, httpResp, responseData)
	return nil
}

func ClaudeHandler(c *gin.Context, resp *http.Response, info *relaycommon.RelayInfo) (*dto.Usage, *types.NewAPIError) {
	defer service.CloseResponseBodyGracefully(resp)

	claudeInfo := &ClaudeResponseInfo{
		ResponseId:   helper.GetResponseID(c),
		Created:      common.GetTimestamp(),
		Model:        info.UpstreamModelName,
		ResponseText: strings.Builder{},
		Usage:        &dto.Usage{},
	}
	responseBody, err := io.ReadAll(resp.Body)
	if err != nil {
		return nil, types.NewError(err, types.ErrorCodeBadResponseBody)
	}
	logger.LogDebug(c, "responseBody: %s", responseBody)
	handleErr := HandleClaudeResponseData(c, info, claudeInfo, resp, responseBody)
	if handleErr != nil {
		return nil, handleErr
	}
	return claudeInfo.Usage, nil
}
