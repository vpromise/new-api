package router

import (
	"fmt"
	"io"
	"net/http"
	"net/http/httptest"
	"os"
	"strings"
	"testing"

	"github.com/QuantumNous/new-api/common"
	"github.com/QuantumNous/new-api/constant"
	"github.com/QuantumNous/new-api/i18n"
	"github.com/QuantumNous/new-api/model"
	"github.com/QuantumNous/new-api/pkg/jsplugin"
	"github.com/QuantumNous/new-api/plugins"
	"github.com/QuantumNous/new-api/relaykit/dto"
	"github.com/gin-gonic/gin"
	"github.com/stretchr/testify/assert"
	"github.com/stretchr/testify/require"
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

func TestClaudeMessagesPreservesUpstreamError(t *testing.T) {
	for _, tc := range []struct {
		name, kind string
		status     int
		stream     bool
		protected  bool
		duplicate  bool
	}{
		{name: "invalid request", status: http.StatusBadRequest, kind: "invalid_request_error"},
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
			assert.Equal(t, upstream, outcome.body)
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
		"Content-Type":     {"application/json"},
		"X-Api-Key":        {relayTestToken},
		"User-Agent":       {"claude-cli/fixture"},
		"X-App":            {"cli"},
		"X-Stainless-Lang": {"js"},
		"X-Client-Trace":   {"internal-trace"},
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
		"X-Stainless-Lang":"{client_header:X-Stainless-Lang}"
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
			assert.Equal(t, http.StatusServiceUnavailable, recorder.Code)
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
