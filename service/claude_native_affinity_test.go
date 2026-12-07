package service

import (
	"crypto/sha256"
	"fmt"
	"github.com/QuantumNous/new-api/common"
	"github.com/QuantumNous/new-api/constant"
	"github.com/gin-gonic/gin"
	"github.com/stretchr/testify/require"
	"net/http/httptest"
	"strings"
	"testing"
)

func TestClaudeNativeRouteAffinity(t *testing.T) {
	t.Setenv("CLAUDE_NATIVE_ROUTE_AFFINITY", "true")
	request := func(token int, system, question, header string) *gin.Context {
		c, _ := gin.CreateTestContext(httptest.NewRecorder())
		c.Request = httptest.NewRequest("POST", "/v1/messages", strings.NewReader(fmt.Sprintf(`{"system":[{"type":"text","text":%q,"cache_control":{"type":"ephemeral"}}],"messages":[{"role":"user","content":%q}]}`, system, question)))
		c.Request.Header.Set("X-Session-ID", header)
		common.SetContextKey(c, constant.ContextKeyUserId, 43)
		common.SetContextKey(c, constant.ContextKeyTokenId, token)
		return c
	}
	model := "claude-test-native"
	for i, header := range []string{"", "opaque-value"} {
		c := request(77, "prefix", "first", header)
		GetPreferredChannelByAffinity(c, model, "default")
		RecordChannelAffinity(c, 901+i)
		t.Cleanup(func() { ClearCurrentChannelAffinityCache(c) })
		nextPrefix := "prefix"
		if header != "" {
			nextPrefix = "changed"
		}
		id, ok := GetPreferredChannelByAffinity(request(77, nextPrefix, "second", header), model, "default")
		require.True(t, ok)
		require.Equal(t, 901+i, id)
		_, ok = GetPreferredChannelByAffinity(request(78, nextPrefix, "second", header), model, "default")
		require.False(t, ok)
	}
}

func TestNativeSignatureOverridesSessionWithinScope(t *testing.T) {
	t.Setenv("CLAUDE_NATIVE_ROUTE_AFFINITY", "true")
	const name = "claude-signed-test"
	makeCtx := func(token int) *gin.Context {
		c, _ := gin.CreateTestContext(httptest.NewRecorder())
		c.Request = httptest.NewRequest("POST", "/v1/messages", strings.NewReader(`{"messages":[{"role":"assistant","content":[{"type":"thinking","signature":"fixture-signature"}]}]}`))
		common.SetContextKey(c, constant.ContextKeyUserId, 48)
		common.SetContextKey(c, constant.ContextKeyTokenId, token)
		c.Request.Header.Set("X-Session-ID", "a-different-session")
		return c
	}
	c := makeCtx(68)
	c.Set(claudeRouteGroup, "default")
	d := sha256.Sum256([]byte("fixture-signature"))
	RememberClaudeSignature(c, name, 765, d)
	t.Cleanup(func() { getChannelAffinityCache().DeleteMany([]string{signatureCacheKey(c, name, "default", d)}) })
	for range 2 {
		next := makeCtx(68)
		id, ok := GetPreferredChannelByAffinity(next, name, "default")
		require.True(t, ok)
		require.Equal(t, 765, id)
		require.True(t, ShouldSkipRetryAfterChannelAffinityFailure(next))
		require.False(t, ClearCurrentChannelAffinityCache(next))
	}
	for _, tc := range []struct {
		token        int
		model, group string
	}{{69, name, "default"}, {68, name, "other"}, {68, name + "2", "default"}} {
		_, ok := GetPreferredChannelByAffinity(makeCtx(tc.token), tc.model, tc.group)
		require.False(t, ok)
	}
}

func TestExplicitClaudeBreakpointOrder(t *testing.T) {
	prefix := func(tool, system, question, suffix, role string) string {
		c, _ := gin.CreateTestContext(httptest.NewRecorder())
		t.Cleanup(func() { common.CleanupBodyStorage(c) })
		c.Request = httptest.NewRequest("POST", "/v1/messages", strings.NewReader(fmt.Sprintf(`{"tools":[{"name":%q}],"system":%q,"messages":[{"role":%q,"content":[{"type":"text","text":%q,"cache_control":{"type":"ephemeral"}},{"type":"text","text":%q}]}]}`, tool, system, role, question, suffix)))
		return claudeExplicitCachePrefix(c)
	}
	key := prefix("a", "b", "c", "d", "user")
	require.NotEmpty(t, key)
	require.Equal(t, key, prefix("a", "b", "c", "e", "user"))
	require.NotEqual(t, key, prefix("x", "b", "c", "d", "user"))
	require.NotEqual(t, key, prefix("a", "x", "c", "d", "user"))
	require.NotEqual(t, key, prefix("a", "b", "x", "d", "user"))
	require.NotEqual(t, key, prefix("a", "b", "c", "d", "assistant"))
}

func TestMovedClaudeToolResultBreakpoint(t *testing.T) {
	t.Setenv("CLAUDE_NATIVE_ROUTE_AFFINITY", "true")
	const model = "claude-moving-tool"
	const id = "toolu_test_move"
	makeRequest := func(token int, body string) *gin.Context {
		c, _ := gin.CreateTestContext(httptest.NewRecorder())
		c.Request = httptest.NewRequest("POST", "/v1/messages", strings.NewReader(body))
		common.SetContextKey(c, constant.ContextKeyUserId, 31)
		common.SetContextKey(c, constant.ContextKeyTokenId, token)
		t.Cleanup(func() { common.CleanupBodyStorage(c) })
		return c
	}
	const start = `{"messages":[{"role":"user","content":[{"type":"text","text":"job","cache_control":{"type":"ephemeral"}}]}]}`
	const next = `{"messages":[{"role":"user","content":[{"type":"text","text":"job"}]},{"role":"assistant","content":[{"type":"tool_use","id":"toolu_test_move"}]},{"role":"user","content":[{"type":"tool_result","tool_use_id":"toolu_test_move","content":"done","cache_control":{"type":"ephemeral"}}]}]}`
	c := makeRequest(42, start)
	GetPreferredChannelByAffinity(c, model, "default")
	RecordChannelAffinity(c, 372)
	t.Cleanup(func() { ClearCurrentChannelAffinityCache(c) })
	RememberClaudeToolUse(c, model, 372, id)
	for _, tc := range []struct {
		token       int
		group, body string
		hit         bool
	}{
		{42, "default", next, true}, {43, "default", next, false}, {42, "other", next, false},
		{42, "default", strings.Replace(next, `"id":"toolu_test_move"`, `"id":"unrelated"`, 1), false},
		{42, "default", strings.ReplaceAll(next, id, "unknown"), false},
	} {
		ctx := makeRequest(tc.token, tc.body)
		channel, hit := GetPreferredChannelByAffinity(ctx, model, tc.group)
		require.Equal(t, tc.hit, hit)
		if hit {
			require.Equal(t, 372, channel)
			meta, _ := getChannelAffinityMeta(ctx)
			require.Equal(t, "tool_result_id_sha256", meta.KeySourceType)
		}
	}
}
