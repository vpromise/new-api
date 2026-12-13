package claude

import (
	"fmt"
	"net/http/httptest"
	"strings"
	"testing"

	"github.com/MoeForge/moego/ojson"
	"github.com/QuantumNous/new-api/constant"
	relaycommon "github.com/QuantumNous/new-api/relay/common"
	"github.com/QuantumNous/new-api/relaykit/dto"
	"github.com/QuantumNous/new-api/relaykit/types"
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
