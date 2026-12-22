package service

import (
	"context"
	"encoding/json"
	"errors"
	"fmt"
	"io"
	"math"
	"net/http"
	"strconv"
	"strings"

	"github.com/MoeForge/moego/ojson"
	"github.com/gin-gonic/gin"

	"github.com/QuantumNous/new-api/common"
	"github.com/QuantumNous/new-api/constant"
	taskdto "github.com/QuantumNous/new-api/dto"
	"github.com/QuantumNous/new-api/i18n"
	"github.com/QuantumNous/new-api/logger"
	"github.com/QuantumNous/new-api/relaykit/dto"
	"github.com/QuantumNous/new-api/relaykit/types"
)

func MidjourneyErrorWrapper(code int, desc string) *taskdto.MidjourneyResponse {
	return &taskdto.MidjourneyResponse{
		Code:        code,
		Description: common.PublicErrorText(desc),
	}
}

func MidjourneyErrorWithStatusCodeWrapper(code int, desc string, statusCode int) *taskdto.MidjourneyResponseWithStatusCode {
	return &taskdto.MidjourneyResponseWithStatusCode{
		StatusCode: statusCode,
		Response:   *MidjourneyErrorWrapper(code, desc),
	}
}

//// OpenAIErrorWrapper wraps an error into an OpenAIErrorWithStatusCode
//func OpenAIErrorWrapper(err error, code string, statusCode int) *dto.OpenAIErrorWithStatusCode {
//	text := err.Error()
//	lowerText := strings.ToLower(text)
//	if !strings.HasPrefix(lowerText, "get file base64 from url") && !strings.HasPrefix(lowerText, "mime type is not supported") {
//		if strings.Contains(lowerText, "post") || strings.Contains(lowerText, "dial") || strings.Contains(lowerText, "http") {
//			common.SysLog(fmt.Sprintf("error: %s", text))
//			text = "请求上游地址失败"
//		}
//	}
//	openAIError := dto.OpenAIError{
//		Message: text,
//		Type:    "new_api_error",
//		Code:    code,
//	}
//	return &dto.OpenAIErrorWithStatusCode{
//		Error:      openAIError,
//		StatusCode: statusCode,
//	}
//}
//
//func OpenAIErrorWrapperLocal(err error, code string, statusCode int) *dto.OpenAIErrorWithStatusCode {
//	openaiErr := OpenAIErrorWrapper(err, code, statusCode)
//	openaiErr.LocalError = true
//	return openaiErr
//}

func ClaudeErrorWrapper(err error, code string, statusCode int) *dto.ClaudeErrorWithStatusCode {
	text := common.PublicError(err).Error()
	lowerText := strings.ToLower(text)
	if !strings.HasPrefix(lowerText, "get file base64 from url") {
		if strings.Contains(lowerText, "post") || strings.Contains(lowerText, "dial") || strings.Contains(lowerText, "http") {
			common.SysLog(common.LogText("error: %s", text))
			text = "request to the upstream address failed"
		}
	}
	claudeError := types.ClaudeError{
		Message: text,
		Type:    "new_api_error",
	}
	return &dto.ClaudeErrorWithStatusCode{
		Error:      claudeError,
		StatusCode: statusCode,
	}
}

func ClaudeErrorWrapperLocal(err error, code string, statusCode int) *dto.ClaudeErrorWithStatusCode {
	claudeErr := ClaudeErrorWrapper(err, code, statusCode)
	claudeErr.LocalError = true
	return claudeErr
}

func RelayErrorHandler(ctx context.Context, resp *http.Response, showBodyWhenFail bool) *types.NewAPIError {
	return relayErrorHandler(ctx, resp, showBodyWhenFail, false)
}

func ClaudeRelayErrorHandler(ctx context.Context, resp *http.Response) *types.NewAPIError {
	return WithClaudeRetryAfter(relayErrorHandler(ctx, resp, false, true), resp)
}

