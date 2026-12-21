package router

import (
	"context"
	"fmt"
	"io"
	"net/http"
	"net/http/httptest"
	"os"
	"slices"
	"strings"
	"sync"
	"testing"
	"time"

	"github.com/QuantumNous/new-api/common"
	"github.com/QuantumNous/new-api/constant"
	"github.com/QuantumNous/new-api/controller"
	"github.com/QuantumNous/new-api/i18n"
	"github.com/QuantumNous/new-api/model"
	"github.com/QuantumNous/new-api/pkg/jsplugin"
	"github.com/QuantumNous/new-api/plugins"
	relaycommon "github.com/QuantumNous/new-api/relay/common"
	"github.com/QuantumNous/new-api/relaykit/dto"
	"github.com/QuantumNous/new-api/service"
	"github.com/QuantumNous/new-api/setting/operation_setting"
	"github.com/gin-gonic/gin"
	"github.com/glebarez/sqlite"
	"github.com/stretchr/testify/assert"
	"github.com/stretchr/testify/require"
	"github.com/tidwall/gjson"
	"gorm.io/driver/mysql"
	"gorm.io/driver/postgres"
	"gorm.io/gorm"
)

func TestClaudeCountTokensUsesNativeChannelWithoutChargingQuota(t *testing.T) {
	const rejection = `{ "type":"error", "request_id":"req_upstream_count", "error":{"type":"invalid_request_error","message":"invalid beta"} }`
	h := newRelayHarness(t)
	h.upstream.respond = func(w http.ResponseWriter, _ int, request capturedRequest) {
		w.Header().Set("Content-Type", "application/json")
		switch {
		case strings.Contains(request.Body, "reject this"):
			w.WriteHeader(http.StatusBadRequest)
			_, _ = io.WriteString(w, rejection)
		case strings.Contains(request.Body, "invalid response"):
			_, _ = io.WriteString(w, `{"input_tokens":-1}`)
		default:
			_, _ = io.WriteString(w, `{"input_tokens":137}`)
		}
	}
	candidate := h.newChannel(constant.ChannelTypeAnthropic, "upstream-claude-key")
	candidate.ModelMapping = common.GetPointer(`{"` + relayTestModel + `":"claude-sonnet-4-6"}`)
	candidate.HeaderOverride = common.GetPointer(`{"X-App":"{client_header:X-App}"}`)
	h.install(t, candidate)
	other := h.newChannel(constant.ChannelTypeOpenAI, "other-channel-key")
	priority := int64(10)
	other.Priority = &priority
	require.NoError(t, other.Insert())
	model.InitChannelCache()

	body := `{ "model":"` + relayTestModel + `", "messages":[{"role":"user","content":"count this"}], "inference_extension":{"mode":"test"} }`
	path := constant.ClaudeCountTokensPath + "?beta=true"
	headers := http.Header{
		"Content-Type":      {"application/json"},
		"Anthropic-Beta":    {"beta-one", "beta-two"},
		"Anthropic-Version": {"2023-06-01"},
		"X-App":             {"cli"},
	}
	unauthenticated := h.sendWithHeaders(t, path, body, headers)
	assert.Equal(t, http.StatusUnauthorized, unauthenticated.status)
	require.Empty(t, h.upstream.captured())

	headers.Set("X-Api-Key", relayTestToken)
	outcome := h.sendWithHeaders(t, path, body, headers)
	require.Equal(t, http.StatusOK, outcome.status, outcome.body)
	assert.JSONEq(t, `{"input_tokens":137}`, outcome.body)
	assert.Zero(t, outcome.quota)
	assert.Zero(t, outcome.log.Id)
	sent := h.upstream.captured()
	require.Len(t, sent, 1)
	assert.Equal(t, http.MethodPost, sent[0].Method)
	assert.Equal(t, path, sent[0].URL)
	assert.Equal(t, strings.Replace(body, relayTestModel, "claude-sonnet-4-6", 1), sent[0].Body)
	assert.Equal(t, "upstream-claude-key", sent[0].Header.Get("X-Api-Key"))
	assert.Empty(t, sent[0].Header.Get("Authorization"))
	assert.Equal(t, "2023-06-01", sent[0].Header.Get("Anthropic-Version"))
	assert.Equal(t, "beta-one,beta-two", sent[0].Header.Get("Anthropic-Beta"))
	assert.Equal(t, "cli", sent[0].Header.Get("X-App"))

	rejected := h.sendWithHeaders(t, path, strings.Replace(body, "count this", "reject this", 1), headers)
	assert.Equal(t, http.StatusBadRequest, rejected.status)
	assert.Equal(t, rejection, rejected.body)
	assert.NotEmpty(t, rejected.header.Get(common.RequestIdKey))
	invalid := h.sendWithHeaders(t, path, strings.Replace(body, "count this", "invalid response", 1), headers)
	assert.Equal(t, http.StatusBadGateway, invalid.status)
}

// The fixture returns its own opaque diagnostics only when it receives the
// invalid input. The wire expectations do not depend on vendor error wording.
func TestNativeClaudeMessagesReturnsUpstreamValidation(t *testing.T) {
	t.Setenv("CLAUDE_NATIVE_API_COMPATIBILITY", "true")
	const modelID = "claude-opus-4-6"
	const user = `{"role":"user","content":"hello"}`
	const badHistory = `{"role":"assistant","content":[{"type":"thinking","thinking":"fixture history","signature":"invalid-fixture"}]}`
	const emptySignature = `{"role":"assistant","content":[{"type":"thinking","thinking":"fixture history","signature":""}]}`
	const missingSignature = `{"role":"assistant","content":[{"type":"thinking","thinking":"fixture history"}]}`
	const zero = `,"thinking":{"type":"enabled","budget_tokens":0}`
	const maxTokens = `,"max_tokens":64`
	errorBody := func(id string) string {
		return `{ "type": "error", "request_id": "` + id + `", "error": { "type": "invalid_request_error", "message": "local fixture ` + id + `" }, "fixture": true }`
	}
	settings := operation_setting.GetGeneralSetting()
	enabled, interval := settings.PingIntervalEnabled, settings.PingIntervalSeconds
	settings.PingIntervalEnabled, settings.PingIntervalSeconds = true, 1
	t.Cleanup(func() { settings.PingIntervalEnabled, settings.PingIntervalSeconds = enabled, interval })
	for _, passthrough := range []bool{false, true} {
		t.Run(fmt.Sprintf("passthrough=%t", passthrough), func(t *testing.T) {
			h := newRelayHarness(t)
			ch := h.newChannel(constant.ChannelTypeAnthropic, "fixture-channel-key")
			ch.Models = modelID
			ch.SetSetting(dto.ChannelSettings{PassThroughBodyEnabled: passthrough, SystemPrompt: "channel fixture instructions", SystemPromptOverride: true})
			h.install(t, ch)
			h.upstream.respond = func(w http.ResponseWriter, _ int, r capturedRequest) {
				var id string
				switch {
				case strings.Contains(r.Header.Get("Anthropic-Beta"), "fixture-unknown-beta"):
					id = "req_fixture_beta"
				case !gjson.Get(r.Body, "max_tokens").Exists():
					id = "req_fixture_missing"
				case gjson.Get(r.Body, "thinking.type").Str == "enabled" && gjson.Get(r.Body, "thinking.budget_tokens").Raw == "0":
					id = "req_fixture_zero"
				case gjson.Get(r.Body, "messages.1.content.0.type").Str == "thinking":
					signature := gjson.Get(r.Body, "messages.1.content.0.signature")
					if !signature.Exists() {
						id = "req_fixture_missing_signature"
					} else if signature.Str == "" {
						id = "req_fixture_empty_signature"
					} else if signature.Str == "invalid-fixture" {
						id = "req_fixture_signature"
					}
				}
				w.Header().Set("Content-Type", "application/json")
				if id != "" {
					if id == "req_fixture_missing" && gjson.Get(r.Body, "stream").Bool() {
						time.Sleep(1150 * time.Millisecond)
					}
					w.Header().Set("Request-Id", id)
					w.WriteHeader(http.StatusBadRequest)
					_, _ = io.WriteString(w, errorBody(id))
					return
				}
				w.Header().Set("Request-Id", "req_fixture_normal")
				if gjson.Get(r.Body, "stream").Bool() {
					w.Header().Set("Content-Type", "text/event-stream")
					_, _ = io.WriteString(w, "event: message_start\ndata: "+`{"type":"message_start","message":{"id":"msg_fixture","role":"assistant","model":"claude-opus-4-6","usage":{"input_tokens":3,"output_tokens":0}}}`+"\n\n"+
						"event: message_delta\ndata: "+`{"type":"message_delta","delta":{"stop_reason":"end_turn"},"usage":{"output_tokens":1}}`+"\n\n"+
						"event: message_stop\ndata: "+`{"type":"message_stop"}`+"\n\n")
					return
				}
				_, _ = io.WriteString(w, `{"id":"msg_fixture","type":"message","role":"assistant","model":"claude-opus-4-6","content":[{"type":"text","text":"received"}],"stop_reason":"end_turn","usage":{"input_tokens":3,"output_tokens":1}}`)
			}
			for _, tc := range []struct {
				name, fields, messages, id string
			}{
				{"regular", maxTokens, user, ""},
				{"caller system", maxTokens + `,"system":"caller only"`, user, ""},
				{"caller system blocks", maxTokens + `,"system":[{"type":"text","text":"caller only"}]`, user, ""},
				{"unknown beta", maxTokens, user, "req_fixture_beta"},
				{"missing max_tokens", "", user, "req_fixture_missing"},
				{"manual zero budget", maxTokens + zero, user, "req_fixture_zero"},
				{"invalid signature", maxTokens, user + "," + badHistory + "," + user, "req_fixture_signature"},
				{"empty signature", maxTokens, user + "," + emptySignature + "," + user, "req_fixture_empty_signature"},
				{"absent signature", maxTokens, user + "," + missingSignature + "," + user, "req_fixture_missing_signature"},
			} {
				for _, stream := range []bool{false, true} {
					t.Run(fmt.Sprintf("%s/stream=%t", tc.name, stream), func(t *testing.T) {
						h.upstream.reset()
						headers := http.Header{"X-Api-Key": {relayTestToken}, "Content-Type": {"application/json"}, "Anthropic-Version": {"2023-06-01"}}
						if tc.id == "req_fixture_beta" {
							headers["Anthropic-Beta"] = []string{"fixture-first", "fixture-unknown-beta"}
						}
						body := fmt.Sprintf(`{"model":%q,"messages":[%s],"stream":%t%s}`, modelID, tc.messages, stream, tc.fields)
						response := h.sendWithHeaders(t, "/v1/messages", body, headers)
						sent := h.upstream.captured()
						require.Len(t, sent, 1, response.body)
						assert.JSONEq(t, body, sent[0].Body)
						if tc.id == "req_fixture_beta" {
							assert.Equal(t, "fixture-first,fixture-unknown-beta", sent[0].Header.Get("Anthropic-Beta"))
						}
						if tc.id == "" {
							require.Equal(t, http.StatusOK, response.status, response.body)
							if stream {
								assert.Contains(t, response.body, `"type":"message_stop"`)
							} else {
								assert.Equal(t, "received", gjson.Get(response.body, "content.0.text").Str)
							}
							assert.Equal(t, "req_fixture_normal", response.header.Get("Request-Id"))
							return
						}
						require.Equal(t, http.StatusBadRequest, response.status, response.body)
						assert.Contains(t, response.header.Get("Content-Type"), "application/json")
						assert.Equal(t, tc.id, response.header.Get("Request-Id"))
						assert.Equal(t, errorBody(tc.id), response.body)
						assert.Zero(t, response.quota)
					})
				}
			}
		})
	}
}

func TestClaudeFinalRetryAfter(t *testing.T) {
	for _, tc := range []struct {
		name, path string
		values     []string
		status     int
		want       string
	}{
		{"messages", "/v1/messages", []string{"73"}, 429, "73"},
		{"count", "/v1/messages/count_tokens", []string{"Wed, 21 Oct 2037 07:28:00 GMT"}, 429, "Wed, 21 Oct 2037 07:28:00 GMT"},
		{"zero", "/v1/messages", []string{"0"}, 429, "0"},
		{"invalid", "/v1/messages", []string{"channel-secret"}, 429, ""},
		{"duplicate", "/v1/messages", []string{"73", "5"}, 429, ""},
		{"different status", "/v1/messages", []string{"73"}, 400, ""},
	} {
		t.Run(tc.name, func(t *testing.T) {
			h := newRelayHarness(t)
			h.install(t, h.newChannel(constant.ChannelTypeAnthropic, "fixture-key"))
			h.upstream.respond = func(w http.ResponseWriter, _ int, _ capturedRequest) {
				for _, value := range tc.values {
					w.Header().Add("Retry-After", value)
				}
				w.WriteHeader(tc.status)
				_, _ = io.WriteString(w, `{"type":"error","error":{"type":"rate_limit_error","message":"fixture"}}`)
			}
			result := h.post(t, tc.path, fmt.Sprintf(`{"model":%q,"max_tokens":32,"messages":[{"role":"user","content":"test"}]}`, relayTestModel))
			require.Equal(t, tc.status, result.status, result.body)
			assert.Equal(t, tc.want, result.header.Get("Retry-After"))
		})
	}
}

