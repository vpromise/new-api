package claude

import (
	"fmt"
	"io"
	"net/http"
	"net/http/httptest"
	"strings"
	"testing"

	"github.com/MoeForge/moego/ojson"
	"github.com/QuantumNous/new-api/common"
	"github.com/QuantumNous/new-api/constant"
	relaycommon "github.com/QuantumNous/new-api/relay/common"
	"github.com/QuantumNous/new-api/relaykit/dto"
	"github.com/QuantumNous/new-api/relaykit/types"
	"github.com/QuantumNous/new-api/service"
	"github.com/QuantumNous/new-api/setting/model_setting"
	"github.com/gin-gonic/gin"
	"github.com/stretchr/testify/assert"
	"github.com/stretchr/testify/require"
)

func TestPatchClaudeMessageDeltaUsageDataPreserveUnknownFields(t *testing.T) {
	originalData := `{"type":"message_delta","delta":{"stop_reason":"end_turn","stop_sequence":null},"usage":{"output_tokens":53},"vendor_meta":{"trace_id":"trace_001"}}`
	usage := &dto.ClaudeUsage{
		InputTokens:              100,
		CacheReadInputTokens:     30,
		CacheCreationInputTokens: 50,
	}

	patchedData := patchClaudeMessageDeltaUsageData(originalData, usage)

	require.Equal(t, "message_delta", ojson.Get(patchedData, "type").String())
	require.Equal(t, "end_turn", ojson.Get(patchedData, "delta.stop_reason").String())
	require.Equal(t, "trace_001", ojson.Get(patchedData, "vendor_meta.trace_id").String())
	require.EqualValues(t, 53, ojson.Get(patchedData, "usage.output_tokens").Int())
	require.EqualValues(t, 100, ojson.Get(patchedData, "usage.input_tokens").Int())
	require.EqualValues(t, 30, ojson.Get(patchedData, "usage.cache_read_input_tokens").Int())
	require.EqualValues(t, 50, ojson.Get(patchedData, "usage.cache_creation_input_tokens").Int())
}

func TestPatchClaudeMessageDeltaUsageDataZeroValueChecks(t *testing.T) {
	originalData := `{"type":"message_delta","usage":{"output_tokens":53,"input_tokens":9,"cache_read_input_tokens":0}}`
	usage := &dto.ClaudeUsage{
		InputTokens:              100,
		CacheReadInputTokens:     30,
		CacheCreationInputTokens: 0,
	}

	patchedData := patchClaudeMessageDeltaUsageData(originalData, usage)

	require.EqualValues(t, 9, ojson.Get(patchedData, "usage.input_tokens").Int())
	require.EqualValues(t, 30, ojson.Get(patchedData, "usage.cache_read_input_tokens").Int())
	assert.False(t, ojson.Get(patchedData, "usage.cache_creation_input_tokens").Exists())
}

func TestShouldSkipClaudeMessageDeltaUsagePatch(t *testing.T) {
	originGlobalPassThrough := model_setting.GetGlobalSettings().PassThroughRequestEnabled
	t.Cleanup(func() {
		model_setting.GetGlobalSettings().PassThroughRequestEnabled = originGlobalPassThrough
	})

	model_setting.GetGlobalSettings().PassThroughRequestEnabled = true
	assert.True(t, shouldSkipClaudeMessageDeltaUsagePatch(&relaycommon.RelayInfo{}))

	model_setting.GetGlobalSettings().PassThroughRequestEnabled = false
	assert.True(t, shouldSkipClaudeMessageDeltaUsagePatch(&relaycommon.RelayInfo{
		ChannelMeta: &relaycommon.ChannelMeta{ChannelSetting: dto.ChannelSettings{PassThroughBodyEnabled: true}},
	}))
	assert.False(t, shouldSkipClaudeMessageDeltaUsagePatch(&relaycommon.RelayInfo{
		ChannelMeta: &relaycommon.ChannelMeta{ChannelSetting: dto.ChannelSettings{PassThroughBodyEnabled: false}},
	}))
}

