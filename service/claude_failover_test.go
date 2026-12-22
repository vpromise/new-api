package service

import (
	"net/http"
	"net/http/httptest"
	"testing"
	"time"

	"github.com/MoeForge/moego/ojson"
	"github.com/gin-gonic/gin"
	"github.com/stretchr/testify/require"
)

func TestClaudeSignedModelIsolation(t *testing.T) {
	t.Setenv("CLAUDE_SIGNED_FAILOVER", `[{"model":"claude-verified","from":1,"to":2},{"model":"claude-other","from":1,"to":3}]`)
	c, _ := gin.CreateTestContext(httptest.NewRecorder())
	c.Request = httptest.NewRequest(http.MethodPost, "/v1/messages", nil)
	setupClaudeRoute(c, "claude-unlisted", "default")
	require.Nil(t, claudeRoute(c))
	setupClaudeRoute(c, "claude-verified", "default")
	require.Equal(t, []claudeTransfer{{Model: "claude-verified", From: 1, To: 2}}, claudeRoute(c).edges)
}

func TestClaudeSignedToolBoundaries(t *testing.T) {
	c, _ := gin.CreateTestContext(httptest.NewRecorder())
	const name = "claude-test-tool-rules"
	const key = "signed-tool-boundary"
	const history = `[{"role":"assistant","content":[{"type":"tool_use","id":"a"},{"type":"tool_use","id":"b"}]},{"role":"user","content":[{"type":"tool_result","tool_use_id":"a"},{"type":"tool_result","tool_use_id":"b"}]},{"role":"user","content":"next"}]`
	cache := getChannelAffinityCache()
	a, b := claudeToolUseKey(c, name, "default", "a"), claudeToolUseKey(c, name, "default", "b")
	t.Cleanup(func() { _, _ = cache.DeleteMany([]string{a, b, "migrated:" + key}) })
	bind := func(target int) *claudeRouting {
		r := &claudeRouting{model: name, group: "default", edges: []claudeTransfer{{Model: name, From: 1, To: target}}}
		r.bind(c, key, 1, ojson.Parse(history).Array())
		return r
	}
	// An extra user message cannot grant permission to transfer results.
	require.Zero(t, bind(2).edge())
	require.NoError(t, cache.SetWithTTL("migrated:"+key, 2, time.Hour))
	require.NoError(t, cache.SetWithTTL(a, 2, time.Hour))
	require.Equal(t, 1, bind(2).current)
	require.NoError(t, cache.SetWithTTL(b, 1, time.Hour))
	require.Equal(t, 1, bind(2).current)
	require.NoError(t, cache.SetWithTTL(b, 2, time.Hour))
	require.Equal(t, 2, bind(2).current)
	require.Zero(t, bind(3).edge())
}