func TestClaudeRetryAfterUsesFinalAttempt(t *testing.T) {
	for _, status := range []int{http.StatusOK, http.StatusTooManyRequests} {
		t.Run(http.StatusText(status), func(t *testing.T) {
			h := newRelayHarness(t)
			oldRetry := common.RetryTimes
			common.RetryTimes = 1
			t.Cleanup(func() { common.RetryTimes = oldRetry })
			h.install(t, h.newChannel(constant.ChannelTypeAnthropic, "first"))
			second := h.newChannel(constant.ChannelTypeAnthropic, "second")
			require.NoError(t, second.Insert())
			model.InitChannelCache()
			h.upstream.respond = func(w http.ResponseWriter, attempt int, _ capturedRequest) {
				w.Header().Set("Content-Type", "application/json")
				if attempt == 1 || status == http.StatusTooManyRequests {
					delay := "73"
					if attempt > 1 {
						delay = "19"
					}
					w.Header().Set("Retry-After", delay)
					w.WriteHeader(http.StatusTooManyRequests)
					_, _ = io.WriteString(w, `{"type":"error","error":{"type":"rate_limit_error","message":"fixture"}}`)
					return
				}
				_, _ = io.WriteString(w, `{"type":"message","role":"assistant","content":[{"type":"text","text":"ok"}],"stop_reason":"end_turn","usage":{"input_tokens":2,"output_tokens":1}}`)
			}
			response := h.post(t, "/v1/messages", fmt.Sprintf(`{"model":%q,"max_tokens":32,"messages":[{"role":"user","content":"fixture"}]}`, relayTestModel))
			require.Len(t, h.upstream.captured(), 2, response.body)
			require.Equal(t, status, response.status, response.body)
			if status == http.StatusOK {
				assert.Empty(t, response.header.Get("Retry-After"))
			} else {
				assert.Equal(t, "19", response.header.Get("Retry-After"))
			}
		})
	}
}

func TestClaudeMessagesPreservesUpstreamError(t *testing.T) {
	for _, tc := range []struct {
		name, kind string
		status     int
		stream     bool
		protected  bool
		duplicate  bool
		headerID   string
	}{
		{name: "invalid request", status: http.StatusBadRequest, kind: "invalid_request_error"},
		{name: "matching response ID", status: http.StatusBadRequest, kind: "invalid_request_error", headerID: "req_upstream"},
		{name: "mismatched response ID", status: http.StatusBadRequest, kind: "invalid_request_error", headerID: "req_different"},
		{name: "rate limit before SSE", status: http.StatusTooManyRequests, kind: "rate_limit_error", stream: true},
		{name: "overload before SSE", status: 529, kind: "overloaded_error", stream: true},
		{name: "sensitive upstream values", status: http.StatusBadRequest, kind: "invalid_request_error", protected: true},
		{name: "escaped key in a duplicate member", status: http.StatusBadRequest, kind: "invalid_request_error", protected: true, duplicate: true},
	} {
		t.Run(tc.name, func(t *testing.T) {
			h := newRelayHarness(t)
			const key = "upstream-claude-key"
			channel := h.newChannel(constant.ChannelTypeAnthropic, key)
			channel.SetSetting(dto.ChannelSettings{PassThroughBodyEnabled: true})
			h.install(t, channel)
			upstream := fmt.Sprintf(`{ "type":"error", "request_id":"req_upstream", "error":{"type":%q,"message":"upstream message"} }`, tc.kind)
			if tc.duplicate {
				upstream = fmt.Sprintf(`{"type":"error","error":{"type":%q,"message":"upstream message"},"debug":{"credential":"upstream-claude-\u006bey"},"debug":null}`, tc.kind)
			} else if tc.protected {
				upstream = fmt.Sprintf(`{"type":"error","error":{"type":%q,"message":%q},"debug":{"credential":"upstream-claude-\u006bey"}}`,
					tc.kind, "upstream message "+channel.GetBaseURL()+" "+key)
			}
			h.upstream.respond = func(w http.ResponseWriter, _ int, _ capturedRequest) {
				w.Header().Set("Content-Type", "application/json")
				if tc.headerID != "" {
					w.Header().Set("Request-Id", tc.headerID)
				}
				w.WriteHeader(tc.status)
				_, _ = io.WriteString(w, upstream)
			}

			body := fmt.Sprintf(`{"model":%q,"messages":[{"role":"user","content":"test"}],"max_tokens":32,"stream":%t}`, relayTestModel, tc.stream)
			outcome := h.post(t, "/v1/messages", body)
			require.Equal(t, tc.status, outcome.status, outcome.body)
			assert.NotEmpty(t, outcome.header.Get(common.RequestIdKey))
			if tc.protected {
				assert.Contains(t, outcome.body, tc.kind)
				assert.NotContains(t, outcome.body, channel.GetBaseURL())
				assert.NotContains(t, outcome.body, key)
				assert.NotContains(t, outcome.body, "debug")
				return
			}
			if tc.headerID == "req_different" {
				id := outcome.header.Get("Request-Id")
				assert.True(t, common.ValidClaudeRequestID(id))
				assert.NotEqual(t, "req_upstream", id)
				assert.NotEqual(t, "req_different", id)
				assert.Equal(t, strings.Replace(upstream, "req_upstream", id, 1), outcome.body)
			} else {
				assert.Equal(t, upstream, outcome.body)
				assert.Equal(t, "req_upstream", outcome.header.Get("Request-Id"))
			}
		})
	}
}

func TestClaudeBodyPassthroughRespectsChannelHeaderOverrides(t *testing.T) {
	h := newRelayHarness(t)
	h.upstream.respond = func(w http.ResponseWriter, _ int, _ capturedRequest) {
		w.Header().Set("Content-Type", "application/json")
		w.WriteHeader(http.StatusBadRequest)
		_, _ = io.WriteString(w, `{"type":"error","error":{"type":"invalid_request_error","message":"fixture rejection"}}`)
	}
	candidate := h.newChannel(constant.ChannelTypeAnthropic, "upstream-claude-key")
	candidate.SetSetting(dto.ChannelSettings{PassThroughBodyEnabled: true})
	candidate.ParamOverride = common.GetPointer(`{"operations":[{"mode":"set","path":"max_tokens","value":99}]}`)
	h.install(t, candidate)
	body := `{ "model":"` + relayTestModel + `", "max_tokens":32, "messages":[{"role":"user","content":"hello"}], "inference_extension":true }`
	headers := http.Header{
		"Content-Type":             {"application/json"},
		"X-Api-Key":                {relayTestToken},
		"User-Agent":               {"claude-cli/fixture"},
		"X-App":                    {"cli"},
		"X-Stainless-Lang":         {"js"},
		"X-Client-Trace":           {"internal-trace"},
		"X-Claude-Code-Session-Id": {"client-session"},
	}

	baseline := h.sendWithHeaders(t, "/v1/messages", body, headers)
	require.Equal(t, http.StatusBadRequest, baseline.status, baseline.body)
	sent := h.upstream.captured()
	require.NotEmpty(t, sent)
	assert.Empty(t, sent[0].Header.Get("X-App"))

	h.upstream.reset()
	candidate.HeaderOverride = common.GetPointer(`{
		"User-Agent":"{client_header:User-Agent}",
		"X-App":"{client_header:X-App}",
		"X-Stainless-Lang":"{client_header:X-Stainless-Lang}",
		"X-Claude-Code-Session-Id":"managed-session"
	}`)
	h.install(t, candidate)
	outcome := h.sendWithHeaders(t, "/v1/messages", body, headers)
	require.Equal(t, http.StatusBadRequest, outcome.status, outcome.body)
	sent = h.upstream.captured()
	require.NotEmpty(t, sent)
	assert.Equal(t, body, sent[0].Body)
	assert.Equal(t, "claude-cli/fixture", sent[0].Header.Get("User-Agent"))
	assert.Equal(t, "cli", sent[0].Header.Get("X-App"))
	assert.Equal(t, "js", sent[0].Header.Get("X-Stainless-Lang"))
	assert.Equal(t, "upstream-claude-key", sent[0].Header.Get("X-Api-Key"))
	assert.Empty(t, sent[0].Header.Get("Authorization"))
	assert.Empty(t, sent[0].Header.Get("X-Client-Trace"))
	assert.Equal(t, "managed-session", sent[0].Header.Get("X-Claude-Code-Session-Id"))
}

func TestClaudeNativeContinuationRelaysSessionAndSignedHistory(t *testing.T) {
	h := newRelayHarness(t)
	channel := h.newChannel(constant.ChannelTypeAnthropic, "upstream-claude-key")
	channel.SetSetting(dto.ChannelSettings{PassThroughBodyEnabled: true})
	h.install(t, channel)

	const upstream = `{"id":"msg_signed","type":"message","role":"assistant","model":"test-model","content":[{"type":"thinking","thinking":"","signature":"Abc/+=XYZ"},{"type":"text","text":"reply"}],"stop_reason":"end_turn","usage":{"input_tokens":90,"output_tokens":4},"input_transformations":[]}`
	h.upstream.respond = func(w http.ResponseWriter, _ int, _ capturedRequest) {
		w.Header().Set("Content-Type", "application/json")
		_, _ = io.WriteString(w, upstream)
	}

	headers := http.Header{
		"Authorization":            {"Bearer " + relayTestToken},
		"Content-Type":             {"application/json"},
		"X-Claude-Code-Session-Id": {"e4cb6f57-c483-441f-adbd-c89513d71b45"},
	}
	prefix := fmt.Sprintf(`{"model":%q,"max_tokens":64,"messages":[{"role":"user","content":"Question."}`, relayTestModel)
	bodies := []string{
		prefix + ` ]}`,
		prefix + `, {"role":"assistant","content":[{"type":"thinking","thinking":"","signature":"Abc/+=XYZ"},{"type":"text","text":"reply"}]}, {"role":"user","content":"Continue."}]}`,
	}
	for _, body := range bodies {
		response := h.sendWithHeaders(t, "/v1/messages", body, headers)
		require.Equal(t, http.StatusOK, response.status, response.body)
		assert.Equal(t, upstream, response.body)
	}
	captured := h.upstream.captured()
	require.Len(t, captured, 2)
	for i, request := range captured {
		assert.Equal(t, bodies[i], request.Body)
		assert.Equal(t, headers.Get("X-Claude-Code-Session-Id"), request.Header.Get("X-Claude-Code-Session-Id"))
	}
}

func TestClaudeNativeRelaysSafeguardsAndCacheUsage(t *testing.T) {
	const tool = `{"type":"tool_use","id":"toolu_fixture","name":"demo_lookup","input":{}}`
	const verdict = `"safeguard_results":[{"type":"dangerous_tool_use","availability":"available","tool_uses":[{"tool_use_id":"toolu_fixture","evaluation":{"type":"evaluated","action":"not_flagged"}}]}]`
	startUsages := []string{
		`{"input_tokens":19,"output_tokens":0,"cache_read_input_tokens":0,"cache_creation_input_tokens":2048}`,
		`{"input_tokens":19,"output_tokens":0,"cache_read_input_tokens":2048,"cache_creation_input_tokens":0}`,
	}
	usages := []string{
		`"usage":{"input_tokens":19,"output_tokens":4,"cache_read_input_tokens":0,"cache_creation_input_tokens":2048,"cache_creation":{"ephemeral_5m_input_tokens":2048,"ephemeral_1h_input_tokens":0}}`,
		`"usage":{"input_tokens":19,"output_tokens":4,"cache_read_input_tokens":2048,"cache_creation_input_tokens":0,"cache_creation":{"ephemeral_5m_input_tokens":0,"ephemeral_1h_input_tokens":0}}`,
	}
	for _, stream := range []bool{false, true} {
		t.Run(fmt.Sprintf("stream=%v", stream), func(t *testing.T) {
			h := newRelayHarness(t)
			channel := h.newChannel(constant.ChannelTypeAnthropic, "upstream-claude-key")
			channel.SetSetting(dto.ChannelSettings{PassThroughBodyEnabled: true})
			h.install(t, channel)
			delta := func(usage string) string {
				return `{"type":"message_delta","delta":{"stop_reason":"tool_use",` + verdict + `},` + usage + `}`
			}
			whole := func(usage string) string {
				return `{"id":"msg_tool","type":"message","role":"assistant","model":"test-model","content":[` + tool + `],"stop_reason":"tool_use",` + verdict + `,` + usage + `}`
			}
			h.upstream.respond = func(w http.ResponseWriter, attempt int, _ capturedRequest) {
				usage := usages[attempt-1]
				if stream {
					w.Header().Set("Content-Type", "text/event-stream")
					for _, event := range []struct{ name, data string }{
						{"message_start", `{"type":"message_start","message":{"id":"msg_tool","type":"message","role":"assistant","model":"test-model","content":[],"usage":` + startUsages[attempt-1] + "}}"},
						{"content_block_start", `{"type":"content_block_start","index":0,"content_block":` + tool + "}"},
						{"message_delta", delta(usage)},
						{"message_stop", `{"type":"message_stop"}`},
					} {
						_, _ = fmt.Fprintf(w, "event: %s\ndata: %s\n\n", event.name, event.data)
					}
					return
				}
				w.Header().Set("Content-Type", "application/json")
				_, _ = io.WriteString(w, whole(usage))
			}
			headers := http.Header{
				"Authorization":  {"Bearer " + relayTestToken},
				"Content-Type":   {"application/json"},
				"Anthropic-Beta": {"dangerous-tool-use-2026-09-03"},
			}
			body := fmt.Sprintf(`{"model":%q,"stream":%t,"max_tokens":64,"system":[{"type":"text","text":"stable cache prefix","cache_control":{"type":"ephemeral","ttl":"5m"}}],"safeguards":[{"type":"dangerous_tool_use","classifier_context":{"v":1,"permission_mode":"auto"}}],"messages":[{"role":"user","content":"Use the tool."}]}`, relayTestModel, stream)
			for _, usage := range usages {
				response := h.sendWithHeaders(t, "/v1/messages", body, headers)
				require.Equal(t, http.StatusOK, response.status, response.body)
				if stream {
					assert.Contains(t, response.body, "data: "+delta(usage))
					assert.Contains(t, response.body, tool)
				} else {
					assert.Equal(t, whole(usage), response.body)
				}
			}
			captured := h.upstream.captured()
			require.Len(t, captured, 2)
			for _, request := range captured {
				assert.Equal(t, body, request.Body)
				assert.Equal(t, "dangerous-tool-use-2026-09-03", request.Header.Get("Anthropic-Beta"))
			}
		})
	}
}