func TestNativeClaudeStreamPreservesUpstreamCacheUsage(t *testing.T) {
	const delta = `{"type":"message_delta","delta":{"stop_reason":"end_turn"},"usage":{"output_tokens":2}}`
	for _, tt := range []struct {
		name, split    string
		want5m, want1h int
	}{
		{name: "total only"},
		{name: "5m only", split: `,"cache_creation":{"ephemeral_5m_input_tokens":600,"ephemeral_1h_input_tokens":0}`, want5m: 600},
		{name: "1h only", split: `,"cache_creation":{"ephemeral_5m_input_tokens":0,"ephemeral_1h_input_tokens":600}`, want1h: 600},
		{name: "mixed", split: `,"cache_creation":{"ephemeral_5m_input_tokens":200,"ephemeral_1h_input_tokens":400}`, want5m: 200, want1h: 400},
	} {
		t.Run(tt.name, func(t *testing.T) {
			start := fmt.Sprintf(`{"type":"message_start","message":{"id":"msg_fixture","model":"claude-opus-5-5","usage":{"input_tokens":4,"output_tokens":0,"cache_creation_input_tokens":600%s}}}`, tt.split)
			rec := httptest.NewRecorder()
			ctx, _ := gin.CreateTestContext(rec)
			ctx.Request = httptest.NewRequest("POST", "/v1/messages", nil)
			info := &relaycommon.RelayInfo{
				RelayFormat: types.RelayFormatClaude,
				ChannelMeta: &relaycommon.ChannelMeta{ChannelType: constant.ChannelTypeAnthropic},
			}
			state := &ClaudeResponseInfo{Usage: &dto.Usage{}}
			require.Nil(t, HandleStreamResponseData(ctx, info, state, start))
			require.Nil(t, HandleStreamResponseData(ctx, info, state, delta))
			assert.Contains(t, rec.Body.String(), "data: "+start+"\n")
			assert.Contains(t, rec.Body.String(), "data: "+delta+"\n")
			assert.Equal(t, 600, state.Usage.PromptTokensDetails.CachedCreationTokens)
			assert.Equal(t, tt.want5m, state.Usage.ClaudeCacheCreation5mTokens)
			assert.Equal(t, tt.want1h, state.Usage.ClaudeCacheCreation1hTokens)
			assert.Equal(t, 2, state.Usage.CompletionTokens)
		})
	}
}

func TestBuildMessageDeltaPatchUsage(t *testing.T) {
	t.Run("merge missing fields from claudeInfo", func(t *testing.T) {
		claudeResponse := &dto.ClaudeResponse{Usage: &dto.ClaudeUsage{OutputTokens: 53}}
		claudeInfo := &ClaudeResponseInfo{
			Usage: &dto.Usage{
				PromptTokens: 100,
				PromptTokensDetails: dto.InputTokenDetails{
					CachedTokens:         30,
					CachedCreationTokens: 50,
				},
				ClaudeCacheCreation5mTokens: 10,
				ClaudeCacheCreation1hTokens: 20,
			},
		}

		usage := buildMessageDeltaPatchUsage(claudeResponse, claudeInfo)
		require.NotNil(t, usage)
		require.EqualValues(t, 100, usage.InputTokens)
		require.EqualValues(t, 30, usage.CacheReadInputTokens)
		require.EqualValues(t, 50, usage.CacheCreationInputTokens)
		require.EqualValues(t, 53, usage.OutputTokens)
		require.NotNil(t, usage.CacheCreation)
		require.EqualValues(t, 30, usage.CacheCreation.Ephemeral5mInputTokens)
		require.EqualValues(t, 20, usage.CacheCreation.Ephemeral1hInputTokens)
	})

	t.Run("keep upstream non-zero values", func(t *testing.T) {
		claudeResponse := &dto.ClaudeResponse{Usage: &dto.ClaudeUsage{
			InputTokens:              9,
			CacheReadInputTokens:     7,
			CacheCreationInputTokens: 6,
		}}
		claudeInfo := &ClaudeResponseInfo{Usage: &dto.Usage{
			PromptTokens: 100,
			PromptTokensDetails: dto.InputTokenDetails{
				CachedTokens:         30,
				CachedCreationTokens: 50,
			},
		}}

		usage := buildMessageDeltaPatchUsage(claudeResponse, claudeInfo)
		require.EqualValues(t, 9, usage.InputTokens)
		require.EqualValues(t, 7, usage.CacheReadInputTokens)
		require.EqualValues(t, 6, usage.CacheCreationInputTokens)
	})

	t.Run("default aggregate cache creation to 5m when split missing", func(t *testing.T) {
		claudeResponse := &dto.ClaudeResponse{Usage: &dto.ClaudeUsage{
			OutputTokens:             53,
			CacheCreationInputTokens: 50,
		}}
		claudeInfo := &ClaudeResponseInfo{Usage: &dto.Usage{
			PromptTokensDetails: dto.InputTokenDetails{
				CachedCreationTokens: 50,
			},
		}}

		usage := buildMessageDeltaPatchUsage(claudeResponse, claudeInfo)
		require.NotNil(t, usage)
		require.NotNil(t, usage.CacheCreation)
		require.EqualValues(t, 50, usage.CacheCreation.Ephemeral5mInputTokens)
		require.EqualValues(t, 0, usage.CacheCreation.Ephemeral1hInputTokens)
	})
}

