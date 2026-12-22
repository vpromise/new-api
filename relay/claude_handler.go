package relay

import (
	"errors"
	"fmt"
	"io"
	"net/http"
	"strings"

	"github.com/QuantumNous/new-api/common"
	"github.com/QuantumNous/new-api/constant"
	"github.com/QuantumNous/new-api/logger"
	"github.com/QuantumNous/new-api/relay/channel"
	"github.com/QuantumNous/new-api/relay/channel/claude"
	relaycommon "github.com/QuantumNous/new-api/relay/common"
	"github.com/QuantumNous/new-api/relay/helper"
	"github.com/QuantumNous/new-api/relay/requestplugin"
	"github.com/QuantumNous/new-api/relaykit/dto"
	"github.com/QuantumNous/new-api/relaykit/types"
	"github.com/QuantumNous/new-api/service"
	"github.com/QuantumNous/new-api/setting/model_setting"

	"github.com/MoeForge/moego/ojson"
	"github.com/gin-gonic/gin"
)

func ClaudeHelper(c *gin.Context, info *relaycommon.RelayInfo) (newAPIError *types.NewAPIError) {

	info.InitChannelMeta(c)

	claudeReq, ok := info.Request.(*dto.ClaudeRequest)

	if !ok {
		return types.NewErrorWithStatusCode(fmt.Errorf("invalid request type, expected *dto.ClaudeRequest, got %T", info.Request), types.ErrorCodeInvalidRequest, http.StatusBadRequest, types.ErrOptionWithSkipRetry())
	}

	request, err := common.DeepCopy(claudeReq)
	if err != nil {
		return types.NewError(fmt.Errorf("failed to copy request to ClaudeRequest: %w", err), types.ErrorCodeInvalidRequest, types.ErrOptionWithSkipRetry())
	}

	err = helper.ModelMappedHelper(c, info, request)
	if err != nil {
		return types.NewError(err, types.ErrorCodeChannelModelMappedError, types.ErrOptionWithSkipRetry())
	}
	restoreClaudeThinkingSuffix(c, info, request)
	if err := helper.ApplyReasoningModelSuffix(c, info, request); err != nil {
		return newConvertRequestFailedError(c, info, err)
	}

	adaptor := GetAdaptor(info.ApiType)
	if adaptor == nil {
		return types.NewError(fmt.Errorf("invalid api type: %d", info.ApiType), types.ErrorCodeInvalidApiType, types.ErrOptionWithSkipRetry())
	}
	adaptor.Init(info)

	if info.ChannelSetting.SystemPrompt != "" && !(info.ChannelType == constant.ChannelTypeAnthropic && common.ClaudeNativeAPICompatibility()) {
		if request.System == nil {
			request.SetStringSystem(info.ChannelSetting.SystemPrompt)
		} else if info.ChannelSetting.SystemPromptOverride {
			common.SetContextKey(c, constant.ContextKeySystemPromptOverride, true)
			if request.IsStringSystem() {
				existing := strings.TrimSpace(request.GetStringSystem())
				if existing == "" {
					request.SetStringSystem(info.ChannelSetting.SystemPrompt)
				} else {
					request.SetStringSystem(info.ChannelSetting.SystemPrompt + "\n" + existing)
				}
			} else {
				systemContents := request.ParseSystem()
				newSystem := dto.ClaudeMediaMessage{Type: dto.ContentTypeText}
				newSystem.SetText(info.ChannelSetting.SystemPrompt)
				if len(systemContents) == 0 {
					request.System = []dto.ClaudeMediaMessage{newSystem}
				} else {
					request.System = append([]dto.ClaudeMediaMessage{newSystem}, systemContents...)
				}
			}
		}
	}

	if !model_setting.GetGlobalSettings().PassThroughRequestEnabled &&
		!info.ChannelSetting.PassThroughBodyEnabled &&
		service.ShouldChatCompletionsUseResponsesGlobal(info.ChannelId, info.ChannelType, info.OriginModelName) {
		usage, newApiErr := textRequestViaResponses(c, info, adaptor, request)
		if newApiErr != nil {
			return newApiErr
		}

		service.PostTextConsumeQuota(c, info, usage, nil)
		return nil
	}

	var requestBody io.Reader
	if model_setting.GetGlobalSettings().PassThroughRequestEnabled || info.ChannelSetting.PassThroughBodyEnabled {
		storage, closerStorage, apiErr := claudeStoredRequest(c, info)
		if apiErr != nil {
			return apiErr
		}
		if closerStorage != nil {
			defer closerStorage.Close()
		}
		if newAPIError = requestplugin.PassThrough(c, info, storage); newAPIError != nil {
			return newAPIError
		}
		if info.ChannelType == constant.ChannelTypeAnthropic {
			service.ObserveClaudeStoredRequest(c, info, storage)
		}
		requestBody = common.NewReplayableBodyReader(storage)
	} else {
		convertedRequest, err := adaptor.ConvertClaudeRequest(c, info, request)
		if err != nil {
			return newConvertRequestFailedError(c, info, err)
		}
		relaycommon.AppendRequestConversionFromRequest(info, convertedRequest)
		jsonData, err := common.Marshal(convertedRequest)
		if err != nil {
			return types.NewError(err, types.ErrorCodeConvertRequestFailed, types.ErrOptionWithSkipRetry())
		}

		// remove disabled fields for Claude API
		jsonData, err = relaycommon.RemoveDisabledFields(jsonData, info.ChannelOtherSettings, info.ChannelSetting.PassThroughBodyEnabled)
		if err != nil {
			return types.NewError(err, types.ErrorCodeConvertRequestFailed, types.ErrOptionWithSkipRetry())
		}

		if jsonData, newAPIError = requestplugin.Outbound(c, info, jsonData); newAPIError != nil {
			return newAPIError
		}
		// apply param override
		if len(info.ParamOverride) > 0 {
			before := jsonData
			jsonData, err = relaycommon.ApplyParamOverrideWithRelayInfo(jsonData, info)
			if err != nil {
				return newAPIErrorFromParamOverride(err)
			}
			if newAPIError = relaycommon.CheckNativeClaudePrompt(c, before, jsonData); newAPIError != nil {
				return newAPIError
			}
		}
		if newAPIError = requestplugin.Egress(c, info, jsonData); newAPIError != nil {
			return newAPIError
		}

		if info.ChannelType == constant.ChannelTypeAnthropic {
			service.ObserveClaudeRequest(c, info, jsonData)
		}
		logger.LogDebug(c, "requestBody: %s", jsonData)
		body, closer, err := relaycommon.NewOutboundJSONBody(jsonData)
		if err != nil {
			return types.NewError(err, types.ErrorCodeConvertRequestFailed, types.ErrOptionWithSkipRetry())
		}
		defer closer.Close()
		jsonData = nil
		requestBody = body
	}

	statusCodeMappingStr := c.GetString("status_code_mapping")
	var httpResp *http.Response
	resp, err := adaptor.DoRequest(c, info, requestBody)
	if err != nil {
		return types.NewOpenAIError(err, types.ErrorCodeDoRequestFailed, http.StatusInternalServerError)
	}

	if resp != nil {
		httpResp = resp.(*http.Response)
		info.IsStream = info.IsStream || strings.HasPrefix(httpResp.Header.Get("Content-Type"), "text/event-stream")
		if httpResp.StatusCode != http.StatusOK {
			if info.ChannelType == constant.ChannelTypeAnthropic {
				service.ObserveClaudeAvailability(c, httpResp)
				newAPIError = service.ClaudeRelayErrorHandler(c, httpResp)
			} else {
				newAPIError = service.RelayErrorHandler(c.Request.Context(), httpResp, false)
			}
			// reset status code 重置状态码
			service.ResetStatusCode(newAPIError, statusCodeMappingStr)
			return newAPIError
		}
		if info.ChannelType == constant.ChannelTypeAnthropic && !c.Writer.Written() {
			if id := httpResp.Header.Get("Request-Id"); common.ValidClaudeRequestID(id) {
				c.Header("Request-Id", id)
			} else if info.IsStream {
				common.ClaudeProtocolRequestID(c)
			}
		}
	}

	usage, newAPIError := adaptor.DoResponse(c, httpResp, info)
	if newAPIError == nil {
		newAPIError = WaiveEmptyStreamFailure(c, info)
	}
	if newAPIError != nil {
		if partial, ok := usage.(*dto.Usage); ok && partial != nil && info.ChannelType == constant.ChannelTypeAnthropic && info.IsStream {
			service.PostTextConsumeQuota(c, info, partial, nil)
		}
		// reset status code 重置状态码
		service.ResetStatusCode(newAPIError, statusCodeMappingStr)
		return newAPIError
	}

	service.PostTextConsumeQuota(c, info, usage.(*dto.Usage), nil)
	return nil
}