func TestListModelsSupportsOpenAIAndGeminiAuthentication(t *testing.T) {
	setupRelayRouterTestDB(t)

	user := model.User{
		Username: "models-user",
		Status:   common.UserStatusEnabled,
		Group:    "default",
		Quota:    100,
	}
	require.NoError(t, model.DB.Create(&user).Error)
	require.NoError(t, model.DB.Create(&model.Token{
		UserId:         user.Id,
		Key:            "modelstestkey",
		Status:         common.TokenStatusEnabled,
		ExpiredTime:    -1,
		UnlimitedQuota: true,
	}).Error)

	engine := gin.New()
	SetRelayRouter(engine)

	tests := []struct {
		name           string
		path           string
		headerName     string
		expectedObject string
		expectedField  string
	}{
		{
			name:           "OpenAI bearer token",
			path:           "/v1/models",
			headerName:     "Authorization",
			expectedObject: "list",
			expectedField:  "data",
		},
		{
			name:          "Gemini API key header",
			path:          "/v1/models",
			headerName:    "x-goog-api-key",
			expectedField: "models",
		},
		{
			name:          "Gemini API key query",
			path:          "/v1/models?key=modelstestkey",
			expectedField: "models",
		},
	}

	for _, test := range tests {
		t.Run(test.name, func(t *testing.T) {
			recorder := httptest.NewRecorder()
			request := httptest.NewRequest(http.MethodGet, test.path, nil)
			if test.headerName != "" {
				value := "modelstestkey"
				if test.headerName == "Authorization" {
					value = "Bearer " + value
				}
				request.Header.Set(test.headerName, value)
			}

			engine.ServeHTTP(recorder, request)

			require.Equal(t, http.StatusOK, recorder.Code)
			var payload map[string]any
			require.NoError(t, common.Unmarshal(recorder.Body.Bytes(), &payload))
			assert.Contains(t, payload, test.expectedField)
			assert.NotContains(t, payload, "error")
			if test.expectedObject != "" {
				assert.Equal(t, test.expectedObject, payload["object"])
			}
		})
	}
}

func TestGeminiRelayHandsLongRunningPredictionToPluginRoute(t *testing.T) {
	setupRelayRouterTestDB(t)
	require.NoError(t, i18n.Init())
	user := model.User{Username: "veo-user", Status: common.UserStatusEnabled, Group: "default", Quota: 100}
	require.NoError(t, model.DB.Create(&user).Error)
	require.NoError(t, model.DB.Create(&model.Token{UserId: user.Id, Key: "veotestkey", Status: common.TokenStatusEnabled, ExpiredTime: -1, UnlimitedQuota: true}).Error)

	engine := gin.New()
	SetRelayRouter(engine)
	source, err := plugins.Source("google")
	require.NoError(t, err)
	registry := jsplugin.NewRegistry()
	_, err = registry.RegisterFactory(source, jsplugin.Options{Key: "google"})
	require.NoError(t, err)
	// The plugin route authenticates as in production, then names itself.
	handlers := func(generation *jsplugin.RoutingGeneration, group jsplugin.RouteGroup) []gin.HandlerFunc {
		production := productionPluginRouteHandlers(generation, group)
		return []gin.HandlerFunc{production[0], production[1], production[2], func(c *gin.Context) {
			c.String(http.StatusOK, "plugin %s for user %d", group.Bindings[0].Plugin.Meta.Key, c.GetInt("id"))
		}}
	}
	require.NoError(t, registry.SetGenerationPreparer(newPluginGenerationBuilder(engine.Routes(), nil, handlers).prepare))
	require.Empty(t, registry.RoutingErrors())
	previousRegistry := defaultPluginDispatcher.registry
	defaultPluginDispatcher.registry = registry
	t.Cleanup(func() { defaultPluginDispatcher.registry = previousRegistry })
	engine.NoRoute(defaultPluginDispatcher.dispatch)

	for _, testCase := range []struct {
		method   string
		path     string
		toPlugin bool
	}{
		{method: http.MethodPost, path: "/v1beta/models/veo-3.1-generate-preview:predictLongRunning", toPlugin: true},
		{method: http.MethodGet, path: "/v1beta/models/veo-3.1-generate-preview/operations/task_sample", toPlugin: true},
		{method: http.MethodPost, path: "/v1beta/models/gemini-2.5-flash:generateContent"},
	} {
		t.Run(testCase.path, func(t *testing.T) {
			request := httptest.NewRequest(testCase.method, testCase.path, strings.NewReader(`{}`))
			request.Header.Set("x-goog-api-key", "veotestkey")
			recorder := httptest.NewRecorder()
			engine.ServeHTTP(recorder, request)

			if testCase.toPlugin {
				assert.Equal(t, fmt.Sprintf("plugin google for user %d", user.Id), recorder.Body.String())
				return
			}
			// The relay looks for a Gemini channel serving the model; there is none.
			assert.Equal(t, http.StatusNotFound, recorder.Code)
			assert.Contains(t, recorder.Body.String(), `"code":"model_not_found"`)
		})
	}
}

func setupRelayRouterTestDB(t *testing.T) {
	t.Helper()

	gin.SetMode(gin.TestMode)
	originalIsMasterNode := common.IsMasterNode
	originalRedisEnabled := common.RedisEnabled
	originalSQLitePath := common.SQLitePath
	originalMainDatabaseType := common.MainDatabaseType()
	originalLogDatabaseType := common.LogDatabaseType()
	originalSQLDSN, hadSQLDSN := os.LookupEnv("SQL_DSN")

	common.IsMasterNode = false
	common.RedisEnabled = false
	common.SQLitePath = fmt.Sprintf("file:%s?mode=memory&cache=shared", strings.ReplaceAll(t.Name(), "/", "_"))
	common.SetDatabaseTypes(common.DatabaseTypeSQLite, common.DatabaseTypeSQLite)
	require.NoError(t, os.Setenv("SQL_DSN", "local"))
	require.NoError(t, model.InitDB())
	model.LOG_DB = model.DB
	require.NoError(t, model.DB.AutoMigrate(&model.User{}, &model.Token{}, &model.Ability{}))

	t.Cleanup(func() {
		if sqlDB, err := model.DB.DB(); err == nil {
			_ = sqlDB.Close()
		}
		common.IsMasterNode = originalIsMasterNode
		common.RedisEnabled = originalRedisEnabled
		common.SQLitePath = originalSQLitePath
		common.SetDatabaseTypes(originalMainDatabaseType, originalLogDatabaseType)
		if hadSQLDSN {
			require.NoError(t, os.Setenv("SQL_DSN", originalSQLDSN))
		} else {
			require.NoError(t, os.Unsetenv("SQL_DSN"))
		}
	})
}

func TestClaudeMessagesReusesChannelWithoutUserID(t *testing.T) {
	h := newRelayHarness(t)
	const modelName = "claude-opus-4-6"
	for i := range 3 {
		channel := h.newChannel(constant.ChannelTypeAnthropic, fmt.Sprintf("fixture-channel-%d", i))
		channel.Models = modelName
		if i == 0 {
			h.install(t, channel)
		} else {
			require.NoError(t, channel.Insert())
		}
	}
	model.InitChannelCache()
	h.upstream.respond = func(w http.ResponseWriter, _ int, r capturedRequest) {
		assert.False(t, gjson.Get(r.Body, "metadata.user_id").Exists())
		w.Header().Set("Content-Type", "application/json")
		_, _ = io.WriteString(w, `{"id":"msg_fixture","type":"message","role":"assistant","model":"claude-opus-4-6","content":[{"type":"text","text":"ok"}],"stop_reason":"end_turn","usage":{"input_tokens":3,"output_tokens":1}}`)
	}
	const body = `{"model":"claude-opus-4-6","max_tokens":32,"messages":[{"role":"user","content":"three channel affinity check"}]}`
	for range 3 {
		result := h.post(t, "/v1/messages", body)
		require.Equal(t, http.StatusOK, result.status, result.body)
	}
	sent := h.upstream.captured()
	require.Len(t, sent, 3)
	first := sent[0].Header.Get("X-Api-Key")
	require.NotEmpty(t, first)
	for _, req := range sent[1:] {
		assert.Equal(t, first, req.Header.Get("X-Api-Key"))
	}
}

func TestNativeClaudeChannelParameterPreservesCallerPrompt(t *testing.T) {
	t.Setenv("CLAUDE_NATIVE_API_COMPATIBILITY", "true")
	h := newRelayHarness(t)
	h.upstream.respond = func(w http.ResponseWriter, _ int, _ capturedRequest) {
		w.Header().Set("Content-Type", "application/json")
		_, _ = io.WriteString(w, `{"id":"msg_fixture","type":"message","role":"assistant","content":[{"type":"text","text":"ok"}],"stop_reason":"end_turn","usage":{"input_tokens":2,"output_tokens":1}}`)
	}
	channel := h.newChannel(constant.ChannelTypeAnthropic, "fixture-channel-key")
	headers := http.Header{"Content-Type": {"application/json"}, "X-Api-Key": {relayTestToken}, "Anthropic-Version": {"2023-06-01"}}
	body := fmt.Sprintf(`{"model":%q,"max_tokens":32,"messages":[{"role":"user","content":"original"}]}`, relayTestModel)
	for _, field := range []string{"system", "messages.0.content", "max_tokens"} {
		t.Run(field, func(t *testing.T) {
			value := `"different"`
			if field == "max_tokens" {
				value = "48"
			}
			channel.ParamOverride = common.GetPointer(fmt.Sprintf(`{"operations":[{"mode":"set","path":%q,"value":%s}]}`, field, value))
			h.install(t, channel)
			h.upstream.reset()
			result := h.sendWithHeaders(t, "/v1/messages", body, headers)
			if field == "max_tokens" {
				require.Equal(t, http.StatusOK, result.status, result.body)
				require.Len(t, h.upstream.captured(), 1, result.body)
				assert.Equal(t, int64(48), gjson.Get(h.upstream.captured()[0].Body, field).Int())
				assert.Equal(t, int64(48), gjson.Get(result.log.Other, "admin_info.claude_diagnostics.request.max_tokens").Int())
			} else {
				assert.Equal(t, http.StatusInternalServerError, result.status, result.body)
				assert.Empty(t, h.upstream.captured())
				assert.Zero(t, result.quota)
			}
		})
	}
}

func TestClaudeCacheCorrectionSettlement(t *testing.T) {
	t.Setenv("CLAUDE_NATIVE_API_COMPATIBILITY", "true")
	const name = "claude-opus-4-6"
	const body = `{"model":"claude-opus-4-6","stream":true,"max_tokens":64,"messages":[{"role":"user","content":"hello"}]}`
	const start = "data: " + `{"type":"message_start","message":{"id":"msg_test","model":"claude-opus-4-6","usage":{"input_tokens":77,"cache_creation":{"ephemeral_1h_input_tokens":2048}}}}` + "\n\n"
	const correction = "data: " + `{"type":"message_delta","delta":{"stop_reason":"end_turn"},"usage":{"output_tokens":5,"cache_read_input_tokens":2048,"cache_creation_input_tokens":0,"cache_creation":{"ephemeral_1h_input_tokens":2048}}}` + "\n\n"
	const stop = "data: " + `{"type":"message_stop"}` + "\n\n"
	const unchanged = "data: " + `{"type":"message_delta","delta":{"stop_reason":"end_turn"},"usage":{"output_tokens":5}}` + "\n\n"
	read := strings.Replace(start, `"cache_creation":{"ephemeral_1h_input_tokens":2048}`, `"cache_read_input_tokens":2048`, 1)
	invalid := strings.Replace(unchanged, `"output_tokens":5`, `"output_tokens":5,"cache_read_input_tokens":-10000`, 1)
	wires := []string{read + unchanged + stop, start + correction + stop, start + correction, read + invalid + stop, start + unchanged + stop}
	h := newRelayHarness(t)
	ch := h.newChannel(constant.ChannelTypeAnthropic, "fixture")
	ch.Models = name
	ch.SetSetting(dto.ChannelSettings{PassThroughBodyEnabled: true})
	h.install(t, ch)
	h.upstream.respond = func(w http.ResponseWriter, attempt int, _ capturedRequest) {
		w.Header().Set("Content-Type", "text/event-stream")
		_, _ = io.WriteString(w, wires[attempt-1])
	}
	headers := http.Header{"Authorization": {"Bearer " + relayTestToken}, "Content-Type": {"application/json"}, "Anthropic-Version": {"2023-06-01"}}
	var charges []int
	for range wires {
		res := h.sendWithHeaders(t, "/v1/messages", body, headers)
		require.Equal(t, http.StatusOK, res.status, res.body)
		require.Positive(t, res.quota)
		assert.Equal(t, res.quota, res.log.Quota)
		charges = append(charges, res.quota)
	}
	assert.Equal(t, charges[0], charges[1], "corrected cache write")
	assert.Equal(t, charges[0], charges[2], "interrupted after correction")
	assert.Equal(t, charges[0], charges[3], "invalid update keeps last valid read")
	assert.Greater(t, charges[4], charges[0], "uncorrected 1h writes still cost more than reads")
}

