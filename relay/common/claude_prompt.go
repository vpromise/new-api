package common

import (
	"bytes"
	"encoding/json"
	"errors"
	"net/http"
	"strings"

	"github.com/QuantumNous/new-api/common"
	"github.com/QuantumNous/new-api/constant"
	"github.com/QuantumNous/new-api/i18n"
	"github.com/QuantumNous/new-api/relaykit/types"
	"github.com/gin-gonic/gin"
	"github.com/tidwall/gjson"
)

// CheckNativeClaudePrompt rejects a configured transform that changes caller
// instructions. Restoring the input could silently bypass a redaction policy.
func CheckNativeClaudePrompt(c *gin.Context, before, after []byte) *types.NewAPIError {
	if c.Request == nil || !common.IsClaudeMessagePath(c.Request.URL.Path) ||
		common.GetContextKeyInt(c, constant.ContextKeyChannelType) != constant.ChannelTypeAnthropic ||
		!common.ClaudeNativeAPICompatibility() || bytes.Equal(before, after) {
		return nil
	}
	original, updated := claudePromptFields(before), claudePromptFields(after)
	for field, values := range original {
		if len(values) != len(updated[field]) {
			return nativePromptConflict(c)
		}
		for index, member := range values {
			other := updated[field][index]
			if member == other {
				continue
			}
			var a, b bytes.Buffer
			if member.name != other.name || json.Compact(&a, []byte(member.raw)) != nil || json.Compact(&b, []byte(other.raw)) != nil || !bytes.Equal(a.Bytes(), b.Bytes()) {
				return nativePromptConflict(c)
			}
		}
	}
	return nil
}

type claudePromptMember struct{ name, raw string }

// Keep every occurrence: a decoder may select a different duplicate member.
func claudePromptFields(body []byte) (fields [2][]claudePromptMember) {
	gjson.ParseBytes(body).ForEach(func(key, value gjson.Result) bool {
		switch {
		case strings.EqualFold(key.Str, "system"):
			fields[0] = append(fields[0], claudePromptMember{key.Str, value.Raw})
		case strings.EqualFold(key.Str, "messages"):
			fields[1] = append(fields[1], claudePromptMember{key.Str, value.Raw})
		}
		return true
	})
	return fields
}

func nativePromptConflict(c *gin.Context) *types.NewAPIError {
	return types.NewErrorWithStatusCode(errors.New(i18n.T(c, i18n.MsgRelayNativePromptConflict)),
		types.ErrorCodeConvertRequestFailed, http.StatusInternalServerError, types.ErrOptionWithSkipRetry())
}
