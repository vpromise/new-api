package service

import (
	"fmt"
	"net/http"
	"os"
	"slices"
	"strconv"
	"strings"
	"sync"
	"time"

	"github.com/MoeForge/moego/ojson"
	"github.com/QuantumNous/new-api/common"
	"github.com/QuantumNous/new-api/constant"
	"github.com/QuantumNous/new-api/i18n"
	"github.com/QuantumNous/new-api/model"
	"github.com/QuantumNous/new-api/relaykit/dto"
	"github.com/gin-gonic/gin"
)

// A directed edge is evidence for exactly one tested source, destination and
// model. Tool continuations require their own verification. No implicit edges.
type claudeTransfer struct {
	Model    string
	From, To int
	Tools    bool
}

const claudeRoutingKey = "claude_native_routing"

type claudeRouting struct {
	edges                              []claudeTransfer
	model, group, key                  string
	owner, current, target, toolIssuer int
	tool, attempted, observed, dropped bool
	quotaID                            int
	failure                            string
}

func claudeRoute(c *gin.Context) *claudeRouting {
	if c == nil {
		return nil
	}
	v, _ := c.Get(claudeRoutingKey)
	r, _ := v.(*claudeRouting)
	return r
}

func setupClaudeRoute(c *gin.Context, name, group string) {
	raw := os.Getenv("CLAUDE_SIGNED_FAILOVER")
	if raw == "" || claudeRoute(c) != nil || c.Request.URL.Path != "/v1/messages" || group == "auto" {
		return
	}
	var edges []claudeTransfer
	if common.UnmarshalJsonStr(raw, &edges) != nil {
		return
	}
	edges = slices.DeleteFunc(edges, func(e claudeTransfer) bool {
		return e.Model != name || e.From <= 0 || e.To <= 0 || e.From == e.To
	})
	if len(edges) > 0 {
		c.Set(claudeRoutingKey, &claudeRouting{edges: edges, model: name, group: group})
	}
}

func (r *claudeRouting) edge() int {
	for _, e := range r.edges {
		if e.Model == r.model && e.From == r.owner && (!r.tool || e.Tools || e.To == r.toolIssuer) {
			return e.To
		}
	}
	return 0
}

// Consecutive user messages belong to the same turn. A result may only
// return to its own issuer without a verified cross-channel tool rule when
// every ID matches both the preceding assistant and a recorded upstream call.
func activeClaudeResults(history []ojson.Result) (ids []string, paired bool) {
	i := len(history) - 1
	for ; i >= 0 && history[i].Get("role").Str == "user"; i-- {
		for _, b := range history[i].Get("content").Array() {
			if b.Get("type").Str == "tool_result" {
				ids = append(ids, b.Get("tool_use_id").Str)
			}
		}
	}
	if len(ids) == 0 || i < 0 || history[i].Get("role").Str != "assistant" {
		return ids, false
	}
	issued := make(map[string]bool)
	for _, b := range history[i].Get("content").Array() {
		if id := b.Get("id").Str; b.Get("type").Str == "tool_use" && id != "" && len(id) <= 512 {
			issued[id] = true
		}
	}
	for _, id := range ids {
		if !issued[id] {
			return ids, false
		}
		delete(issued, id)
	}
	return ids, true
}

func (r *claudeRouting) bind(c *gin.Context, key string, owner int, history []ojson.Result) int {
	r.key, r.owner, r.current = key, owner, owner
	ids, paired := activeClaudeResults(history)
	r.tool = len(ids) > 0
	cache := getChannelAffinityCache()
	id, ok, err := cache.Get("migrated:" + key)
	if err != nil || !ok || id <= 0 {
		return owner
	}
	if r.tool && paired {
		// A completed handoff can produce new tools even on a text-only
		// migration. Returning those results does not transfer an existing tool to a new channel.
		for _, toolID := range ids {
			issuer, found, err := cache.Get(claudeToolUseKey(c, r.model, r.group, toolID))
			if err != nil || !found || issuer != id {
				paired = false
				break
			}
		}
		if paired {
			r.toolIssuer = id
		}
	}
	if id == r.edge() {
		r.current = id
	}
	return r.current
}

