package claude

import (
	"math"

	"github.com/MoeForge/moego/ojson"
	"github.com/QuantumNous/new-api/constant"
	relaycommon "github.com/QuantumNous/new-api/relay/common"
	"github.com/QuantumNous/new-api/relaykit/dto"
)

func mergeClaudeStreamCounters(info *relaycommon.RelayInfo, event *dto.ClaudeResponse, data string, previous *dto.Usage) ojson.Result {
	if info.GetChannelType() != constant.ChannelTypeAnthropic {
		return ojson.Result{}
	}
	switch event.Type {
	case "message_start":
		if msg := event.Message; msg != nil && msg.Usage != nil {
			raw := ojson.Get(data, "message.usage")
			mergeClaudeCounters(msg.Usage, raw, nil)
			return raw
		}
	case "message_delta":
		if u := event.Usage; u != nil {
			raw := ojson.Get(data, "usage")
			mergeClaudeCounters(u, raw, previous)
			// Seed the positive-only formatter for every downstream format,
			// including explicit zeroes in the corrected snapshot.
			if previous != nil {
				previous.PromptTokens, previous.CompletionTokens = u.InputTokens, u.OutputTokens
				applyClaudeCacheUsage(previous, u)
			}
			return raw
		}
	}
	return ojson.Result{}
}

// Claude sends cumulative usage. The decoded integers alone cannot distinguish
// omitted or null fields from corrections to zero. Keep the wire payload and
// provider billing snapshot intact, and merge only the accounting counters.
func mergeClaudeCounters(u *dto.ClaudeUsage, raw ojson.Result, previous *dto.Usage) {
	if previous == nil {
		previous = &dto.Usage{}
	}
	old := [4]int{
		previous.PromptTokens, previous.CompletionTokens,
		previous.PromptTokensDetails.CachedTokens, previous.PromptTokensDetails.CachedCreationTokens,
	}
	writes, short, long := mergeClaudeWrites(u, raw, previous)
	next := [4]int{u.InputTokens, u.OutputTokens, u.CacheReadInputTokens, writes}
	for i, key := range [...]string{"input_tokens", "output_tokens", "cache_read_input_tokens"} {
		if raw.Get(key).Type != ojson.Number || next[i] < 0 {
			next[i] = old[i]
		}
	}

	// An empty prompt on the delta is a placeholder. Do not discard measured
	// input in favor of a local estimate. A cache-only prompt really has zero
	// uncached input and must still replace a nonzero initial sample.
	if next[0] == 0 && next[2] == 0 && next[3] == 0 {
		next[0] = old[0]
	}

	// Reserve the smaller values first so simultaneous read/write corrections
	// fit regardless of their order. Ignore only increases that overflow.
	remaining := math.MaxInt
	for i, value := range next {
		remaining -= min(old[i], value)
	}
	for i, value := range next {
		if increase := value - old[i]; increase > remaining {
			next[i] = old[i]
		} else if increase > 0 {
			remaining -= increase
		}
	}
	if next[3] != writes {
		short, long = previous.ClaudeCacheCreation5mTokens, previous.ClaudeCacheCreation1hTokens
	}
	u.InputTokens, u.OutputTokens = next[0], next[1]
	u.CacheReadInputTokens, u.CacheCreationInputTokens = next[2], next[3]
	u.ClaudeCacheCreation5mTokens, u.ClaudeCacheCreation1hTokens = 0, 0
	u.CacheCreation = nil
	if short > 0 || long > 0 {
		u.CacheCreation = &dto.ClaudeCacheCreationUsage{Ephemeral5mInputTokens: short, Ephemeral1hInputTokens: long}
	}
}

func mergeClaudeWrites(u *dto.ClaudeUsage, raw ojson.Result, previous *dto.Usage) (int, int, int) {
	total := previous.PromptTokensDetails.CachedCreationTokens
	short, long := previous.ClaudeCacheCreation5mTokens, previous.ClaudeCacheCreation1hTokens
	hasTotal := raw.Get("cache_creation_input_tokens").Type == ojson.Number
	if hasTotal {
		if u.CacheCreationInputTokens < 0 {
			return total, short, long
		}
		if total != u.CacheCreationInputTokens {
			total, short, long = u.CacheCreationInputTokens, 0, 0
		}
	}

	// A supplied split replaces both lifetimes. Missing lifetimes are unknown
	// when the total changes. Pricing, not the snapshot, assigns a default TTL.
	split := raw.Get("cache_creation")
	hasSplit := split.Get("ephemeral_5m_input_tokens").Type == ojson.Number || split.Get("ephemeral_1h_input_tokens").Type == ojson.Number
	if u.CacheCreation == nil {
		hasSplit = raw.Get("claude_cache_creation_5_m_tokens").Type == ojson.Number || raw.Get("claude_cache_creation_1_h_tokens").Type == ojson.Number
	}
	if hasSplit {
		s, l := u.GetCacheCreation5mTokens(), u.GetCacheCreation1hTokens()
		if s >= 0 && l >= 0 && s <= math.MaxInt-l {
			if !hasTotal {
				total = s + l
			}
			if s+l <= total {
				return total, s, l
			}
		}
	}
	return total, short, long
}