func TestClaudeInterruptedStreamSettlement(t *testing.T) {
	// Exercise real reservation, settlement and refund, including the case
	// where the handler returns a client error after a confirmed usage report.
	quotaSettings := operation_setting.GetQuotaSetting()
	previousTrust := quotaSettings.TrustQuotaUSD
	quotaSettings.TrustQuotaUSD = 0
	t.Cleanup(func() { quotaSettings.TrustQuotaUSD = previousTrust })
	t.Setenv("CLAUDE_NATIVE_API_COMPATIBILITY", "true")
	const modelName = "claude-opus-4-6"
	const start = "data: " + `{"type":"message_start","message":{"id":"msg_test","model":"claude-opus-4-6","usage":{"input_tokens":77,"output_tokens":1}}}` + "\n\n"
	const delta = "data: " + `{"type":"message_delta","delta":{"stop_reason":"end_turn"},"usage":{"output_tokens":5}}` + "\n\n"
	const stop = "data: " + `{"type":"message_stop"}` + "\n\n"
	const failure = "data: " + `{"type":"error","error":{"type":"overloaded_error","message":"fixture"}}` + "\n\n"
	const ping = "data: " + `{"type":"ping"}` + "\n\n"
	const initialSnapshot = `"output_tokens":1,"billing_usage":{"source":"claude_messages","claude_usage":{"input_tokens":77,"output_tokens":1}}`
	const finalSnapshot = `"output_tokens":5,"billing_usage":{"source":"claude_messages","claude_usage":{"input_tokens":77,"output_tokens":5}}`
	startWithSnapshot := strings.Replace(start, `"output_tokens":1`, initialSnapshot, 1)
	headers := http.Header{"Authorization": {"Bearer " + relayTestToken}, "Content-Type": {"application/json"}, "Anthropic-Version": {"2023-06-01"}}
	for _, tc := range []struct {
		name, wire     string
		status, output int
		completed      bool
	}{
		{"normal", start + delta + stop, 200, 5, true},
		{"empty", "", 502, -1, false},
		{"openai_done", "data: [DONE]\n\n", 502, -1, false},
		{"ping_only", ping, 200, -1, false},
		{"start_only", start, 200, -1, false},
		{"start_and_error", start + failure, 200, -1, false},
		{"start_and_bad_frame", start + "data: invalid\n\n", 200, -1, false},
		{"confirmed_then_eof", start + delta, 200, 5, false},
		{"confirmed_then_error", start + delta + failure, 200, 5, false},
		{"zero_reported_output", start + strings.Replace(delta, `"output_tokens":5`, `"output_tokens":0`, 1), 200, 0, false},
		{"negative_final_output", start + strings.Replace(delta, `"output_tokens":5`, `"output_tokens":-1`, 1), 200, -1, false},
		{"overflow_final_output", start + strings.Replace(delta, `"output_tokens":5`, `"output_tokens":9223372036854775807`, 1), 200, -1, false},
		{"input_only_without_stop", start + strings.Replace(delta, `"output_tokens":5`, `"input_tokens":77`, 1), 200, -1, false},
		{"no_final_usage", start + strings.Replace(delta, `"output_tokens":5`, "", 1), 200, -1, false},
		{"no_stop_reason", start + strings.Replace(delta, `"end_turn"`, "null", 1), 200, -1, false},
		{"estimated_final", start + strings.Replace(delta, `"output_tokens":5`, `"output_tokens":5,"billing_usage":{"estimated":true}`, 1), 200, -1, false},
		{"stale_billing_snapshot", startWithSnapshot + delta, 200, -1, false},
		{"refreshed_billing_snapshot", startWithSnapshot + strings.Replace(delta, `"output_tokens":5`, finalSnapshot, 1), 200, 5, false},
	} {
		t.Run(tc.name, func(t *testing.T) {
			h := newRelayHarness(t)
			oldRetry := common.RetryTimes
			common.RetryTimes = 2
			t.Cleanup(func() { common.RetryTimes = oldRetry })
			for i := range 2 {
				ch := h.newChannel(constant.ChannelTypeAnthropic, fmt.Sprintf("fixture-%d", i))
				ch.Models = modelName
				ch.SetSetting(dto.ChannelSettings{PassThroughBodyEnabled: true})
				if i == 0 {
					h.install(t, ch)
				} else {
					require.NoError(t, ch.Insert())
					model.InitChannelCache()
				}
			}
			h.upstream.respond = func(w http.ResponseWriter, _ int, _ capturedRequest) {
				w.Header().Set("Content-Type", "text/event-stream")
				w.WriteHeader(200)
				_, _ = io.WriteString(w, tc.wire)
			}
			var before model.User
			require.NoError(t, model.DB.First(&before, h.userID).Error)
			res := h.sendWithHeaders(t, "/v1/messages", `{"model":"claude-opus-4-6","stream":true,"max_tokens":64,"messages":[{"role":"user","content":"hello"}]}`, headers)
			require.Equal(t, tc.status, res.status, res.body)
			require.Len(t, h.upstream.captured(), 1)
			var after model.User
			require.NoError(t, model.DB.First(&after, h.userID).Error)
			require.Equal(t, res.quota, before.Quota-after.Quota)
			var settlements int64
			require.NoError(t, model.LOG_DB.Model(&model.Log{}).Where("type = ?", model.LogTypeConsume).Count(&settlements).Error)
			if tc.output < 0 {
				require.Zero(t, settlements)
			} else {
				require.EqualValues(t, 1, settlements)
			}
			if tc.completed {
				require.Contains(t, res.body, "event: message_stop")
				require.NotContains(t, res.body, "event: error")
			} else if tc.status == 200 {
				require.Equal(t, 1, strings.Count(res.body, "event: error"))
				require.NotContains(t, res.body, "event: message_stop")
			} else {
				require.Equal(t, "error", gjson.Get(res.body, "type").String())
				require.Contains(t, res.header.Get("Content-Type"), "application/json")
			}
			if tc.output < 0 {
				require.Zero(t, res.quota)
				require.Zero(t, res.log.Id)
			} else {
				require.Positive(t, res.quota)
				require.Equal(t, 77, res.log.PromptTokens)
				require.Equal(t, tc.output, res.log.CompletionTokens)
				require.Equal(t, res.quota, res.log.Quota)
			}
		})
	}
}

func TestClaudeModelMappingUsesSameModelForBothEndpoints(t *testing.T) {
	for _, pass := range []bool{true, false} {
		t.Run(fmt.Sprint("passthrough=", pass), func(t *testing.T) {
			h := newRelayHarness(t)
			ch := h.newChannel(constant.ChannelTypeAnthropic, "fixture")
			ch.Models = "claude-opus-4-6"
			ch.SetSetting(dto.ChannelSettings{PassThroughBodyEnabled: pass})
			ch.ModelMapping = common.GetPointer(`{"claude-opus-4-6":"alias","alias":"claude-sonnet-4-6"}`)
			h.install(t, ch)
			h.upstream.respond = func(w http.ResponseWriter, _ int, r capturedRequest) {
				w.Header().Set("Content-Type", "application/json")
				if strings.Contains(r.URL, "count_tokens") {
					_, _ = io.WriteString(w, `{"input_tokens":15}`)
					return
				}
				_, _ = io.WriteString(w, `{"type":"message","role":"assistant","content":[{"type":"text","text":"hi"}],"usage":{"input_tokens":15,"output_tokens":1}}`)
			}
			const body = `{ "model": "claude-opus-4-6", "system":"claude-opus-4-6", "max_tokens":64, "messages":[{"role":"user","content":"hello"}] }`
			for _, path := range []string{"/v1/messages", "/v1/messages/count_tokens"} {
				response := h.post(t, path, body)
				require.Equal(t, 200, response.status, response.body)
				sent := h.upstream.captured()
				wire := sent[len(sent)-1].Body
				require.Equal(t, "claude-sonnet-4-6", gjson.Get(wire, "model").String())
				require.Equal(t, "claude-opus-4-6", gjson.Get(wire, "system").String())
				if pass {
					require.Equal(t, strings.Replace(body, "claude-opus-4-6", "claude-sonnet-4-6", 1), wire)
				}
			}
		})
	}
}

func TestNativeClaudeThinkingSuffix(t *testing.T) {
	t.Setenv("CLAUDE_NATIVE_API_COMPATIBILITY", "true")
	const base = "claude-opus-4-6"
	const body = `{ "model":"claude-opus-4-6(high)", "max_tokens":128, "messages":[{"role":"user","content":"hello"}] }`
	headers := http.Header{"X-Api-Key": {relayTestToken}, "Anthropic-Version": {"2023-06-01"}, "Content-Type": {"application/json"}}
	for _, tc := range []struct {
		name, mapped, upstream string
		passthrough            bool
	}{
		{"unchanged", "", base + "(high)", true},
		{"mapped", "claude-sonnet-4-6", "claude-sonnet-4-6(high)", true},
		{"converted", "claude-sonnet-4-6", "claude-sonnet-4-6(high)", false},
		{"mapped effort wins", "claude-sonnet-4-6(low)", "claude-sonnet-4-6(low)", true},
	} {
		t.Run(tc.name, func(t *testing.T) {
			h := newRelayHarness(t)
			ch := h.newChannel(constant.ChannelTypeAnthropic, "fixture-key")
			ch.Models = base
			if tc.mapped != "" {
				ch.ModelMapping = common.GetPointer(`{"` + base + `":"` + tc.mapped + `"}`)
			}
			ch.SetSetting(dto.ChannelSettings{PassThroughBodyEnabled: tc.passthrough})
			h.install(t, ch)
			other := h.newChannel(constant.ChannelTypeOpenAI, "other-key")
			other.Models, other.Priority = base, common.GetPointer(int64(10))
			require.NoError(t, other.Insert())
			model.InitChannelCache()
			h.upstream.respond = func(w http.ResponseWriter, _ int, r capturedRequest) {
				w.Header().Set("Content-Type", "application/json")
				if strings.Contains(r.URL, "count_tokens") {
					_, _ = io.WriteString(w, `{"input_tokens":137}`)
					return
				}
				_, _ = io.WriteString(w, `{"id":"msg_fixture","type":"message","role":"assistant","model":"claude-opus-4-6","content":[{"type":"text","text":"ok"}],"stop_reason":"end_turn","usage":{"input_tokens":3,"output_tokens":1}}`)
			}
			limit := func(name string) {
				require.NoError(t, model.DB.Model(&model.Token{}).Where("id = ?", h.tokenID).Updates(map[string]any{"model_limits_enabled": true, "model_limits": name}).Error)
			}
			if tc.name == "unchanged" {
				for _, name := range []string{base + "(bogus)", base + "(high)(low)", "claude-unknown(high)"} {
					missing := h.sendWithHeaders(t, "/v1/messages", strings.Replace(body, base+"(high)", name, 1), headers)
					require.Equal(t, http.StatusNotFound, missing.status, missing.body)
				}
			}
			limit("claude-haiku-4-5")
			blocked := h.sendWithHeaders(t, "/v1/messages", body, headers)
			require.Equal(t, http.StatusForbidden, blocked.status, blocked.body)
			require.Empty(t, h.upstream.captured())
			limit(base)
			count := h.sendWithHeaders(t, constant.ClaudeCountTokensPath, body, headers)
			require.Equal(t, http.StatusOK, count.status, count.body)
			assert.Zero(t, count.quota)
			assert.Zero(t, count.log.Id)
			out := h.sendWithHeaders(t, "/v1/messages", body, headers)
			require.Equal(t, http.StatusOK, out.status, out.body)
			assert.Positive(t, out.quota)
			assert.Equal(t, base, out.log.ModelName)
			sent := h.upstream.captured()
			require.Len(t, sent, 2)
			for _, req := range sent {
				assert.Equal(t, "fixture-key", req.Header.Get("X-Api-Key"))
				assert.Equal(t, tc.upstream, gjson.Get(req.Body, "model").Str)
				if tc.passthrough && tc.mapped == "" {
					assert.Equal(t, body, req.Body)
				}
			}
		})
	}
}