func (r *claudeRouting) poolKey(id int) string { return fmt.Sprintf("claude-quota:%d:%s", id, r.model) }
func (r *claudeRouting) until(id int) int {
	if r == nil {
		return 0
	}
	cache := getChannelAffinityCache()
	until, _, _ := cache.Get(r.poolKey(id))
	if r.key != "" {
		scoped, _, _ := cache.Get(r.poolKey(id) + ":" + r.key)
		until = max(until, scoped)
	}
	if until <= int(time.Now().Unix()) {
		return 0
	}
	return until
}

// Accept only the proxy's structured shared-window rejection. An ordinary
// Retry-After (including a long one) never signals subscription exhaustion.
func ObserveClaudeAvailability(c *gin.Context, resp *http.Response) {
	r := claudeRoute(c)
	if r == nil {
		return
	}
	id := c.GetInt("channel_id")
	if !slices.ContainsFunc(r.edges, func(e claudeTransfer) bool { return e.From == id || e.To == id }) {
		return
	}
	h := resp.Header
	if resp.StatusCode >= 500 && id == r.owner && len(h.Values("X-Cpa-Claude-Binding")) == 1 && h.Get("X-Cpa-Claude-Binding") == "issuer_unavailable" {
		r.failure = "issuer_unavailable"
		return
	}
	if resp.StatusCode != http.StatusTooManyRequests {
		return
	}
	if len(h.Values("X-Cpa-Claude-Quota")) != 1 || len(h.Values("X-Cpa-Claude-Reset")) != 1 {
		return
	}
	window := h.Get("X-Cpa-Claude-Quota")
	reset, err := strconv.Atoi(h.Get("X-Cpa-Claude-Reset"))
	ttl := reset - int(time.Now().Unix())
	if err != nil || ttl <= 0 || ttl > 7*86400+120 {
		return
	}
	key := r.poolKey(id)
	switch window {
	case "pool", "pool-5h", "pool-7d", "pool-shared":
	case "5h", "7d", "shared", "account-5h", "account-7d", "account-shared", "account-pool":
		// A credential rejection is not evidence that its siblings are unavailable.
		if r.key == "" {
			return
		}
		key += ":" + r.key
	default:
		return
	}
	r.failure, r.quotaID = "quota_cooldown", id
	_ = getChannelAffinityCache().SetWithTTL(key, reset, time.Duration(ttl)*time.Second)
	RequestPolicy(c).AddEvent(PolicyEvent{ChannelID: id, Status: 429, Health: "quota_cooldown", ResetAt: reset, Decision: PolicyDecision{Action: "cooldown", Reason: strings.TrimPrefix(strings.TrimPrefix(window, "account-"), "pool-"), Source: "proxy"}})
}

func nativePassThrough(ch *model.Channel) bool {
	if ch == nil || ch.Type != constant.ChannelTypeAnthropic || ch.ChannelInfo.IsMultiKey || ch.Setting == nil {
		return false
	}
	var settings dto.ChannelSettings
	mapping := strings.TrimSpace(ch.GetModelMapping())
	return (mapping == "" || mapping == "{}") && common.UnmarshalJsonStr(*ch.Setting, &settings) == nil && settings.PassThroughBodyEnabled
}

func (r *claudeRouting) compatible(c *gin.Context, id int) *model.Channel {
	from, err := model.CacheGetChannel(r.owner)
	if err != nil || !nativePassThrough(from) {
		return nil
	}
	ch, err := model.CacheGetChannel(id)
	if err != nil || ch.Status != common.ChannelStatusEnabled || !nativePassThrough(ch) || r.until(id) > 0 {
		return nil
	}
	if !sameClaudeHeaders(from.HeaderOverride, ch.HeaderOverride) {
		return nil
	}
	if ok, _ := model.ChannelSatisfiesFilters(ch, r.model, GetChannelConstraints(c).Filters); !ok || eligibleChannelGroup(c, r.group, r.model, ch.Id) == "" {
		return nil
	}
	return ch
}