func TestNativeClaudeStreamCacheCorrections(t *testing.T) {
	const first = `{"type":"message_start","message":{"model":"claude-opus-5","usage":{"input_tokens":2,"cache_read_input_tokens":1397,"cache_creation_input_tokens":156,"cache_creation":{"ephemeral_5m_input_tokens":120,"ephemeral_1h_input_tokens":36}}}}`
	for _, start := range []string{first, strings.Replace(first, `"cache_creation_input_tokens":156,`, "", 1)} {
		for _, tc := range []struct {
			name, fields             string
			read, write, short, long int
		}{
			{"omitted", "", 1397, 156, 120, 36},
			{"repeated aggregate", `,"cache_creation_input_tokens":156`, 1397, 156, 120, 36},
			{"null split", `,"cache_creation":null`, 1397, 156, 120, 36},
			{"explicit zero", `,"cache_read_input_tokens":0,"cache_creation_input_tokens":0`, 0, 0, 0, 0},
			{"split correction", `,"cache_creation":{"ephemeral_5m_input_tokens":156,"ephemeral_1h_input_tokens":0}`, 1397, 156, 156, 0},
			{"split only update", `,"cache_creation":{"ephemeral_1h_input_tokens":80}`, 1397, 80, 0, 80},
			{"split replacement", `,"cache_creation_input_tokens":90,"cache_creation":{"ephemeral_5m_input_tokens":90}`, 1397, 90, 90, 0},
			{"total without split", `,"cache_creation_input_tokens":90`, 1397, 90, 0, 0},
			{"negative read", `,"cache_read_input_tokens":-8`, 1397, 156, 120, 36},
			{"overflow", `,"cache_read_input_tokens":9223372036854775807`, 1397, 156, 120, 36},
			{"invalid lifetime", `,"cache_creation":{"ephemeral_1h_input_tokens":-1}`, 1397, 156, 120, 36},
			{"legacy lifetime", `,"cache_creation_input_tokens":80,"claude_cache_creation_1_h_tokens":80`, 1397, 80, 0, 80},
			{"legacy split only", `,"claude_cache_creation_1_h_tokens":80`, 1397, 80, 0, 80},
			{"total zero with stale breakdown", `,"cache_creation_input_tokens":0,"cache_creation":{"ephemeral_1h_input_tokens":36}`, 1397, 0, 0, 0},
			{"write becomes read", `,"cache_creation_input_tokens":0,"cache_read_input_tokens":1553`, 1553, 0, 0, 0},
		} {
			name := tc.name
			if start != first {
				name += " with split-only start"
			}
			t.Run(name, func(t *testing.T) {
				rec := httptest.NewRecorder()
				ctx, _ := gin.CreateTestContext(rec)
				ctx.Request = httptest.NewRequest("POST", "/v1/messages", nil)
				info := &relaycommon.RelayInfo{RelayFormat: types.RelayFormatClaude, ChannelMeta: &relaycommon.ChannelMeta{ChannelType: constant.ChannelTypeAnthropic}}
				state := &ClaudeResponseInfo{Usage: &dto.Usage{}}
				var measured nativeStreamUsage
				delta := `{"type":"message_delta","delta":{"stop_reason":"end_turn"},"usage":{"output_tokens":12` + tc.fields + `}}`
				for _, event := range []string{start, delta, `{"type":"message_stop"}`} {
					require.Nil(t, handleStreamResponseData(ctx, info, state, event, &measured))
					require.Contains(t, rec.Body.String(), "data: "+event+"\n")
				}
				HandleStreamFinalResponse(ctx, info, state)
				bill, ok := state.Usage.BillingUsage.CanonicalUsage()
				require.True(t, ok)
				for label, u := range map[string]*dto.Usage{"complete": state.Usage, "settlement": bill, "interrupted after stop delta": measured.confirmed} {
					require.NotNil(t, u)
					got := [4]int{u.PromptTokensDetails.CachedTokens, u.PromptTokensDetails.CachedCreationTokens, u.ClaudeCacheCreation5mTokens, u.ClaudeCacheCreation1hTokens}
					want := [4]int{tc.read, tc.write, tc.short, tc.long}
					assert.Equal(t, want, got, label)
				}
			})
		}
	}
}

