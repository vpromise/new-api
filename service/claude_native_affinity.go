package service

import (
	"crypto/sha256"
	"encoding/hex"
	"fmt"
	"io"
	"strings"
	"time"

	"github.com/MoeForge/moego/ojson"
	"github.com/QuantumNous/new-api/common"
	"github.com/QuantumNous/new-api/constant"
	"github.com/QuantumNous/new-api/setting/operation_setting"
	"github.com/gin-gonic/gin"
)

const claudeSignatureRule = "claude thinking signature"
const claudeRouteGroup = "claude_native_affinity_group"

func ClaudeNativeRouteEnabled(c *gin.Context, model string) bool {
	if c == nil || c.Request == nil || c.Request.URL == nil || !common.IsClaudeMessagePath(c.Request.URL.Path) || !strings.HasPrefix(model, "claude-") {
		return false
	}
	return common.GetEnvOrDefaultBool("CLAUDE_NATIVE_ROUTE_AFFINITY", false) && common.GetContextKeyInt(c, constant.ContextKeyUserId) > 0 && operation_setting.GetChannelAffinitySetting().Enabled
}

// Length framing keeps user-controlled values and scope components distinct.
func claudeRouteDigest(c *gin.Context, model, group, kind, value string) string {
	h := sha256.New()
	fmt.Fprintf(h, "%d/%d/", common.GetContextKeyInt(c, constant.ContextKeyUserId), common.GetContextKeyInt(c, constant.ContextKeyTokenId))
	for _, s := range []string{model, group, kind, value} {
		fmt.Fprintf(h, "%d:", len(s))
		io.WriteString(h, s)
	}
	return hex.EncodeToString(h.Sum(nil))
}

// The earliest explicit breakpoint stays stable as later turns acquire more markers.
// Automatic caching uses the existing first-message affinity as the history grows.
func claudeExplicitCachePrefix(c *gin.Context) string {
	body, err := common.GetBodyStorage(c)
	if err != nil {
		return ""
	}
	fields, err := common.ReadBodyJSONFields(body, "tools", "system", "messages")
	if err != nil {
		return ""
	}
	if !strings.Contains(fields[0].Raw, "cache_control") && !strings.Contains(fields[1].Raw, "cache_control") && !strings.Contains(fields[2].Raw, "cache_control") {
		return ""
	}
	h := sha256.New()
	write := func(kind string, block ojson.Result) bool {
		// Compact without changing field order or precision inside tool schemas.
		compact, err := common.Marshal(common.RawMessage(block.Raw))
		if err != nil {
			return false
		}
		fmt.Fprintf(h, "%s/%d:", kind, len(compact))
		h.Write(compact)
		return block.Get("cache_control.type").String() == "ephemeral"
	}
	for i, kind := range []string{"tool", "system"} {
		field := fields[i]
		if field.Type == ojson.String {
			write(kind, field)
			continue
		}
		for _, block := range field.Array() {
			if write(kind, block) {
				return hex.EncodeToString(h.Sum(nil))
			}
		}
	}
	for _, message := range fields[2].Array() {
		write("role", message.Get("role"))
		content := message.Get("content")
		if content.Type == ojson.String {
			write("content", content)
			continue
		}
		for _, block := range content.Array() {
			if write("content", block) {
				return hex.EncodeToString(h.Sum(nil))
			}
		}
	}
	return ""
}

func claudeNativeSource(c *gin.Context, model, group string, src operation_setting.ChannelAffinityKeySource) (string, operation_setting.ChannelAffinityKeySource) {
	if src.Type == "gjson" && src.Path == "metadata.user_id" {
		for _, key := range []string{"X-Claude-Code-Session-Id", "X-Session-ID"} {
			if v := strings.TrimSpace(c.GetHeader(key)); v != "" && len(v) <= 512 {
				return claudeRouteDigest(c, model, group, key, v), operation_setting.ChannelAffinityKeySource{Type: "request_header_sha256", Key: key}
			}
		}
	}
	if src.Type == "gjson_sha256" && src.Path == "messages.0.content" {
		if prefix := claudeExplicitCachePrefix(c); prefix != "" {
			return claudeRouteDigest(c, model, group, "cache_prefix", prefix), operation_setting.ChannelAffinityKeySource{Type: "claude_cache_prefix"}
		}
	}
	return extractChannelAffinityValue(c, src), src
}

