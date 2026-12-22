package router

import (
	"fmt"
	"io"
	"net/http"
	"strings"
	"testing"
	"time"

	"github.com/QuantumNous/new-api/common"
	"github.com/QuantumNous/new-api/constant"
	"github.com/QuantumNous/new-api/model"
	"github.com/QuantumNous/new-api/relaykit/dto"
	"github.com/QuantumNous/new-api/service"
	"github.com/stretchr/testify/assert"
	"github.com/stretchr/testify/require"
)

func TestClaudeSignedTaskContinuation(t *testing.T) {
	t.Setenv("CLAUDE_NATIVE_ROUTE_AFFINITY", "true")
	old := common.RetryTimes
	common.RetryTimes = 2
	t.Cleanup(func() { common.RetryTimes = old })
	const name = "claude-opus-4-6"
	const dropped = `[{"type":"thinking_dropped","reason":"end_user_binding_mismatch"}]`
	for _, tc := range []struct {
		label, changes            string
		quota, allowTools, stream bool
	}{
		{"quota missing diagnostics", "null", true, true, false},
		{"quota dropped thinking", dropped, true, true, false},
		{"quota streamed tool", dropped, true, true, true},
		{"own tools without cross-channel tool transfer", "[]", true, false, false},
		{"source recovered", "null", false, false, false},
	} {
		t.Run(tc.label, func(t *testing.T) {
			h := newRelayHarness(t)
			service.ClearChannelAffinityCacheAll()
			t.Cleanup(func() { service.ClearChannelAffinityCacheAll() })
			src := h.newChannel(constant.ChannelTypeAnthropic, "source")
			src.Models = name
			src.SetSetting(dto.ChannelSettings{PassThroughBodyEnabled: true})
			h.install(t, src)
			dst := h.newChannel(constant.ChannelTypeAnthropic, "backup")
			dst.Models = name
			dst.SetSetting(dto.ChannelSettings{PassThroughBodyEnabled: true})
			require.NoError(t, dst.Insert())
			t.Setenv("CLAUDE_SIGNED_FAILOVER", fmt.Sprintf(`[{"model":%q,"from":%d,"to":%d,"tools":%t}]`, name, src.Id, dst.Id, tc.allowTools))
			const signed = `[{"type":"thinking","thinking":"","signature":"sig-origin"},{"type":"text","text":"start"}]`
			const done = `[{"type":"text","text":"done"}]`
			tool := func(i int) string {
				return fmt.Sprintf(`{"type":"tool_use","id":"toolu_%d","name":"lookup","input":{}}`, i)
			}
			h.upstream.respond = func(w http.ResponseWriter, attempt int, req capturedRequest) {
				w.Header().Set("Content-Type", "application/json")
				if tc.quota && attempt == 2 {
					w.Header().Set("X-Cpa-Claude-Quota", "pool-5h")
					w.Header().Set("X-Cpa-Claude-Reset", fmt.Sprint(time.Now().Unix()+3600))
					w.Header().Set("Retry-After", "3600")
					w.WriteHeader(429)
					_, _ = io.WriteString(w, `{"type":"error","error":{"type":"rate_limit_error","message":"quota"}}`)
					return
				}
				if tc.quota && attempt > 2 {
					attempt--
				}
				if tc.stream && attempt == 2 {
					w.Header().Set("Content-Type", "text/event-stream")
					_, _ = fmt.Fprintf(w, "event: message_start\ndata: "+`{"type":"message_start","message":{"id":"msg_test","type":"message","role":"assistant","input_transformations":%s,"content":[],"usage":{"input_tokens":2,"output_tokens":0}}}`+"\n\n", tc.changes)
					_, _ = fmt.Fprintf(w, "event: content_block_start\ndata: "+`{"type":"content_block_start","index":0,"content_block":%s}`+"\n\n", tool(1))
					_, _ = io.WriteString(w, `event: content_block_stop
data: {"type":"content_block_stop","index":0}

event: message_delta
data: {"type":"message_delta","delta":{"stop_reason":"tool_use"},"usage":{"output_tokens":3}}

event: message_stop
data: {"type":"message_stop"}

`)
					return
				}
				content, stop := done, "end_turn"
				switch attempt {
				case 1:
					content = signed
				case 2, 3:
					content = "[" + tool(attempt-1) + "]"
					stop = "tool_use"
				}
				_, _ = fmt.Fprintf(w, `{"type":"message","role":"assistant","input_transformations":%s,"content":%s,"stop_reason":%q,"usage":{"input_tokens":2,"output_tokens":3}}`, tc.changes, content, stop)
			}
			history := fmt.Sprintf(`{"model":%q,"max_tokens":64,"tools":[{"name":"lookup","input_schema":{"type":"object"}}],"messages":[{"role":"user","content":"begin"}`, name)
			first := h.post(t, "/v1/messages", history+"]}")
			require.Equal(t, 200, first.status)
			require.Positive(t, first.quota)
			if !tc.quota {
				require.NoError(t, model.DB.Model(src).Update("status", common.ChannelStatusManuallyDisabled).Error)
			}
			model.InitChannelCache()
			history += `,{"role":"assistant","content":` + signed + `},{"role":"user","content":"go"}`
			calls := 1
			if tc.quota {
				calls++
			}
			for round := 1; round <= 3; round++ {
				body := history + fmt.Sprintf(`],"stream":%t}`, tc.stream && round == 1)
				out := h.post(t, "/v1/messages", body)
				require.Equal(t, 200, out.status, "round %d: %s", round, out.body)
				assert.Equal(t, first.quota, out.quota)
				calls++
				sent := h.upstream.captured()
				require.Len(t, sent, calls)
				if tc.quota && round == 1 {
					assert.Equal(t, "source", sent[1].Header.Get("X-Api-Key"))
					assert.Equal(t, body, sent[1].Body)
				}
				assert.Equal(t, "backup", sent[calls-1].Header.Get("X-Api-Key"))
				assert.Equal(t, body, sent[calls-1].Body)
				if round == 3 {
					assert.Contains(t, out.body, "done")
					break
				}
				if tc.changes == dropped {
					assert.Contains(t, out.body, "thinking_dropped")
				}
				assert.Equal(t, 1, strings.Count(out.body, fmt.Sprintf("toolu_%d", round)))
				if !tc.quota && round == 1 {
					require.NoError(t, model.DB.Model(src).Update("status", common.ChannelStatusEnabled).Error)
					model.InitChannelCache()
				}
				history += fmt.Sprintf(`,{"role":"assistant","content":[%s]},{"role":"user","content":[{"type":"tool_result","tool_use_id":"toolu_%d","content":"ok"}]}`, tool(round), round)
				if round == 2 {
					history += `,{"role":"user","content":"continue"}`
				}
			}
		})
	}
}