// A channel mapping with an explicit effort takes precedence over the client.
// Unmapped pass-through requests still use their original bytes.
func restoreClaudeThinkingSuffix(c *gin.Context, info *relaycommon.RelayInfo, request *dto.ClaudeRequest) {
	suffix := common.GetContextKeyString(c, constant.ContextKeyClaudeThinkingSuffix)
	if suffix == "" || info.ChannelType != constant.ChannelTypeAnthropic || strings.ContainsAny(info.UpstreamModelName, "()@") {
		return
	}
	info.UpstreamModelName += suffix
	if request != nil {
		request.SetModelName(info.UpstreamModelName)
	}
}

// Both native endpoints must send the same resolved model. Keep the caller's
// body replayable across channel attempts, and leave all other fields on wire.
func claudeStoredRequest(c *gin.Context, info *relaycommon.RelayInfo) (common.BodyStorage, io.Closer, *types.NewAPIError) {
	storage, err := common.GetBodyStorage(c)
	if err != nil {
		return nil, nil, types.NewErrorWithStatusCode(err, types.ErrorCodeReadRequestBodyFailed, http.StatusBadRequest, types.ErrOptionWithSkipRetry())
	}
	if !info.IsModelMapped || info.ChannelType != constant.ChannelTypeAnthropic {
		return storage, nil, nil
	}
	raw, err := storage.Bytes()
	if err != nil {
		return nil, nil, types.NewError(err, types.ErrorCodeReadRequestBodyFailed)
	}
	mapped, err := ojson.SetBytes(raw, "model", info.UpstreamModelName)
	if err != nil {
		return nil, nil, types.NewError(err, types.ErrorCodeChannelModelMappedError)
	}
	owned, err := common.CreateBodyStorage(mapped)
	if err != nil {
		return nil, nil, types.NewError(err, types.ErrorCodeConvertRequestFailed)
	}
	return owned, owned, nil
}

