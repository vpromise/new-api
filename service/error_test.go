package service

import (
	"bytes"
	"context"
	"fmt"
	"io"
	"net/http"
	"net/http/httptest"
	"strings"
	"testing"

	"github.com/QuantumNous/new-api/common"
	"github.com/QuantumNous/new-api/constant"
	"github.com/QuantumNous/new-api/relaykit/types"
	"github.com/gin-gonic/gin"
	"github.com/stretchr/testify/require"
)

func TestResetStatusCode(t *testing.T) {
	t.Parallel()

	testCases := []struct {
		name             string
		statusCode       int
		statusCodeConfig string
		expectedCode     int
	}{
		{
			name:             "map string value",
			statusCode:       429,
			statusCodeConfig: `{"429":"503"}`,
			expectedCode:     503,
		},
		{
			name:             "map int value",
			statusCode:       429,
			statusCodeConfig: `{"429":503}`,
			expectedCode:     503,
		},
		{
			name:             "skip invalid string value",
			statusCode:       429,
			statusCodeConfig: `{"429":"bad-code"}`,
			expectedCode:     429,
		},
		{
			name:             "skip status code 200",
			statusCode:       200,
			statusCodeConfig: `{"200":503}`,
			expectedCode:     200,
		},
	}

	for _, tc := range testCases {
		t.Run(tc.name, func(t *testing.T) {
			t.Parallel()

			newAPIError := &types.NewAPIError{
				StatusCode: tc.statusCode,
			}
			ResetStatusCode(newAPIError, tc.statusCodeConfig)
			require.Equal(t, tc.expectedCode, newAPIError.StatusCode)
		})
	}
}

func TestRelayErrorHandlerTruncatesInvalidJSONBodyInLog(t *testing.T) {
	withDebugEnabled(t, false)

	body := strings.Repeat("b", common.LocalLogContentLimit+256)
	var logBuffer bytes.Buffer

	common.LogWriterMu.Lock()
	oldWriter := gin.DefaultErrorWriter
	gin.DefaultErrorWriter = &logBuffer
	common.LogWriterMu.Unlock()
	t.Cleanup(func() {
		common.LogWriterMu.Lock()
		gin.DefaultErrorWriter = oldWriter
		common.LogWriterMu.Unlock()
	})

	resp := &http.Response{
		StatusCode: http.StatusInternalServerError,
		Body:       io.NopCloser(strings.NewReader(body)),
	}

	newAPIError := RelayErrorHandler(context.Background(), resp, false)

	require.NotNil(t, newAPIError)
	require.Equal(t, "bad response status code 500", newAPIError.Error())
	require.Contains(t, logBuffer.String(), "[truncated")
	require.Contains(t, logBuffer.String(), fmt.Sprintf("original_length=%d", len(body)))
	require.NotContains(t, logBuffer.String(), strings.Repeat("b", common.LocalLogContentLimit+1))
}

func TestRelayErrorHandlerKeepsStructuredErrorMessage(t *testing.T) {
	message := strings.Repeat("c", common.LocalLogContentLimit+256)
	body := `{"message":"` + message + `"}`
	resp := &http.Response{
		StatusCode: http.StatusInternalServerError,
		Body:       io.NopCloser(strings.NewReader(body)),
	}

	newAPIError := RelayErrorHandler(context.Background(), resp, false)

	require.NotNil(t, newAPIError)
	require.Equal(t, message, newAPIError.Error())
}

func TestRelayErrorHandlerKeepsOpenAIErrorMessage(t *testing.T) {
	message := strings.Repeat("d", common.LocalLogContentLimit+256)
	body := `{"error":{"message":"` + message + `","type":"server_error","code":"server_error"}}`
	resp := &http.Response{
		StatusCode: http.StatusInternalServerError,
		Body:       io.NopCloser(strings.NewReader(body)),
	}

	newAPIError := RelayErrorHandler(context.Background(), resp, false)

	require.NotNil(t, newAPIError)
	require.Equal(t, message, newAPIError.Error())
}

func TestRelayErrorHandlerKeepsInvalidJSONBodyInDebugLog(t *testing.T) {
	withDebugEnabled(t, true)

	body := strings.Repeat("e", common.LocalLogContentLimit+256)
	var logBuffer bytes.Buffer

	common.LogWriterMu.Lock()
	oldWriter := gin.DefaultErrorWriter
	gin.DefaultErrorWriter = &logBuffer
	common.LogWriterMu.Unlock()
	t.Cleanup(func() {
		common.LogWriterMu.Lock()
		gin.DefaultErrorWriter = oldWriter
		common.LogWriterMu.Unlock()
	})

	resp := &http.Response{
		StatusCode: http.StatusInternalServerError,
		Body:       io.NopCloser(strings.NewReader(body)),
	}

	newAPIError := RelayErrorHandler(context.Background(), resp, false)

	require.NotNil(t, newAPIError)
	require.NotContains(t, logBuffer.String(), "[truncated")
	require.Contains(t, logBuffer.String(), body)
}