func TestClaudeStopDiagnostics(t *testing.T) {
	t.Setenv("CLAUDE_NATIVE_API_COMPATIBILITY", "true")
	const body = `{"model":"claude-opus-4-6","max_tokens":16,"thinking":{"type":"adaptive"},"messages":[{"role":"user","content":"private-prompt"}]}`
	const refusal = `{"type":"message","model":"claude-opus-4-6","content":[],"stop_reason":"refusal","stop_details":{"type":"refusal","category":"cyber","explanation":"private-explanation"},"usage":{"input_tokens":31,"output_tokens":0}}`
	const limited = `{"type":"message","model":"claude-opus-4-6","content":[{"type":"thinking","thinking":"private-thought","signature":"private-signature"}],"stop_reason":"max_tokens","usage":{"input_tokens":31,"output_tokens":16,"output_tokens_details":{"thinking_tokens":16}}}`
	const start = "data: " + `{"type":"message_start","message":{"id":"msg_test","model":"claude-opus-4-6","usage":{"input_tokens":31}}}` + "\n\n"
	const text = "data: " + `{"type":"content_block_delta","index":0,"delta":{"type":"text_delta","text":"private-output"}}` + "\n\n"
	const delta = "data: " + `{"type":"message_delta","delta":{"stop_reason":"max_tokens"},"usage":{"output_tokens":16,"output_tokens_details":{"thinking_tokens":16}}}` + "\n\n"
	const denied = "data: " + `{"type":"message_delta","delta":{"stop_reason":"refusal","stop_details":{"type":"refusal","category":"private-unknown"}},"usage":{"output_tokens":0}}` + "\n\n"
	const stop = "data: " + `{"type":"message_stop"}` + "\n\n"
	h := newRelayHarness(t)
	ch := h.newChannel(constant.ChannelTypeAnthropic, "fixture")
	ch.Models = "claude-opus-4-6"
	ch.SetSetting(dto.ChannelSettings{PassThroughBodyEnabled: true})
	h.install(t, ch)
	headers := http.Header{"Authorization": {"Bearer " + relayTestToken}, "Content-Type": {"application/json"}, "Anthropic-Version": {"2023-06-01"}}
	for _, tc := range []struct{ name, wire, outcome, category string }{
		{"refusal", refusal, "refusal", "cyber"},
		{"uncategorized", strings.Replace(refusal, `"cyber"`, "null", 1), "refusal", ""},
		{"thinking", limited, "thinking_only_max_tokens", ""},
		{"mixed", strings.Replace(limited, `"thinking_tokens":16`, `"thinking_tokens":9`, 1), "max_tokens", ""},
		{"invalid", strings.Replace(limited, `"thinking_tokens":16`, `"thinking_tokens":17`, 1), "max_tokens", ""},
		{"missing", strings.Replace(limited, `,"output_tokens_details":{"thinking_tokens":16}`, "", 1), "max_tokens", ""},
		{"stream_refusal", start + denied + stop, "refusal", "other"},
		{"stream_top_level", start + strings.Replace(denied, `"delta":{"stop_reason":"refusal","stop_details":{"type":"refusal","category":"private-unknown"}}`, `"delta":{"stop_reason":"refusal"},"stop_details":{"type":"refusal","category":"frontier_llm"}`, 1) + stop, "refusal", "frontier_llm"},
		{"budget_mismatch", strings.ReplaceAll(limited, ":16", ":12"), "max_tokens", ""},
		{"tool_output", strings.Replace(limited, `"type":"thinking"`, `"type":"tool_use"`, 1), "max_tokens", ""},
		{"stream_thinking", start + delta + stop, "thinking_only_max_tokens", ""},
		{"stream_visible_text", start + text + delta + stop, "max_tokens", ""},
		{"stream_corrected", start + delta + "data: " + `{"type":"message_delta","usage":{"output_tokens_details":{"thinking_tokens":7}}}` + "\n\n" + stop, "max_tokens", ""},
		{"estimated", strings.Replace(limited, `"output_tokens":16`, `"output_tokens":16,"billing_usage":{"estimated":true}`, 1), "max_tokens", ""},
	} {
		t.Run(tc.name, func(t *testing.T) {
			stream := strings.HasPrefix(tc.wire, "data:")
			request := body
			if stream {
				request = `{"stream":true,` + body[1:]
			}
			h.upstream.respond = func(w http.ResponseWriter, _ int, _ capturedRequest) {
				if stream {
					w.Header().Set("Content-Type", "text/event-stream")
				} else {
					w.Header().Set("Content-Type", "application/json")
				}
				_, _ = io.WriteString(w, tc.wire)
			}
			res := h.sendWithHeaders(t, "/v1/messages", request, headers)
			require.Equal(t, http.StatusOK, res.status, res.body)
			captured := h.upstream.captured()
			require.NotEmpty(t, captured)
			assert.Equal(t, request, captured[len(captured)-1].Body)
			if stream {
				for line := range strings.SplitSeq(strings.TrimSpace(tc.wire), "\n\n") {
					assert.Contains(t, res.body, line)
				}
			} else {
				assert.Equal(t, tc.wire, res.body)
			}
			assert.Equal(t, res.quota, res.log.Quota)
			admin := gjson.Get(res.log.Other, "admin_info")
			d := admin.Get("claude_diagnostics")
			require.True(t, d.Exists())
			assert.Equal(t, tc.outcome, d.Get("outcome").Str)
			assert.Equal(t, int64(16), d.Get("request.max_tokens").Int())
			assert.NotContains(t, d.Raw, "private-")
			assert.False(t, gjson.Get(res.log.Other, "claude_diagnostics").Exists())
			if tc.outcome == "refusal" {
				assert.Equal(t, "claude_stop_reason=refusal", admin.Get("reject_reason").Str)
				assert.Equal(t, "refusal", d.Get("stop_details.type").Str)
				assert.Equal(t, tc.category, d.Get("stop_details.category").Str)
				assert.True(t, d.Get("output_tokens").Exists())
				assert.Zero(t, d.Get("output_tokens").Int())
			} else {
				assert.Equal(t, "max_tokens", d.Get("stop_reason").Str)
				assert.False(t, d.Get("stop_details").Exists())
				assert.False(t, admin.Get("reject_reason").Exists())
			}
		})
	}
	tokenLogs, err := model.GetLogByTokenId(h.tokenID)
	require.NoError(t, err)
	userLogs, _, err := model.GetUserLogs(h.userID, model.LogFilter{}, 0, 30)
	require.NoError(t, err)
	for _, logs := range [][]*model.Log{userLogs, tokenLogs} {
		require.NotEmpty(t, logs)
		for _, entry := range logs {
			assert.NotContains(t, entry.Other, "claude_diagnostics")
			assert.NotContains(t, entry.Other, "claude_stop_reason")
			assert.NotContains(t, entry.Other, "claude_refusal_waived_quota")
		}
	}
}

func TestClaudeToolContinuationDiagnostics(t *testing.T) {
	t.Setenv("CLAUDE_NATIVE_API_COMPATIBILITY", "true")
	const prefix = `{"model":"claude-opus-4-6","max_tokens":200,"tools":[{"name":"private-name","input_schema":{"type":"object"},"cache_control":{"type":"ephemeral","ttl":"1h"}}],`
	const first = `{"role":"user","content":"private-prompt"}`
	const tool = `{"type":"tool_use","id":"private-tool-id","name":"private-name","input":{}}`
	const history = `"messages":[` + first + `,{"role":"assistant","content":[` + tool + `]},{"role":"user","content":[{"type":"tool_result","tool_use_id":"private-tool-id","content":"private-result"}]}]}`
	const choice = `"tool_choice":{"type":"tool","name":"private-name"},`
	const issue = `{"type":"message","model":"claude-opus-4-6","content":[` + tool + `],"stop_reason":"tool_use","usage":{"input_tokens":20,"output_tokens":9,"cache_creation_input_tokens":2558}}`
	const result = `{"type":"message","model":"claude-opus-4-6","content":[{"type":"text","text":"ok"}],"stop_reason":"end_turn","usage":{"input_tokens":27,"output_tokens":1,"cache_read_input_tokens":0,"cache_creation_input_tokens":2505}}`
	h := newRelayHarness(t)
	ch := h.newChannel(constant.ChannelTypeAnthropic, "fixture")
	ch.Models = "claude-opus-4-6"
	ch.SetSetting(dto.ChannelSettings{PassThroughBodyEnabled: true})
	h.install(t, ch)
	h.upstream.respond = func(w http.ResponseWriter, attempt int, _ capturedRequest) {
		w.Header().Set("Content-Type", "application/json")
		if attempt == 1 {
			_, _ = io.WriteString(w, issue)
		} else {
			_, _ = io.WriteString(w, result)
		}
	}
	headers := http.Header{"Authorization": {"Bearer " + relayTestToken}, "Content-Type": {"application/json"}, "Anthropic-Version": {"2023-06-01"}}
	send := func(body string) gjson.Result {
		t.Helper()
		res := h.sendWithHeaders(t, "/v1/messages", body, headers)
		require.Equal(t, 200, res.status, res.body)
		d := gjson.Get(res.log.Other, "admin_info.claude_diagnostics")
		require.True(t, d.Exists())
		assert.NotContains(t, d.Raw, "private-")
		return d
	}
	issuer := send(prefix + choice + `"messages":[` + first + `]}`)
	assert.Equal(t, "tool", issuer.Get("request.tool_choice").Str)
	assert.False(t, issuer.Get("tool_continuation").Exists())
	changed := send(prefix + history)
	assert.Equal(t, "matched", changed.Get("tool_continuation.baseline").Str)
	assert.Equal(t, "tool", changed.Get("tool_continuation.previous_request.tool_choice").Str)
	assert.Equal(t, "omitted", changed.Get("request.tool_choice").Str)
	assert.JSONEq(t, `["tool_choice"]`, changed.Get("tool_continuation.changed_fields").Raw)
	assert.Equal(t, int64(2558), changed.Get("tool_continuation.previous_cache_creation_input_tokens").Int())
	assert.Equal(t, int64(2505), changed.Get("cache_creation_input_tokens").Int())
	assert.Equal(t, "0", changed.Get("cache_read_input_tokens").Raw)
	stable := send(prefix + choice + history)
	assert.JSONEq(t, "[]", stable.Get("tool_continuation.changed_fields").Raw)
	modified := send(strings.Replace(prefix, "1h", "5m", 1) + choice + `"thinking":{"type":"disabled"},"output_config":{"effort":"low"},` + history)
	assert.JSONEq(t, `["thinking","effort","cache_control"]`, modified.Get("tool_continuation.changed_fields").Raw)
	missing := send(prefix + strings.ReplaceAll(history, "private-tool-id", "private-unmatched-id"))
	assert.Equal(t, "unavailable", missing.Get("tool_continuation.baseline").Str)
	assert.False(t, missing.Get("tool_continuation.changed_fields").Exists())
	other := model.Token{UserId: h.userID, Key: strings.Repeat("z", len(relayTestToken)), Status: common.TokenStatusEnabled, ExpiredTime: -1, RemainQuota: 1000000, Group: "default"}
	require.NoError(t, model.DB.Create(&other).Error)
	headers.Set("Authorization", "Bearer "+other.Key)
	isolated := send(prefix + history)
	assert.Equal(t, "unavailable", isolated.Get("tool_continuation.baseline").Str)
	assert.False(t, isolated.Get("tool_continuation.previous_request").Exists())
}

func TestClaudeStreamToolDiagnostics(t *testing.T) {
	t.Setenv("CLAUDE_NATIVE_API_COMPATIBILITY", "true")
	t.Setenv("CLAUDE_NATIVE_ROUTE_AFFINITY", "false")
	const prefix = `{"model":"claude-opus-4-6","max_tokens":200,`
	const first = `{"role":"user","content":"private-prompt"}`
	const tool = `{"type":"tool_use","id":"private-stream-id","name":"private-name","input":{}}`
	const history = `"messages":[` + first + `,{"role":"assistant","content":[` + tool + `]},{"role":"user","content":[{"type":"tool_result","tool_use_id":"private-stream-id","content":"private-result"}]}]}`
	const start = "data: " + `{"type":"message_start","message":{"id":"msg_test","model":"claude-opus-4-6","usage":{"input_tokens":40,"cache_creation":{"ephemeral_5m_input_tokens":2450}}}}` + "\n\n" +
		"data: " + `{"type":"content_block_start","index":0,"content_block":` + tool + `}` + "\n\n"
	const blockStop = "data: " + `{"type":"content_block_stop","index":0}` + "\n\n"
	const delta = "data: " + `{"type":"message_delta","delta":{"stop_reason":"tool_use"},"usage":{"output_tokens":10}}` + "\n\n"
	const stop = "data: " + `{"type":"message_stop"}` + "\n\n"
	const result = `{"type":"message","model":"claude-opus-4-6","content":[{"type":"text","text":"ok"}],"stop_reason":"end_turn","usage":{"input_tokens":27,"output_tokens":1,"cache_read_input_tokens":2450,"cache_creation_input_tokens":57}}`
	h := newRelayHarness(t)
	ch := h.newChannel(constant.ChannelTypeAnthropic, "fixture")
	ch.Models = "claude-opus-4-6"
	ch.SetSetting(dto.ChannelSettings{PassThroughBodyEnabled: true})
	h.install(t, ch)
	headers := http.Header{"Authorization": {"Bearer " + relayTestToken}, "Content-Type": {"application/json"}, "Anthropic-Version": {"2023-06-01"}}
	for _, tc := range []struct{ name, wire, baseline string }{
		{"interrupted", start + blockStop + delta, "unavailable"},
		{"incomplete_block", start + delta + stop, "unavailable"},
		{"completed", start + blockStop + delta + stop, "matched"},
	} {
		t.Run(tc.name, func(t *testing.T) {
			replace := func(s string) string { return strings.ReplaceAll(s, "private-stream-id", "private-stream-"+tc.name) }
			h.upstream.respond = func(w http.ResponseWriter, _ int, r capturedRequest) {
				if gjson.Get(r.Body, "stream").Bool() {
					w.Header().Set("Content-Type", "text/event-stream")
					_, _ = io.WriteString(w, replace(tc.wire))
				} else {
					w.Header().Set("Content-Type", "application/json")
					_, _ = io.WriteString(w, result)
				}
			}
			issued := h.sendWithHeaders(t, "/v1/messages", prefix+`"stream":true,"messages":[`+first+`]}`, headers)
			require.Equal(t, 200, issued.status, issued.body)
			res := h.sendWithHeaders(t, "/v1/messages", replace(prefix+history), headers)
			require.Equal(t, 200, res.status, res.body)
			d := gjson.Get(res.log.Other, "admin_info.claude_diagnostics")
			assert.Equal(t, tc.baseline, d.Get("tool_continuation.baseline").Str)
			assert.NotContains(t, d.Raw, "private-")
			if tc.baseline == "matched" {
				assert.Equal(t, int64(2450), d.Get("tool_continuation.previous_cache_creation_input_tokens").Int())
				assert.Equal(t, int64(2450), d.Get("cache_read_input_tokens").Int())
				assert.Equal(t, int64(57), d.Get("cache_creation_input_tokens").Int())
			}
		})
	}
}

func TestClaudeRefusalSettlement(t *testing.T) {
	for _, native := range []string{"false", "true"} {
		t.Run("native="+native, func(t *testing.T) {
			t.Setenv("CLAUDE_NATIVE_API_COMPATIBILITY", native)
			runClaudeRefusalSettlement(t)
		})
	}
}