// CountClaudeTokens uses the native counting endpoint without generation or quota settlement.
func CountClaudeTokens(c *gin.Context, info *relaycommon.RelayInfo) (int64, *types.NewAPIError) {
	info.InitChannelMeta(c)
	info.IsStream = false
	finishReply := requestplugin.Reply(c, types.RelayFormatClaude, info)
	defer finishReply()
	if info.ChannelType != constant.ChannelTypeAnthropic || info.ApiKey == "" {
		return 0, types.NewErrorWithStatusCode(errors.New("no native Anthropic channel with an available key"), types.ErrorCodeGetChannelFailed, http.StatusServiceUnavailable)
	}
	if err := helper.ModelMappedHelper(c, info, nil); err != nil {
		return 0, types.NewError(err, types.ErrorCodeChannelModelMappedError)
	}
	restoreClaudeThinkingSuffix(c, info, nil)

	// The request hook may reject a count. Its generation-effort setting is
	// only applied by inference adapters.
	if _, apiErr := requestplugin.Request(c, info, ""); apiErr != nil {
		return 0, apiErr
	}
	storage, closerStorage, storageErr := claudeStoredRequest(c, info)
	if storageErr != nil {
		return 0, storageErr
	}
	if closerStorage != nil {
		defer closerStorage.Close()
	}
	passThrough := model_setting.GetGlobalSettings().PassThroughRequestEnabled || info.ChannelSetting.PassThroughBodyEnabled
	body, closer, apiErr := requestplugin.StoredJSON(c, info, storage, passThrough)
	if apiErr != nil {
		return 0, apiErr
	}
	if closer != nil {
		defer closer.Close()
	}

	resp, err := channel.DoApiRequest(&claude.Adaptor{}, c, info, body)
	if err != nil {
		return 0, types.NewError(err, types.ErrorCodeDoRequestFailed, types.ErrOptionWithStatusCode(http.StatusBadGateway))
	}
	defer service.CloseResponseBodyGracefully(resp)

	const maxResponseBytes = 64 << 10
	raw, err := io.ReadAll(io.LimitReader(resp.Body, maxResponseBytes+1))
	if resp.StatusCode != http.StatusOK {
		if err == nil && len(raw) <= maxResponseBytes {
			if apiErr := service.ParseClaudeChannelError(c, raw, resp.StatusCode, resp.Header); apiErr != nil {
				return 0, service.WithClaudeRetryAfter(apiErr, resp)
			}
		}
		return 0, service.WithClaudeRetryAfter(types.WithClaudeError(types.ClaudeError{
			Type:    "api_error",
			Message: fmt.Sprintf("upstream token count returned HTTP %d", resp.StatusCode),
		}, resp.StatusCode), resp)
	}
	var result struct {
		InputTokens *int64            `json:"input_tokens"`
		Error       types.ClaudeError `json:"error"`
	}
	if err == nil && len(raw) > maxResponseBytes {
		err = errors.New("token count response is too large")
	}
	if err == nil {
		err = common.Unmarshal(raw, &result)
	}
	if err != nil || result.InputTokens == nil || *result.InputTokens < 0 || result.Error.Type != "" {
		return 0, types.NewErrorWithStatusCode(errors.New("invalid upstream token count response"), types.ErrorCodeBadResponseBody, http.StatusBadGateway)
	}
	if id := resp.Header.Get("Request-Id"); common.ValidClaudeRequestID(id) {
		c.Header("Request-Id", id)
	}
	return *result.InputTokens, nil
}