// WithClaudeRetryAfter attaches a single HTTP delay or date to its own attempt.
func WithClaudeRetryAfter(err *types.NewAPIError, resp *http.Response) *types.NewAPIError {
	if resp.StatusCode != http.StatusTooManyRequests || err == nil {
		return err
	}
	values := resp.Header.Values("Retry-After")
	if len(values) != 1 {
		return err
	}
	value := strings.Trim(values[0], " \t")
	if value == "" {
		return err
	}
	if strings.Trim(value, "0123456789") == "" {
		err.RetryAfter = value
	} else if date, parseErr := http.ParseTime(value); parseErr == nil {
		err.RetryAfter = date.UTC().Format(http.TimeFormat)
	}
	return err
}

// ParseClaudeUpstreamError recognizes the native Anthropic error envelope.
func ParseClaudeUpstreamError(body []byte, status int, headers ...http.Header) *types.NewAPIError {
	var response struct {
		Type  string            `json:"type"`
		Error types.ClaudeError `json:"error"`
	}
	if err := common.Unmarshal(body, &response); err != nil || response.Type != "error" ||
		response.Error.Type == "" || response.Error.Type == "<nil>" || response.Error.Message == "" {
		return nil
	}
	apiErr := types.WithClaudeError(response.Error, status)
	upstream := &claudeUpstreamError{error: apiErr.Err, body: body}
	var headerID string
	if len(headers) > 0 {
		headerID = headers[0].Get("Request-Id")
	}
	bodyID := ojson.GetBytes(body, "request_id")
	if bodyID.Type == ojson.String && common.ValidClaudeRequestID(bodyID.Str) && (headerID == "" || headerID == bodyID.Str) {
		upstream.requestID = bodyID.Str
	} else if bodyID.Type == ojson.Null && common.ValidClaudeRequestID(headerID) {
		// Some providers identify a rejection only in its HTTP header.
		if withID, err := ojson.SetBytes(body, "request_id", headerID); err == nil {
			upstream.requestID = headerID
			upstream.body = withID
		}
	}
	apiErr.Err = upstream
	return apiErr
}

// ParseClaudeChannelError also protects internal consumers of errors, including
// retry diagnostics and persistent logs, before the response reaches a writer.
func ParseClaudeChannelError(ctx context.Context, body []byte, status int, header http.Header) *types.NewAPIError {
	apiErr := ParseClaudeUpstreamError(body, status, header)
	c, ok := ctx.(*gin.Context)
	if !ok || c == nil {
		return apiErr
	}
	key := common.GetContextKeyString(c, constant.ContextKeyChannelKey)
	addresses := common.UpstreamAddresses(c)
	if apiErr != nil {
		original := apiErr.RelayError.(types.ClaudeError)
		clean := original
		if key != "" {
			clean.Message = strings.ReplaceAll(clean.Message, key, "***")
		}
		clean.Message = common.MaskSensitiveInfo(common.PublicErrorText(clean.Message), addresses...)
		if (key != "" && strings.Contains(clean.Type, key)) || common.PublicErrorText(clean.Type) != clean.Type || common.MaskSensitiveInfo(clean.Type, addresses...) != clean.Type {
			clean.Type = common.ClaudeProtocolErrorType(status)
		}
		if clean != original || !safeClaudeUpstreamJSON(ojson.ParseBytes(body), addresses, key) {
			// Discard unsafe metadata, retaining only a verified transport ID.
			id := ClaudeUpstreamRequestID(apiErr)
			if id != "" && (key == "" || !strings.Contains(id, key)) {
				filtered, err := common.Marshal(gin.H{"type": "error", "error": clean, "request_id": id})
				if err == nil {
					return ParseClaudeUpstreamError(filtered, status)
				}
			}
			return types.WithClaudeError(clean, status)
		}
		return apiErr
	}
	// The generic fallback can log unrecognized bodies verbatim. Check both
	// their wire text and decoded JSON strings (including duplicate keys).
	raw := string(body)
	if (key != "" && strings.Contains(raw, key)) || common.PublicErrorText(raw) != raw || common.MaskSensitiveInfo(raw, addresses...) != raw ||
		(json.Valid(body) && !safeClaudeUpstreamJSON(ojson.ParseBytes(body), addresses, key)) {
		return types.WithClaudeError(types.ClaudeError{
			Type: common.ClaudeProtocolErrorType(status), Message: i18n.T(c, i18n.MsgRelayRedactedUpstreamStatus, map[string]any{"Status": status}),
		}, status)
	}
	return nil
}