func signatureCacheKey(c *gin.Context, model, group string, digest [sha256.Size]byte) string {
	return claudeSignatureRule + ":" + claudeRouteDigest(c, model, group, "thinking", string(digest[:]))
}

// Remember only a digest from a completed upstream thinking block. A caller
// cannot bind an arbitrary input signature by sending it through the gateway.
func RememberClaudeSignature(c *gin.Context, model string, channel int, digest [sha256.Size]byte) {
	group := c.GetString(claudeRouteGroup)
	if group == "" || channel <= 0 || !ClaudeNativeRouteEnabled(c, model) {
		return
	}
	key := signatureCacheKey(c, model, group, digest)
	if r := claudeRoute(c); r != nil && r.key == key && r.owner != channel {
		return
	}
	if err := getChannelAffinityCache().SetWithTTL(key, channel, time.Hour); err != nil {
		common.SysError("could not record Claude thinking channel affinity")
	}
}

func claudeAffinityHistory(c *gin.Context) []ojson.Result {
	storage, err := common.GetBodyStorage(c)
	if err != nil {
		return nil
	}
	fields, err := common.ReadBodyJSONFields(storage, "messages")
	if err != nil || (!strings.Contains(fields[0].Raw, "signature") && !strings.Contains(fields[0].Raw, "tool_result")) {
		return nil
	}
	return fields[0].Array()
}

func claudeToolUseKey(c *gin.Context, model, group, id string) string {
	return "claude tool use:" + claudeRouteDigest(c, model, group, "tool_use", id)
}

// Only upstream-issued tool calls create a binding. Like prompt affinity, this
// is a routing preference. Provider cache writes and reads remain independent.
func RememberClaudeToolUse(c *gin.Context, model string, channel int, id string) {
	if channel <= 0 || id == "" || len(id) > 512 || !ClaudeNativeRouteEnabled(c, model) {
		return
	}
	group := c.GetString(claudeRouteGroup)
	if group == "" {
		return
	}
	if err := getChannelAffinityCache().SetWithTTL(claudeToolUseKey(c, model, group, id), channel, time.Hour); err != nil {
		common.SysError("could not record Claude tool channel affinity")
	}
}

// Only the active tool round can affect routing. Parallel calls emitted in
// the same assistant response share their issuing channel.
func claudeReturnedToolID(history []ojson.Result) string {
	if len(history) < 2 {
		return ""
	}
	assistant, user := history[len(history)-2], history[len(history)-1]
	if assistant.Get("role").Str != "assistant" || user.Get("role").Str != "user" {
		return ""
	}
	issued := make(map[string]bool)
	for _, block := range assistant.Get("content").Array() {
		id := block.Get("id").Str
		if block.Get("type").Str == "tool_use" && id != "" && len(id) <= 512 {
			issued[id] = true
		}
	}
	for _, block := range user.Get("content").Array() {
		id := block.Get("tool_use_id").Str
		if block.Get("type").Str == "tool_result" && issued[id] {
			return id
		}
	}
	return ""
}

func knownClaudeSignature(c *gin.Context, model, group string, messages []ojson.Result) (int, bool) {
	checked := 0
	for i := len(messages) - 1; i >= 0; i-- {
		if messages[i].Get("role").String() != "assistant" {
			continue
		}
		blocks := messages[i].Get("content").Array()
		for j := len(blocks) - 1; j >= 0; j-- {
			if blocks[j].Get("type").String() != "thinking" {
				continue
			}
			sig := blocks[j].Get("signature")
			if sig.Type != ojson.String || sig.Str == "" {
				continue
			}
			key := signatureCacheKey(c, model, group, sha256.Sum256([]byte(sig.Str)))
			if channel, ok, err := getChannelAffinityCache().Get(key); err == nil && ok {
				state := RequestPolicy(c)
				state.SessionMode = "strict"
				state.SessionModeSource = "session_rule"
				state.RuleName = claudeSignatureRule
				if r := claudeRoute(c); r != nil {
					channel = r.bind(key, channel, messages)
				}
				setChannelAffinityContext(c, channelAffinityMeta{CacheKey: channelAffinityCacheNamespace + ":" + key, TTLSeconds: 3600, RuleName: claudeSignatureRule, SkipRetry: true, KeySourceType: "thinking_signature_sha256", UsingGroup: group, ModelName: model, RequestPath: c.Request.URL.Path, KeyFingerprint: affinityFingerprint(key)})
				return channel, true
			}
			checked++
			if checked == 8 {
				return 0, false
			}
		}
	}
	return 0, false
}