func sameClaudeHeaders(a, b *string) bool {
	if a == nil || b == nil {
		return a == b
	}
	return *a == *b
}

var claudeTransfers sync.Map

func ReleaseClaudeTransfer(c *gin.Context) {
	if r := claudeRoute(c); r != nil && r.attempted {
		claudeTransfers.CompareAndDelete(r.key, r)
	}
}

func (r *claudeRouting) transfer(c *gin.Context, reason string) *model.Channel {
	if r.key == "" || r.attempted || r.current != r.owner {
		return nil
	}
	if _, pinned, _ := GetChannelConstraints(c).ResolvedPin(); pinned {
		return nil
	}
	id := r.edge()
	if id == 0 {
		return nil
	}
	if blocked, ok, _ := getChannelAffinityCache().Get("rejected:" + r.key); ok && blocked == id {
		return nil
	}
	ch := r.compatible(c, id)
	if ch == nil {
		return nil
	}
	if _, busy := claudeTransfers.LoadOrStore(r.key, r); busy {
		return nil
	}
	r.target, r.attempted = id, true
	RequestPolicy(c).AddEvent(PolicyEvent{ChannelID: id, Decision: PolicyDecision{Action: "migrate", Reason: reason, Source: "thinking_signature"}})
	return ch
}

func (r *claudeRouting) unavailable(c *gin.Context, until int) *ChannelSelectError {
	if until > 0 {
		c.Header("Retry-After", strconv.Itoa(max(1, until-int(time.Now().Unix()))))
		return &ChannelSelectError{StatusCode: 429, MessageID: i18n.MsgSignedSessionExhausted}
	}
	return &ChannelSelectError{StatusCode: http.StatusConflict, MessageID: i18n.MsgSignedSessionUnavailable}
}

func ClaudeTransferActive(c *gin.Context) bool {
	r := claudeRoute(c)
	return r != nil && (r.attempted || r.current != r.owner)
}

func ObserveClaudeTransformations(c *gin.Context, changes ojson.Result) {
	r := claudeRoute(c)
	if r == nil || !changes.IsArray() {
		return
	}
	r.observed = true
	for _, change := range changes.Array() {
		if change.Get("type").Str == "thinking_dropped" {
			r.dropped = true
			RequestPolicy(c).AddEvent(PolicyEvent{ChannelID: c.GetInt("channel_id"), Decision: PolicyDecision{Action: "observe", Reason: "thinking_dropped", Source: "upstream"}})
			return
		}
	}
}

// Do not repeatedly replay rejected history to the same backup.
func (r *claudeRouting) rejectTarget() {
	if id := r.edge(); id != 0 && (r.attempted || r.current == id) {
		cache := getChannelAffinityCache()
		_ = cache.SetWithTTL("rejected:"+r.key, id, time.Hour)
		_, _ = cache.DeleteMany([]string{"migrated:" + r.key})
	}
}

func (r *claudeRouting) record(c *gin.Context, id int) {
	if !RequestPolicy(c).Successful || c.Request.Context().Err() != nil {
		return
	}
	cache := getChannelAffinityCache()
	if r.attempted || r.current != r.owner {
		// Completion determines routing. Thinking diagnostics only describe
		// how the provider handled the history of this particular turn.
		if id != r.edge() {
			return
		}
		_ = cache.SetWithTTL("migrated:"+r.key, id, time.Hour)
	} else if id != r.owner {
		return
	}
	// Preserve the issuer separately, including when the target emits no new signature.
	_ = cache.SetWithTTL(r.key, r.owner, time.Hour)
}