func TestClaudeConvertedStreamCacheCorrection(t *testing.T) {
	previousTimeout := constant.StreamingTimeout
	constant.StreamingTimeout = 30
	t.Cleanup(func() { constant.StreamingTimeout = previousTimeout })
	const wire = "data: " + `{"type":"message_start","message":{"id":"msg_tool","model":"claude-opus-5","usage":{"input_tokens":2,"cache_creation":{"ephemeral_5m_input_tokens":120,"ephemeral_1h_input_tokens":36}}}}` + "\n\n" +
		"data: " + `{"type":"message_delta","delta":{"stop_reason":"end_turn"},"usage":{"cache_creation_input_tokens":0,"cache_read_input_tokens":1553,"output_tokens":12}}` + "\n\n" +
		"data: " + `{"type":"message_stop"}` + "\n\n"
	for _, tc := range []struct {
		name, path, field string
		format            types.RelayFormat
		handler           func(*gin.Context, *http.Response, *relaycommon.RelayInfo) (*dto.Usage, *types.NewAPIError)
	}{
		{"chat", "/v1/chat/completions", "prompt_tokens", types.RelayFormatOpenAI, ClaudeStreamHandler},
		{"responses", "/v1/responses", "input_tokens", types.RelayFormatOpenAIResponses, ClaudeResponsesStreamHandler},
	} {
		t.Run(tc.name, func(t *testing.T) {
			rec := httptest.NewRecorder()
			ctx, _ := gin.CreateTestContext(rec)
			ctx.Request = httptest.NewRequest("POST", tc.path, nil)
			info := &relaycommon.RelayInfo{RelayFormat: tc.format, IsStream: true, DisablePing: true, ShouldIncludeUsage: true, ChannelMeta: &relaycommon.ChannelMeta{ChannelType: constant.ChannelTypeAnthropic}}
			usage, err := tc.handler(ctx, &http.Response{StatusCode: http.StatusOK, Header: make(http.Header), Body: io.NopCloser(strings.NewReader(wire))}, info)
			require.Nil(t, err)
			require.NotNil(t, usage)
			bill, ok := usage.BillingUsage.CanonicalUsage()
			require.True(t, ok)
			assert.Zero(t, bill.PromptTokensDetails.CachedCreationTokens)
			assert.Equal(t, 1555, bill.InputTokens)
			assert.Contains(t, rec.Body.String(), `"`+tc.field+`":1555`)
			assert.NotContains(t, rec.Body.String(), `"`+tc.field+`":1711`)
		})
	}
}

