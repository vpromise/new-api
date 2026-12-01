package common

import (
	"encoding/base32"
	"net/http"
	"regexp"
	"strings"

	"github.com/gin-gonic/gin"
	"github.com/google/uuid"
)

func ClaudeNativeAPICompatibility() bool {
	return GetEnvOrDefaultBool("CLAUDE_NATIVE_API_COMPATIBILITY", false)
}

func IsClaudeMessagePath(path string) bool {
	return path == "/v1/messages" || path == "/v1/messages/count_tokens"
}

// IsClaudeModelsRequest disambiguates the shared Anthropic/OpenAI model endpoint.
func IsClaudeModelsRequest(c *gin.Context) bool {
	path := c.Request.URL.Path
	if path != "/v1/models" && !strings.HasPrefix(path, "/v1/models/") {
		return false
	}
	if c.GetHeader("x-goog-api-key") != "" || c.Query("key") != "" {
		return false
	}
	return c.GetHeader("anthropic-version") != "" || c.GetHeader("x-api-key") != ""
}

var claudeRequestIDPattern = regexp.MustCompile(`^req_[A-Za-z0-9_-]{1,96}$`)

func ValidClaudeRequestID(id string) bool { return claudeRequestIDPattern.MatchString(id) }

func ClaudeProtocolRequestID(c *gin.Context) string {
	if id := c.Writer.Header().Get("Request-Id"); id != "" {
		return id
	}
	value := uuid.New()
	id := "req_" + strings.ToLower(base32.StdEncoding.WithPadding(base32.NoPadding).EncodeToString(value[:]))
	c.Header("Request-Id", id)
	return id
}

func ClaudeProtocolErrorType(status int) string {
	switch status {
	case http.StatusUnauthorized:
		return "authentication_error"
	case http.StatusPaymentRequired:
		return "billing_error"
	case http.StatusForbidden:
		return "permission_error"
	case http.StatusNotFound:
		return "not_found_error"
	case http.StatusConflict:
		return "conflict_error"
	case http.StatusRequestEntityTooLarge:
		return "request_too_large"
	case http.StatusTooManyRequests:
		return "rate_limit_error"
	case http.StatusGatewayTimeout:
		return "timeout_error"
	case 529:
		return "overloaded_error"
	default:
		if status >= 500 {
			return "api_error"
		}
		return "invalid_request_error"
	}
}

func WriteClaudeProtocolError(c *gin.Context, status int, message string) {
	c.JSON(status, gin.H{
		"type": "error", "request_id": ClaudeProtocolRequestID(c),
		"error": gin.H{"type": ClaudeProtocolErrorType(status), "message": message},
	})
}