func runClaudeRefusalSettlement(t *testing.T) {
	t.Helper()
	settings := operation_setting.GetQuotaSetting()
	trust := settings.TrustQuotaUSD
	settings.TrustQuotaUSD = 0
	t.Cleanup(func() { settings.TrustQuotaUSD = trust })
	const detail = `"stop_reason":"refusal","stop_details":{"type":"refusal","category":"cyber"}`
	const usage = `"input_tokens":77,"cache_creation_input_tokens":68,"cache_read_input_tokens":25,"output_tokens":0`
	const refusal = `{"type":"message","model":"claude-opus-4-6","content":[],` + detail + `,"usage":{` + usage + `}}`
	const start = "data: " + `{"type":"message_start","message":{"id":"msg_test","model":"claude-opus-4-6","content":[],"usage":{` + usage + `}}}` + "\n\n"
	const delta = "data: " + `{"type":"message_delta","delta":{` + detail + `},"usage":{"output_tokens":0}}` + "\n\n"
	const stop = "data: " + `{"type":"message_stop"}` + "\n\n"
	const block = "data: " + `{"type":"content_block_start","index":0,"content_block":{"type":"thinking","thinking":""}}` + "\n\n"
	const text = "data: " + `{"type":"content_block_delta","index":0,"delta":{"type":"text_delta","text":"partial"}}` + "\n\n"
	const ping = "data: " + `{"type":"ping"}` + "\n\n"
	category := func(value string) string { return strings.Replace(refusal, `"cyber"`, value, 1) }
	h := newRelayHarness(t)
	ch := h.newChannel(constant.ChannelTypeAnthropic, "fixture")
	ch.Models = "claude-opus-4-6"
	ch.SetSetting(dto.ChannelSettings{PassThroughBodyEnabled: true})
	h.install(t, ch)
	headers := http.Header{"Authorization": {"Bearer " + relayTestToken}, "Content-Type": {"application/json"}, "Anthropic-Version": {"2023-06-01"}}
	for _, tc := range []struct {
		name, wire string
		waive      bool
	}{
		{"before_output", refusal, true},
		{"null_category", category("null"), true},
		{"cryptanalysis", category(`"cryptanalysis"`), true},
		{"general_harms", category(`"general_harms"`), true},
		{"billable_bio", category(`"bio"`), false},
		{"billable_frontier", category(`"frontier_llm"`), false},
		{"billable_reasoning", category(`"reasoning_extraction"`), false},
		{"unknown_category", category(`"unknown"`), false},
		{"missing_category", strings.Replace(refusal, `,"category":"cyber"`, "", 1), false},
		{"missing_details", strings.Replace(refusal, detail, `"stop_reason":"refusal"`, 1), false},
		{"missing_content", strings.Replace(refusal, `"content":[],`, "", 1), false},
		{"thinking_block", strings.Replace(refusal, "[]", `[{"type":"redacted_thinking","data":"opaque"}]`, 1), false},
		{"positive_output", strings.Replace(refusal, `"output_tokens":0`, `"output_tokens":1`, 1), false},
		{"missing_output", strings.Replace(refusal, `,"output_tokens":0`, "", 1), false},
		{"estimated", strings.Replace(refusal, usage, usage+`,"billing_usage":{"estimated":true}`, 1), false},
		{"thinking_counter", strings.Replace(refusal, usage, usage+`,"output_tokens_details":{"thinking_tokens":2}`, 1), false},
		{"provider_thinking_disagreement", strings.Replace(refusal, usage, usage+`,"billing_usage":{"source":"claude_messages","claude_usage":{"input_tokens":77,"output_tokens":0,"output_tokens_details":{"thinking_tokens":2}}}`, 1), false},
		{"provider_mixed_sources", strings.Replace(refusal, usage, usage+`,"billing_usage":{"source":"claude_messages","claude_usage":{`+usage+`},"openai_usage":{"completion_tokens":4}}`, 1), false},
		{"provider_missing_final_count", strings.Replace(refusal, usage, usage+`,"billing_usage":{"source":"claude_messages","claude_usage":{"input_tokens":77}}`, 1), false},
		{"server_tool", strings.Replace(refusal, usage, usage+`,"server_tool_use":{"web_search_requests":1}`, 1), false},
		{"no_iterations", strings.Replace(refusal, usage, usage+`,"iterations":null`, 1), true},
		{"empty_iterations", strings.Replace(refusal, usage, usage+`,"iterations":[]`, 1), true},
		{"confirmed_provider", strings.Replace(refusal, usage, usage+`,"billing_usage":{"source":"claude_messages","claude_usage":{`+usage+`}}`, 1), true},
		{"fallback", strings.Replace(refusal, usage, usage+`,"iterations":[{"type":"fallback_message","output_tokens":3}]`, 1), false},
		{"provider_disagreement", strings.Replace(refusal, usage, usage+`,"billing_usage":{"source":"claude_messages","claude_usage":{"input_tokens":77,"output_tokens":4}}`, 1), false},
		{"ordinary_stop", strings.Replace(refusal, `"stop_reason":"refusal"`, `"stop_reason":"end_turn"`, 1), false},
		{"stream", start + ping + delta + stop, true},
		{"stream_incomplete", start + delta, false},
		{"stream_mixed_categories", start + strings.Replace(delta, `"usage"`, `"stop_details":{"type":"refusal","category":"bio"},"usage"`, 1) + stop, false},
		{"stream_start_with_content", strings.Replace(start, "[]", `[{"type":"text","text":"partial"}]`, 1) + delta + stop, false},
		{"stream_start_with_output", strings.Replace(start, `"output_tokens":0`, `"output_tokens":3`, 1) + delta + stop, false},
		{"stream_start_with_extra_usage", strings.Replace(start, `"message":`, `"usage":{"output_tokens":3},"message":`, 1) + delta + stop, false},
		{"stream_delta_with_usage", start + strings.Replace(delta, detail, detail+`,"usage":{"output_tokens":4}`, 1) + stop, false},
		{"stream_start_with_thinking", strings.Replace(start, `"content":[]`, `"content":[],"thinking":"partial"`, 1) + delta + stop, false},
		{"stream_delta_with_signature", start + strings.Replace(delta, detail, detail+`,"signature":"opaque"`, 1) + stop, false},
		{"stream_delta_with_content", start + strings.Replace(delta, detail, detail+`,"content":[{"type":"text","text":"partial"}]`, 1) + stop, false},
		{"stream_thinking", start + block + delta + stop, false},
		{"stream_text", start + text + delta + stop, false},
		{"stream_no_final_counter", start + strings.Replace(delta, `"output_tokens":0`, `"input_tokens":77`, 1) + stop, false},
		{"stream_restart", start + block + start + delta + stop, false},
		{"stream_conflicting_delta", start + delta + "data: " + `{"type":"message_delta","usage":{"output_tokens":3}}` + "\n\n" + stop, false},
	} {
		t.Run(tc.name, func(t *testing.T) {
			stream := strings.HasPrefix(tc.wire, "data:")
			h.upstream.respond = func(w http.ResponseWriter, _ int, _ capturedRequest) {
				if stream {
					w.Header().Set("Content-Type", "text/event-stream")
				} else {
					w.Header().Set("Content-Type", "application/json")
				}
				_, _ = io.WriteString(w, tc.wire)
			}
			var before, after model.User
			require.NoError(t, model.DB.First(&before, h.userID).Error)
			result := h.sendWithHeaders(t, "/v1/messages", fmt.Sprintf(`{"model":"claude-opus-4-6","max_tokens":256,"stream":%t,"messages":[{"role":"user","content":"fixture"}]}`, stream), headers)
			require.Equal(t, http.StatusOK, result.status, result.body)
			require.Positive(t, result.log.Id)
			require.NoError(t, model.DB.First(&after, h.userID).Error)
			assert.Equal(t, before.Quota-after.Quota, result.quota)
			assert.Equal(t, after.UsedQuota-before.UsedQuota, result.quota)
			assert.Equal(t, before.RequestCount+1, after.RequestCount)
			assert.Equal(t, result.quota, result.log.Quota)
			waiver := gjson.Get(result.log.Other, "admin_info.claude_refusal_waived_quota")
			if tc.waive {
				assert.Zero(t, result.quota)
				assert.Positive(t, waiver.Int())
				assert.Equal(t, 77, result.log.PromptTokens)
				assert.Equal(t, int64(68), gjson.Get(result.log.Other, "cache_creation_tokens").Int())
				assert.Equal(t, int64(25), gjson.Get(result.log.Other, "cache_tokens").Int())
				if stream {
					assert.Contains(t, result.body, detail)
				}
			} else {
				assert.Positive(t, result.quota)
				assert.False(t, waiver.Exists())
			}
			if !stream {
				assert.Equal(t, tc.wire, result.body)
			}
		})
	}
}

func TestEvidenceCapture(t *testing.T) {
	h := newRelayHarness(t)
	codec, err := service.NewEvidenceCodec([]byte(strings.Repeat("x", 32)))
	require.NoError(t, err)
	previous := service.Evidence
	service.Evidence = codec
	t.Cleanup(func() { service.Evidence = previous })
	require.NoError(t, model.DB.AutoMigrate(&model.RequestEvidence{}))
	ch := h.newChannel(constant.ChannelTypeAnthropic, "fixture")
	ch.Models = "claude-opus-4-6"
	ch.SetSetting(dto.ChannelSettings{PassThroughBodyEnabled: true})
	h.install(t, ch)
	headers := http.Header{"Authorization": {"Bearer " + relayTestToken}, "Content-Type": {"application/json"}, "Anthropic-Version": {"2023-06-01"}}
	const body = `{"model":"claude-opus-4-6","max_tokens":16,"messages":[{"role":"user","content":"private-prompt"}]}`
	for _, tc := range []struct {
		category, result string
		output           int
		prewarm          bool
	}{
		{"cyber", "refusal", 0, false}, {"cyber", "refusal", 4, false}, {"cyber", "review", 0, false}, {"reasoning_extraction", "review", 0, false}, {"", "zero", 0, false}, {"", "normal", 0, true}, {"", "normal", 4, false},
	} {
		h.upstream.respond = func(w http.ResponseWriter, _ int, _ capturedRequest) {
			w.Header().Set("X-CodexProxy-Request-Id", "trace-123")
			w.Header().Set("Content-Type", "application/json")
			reason := "refusal"
			if tc.category == "" {
				reason = "end_turn"
			}
			_, _ = fmt.Fprintf(w, `{"type":"message","model":"claude-opus-4-6","content":[],"stop_reason":"%s","stop_details":{"type":"refusal","category":"%s"},"usage":{"input_tokens":31,"output_tokens":%d}}`, reason, tc.category, tc.output)
		}
		payload := body
		if tc.prewarm {
			payload = strings.Replace(body, ":16", ":0", 1)
		}
		res := h.sendWithHeaders(t, "/v1/messages", payload, headers)
		require.Equal(t, 200, res.status, res.body)
		h.waitIdle(t)
		var e model.RequestEvidence
		require.NoError(t, model.DB.Where("request_id = ?", res.log.RequestId).First(&e).Error)
		assert.Equal(t, tc.result, e.Result)
		assert.Equal(t, "trace-123", res.log.UpstreamRequestId)
		assert.Empty(t, res.header.Get("X-CodexProxy-Request-Id"))
		assert.NotContains(t, e.Sealed, "private-")
		detail, err := codec.Open(e)
		require.NoError(t, err)
		assert.Equal(t, tc.category, detail.Category)
		require.NotNil(t, detail.Quota)
		assert.Equal(t, res.log.Quota, *detail.Quota)
		assert.Len(t, detail.BodyMAC, 64)
		require.Len(t, detail.Attempts, 1)
		assert.Equal(t, "trace-123", detail.Attempts[0].ID)
		assert.Equal(t, tc.prewarm, detail.Prewarm)
		e.RequestID = "tampered"
		_, err = codec.Open(e)
		assert.Error(t, err)
	}
	bad := h.sendWithHeaders(t, "/v1/messages", `{"model":"claude-opus-4-6","messages":[]}`, headers)
	require.GreaterOrEqual(t, bad.status, 400)
	h.waitIdle(t)
	failures, err := model.ListEvidence("failure", "", h.tokenID, 0, common.RoleRootUser)
	require.NoError(t, err)
	require.Len(t, failures, 1)
	assert.Nil(t, failures[0].Output)
	assert.Empty(t, failures[0].Sealed)
	invalid := httptest.NewRecorder()
	ic, _ := gin.CreateTestContext(invalid)
	ic.Request = httptest.NewRequest("GET", "/api/log/evidence/?token_id=0", nil)
	ic.Set("role", common.RoleRootUser)
	controller.EvidenceIndex(ic)
	assert.Equal(t, 400, invalid.Code)
	var count int64
	require.NoError(t, model.VisibleEvidence(common.RoleCommonUser).Count(&count).Error)
	assert.Zero(t, count)
	require.NoError(t, model.VisibleEvidence(common.RoleAdminUser).Count(&count).Error)
	assert.Equal(t, int64(8), count)
	require.NoError(t, model.DB.Model(&model.User{}).Where("id = ?", h.userID).Update("role", common.RoleRootUser).Error)
	require.NoError(t, model.VisibleEvidence(common.RoleAdminUser).Count(&count).Error)
	assert.Zero(t, count)
	require.NoError(t, model.DB.AutoMigrate(&model.AuditLog{}))
	w := httptest.NewRecorder()
	c, _ := gin.CreateTestContext(w)
	c.Request = httptest.NewRequest("GET", "/api/log/evidence/", nil)
	c.Set("role", common.RoleRootUser)
	c.Set("id", h.userID)
	c.Params = gin.Params{{Key: "id", Value: "1"}}
	controller.EvidenceDetail(c)
	require.Equal(t, 200, w.Code)
	assert.Equal(t, "cyber", gjson.Get(w.Body.String(), "data.category").Str)
	var audit model.AuditLog
	require.NoError(t, model.DB.Where("action = ?", "request_evidence.read").First(&audit).Error)
	entries := []*model.Log{{Type: model.LogTypeError, RequestId: audit.Content}, {Type: model.LogTypeConsume, RequestId: audit.Content}}
	require.NoError(t, model.AttachEvidenceResults(entries, common.RoleRootUser))
	assert.Empty(t, entries[0].Risk)
	assert.Equal(t, "refusal", entries[1].Risk)
	assert.True(t, audit.Success)
	assert.NotContains(t, audit.Content, "private-")
	for _, role := range []int{common.RoleAdminUser, common.RoleRootUser} {
		rec := httptest.NewRecorder()
		ctx, _ := gin.CreateTestContext(rec)
		ctx.Request = httptest.NewRequest("GET", "/api/log/?request_id="+audit.Content, nil)
		ctx.Set("id", 42)
		ctx.Set("role", role)
		controller.GetAllLogs(ctx)
		require.Equal(t, 200, rec.Code)
		require.Equal(t, audit.Content, gjson.Get(rec.Body.String(), "data.items.0.request_id").Str)
		assert.Equal(t, role == common.RoleRootUser, gjson.Get(rec.Body.String(), "data.items.0.risk").Exists())
	}
	require.NoError(t, model.DB.Model(&model.RequestEvidence{}).Where("id = 1").Update("sealed", "invalid").Error)
	rec := httptest.NewRecorder()
	ctx, _ := gin.CreateTestContext(rec)
	ctx.Request = c.Request
	ctx.Set("role", common.RoleRootUser)
	ctx.Set("id", h.userID)
	ctx.Params = c.Params
	controller.EvidenceDetail(ctx)
	require.Equal(t, 500, rec.Code)
	var denied model.AuditLog
	require.NoError(t, model.DB.Where("action = ?", "request_evidence.read").Last(&denied).Error)
	assert.False(t, denied.Success)
	assert.Equal(t, 500, denied.Status)
	req, err := http.NewRequest("GET", h.gateway.URL+"/v1/models", nil)
	require.NoError(t, err)
	req.Header = headers.Clone()
	res, err := http.DefaultClient.Do(req)
	require.NoError(t, err)
	res.Body.Close()
	h.waitIdle(t)
	var event model.RequestEvidence
	require.NoError(t, model.DB.Where("request_id = ?", res.Header.Get(common.RequestIdKey)).First(&event).Error)
	assert.Equal(t, "/v1/models", event.Route)
	assert.Equal(t, res.StatusCode, event.Status)
	assert.Nil(t, event.Output)
}