func TestClaudeJSONCacheCounters(t *testing.T) {
	for _, tc := range []struct {
		fields      string
		read, write int
	}{
		{`"cache_read_input_tokens":-1`, 0, 0},
		{`"cache_creation_input_tokens":0,"cache_creation":{"ephemeral_1h_input_tokens":36}`, 0, 0},
		{`"cache_creation_input_tokens":10,"cache_creation":{"ephemeral_1h_input_tokens":36}`, 0, 10},
		{`"cache_read_input_tokens":9223372036854775807`, 0, 0},
		{`"cache_creation_input_tokens":null,"cache_creation":{"ephemeral_5m_input_tokens":30}`, 0, 30},
	} {
		rec := httptest.NewRecorder()
		ctx, _ := gin.CreateTestContext(rec)
		ctx.Request = httptest.NewRequest("POST", "/v1/messages", nil)
		info := &relaycommon.RelayInfo{RelayFormat: types.RelayFormatClaude, ChannelMeta: &relaycommon.ChannelMeta{ChannelType: constant.ChannelTypeAnthropic}}
		state := &ClaudeResponseInfo{Usage: &dto.Usage{}}
		raw := []byte(`{"type":"message","content":[],"usage":{"input_tokens":2,"output_tokens":3,` + tc.fields + `}}`)
		require.Nil(t, HandleClaudeResponseData(ctx, info, state, nil, raw))
		assert.Equal(t, string(raw), rec.Body.String())
		bill, ok := state.Usage.BillingUsage.CanonicalUsage()
		require.True(t, ok, tc.fields)
		assert.Equal(t, tc.read, bill.PromptTokensDetails.CachedTokens)
		assert.Equal(t, tc.write, bill.PromptTokensDetails.CachedCreationTokens)
		assert.LessOrEqual(t, bill.ClaudeCacheCreation1hTokens+bill.ClaudeCacheCreation5mTokens, tc.write)
	}
}

func TestClaudeResponsesRefusalDiagnosticsResetOnRetry(t *testing.T) {
	previousTimeout := constant.StreamingTimeout
	constant.StreamingTimeout = 30
	t.Cleanup(func() { constant.StreamingTimeout = previousTimeout })
	const wire = "data: " + `{"type":"message_start","message":{"id":"msg_refusal","model":"claude-opus-5","content":[],"usage":{"input_tokens":20}}}` + "\n\n" +
		"data: " + `{"type":"message_delta","delta":{"stop_reason":"refusal","stop_details":{"type":"refusal","category":"general_harms","explanation":"private-explanation"}},"usage":{"output_tokens":0}}` + "\n\n" +
		"data: " + `{"type":"message_stop"}` + "\n\n"
	ctx, _ := gin.CreateTestContext(httptest.NewRecorder())
	ctx.Request = httptest.NewRequest(http.MethodPost, "/v1/responses", nil)
	common.SetContextKey(ctx, constant.ContextKeyChannelType, constant.ChannelTypeAnthropic)
	info := &relaycommon.RelayInfo{RelayFormat: types.RelayFormatOpenAIResponses, IsStream: true, DisablePing: true}
	info.InitChannelMeta(ctx)
	_, err := ClaudeResponsesStreamHandler(ctx, &http.Response{StatusCode: http.StatusOK, Header: make(http.Header), Body: io.NopCloser(strings.NewReader(wire))}, info)
	require.Nil(t, err)
	assert.True(t, info.PerformanceBusinessRejection)
	assert.True(t, info.ClaudeRefusal.ConfirmedBeforeOutput())
	first := service.GenerateTextOtherInfo(ctx, info, 1, 1, 1, 0, 0, 0, 0)
	info.InitChannelMeta(ctx)
	assert.False(t, info.ClaudeRefusal.ConfirmedBeforeOutput())
	assert.Empty(t, common.GetContextKeyString(ctx, constant.ContextKeyAdminRejectReason))
	retry := service.GenerateTextOtherInfo(ctx, info, 1, 1, 1, 0, 0, 0, 0)
	assert.NotContains(t, retry.JSONString(), "claude_diagnostics")
	assert.Equal(t, "general_harms", ojson.Get(first.JSONString(), "admin_info.claude_diagnostics.stop_details.category").Str)
	assert.NotContains(t, first.JSONString(), "private-explanation")
}