func withDebugEnabled(t *testing.T, enabled bool) {
	t.Helper()

	oldDebug := common.DebugEnabled
	common.DebugEnabled = enabled
	t.Cleanup(func() {
		common.DebugEnabled = oldDebug
	})
}

func TestClaudeChannelErrorRedactsInternalDiagnostics(t *testing.T) {
	const key = "fixture-bare-credential"
	const address = "http://fixture-upstream.invalid"
	for _, test := range []struct{ name, body string }{
		{"message", `{"type":"error","error":{"type":"invalid_request_error","message":"echo fixture-bare-\u0063redential from http://fixture-upstream.invalid"}}`},
		{"type", `{"type":"error","error":{"type":"bad-fixture-bare-credential","message":"failed"}}`},
		{"foreign envelope", `{"error":{"message":"echo fixture-bare-\u0063redential"}}`},
		{"plain text", "failed: " + key + " at " + address},
	} {
		t.Run(test.name, func(t *testing.T) {
			c, _ := gin.CreateTestContext(httptest.NewRecorder())
			c.Request = httptest.NewRequest(http.MethodPost, "/v1/messages", nil)
			common.SetContextKey(c, constant.ContextKeyChannelKey, key)
			common.SetContextKey(c, constant.ContextKeyChannelBaseUrl, address)
			apiErr := ClaudeRelayErrorHandler(c, &http.Response{
				StatusCode: http.StatusBadRequest, Body: io.NopCloser(strings.NewReader(test.body)),
			})
			require.Equal(t, http.StatusBadRequest, apiErr.StatusCode)
			require.Nil(t, ClaudeUpstreamErrorBody(apiErr, []string{address}, key))
			for _, diagnostic := range []string{apiErr.Error(), string(apiErr.GetErrorCode()), apiErr.MaskSensitiveErrorWithStatusCode(), fmt.Sprint(apiErr.RelayError)} {
				require.NotContains(t, diagnostic, key)
				require.NotContains(t, diagnostic, "fixture-upstream.invalid")
			}
		})
	}
}

func TestClaudeUpstreamErrorWithHeaderOnlyRequestID(t *testing.T) {
	for _, idField := range []string{"", `"request_id":null,`} {
		body := []byte(`{` + idField + `"type":"error","error":{"type":"invalid_request_error","message":"fixture","error_type":"detail"},"metadata":{"field":"cache_control"}}`)
		headers := http.Header{"Request-Id": {"req_transport"}}
		rejection := ParseClaudeUpstreamError(body, 400, headers)
		require.Equal(t, "req_transport", ClaudeUpstreamRequestID(rejection))
		require.JSONEq(t, `{"request_id":"req_transport","type":"error","error":{"type":"invalid_request_error","message":"fixture","error_type":"detail"},"metadata":{"field":"cache_control"}}`, string(ClaudeUpstreamErrorBody(rejection, nil, "")))
	}
}

func TestClaudeNativeErrorFiltersNetworkDetails(t *testing.T) {
	c, _ := gin.CreateTestContext(httptest.NewRecorder())
	c.Request = httptest.NewRequest(http.MethodPost, "/v1/messages", nil)
	for _, body := range []string{
		`{"type":"error","request_id":"req_transport","error":{"type":"api_error","message":"lookup backend.invalid: no such host"}}`,
		`{"type":"error","request_id":"req_transport","error":{"type":"api_error","message":"failed","metadata":{"host":"backend.invalid","port":443}}}`,
	} {
		apiErr := ParseClaudeChannelError(c, []byte(body), http.StatusBadGateway, nil)
		require.NotNil(t, apiErr)
		require.Equal(t, http.StatusBadGateway, apiErr.StatusCode)
		require.Equal(t, "req_transport", ClaudeUpstreamRequestID(apiErr))
		require.NotContains(t, apiErr.Error(), "backend.invalid")
		require.NotContains(t, apiErr.ToClaudeError().Message, "backend.invalid")
		require.NotContains(t, string(ClaudeUpstreamErrorBody(apiErr, nil, "")), "backend.invalid")
	}
}