func TestEvidenceStorage(t *testing.T) {
	for _, kind := range []string{"sqlite", "mysql", "postgres"} {
		t.Run(kind, func(t *testing.T) {
			var driver gorm.Dialector
			switch kind {
			case "sqlite":
				driver = sqlite.Open(":memory:")
			case "mysql", "postgres":
				dsn := os.Getenv("TEST_EVIDENCE_" + strings.ToUpper(kind) + "_DSN")
				if dsn == "" {
					t.Skip("requires disposable database")
				}
				if kind == "mysql" {
					driver = mysql.Open(dsn)
				} else {
					driver = postgres.Open(dsn)
				}
			}
			db, err := gorm.Open(driver)
			require.NoError(t, err)
			sql, err := db.DB()
			require.NoError(t, err)
			if kind == "sqlite" {
				sql.SetMaxOpenConns(1)
			} else {
				sql.SetMaxOpenConns(4)
			}
			defer sql.Close()
			defer common.SetMainDatabaseType(common.MainDatabaseType())
			common.SetMainDatabaseType(common.DatabaseType(kind))
			require.NoError(t, db.AutoMigrate(&model.Token{}))
			key := model.Token{Key: common.NewRequestId(), UserId: 1}
			require.NoError(t, db.Create(&key).Error)
			previous := model.DB
			model.DB = db
			defer func() { model.DB = previous }()
			version := "SELECT version()"
			if kind == "sqlite" {
				version = "SELECT sqlite_version()"
			}
			var ver string
			require.NoError(t, db.Raw(version).Scan(&ver).Error)
			t.Log("database:", ver)
			for _, upgrade := range []bool{false, true} {
				if upgrade {
					// Recreate the previous evidence table, with rows written before the
					// optional delivery classification existed.
					require.NoError(t, db.AutoMigrate(&model.RequestEvidence{}))
					require.NoError(t, db.Migrator().DropColumn(&model.RequestEvidence{}, "Interruption"))
					require.NoError(t, db.Omit("Interruption").Create(&model.RequestEvidence{RequestID: "legacy-stream", CreatedAt: time.Now().Unix(), TokenID: 41, Result: "charged_interruption", Sealed: "legacy-sealed"}).Error)
					require.NoError(t, db.AutoMigrate(&model.Log{}))
					require.NoError(t, db.Create(&model.Log{RequestId: "legacy", Type: 2, Content: "preserved"}).Error)
				}
				require.NoError(t, db.AutoMigrate(&model.RequestEvidence{}))
				now := time.Now()
				for i, age := range []time.Duration{time.Hour, model.EvidenceWindow + time.Second} {
					require.NoError(t, db.Create(&model.RequestEvidence{RequestID: fmt.Sprint(i), CreatedAt: now.Add(-age).Unix(), Result: "refusal", TokenID: 42, Sealed: "encrypted"}).Error)
				}
				require.NoError(t, db.AutoMigrate(&model.RequestEvidence{}))
				require.Error(t, db.Create(&model.RequestEvidence{RequestID: "0"}).Error)
				if !upgrade {
					require.NoError(t, db.Create(&model.RequestEvidence{RequestID: "legacy-stream", CreatedAt: now.Unix(), TokenID: 41, Result: "charged_interruption", Sealed: "legacy-sealed"}).Error)
				}
				require.NoError(t, db.Create(&model.RequestEvidence{RequestID: "mixed", CreatedAt: now.Unix(), TokenID: 41, Result: "review", Interruption: "charged_interruption", Sealed: "mixed-sealed"}).Error)
				for _, filter := range []string{"charged_interruption", "interrupted", "alerts"} {
					charged, err := model.ListEvidence(filter, "", 41, 0, common.RoleRootUser)
					require.NoError(t, err)
					require.Len(t, charged, 2)
					assert.Equal(t, "review", charged[0].Result)
					assert.Equal(t, "charged_interruption", charged[0].Interruption)
					assert.Empty(t, charged[1].Interruption)
				}
				filtered, err := model.ListEvidence("charged_interruption", "mixed", 42, 0, common.RoleRootUser)
				require.NoError(t, err)
				assert.Empty(t, filtered)
				logs := []*model.Log{{RequestId: "mixed", Type: model.LogTypeConsume}}
				require.NoError(t, model.AttachEvidenceResults(logs, common.RoleRootUser))
				assert.Equal(t, "charged_interruption", logs[0].Risk)
				require.NoError(t, db.Where("token_id = ?", 41).Delete(&model.RequestEvidence{}).Error)
				rows, err := model.ListEvidence("refusal", "", 42, 0, common.RoleRootUser)
				require.NoError(t, err)
				require.Len(t, rows, 1)
				assert.Empty(t, rows[0].Sealed)
				require.NoError(t, model.ExpireEvidence(now))
				var kept []model.RequestEvidence
				require.NoError(t, db.Find(&kept).Error)
				require.Len(t, kept, 1)
				assert.Equal(t, "encrypted", kept[0].Sealed)
				assert.True(t, db.Migrator().HasIndex(&model.RequestEvidence{}, "idx_evidence_recent"))
				if upgrade {
					var log model.Log
					require.NoError(t, db.First(&log).Error)
					assert.Equal(t, "preserved", log.Content)
					assert.True(t, db.Migrator().HasIndex(&model.Log{}, "idx_logs_request_id"))
				}
				var wg sync.WaitGroup
				start := make(chan struct{})
				errs := make(chan error, 4)
				for i := range 4 {
					wg.Go(func() {
						<-start
						record := model.RequestEvidence{RequestID: fmt.Sprintf("concurrent-%d", i), TokenID: key.Id, CreatedAt: now.Unix(), Result: "refusal"}
						errs <- record.Store()
					})
				}
				close(start)
				wg.Wait()
				close(errs)
				for err := range errs {
					require.NoError(t, err)
				}
				priority, err := model.ListEvidence("review", "", key.Id, 0, common.RoleRootUser)
				require.NoError(t, err)
				require.Len(t, priority, 2)
				all, err := model.ListEvidence("refusal", "", key.Id, 0, common.RoleRootUser)
				require.NoError(t, err)
				require.Len(t, all, 4)
				assert.Equal(t, all[0].ID, priority[0].ID)
				assert.Equal(t, all[1].ID, priority[1].ID)
				require.NoError(t, db.Migrator().DropTable(&model.RequestEvidence{}))
			}
		})
	}
}

func TestEvidenceOnlyUsesExplicitOpenAIRefusals(t *testing.T) {
	for _, tc := range []struct{ event, body, reason string }{
		{"chat", `{"choices":[{"message":{"content":"refusal"}}]}`, ""},
		{"chat", `{"choices":[{"delta":{"refusal":"denied"}}]}`, "openai_refusal"},
		{"chat", `{"choices":[{"finish_reason":"content_filter"}]}`, "openai_finish_reason=content_filter"},
		{"", `{"output":[{"content":[{"type":"refusal"}]}]}`, "openai_refusal"},
		{"response.completed", `{"response":{"output":[{"content":[{"type":"refusal"}]}]}}`, "openai_refusal"},
		{"error", `{"code":"content_policy_violation"}`, "content_policy_violation"},
		{"response.error", `{"error":{"code":"content_filter"}}`, "content_policy_violation"},
		{"response.output_item.done", `{"item":{"type":"message","content":[{"type":"refusal"}]}}`, "openai_refusal"},
		{"response.refusal.delta", `{"delta":"denied"}`, "openai_refusal"},
		{"response.failed", `{"response":{"error":{"code":"content_policy_violation"}}}`, "content_policy_violation"},
	} {
		c, _ := gin.CreateTestContext(httptest.NewRecorder())
		service.ObserveOpenAIRefusal(c, []byte(tc.body), tc.event)
		assert.Equal(t, tc.reason, common.GetContextKeyString(c, constant.ContextKeyAdminRejectReason))
	}
}

func TestEvidenceStreamOutcomes(t *testing.T) {
	setupRelayRouterTestDB(t)
	require.NoError(t, model.DB.AutoMigrate(&model.RequestEvidence{}))
	codec, err := service.NewEvidenceCodec([]byte(strings.Repeat("k", 32)))
	require.NoError(t, err)
	for _, tc := range []struct {
		name   string
		output int
		want   string
	}{
		{"eof", 12, "interrupted"}, {"complete", 12, "normal"}, {"client_gone", 0, "interrupted"}, {"cancelled", 12, "interrupted"}, {"prewarm", 0, "normal"}, {"failed", 0, "failure"}, {"policy", 12, "refusal"}, {"gemini", 0, "refusal"},
	} {
		t.Run(tc.name, func(t *testing.T) {
			engine := gin.New()
			engine.POST("/v1/responses", func(c *gin.Context) {
				c.Set(common.RequestIdKey, tc.name)
				status := relaycommon.NewStreamStatus()
				status.RequireTerminal()
				switch tc.name {
				case "complete":
					status.MarkCompleted()
				case "client_gone":
					status.SetEndReason(relaycommon.StreamEndReasonClientGone, nil)
				case "cancelled":
					status.MarkCancelled()
				case "prewarm":
					c.Set("responses_prewarm", true)
					status.MarkCompleted()
				case "failed":
					status.MarkFailed("upstream_error", "", 502)
				case "policy":
					status.MarkIncomplete("content_filter")
				case "gemini":
					common.SetContextKey(c, constant.ContextKeyAdminRejectReason, "gemini_block_reason=SAFETY")
				}
				status.SetEndReason(relaycommon.StreamEndReasonEOF, nil)
				common.SetContextKey(c, constant.ContextKeyResponseStreamStatus, status)
				other := model.NewLogOther()
				other.SetAdmin("usage_billing_path", "billing-usage-openai-estimated")
				common.SetContextKey(c, constant.ContextKeyConsumeLog, &model.RecordConsumeLogParams{CompletionTokens: tc.output, Other: other})
				require.NoError(t, codec.Record(c, false))
			})
			engine.ServeHTTP(httptest.NewRecorder(), httptest.NewRequest("POST", "/v1/responses", nil))
			var e model.RequestEvidence
			require.NoError(t, model.DB.Where("request_id = ?", tc.name).First(&e).Error)
			assert.Equal(t, tc.want, e.Result)
			detail, err := codec.Open(e)
			require.NoError(t, err)
			assert.True(t, detail.Estimated)
		})
	}
}

// Fail a single downstream operation while the upstream still produces valid SSE.
type failingClaudeWriter struct {
	http.ResponseWriter
	mode     string
	cancel   context.CancelFunc
	terminal bool
}

func (w *failingClaudeWriter) Write(b []byte) (int, error) {
	if strings.Contains(string(b), "message_stop") {
		w.terminal = true
		if w.mode == "cancel" {
			w.cancel()
			return 0, io.ErrClosedPipe
		}
	}
	if w.terminal && w.mode == "write" || w.mode == "early" && strings.Contains(string(b), "text_delta") {
		return 0, io.ErrClosedPipe
	}
	return w.ResponseWriter.Write(b)
}
func (w *failingClaudeWriter) Flush() { w.ResponseWriter.(http.Flusher).Flush() }
func (w *failingClaudeWriter) FlushError() error {
	if w.mode == "flush" && w.terminal {
		return io.ErrClosedPipe
	}
	return nil
}