type claudeUpstreamError struct {
	error
	body      []byte
	requestID string
}

// ClaudeUpstreamRequestID returns the envelope ID if it agrees with any upstream header.
func ClaudeUpstreamRequestID(apiErr *types.NewAPIError) string {
	var upstream *claudeUpstreamError
	if errors.As(apiErr, &upstream) {
		return upstream.requestID
	}
	return ""
}

// ClaudeUpstreamErrorBody returns the original envelope for a verified native
// error when its contents can be exposed under the existing redaction policy.
func ClaudeUpstreamErrorBody(apiErr *types.NewAPIError, upstreamURLs []string, channelKey string) []byte {
	var upstream *claudeUpstreamError
	if !errors.As(apiErr, &upstream) {
		return nil
	}
	if !safeClaudeUpstreamJSON(ojson.ParseBytes(upstream.body), upstreamURLs, channelKey) {
		return nil
	}
	return upstream.body
}

func safeClaudeUpstreamJSON(value ojson.Result, upstreamURLs []string, channelKey string) bool {
	if value.Type == ojson.String {
		text := value.String()
		return (channelKey == "" || !strings.Contains(text, channelKey)) &&
			common.PublicErrorText(text) == text && common.MaskSensitiveInfo(text, upstreamURLs...) == text
	}
	if !value.IsObject() && !value.IsArray() {
		return true
	}
	safe := true
	// Inspect the wire members individually, including duplicate JSON keys.
	value.ForEach(func(key, entry ojson.Result) bool {
		switch strings.ToLower(key.Str) {
		case "ip", "host", "hostname", "address", "port", "endpoint", "url":
			safe = false
			return false
		}
		safe = safeClaudeUpstreamJSON(key, upstreamURLs, channelKey) &&
			safeClaudeUpstreamJSON(entry, upstreamURLs, channelKey)
		return safe
	})
	return safe
}

func relayErrorHandler(ctx context.Context, resp *http.Response, showBodyWhenFail, nativeClaude bool) (newApiErr *types.NewAPIError) {
	newApiErr = types.InitOpenAIError(types.ErrorCodeBadResponseStatusCode, resp.StatusCode)

	responseBody, err := io.ReadAll(resp.Body)
	if err != nil {
		return
	}
	CloseResponseBodyGracefully(resp)
	if nativeClaude {
		if claudeError := ParseClaudeChannelError(ctx, responseBody, resp.StatusCode, resp.Header); claudeError != nil {
			return claudeError
		}
	}
	var errResponse dto.GeneralErrorResponse
	responseBodyText := string(responseBody)
	responseBodyPreview := common.LocalLogPreview(responseBodyText)
	buildErrWithBody := func(message string) error {
		if message == "" {
			return fmt.Errorf("bad response status code %d, body: %s", resp.StatusCode, responseBodyText)
		}
		return fmt.Errorf("bad response status code %d, message: %s, body: %s", resp.StatusCode, message, responseBodyText)
	}

	err = common.Unmarshal(responseBody, &errResponse)
	if err != nil {
		if showBodyWhenFail {
			newApiErr.Err = buildErrWithBody("")
		} else {
			logger.LogError(ctx, common.LogText("bad response status code %d, body: %s", resp.StatusCode, responseBodyPreview))
			newApiErr.Err = fmt.Errorf("bad response status code %d", resp.StatusCode)
		}
		return
	}

	if common.GetJsonType(errResponse.Error) == "object" {
		// General format error (OpenAI, Anthropic, Gemini, etc.)
		oaiError := errResponse.TryToOpenAIError()
		if oaiError != nil {
			newApiErr = types.WithOpenAIError(*oaiError, resp.StatusCode)
			if showBodyWhenFail {
				newApiErr.Err = buildErrWithBody(newApiErr.Error())
			}
			return
		}
	}
	message := errResponse.ToMessage()
	if message == "" {
		// The body parsed as JSON but carried no usable error message; log the
		// raw body so the upstream failure remains diagnosable.
		logger.LogError(ctx, common.LogText("bad response status code %d with empty error message, body: %s", resp.StatusCode, responseBodyPreview))
	}
	newApiErr = types.NewOpenAIError(errors.New(message), types.ErrorCodeBadResponseStatusCode, resp.StatusCode)
	if showBodyWhenFail {
		newApiErr.Err = buildErrWithBody(newApiErr.Error())
	}
	return
}

