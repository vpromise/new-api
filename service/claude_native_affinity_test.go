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