func TestNativeStreamDelivery(t *testing.T) {
	t.Setenv("CLAUDE_NATIVE_API_COMPATIBILITY", "true")
	codec, err := service.NewEvidenceCodec([]byte(strings.Repeat("t", 32)))
	require.NoError(t, err)
	previous := service.Evidence
	service.Evidence = codec
	t.Cleanup(func() { service.Evidence = previous })
	const start = `{"type":"message_start","message":{"id":"msg_test","model":"claude-opus-4-6","content":[],"usage":{"input_tokens":77,"output_tokens":0}}}`
	const text = `{"type":"content_block_delta","index":0,"delta":{"type":"text_delta","text":"private-answer"}}`
	const delta = `{"type":"message_delta","delta":{"stop_reason":"end_turn"},"usage":{"output_tokens":5}}`
	const deny = `{"type":"message_delta","delta":{"stop_reason":"refusal","stop_details":{"type":"refusal","category":"general_harms"}},"usage":{"output_tokens":0}}`
	const fail = `{"type":"error","error":{"type":"overloaded_error","message":"fixture"}}`
	const stop = `{"type":"message_stop"}`
	complete := []string{start, text, delta, stop}
	refused := []string{start, deny, stop}
	for _, tc := range []struct {
		name, mode, result, stage, reason string
		frames                            []string
		charged, waived                   bool
	}{
		{"ok", "", "normal", "flushed", "", complete, true, false},
		{"write", "write", "charged_interruption", "write_failed", "write_failed", complete, true, false},
		{"cancel", "cancel", "charged_interruption", "cancelled", "cancelled", complete, true, false},
		{"flush", "flush", "charged_interruption", "flush_failed", "flush_failed", complete, true, false},
		{"early", "early", "interrupted", "write_failed", "write_failed", complete, false, false},
		{"eof", "", "charged_interruption", "incomplete", "missing_terminal_event", complete[:3], true, false},
		{"waived_write", "write", "refusal", "write_failed", "claude_stop_reason=refusal", refused, false, true},
		{"waived_flush", "flush", "refusal", "flush_failed", "claude_stop_reason=refusal", refused, false, true},
		{"waived_cancel", "cancel", "refusal", "cancelled", "claude_stop_reason=refusal", refused, false, true},
		{"partial_refusal", "write", "refusal", "write_failed", "claude_stop_reason=refusal", []string{start, text, strings.Replace(deny, `tokens":0`, `tokens":5`, 1), stop}, true, false},
		{"review_flush", "flush", "review", "flush_failed", "claude_stop_reason=refusal", []string{start, strings.Replace(deny, "general_harms", "frontier_llm", 1), stop}, true, false},
		{"input_only", "", "charged_interruption", "incomplete", "missing_final_usage", []string{start, text, `{"type":"message_delta","delta":{"stop_reason":"end_turn"},"usage":{"input_tokens":77}}`, stop}, true, false},
		{"explicit_error", "", "failure", "incomplete", "overloaded_error", []string{start, fail}, false, false},
		{"error_after_usage", "", "failure", "incomplete", "overloaded_error", []string{start, text, delta, fail}, true, false},
		{"stop_only", "", "interrupted", "incomplete", "missing_message_start", []string{stop}, false, false},
		{"no_start", "", "interrupted", "incomplete", "missing_message_start", []string{delta, stop}, false, false},
		{"no_delta", "", "interrupted", "incomplete", "missing_terminal_delta", []string{start, text, stop}, false, false},
		{"no_usage", "", "interrupted", "incomplete", "missing_final_usage", []string{start, text, `{"type":"message_delta","delta":{"stop_reason":"end_turn"}}`, stop}, false, false},
	} {
		t.Run(tc.name, func(t *testing.T) {
			h := newRelayHarness(t)
			require.NoError(t, model.DB.AutoMigrate(&model.RequestEvidence{}))
			handler := h.gateway.Config.Handler
			h.gateway = httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
				ctx, cancel := context.WithCancel(r.Context())
				defer cancel()
				handler.ServeHTTP(&failingClaudeWriter{ResponseWriter: w, mode: tc.mode, cancel: cancel}, r.WithContext(ctx))
			}))
			defer h.gateway.Close()
			ch := h.newChannel(constant.ChannelTypeAnthropic, "fixture")
			ch.Models = "claude-opus-4-6"
			ch.SetSetting(dto.ChannelSettings{PassThroughBodyEnabled: true})
			h.install(t, ch)
			h.upstream.respond = func(w http.ResponseWriter, _ int, _ capturedRequest) {
				w.Header().Set("Content-Type", "text/event-stream")
				for _, frame := range tc.frames {
					_, _ = io.WriteString(w, "data: "+frame+"\n\n")
				}
			}
			res := h.sendWithHeaders(t, "/v1/messages", `{"model":"claude-opus-4-6","max_tokens":128,"stream":true,"messages":[{"role":"user","content":"hello"}]}`, http.Header{"Authorization": {"Bearer " + relayTestToken}, "Content-Type": {"application/json"}, "Anthropic-Version": {"2023-06-01"}})
			h.waitIdle(t)
			require.Len(t, h.upstream.captured(), 1)
			assert.Equal(t, tc.charged, res.quota > 0)
			if tc.name == "input_only" {
				assert.Equal(t, 77, res.log.PromptTokens)
				assert.Zero(t, res.log.CompletionTokens)
			}
			if tc.charged || tc.waived {
				assert.Positive(t, res.log.Id)
				assert.Equal(t, res.quota, res.log.Quota)
				state := gjson.Get(res.log.Other, "stream_status.response_status").Str
				if tc.name == "ok" {
					assert.Equal(t, "completed", state)
				} else {
					assert.Equal(t, "failed", state)
				}
			} else {
				assert.Zero(t, res.log.Id)
			}
			if tc.name == "ok" {
				assert.Contains(t, res.body, "event: message_stop")
			} else if tc.mode != "flush" {
				assert.NotContains(t, res.body, "event: message_stop")
			}
			var e model.RequestEvidence
			require.NoError(t, model.DB.First(&e).Error)
			assert.Equal(t, tc.result, e.Result)
			detail, err := codec.Open(e)
			require.NoError(t, err)
			assert.Equal(t, tc.reason, detail.Reason)
			assert.Equal(t, tc.waived, detail.Waived)
			require.NotNil(t, detail.Delivery)
			trace := detail.Delivery
			assert.Equal(t, tc.stage, trace.Gateway)
			assert.Equal(t, tc.mode != "early" && tc.frames[len(tc.frames)-1] == stop, trace.UpstreamStop)
			assert.Equal(t, tc.mode == "cancel", trace.Disconnected)
			if slices.Contains(tc.frames, text) {
				require.NotNil(t, trace.FirstTextMS)
				assert.LessOrEqual(t, *trace.FirstFrameMS, *trace.FirstTextMS)
				assert.LessOrEqual(t, *trace.FirstTextMS, *trace.LastFrameMS)
			} else {
				assert.Nil(t, trace.FirstTextMS)
			}
			raw, err := common.Marshal(detail)
			require.NoError(t, err)
			assert.NotContains(t, string(raw), "private-answer")
			assert.NotContains(t, res.log.Other, "private-answer")
			if tc.mode != "" {
				assert.NotContains(t, res.body, "event: error")
			}
			for filter, want := range map[string]bool{
				"refusal":              tc.result == "refusal" || tc.result == "review",
				"review":               tc.result == "review",
				"interrupted":          tc.name != "ok" && tc.name != "explicit_error",
				"charged_interruption": tc.charged && tc.name != "ok",
				"failure":              tc.result == "failure",
			} {
				rows, err := model.ListEvidence(filter, "", h.tokenID, 0, common.RoleRootUser)
				require.NoError(t, err)
				assert.Equal(t, want, len(rows) == 1, filter)
			}
		})
	}
}

func TestClaudeSignedFailover(t *testing.T) {
	t.Setenv("CLAUDE_NATIVE_ROUTE_AFFINITY", "true")
	old := common.RetryTimes
	common.RetryTimes = 2
	t.Cleanup(func() { common.RetryTimes = old })
	const name = "claude-opus-4-6"
	for _, tc := range []struct {
		name, window             string
		disable, tool, allowTool bool
		status, calls            int
	}{
		{"5h", "account-5h", false, false, false, 200, 3},
		{"7d", "7d", false, false, false, 200, 3},
		{"short throttle", "", false, false, false, 429, 2},
		{"manual disable", "", true, false, false, 200, 2},
		{"tool not verified", "", true, true, false, 409, 1},
		{"verified tool", "", true, true, true, 200, 2},
		{"signature rejected", "account-5h", false, false, false, 400, 3},
		{"quota on both", "account-7d", false, false, false, 429, 3},
		{"thinking dropped", "", true, false, false, 200, 2},
		{"interrupted", "", true, false, false, 200, 2},
		{"unconfirmed", "", true, false, false, 200, 2},
		{"removed account", "", false, false, false, 200, 3},
		{"wrong model", "", true, false, false, 409, 1},
		{"body conversion", "", true, false, false, 409, 1},
		{"unverified server failure", "", false, false, false, 503, 2},
	} {
		t.Run(tc.name, func(t *testing.T) {
			h := newRelayHarness(t)
			src := h.newChannel(constant.ChannelTypeAnthropic, "source")
			src.Models = name
			src.SetSetting(dto.ChannelSettings{PassThroughBodyEnabled: true})
			h.install(t, src)
			dst := h.newChannel(constant.ChannelTypeAnthropic, "backup")
			dst.Models = name
			dst.SetSetting(dto.ChannelSettings{PassThroughBodyEnabled: tc.name != "body conversion"})
			require.NoError(t, dst.Insert())
			verifiedModel := name
			if tc.name == "wrong model" {
				verifiedModel = "claude-unverified"
			}
			t.Setenv("CLAUDE_SIGNED_FAILOVER", fmt.Sprintf(`[{"model":%q,"from":%d,"to":%d,"tools":%t}]`, verifiedModel, src.Id, dst.Id, tc.allowTool))
			sig := fmt.Sprintf("signed-%d", time.Now().UnixNano())
			blocks := fmt.Sprintf(`[{"type":"thinking","thinking":"","signature":%q},{"type":"text","text":"question"}]`, sig)
			follow := `"next"`
			if tc.tool {
				blocks = strings.TrimSuffix(blocks, "]") + `,{"type":"tool_use","id":"toolu_test","name":"lookup","input":{}}]`
				follow = `[{"type":"tool_result","tool_use_id":"toolu_test","content":"ok"}]`
			}
			h.upstream.respond = func(w http.ResponseWriter, attempt int, req capturedRequest) {
				w.Header().Set("Content-Type", "application/json")
				if attempt == 1 {
					_, _ = fmt.Fprintf(w, `{"type":"message","role":"assistant","content":%s,"stop_reason":"end_turn","usage":{"input_tokens":2,"output_tokens":3}}`, blocks)
					return
				}
				if attempt == 2 && (tc.name == "removed account" || tc.name == "unverified server failure") {
					if tc.name == "removed account" {
						w.Header().Set("X-Cpa-Claude-Binding", "issuer_unavailable")
					}
					w.WriteHeader(503)
					_, _ = io.WriteString(w, `{"type":"error","error":{"type":"api_error","message":"unavailable"}}`)
					return
				}
				if (req.Header.Get("X-Api-Key") == "source" && attempt == 2 && !tc.disable) || tc.name == "quota on both" {
					if tc.window != "" {
						w.Header().Set("X-Cpa-Claude-Quota", tc.window)
						w.Header().Set("X-Cpa-Claude-Reset", fmt.Sprint(time.Now().Unix()+3600))
					}
					w.Header().Set("Retry-After", "60")
					w.WriteHeader(429)
					_, _ = io.WriteString(w, `{"type":"error","error":{"type":"rate_limit_error","message":"quota"}}`)
					return
				}
				if tc.name == "signature rejected" {
					w.WriteHeader(400)
					_, _ = io.WriteString(w, `{"type":"error","error":{"type":"invalid_request_error","message":"bad signature"}}`)
					return
				}
				if tc.name == "interrupted" && attempt == 2 {
					w.Header().Set("Content-Type", "text/event-stream")
					_, _ = io.WriteString(w, "event: message_start\ndata: {\"type\":\"message_start\",\"message\":{\"role\":\"assistant\",\"input_transformations\":[],\"usage\":{\"input_tokens\":3}}}\n\n")
					return
				}
				changes := "[]"
				if tc.name == "unconfirmed" {
					changes = "null"
				}
				if tc.name == "thinking dropped" {
					changes = `[{"type":"thinking_dropped","reason":"end_user_binding_mismatch"}]`
				}
				_, _ = fmt.Fprintf(w, `{"type":"message","role":"assistant","input_transformations":%s,"content":[{"type":"text","text":"ok"}],"stop_reason":"end_turn","usage":{"input_tokens":2,"output_tokens":3}}`, changes)
			}
			prefix := fmt.Sprintf(`{"model":%q,"max_tokens":64,"messages":[{"role":"user","content":%q}`, name, sig)
			first := h.post(t, "/v1/messages", prefix+"]}")
			require.Equal(t, 200, first.status, first.body)
			if tc.disable {
				require.NoError(t, model.DB.Model(src).Update("status", common.ChannelStatusManuallyDisabled).Error)
			}
			model.InitChannelCache()
			body := prefix + fmt.Sprintf(`,{"role":"assistant","content":%s},{"role":"user","content":%s}],"stream":%t}`, blocks, follow, tc.name == "interrupted")
			out := h.post(t, "/v1/messages", body)
			require.Equal(t, tc.status, out.status, out.body)
			sent := h.upstream.captured()
			require.Len(t, sent, tc.calls)
			for _, req := range sent[1:] {
				assert.Equal(t, body, req.Body)
			}
			if out.status != 200 {
				assert.Zero(t, out.quota)
				if tc.name == "quota on both" || tc.name == "signature rejected" {
					again := h.post(t, "/v1/messages", body)
					assert.Equal(t, 429, again.status)
					assert.NotEmpty(t, again.header.Get("Retry-After"))
					assert.Len(t, h.upstream.captured(), tc.calls)
				}
				return
			}
			assert.Equal(t, "backup", sent[len(sent)-1].Header.Get("X-Api-Key"))
			assert.Contains(t, sent[len(sent)-1].Header.Get("Anthropic-Beta"), "thinking-binding-controls")
			if tc.name != "interrupted" {
				assert.Equal(t, first.quota, out.quota)
			}
			require.NoError(t, model.DB.Model(src).Update("status", common.ChannelStatusEnabled).Error)
			model.InitChannelCache()
			again := h.post(t, "/v1/messages", strings.Replace(body, `"stream":true`, `"stream":false`, 1))
			require.Equal(t, 200, again.status, again.body)
			want := "backup"
			if tc.name == "thinking dropped" || tc.name == "interrupted" || tc.name == "unconfirmed" {
				want = "source"
			}
			assert.Equal(t, want, h.upstream.captured()[tc.calls].Header.Get("X-Api-Key"))
		})
	}
}