func ResetStatusCode(newApiErr *types.NewAPIError, statusCodeMappingStr string) {
	if newApiErr == nil {
		return
	}
	if statusCodeMappingStr == "" || statusCodeMappingStr == "{}" {
		return
	}
	statusCodeMapping := make(map[string]any)
	err := common.Unmarshal([]byte(statusCodeMappingStr), &statusCodeMapping)
	if err != nil {
		return
	}
	if newApiErr.StatusCode == http.StatusOK {
		return
	}
	codeStr := strconv.Itoa(newApiErr.StatusCode)
	if value, ok := statusCodeMapping[codeStr]; ok {
		intCode, ok := parseStatusCodeMappingValue(value)
		if !ok {
			return
		}
		newApiErr.StatusCode = intCode
	}
}

func parseStatusCodeMappingValue(value any) (int, bool) {
	switch v := value.(type) {
	case string:
		if v == "" {
			return 0, false
		}
		statusCode, err := strconv.Atoi(v)
		if err != nil {
			return 0, false
		}
		return statusCode, true
	case float64:
		if v != math.Trunc(v) {
			return 0, false
		}
		return int(v), true
	case int:
		return v, true
	case json.Number:
		statusCode, err := strconv.Atoi(v.String())
		if err != nil {
			return 0, false
		}
		return statusCode, true
	default:
		return 0, false
	}
}

func TaskErrorWrapperLocal(err error, code string, statusCode int) *taskdto.TaskError {
	openaiErr := TaskErrorWrapper(err, code, statusCode)
	openaiErr.LocalError = true
	return openaiErr
}

// TaskErrorWrapper masks the upstream addresses of the task channel in network
// errors; see common.MaskSensitiveInfo.
func TaskErrorWrapper(err error, code string, statusCode int, upstreamURLs ...string) *taskdto.TaskError {
	text := common.PublicError(err).Error()
	lowerText := strings.ToLower(err.Error())
	if strings.Contains(lowerText, "post") || strings.Contains(lowerText, "dial") || strings.Contains(lowerText, "http") {
		text = common.MaskSensitiveInfo(text, upstreamURLs...)
		common.SysLog(common.LogText("error: %s", text))
	}
	//避免暴露内部错误
	taskError := &taskdto.TaskError{
		Code:       code,
		Message:    text,
		StatusCode: statusCode,
		Error:      err,
	}

	return taskError
}

// TaskErrorFromAPIError 将 PreConsumeBilling 返回的 NewAPIError 转换为 TaskError。
func TaskErrorFromAPIError(apiErr *types.NewAPIError) *taskdto.TaskError {
	if apiErr == nil {
		return nil
	}
	return &taskdto.TaskError{
		Code:       string(apiErr.GetErrorCode()),
		Message:    common.PublicError(apiErr.Err).Error(),
		StatusCode: apiErr.StatusCode,
		Error:      apiErr.Err,
	}
}
