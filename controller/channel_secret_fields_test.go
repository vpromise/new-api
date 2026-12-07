package controller

import (
	"encoding/json"
	"net/http"
	"net/http/httptest"
	"strconv"
	"strings"
	"testing"

	"github.com/QuantumNous/new-api/common"
	"github.com/QuantumNous/new-api/model"
	"github.com/gin-gonic/gin"
	"github.com/stretchr/testify/require"
)

func TestChannelSecretFieldsReadsAndRoundTrip(t *testing.T) {
	db := setupModelListControllerTestDB(t)
	row := model.Channel{
		Name: "read-view", Key: "fixture-primary-secret", Group: "default", Models: "m", Tag: common.GetPointer("read-view"),
		BaseURL:        common.GetPointer("https://example.test/?key=fixture-base-secret"),
		Setting:        common.GetPointer(`{ "proxy": "http://user:fixture-proxy-secret@proxy.example", "force_format": true }`),
		OtherSettings:  `{ "plugin_config": {"value":"fixture-plugin-secret"}, "advanced_custom": { "advanced_routes": [{"Upstream_Path":"/models?key=fixture-query-secret","auth":{"name":"X-Example","value":"fixture-auth-secret"}}] } }`,
		HeaderOverride: common.GetPointer(`{ "X-Custom": "fixture-header-secret" }`),
		ParamOverride:  common.GetPointer(`{ "nested": {"example": "fixture-param-secret"} }`),
	}
	require.NoError(t, db.Create(&row).Error)
	engine := gin.New()
	engine.GET("/channels", GetAllChannels)
	engine.GET("/channels/search", SearchChannels)
	engine.GET("/channels/:id", GetChannel)
	for _, path := range []string{"/channels", "/channels?tag_mode=true", "/channels/search?keyword=read-view", "/channels/search?keyword=read-view&tag_mode=true", "/channels/" + strconv.Itoa(row.Id)} {
		t.Run(path, func(t *testing.T) {
			r := httptest.NewRecorder()
			engine.ServeHTTP(r, httptest.NewRequest(http.MethodGet, path, nil))
			require.Equal(t, 200, r.Code)
			require.Contains(t, r.Body.String(), "read-view")
			require.NotContains(t, r.Body.String(), "fixture-")
			require.Contains(t, r.Body.String(), storedChannelValueSuffix)
		})
	}
	view := row
	clearChannelInfo(&view)
	require.NoError(t, restoreChannelSecrets(&view, &row))
	require.Equal(t, *row.BaseURL, *view.BaseURL)
	require.Equal(t, *row.Setting, *view.Setting)
	require.Equal(t, row.OtherSettings, view.OtherSettings)
	require.Equal(t, *row.HeaderOverride, *view.HeaderOverride)
	require.Equal(t, *row.ParamOverride, *view.ParamOverride)
	require.False(t, channelHasSensitiveChanges(&PatchChannel{Channel: view}, &row, map[string]any{"settings": true, "setting": true, "header_override": true, "param_override": true, "base_url": true}))
}

func TestChannelSecretFieldsReplacementAndScope(t *testing.T) {
	stored := model.Channel{Id: 7, Setting: common.GetPointer(`{"proxy":"http://user:first@example.test","force_format":true}`), HeaderOverride: common.GetPointer(`{"X-Custom":"prior"}`)}
	view := stored
	clearChannelInfo(&view)
	var config map[string]any
	require.NoError(t, json.Unmarshal([]byte(*view.Setting), &config))
	config["force_format"] = false
	raw, err := json.Marshal(config)
	require.NoError(t, err)
	view.Setting = common.GetPointer(string(raw))
	view.HeaderOverride = common.GetPointer(`{"X-Custom":"replacement"}`)
	require.NoError(t, restoreChannelSecrets(&view, &stored))
	require.JSONEq(t, `{"proxy":"http://user:first@example.test","force_format":false}`, *view.Setting)
	require.Equal(t, `{"X-Custom":"replacement"}`, *view.HeaderOverride)
	view = stored
	clearChannelInfo(&view)
	wrong := stored
	wrong.Id++
	require.Error(t, restoreChannelSecrets(&view, &wrong))
	view = stored
	clearChannelInfo(&view)
	wrong = stored
	wrong.Setting = common.GetPointer(strings.ReplaceAll(*stored.Setting, "first", "rotated"))
	require.Error(t, restoreChannelSecrets(&view, &wrong))
	require.NoError(t, restoreChannelSecrets(&model.Channel{}, &stored))
	require.NoError(t, restoreChannelSecrets(&model.Channel{Setting: common.GetPointer(`{"proxy":""}`), HeaderOverride: common.GetPointer("")}, &stored))
	legacy := model.Channel{Id: 7, Setting: common.GetPointer("malformed fixture-secret"), OtherSettings: "invalid fixture-secret"}
	clearChannelInfo(&legacy)
	require.NotContains(t, *legacy.Setting, "fixture")
	require.NotContains(t, legacy.OtherSettings, "fixture")
}

func TestChannelSecretFieldsAmbiguousDocuments(t *testing.T) {
	for _, raw := range []string{
		`{"proxy":"https://secret@example.test","proxy":""}`,
		`{"advanced_custom":{"advanced_routes":[{"auth":{"value":"secret","value":""}}]}}`,
		`{"X-Example":"secret","X-Example":"{api_key}"}`,
	} {
		stored := model.Channel{Id: 4, Setting: &raw, OtherSettings: raw, HeaderOverride: &raw}
		view := stored
		clearChannelInfo(&view)
		for _, field := range []string{*view.Setting, view.OtherSettings, *view.HeaderOverride} {
			require.NotContains(t, field, "secret")
			require.Contains(t, field, storedChannelValueSuffix)
		}
		require.NoError(t, restoreChannelSecrets(&view, &stored))
		require.Equal(t, raw, *view.Setting)
		require.Equal(t, raw, view.OtherSettings)
		require.Equal(t, raw, *view.HeaderOverride)
	}
}

func TestChannelSecretFieldsAdvancedPreview(t *testing.T) {
	db := setupModelListControllerTestDB(t)
	channel := newAdvancedCustomModelListChannel("https://example.test", "fixture-primary", "/v1/models?connection=fixture-route", nil)
	channel.HeaderOverride = common.GetPointer(`{"X-Service":"fixture-value"}`)
	channel.Setting = common.GetPointer(`{"proxy":"http://u:fixture-password@proxy.example"}`)
	require.NoError(t, db.Create(channel).Error)
	view := *channel
	clearChannelInfo(&view)
	v := view.GetOtherSettings().AdvancedCustom
	vjson, err := json.Marshal(v)
	require.NoError(t, err)
	request := fetchModelsRequest{ChannelID: channel.Id, Type: channel.Type, BaseURL: view.BaseURL, Proxy: common.GetPointer(view.GetSetting().Proxy), HeaderOverride: view.HeaderOverride, AdvancedCustom: common.GetPointer(string(vjson))}
	result, err := buildAdvancedCustomModelPreviewChannel(request)
	require.NoError(t, err)
	require.Equal(t, channel.GetSetting().Proxy, result.GetSetting().Proxy)
	require.Equal(t, *channel.HeaderOverride, *result.HeaderOverride)
	require.Equal(t, channel.GetOtherSettings().AdvancedCustom, result.GetOtherSettings().AdvancedCustom)
	request.ChannelID = 0
	_, err = buildAdvancedCustomModelPreviewChannel(request)
	require.Error(t, err)
}

func TestChannelSecretFieldsSnapshotProtectsConcurrentRotation(t *testing.T) {
	db := setupModelListControllerTestDB(t)
	old := model.Channel{Id: 8, Name: "original", Key: "initial", Group: "default", Models: "m", HeaderOverride: common.GetPointer(`{"Auth":"previous"}`)}
	require.NoError(t, db.Create(&old).Error)
	edit := old
	clearChannelInfo(&edit)
	require.NoError(t, restoreChannelSecrets(&edit, &old))
	edit.Name = "new name"
	rotated := `{"Auth":"fresh"}`
	require.NoError(t, db.Model(&old).UpdateColumn("header_override", rotated).Error)
	// Use the original inspected snapshot: GORM may update the receiver.
	old.HeaderOverride = common.GetPointer(`{"Auth":"previous"}`)
	err := edit.UpdateFromSnapshot(&old, func(string) (string, error) { return "new key", nil })
	require.Error(t, err)
	var current model.Channel
	require.NoError(t, db.First(&current, old.Id).Error)
	require.Equal(t, "initial", current.Key)
	require.Equal(t, "original", current.Name)
	require.Equal(t, rotated, *current.HeaderOverride)
	next := current
	next.Name = "new name"
	require.NoError(t, next.UpdateFromSnapshot(&current, func(string) (string, error) { return "new key", nil }))
	require.Equal(t, "new key", next.Key)
	require.Equal(t, rotated, *next.HeaderOverride)
}

func TestChannelHeaderPassthroughSwitchRoundTrip(t *testing.T) {
	const refs = `{"X-App":"{client_header:X-App}"}`
	const enabled = `{"*":true,"X-App":"{client_header:X-App}"}`
	for _, tc := range []struct{ name, stored, saved string }{
		{"disable", enabled, refs},
		{"enable", refs, enabled},
	} {
		t.Run(tc.name, func(t *testing.T) {
			stored := model.Channel{Id: 7, HeaderOverride: common.GetPointer(tc.stored)}
			view := stored
			clearChannelInfo(&view)
			require.JSONEq(t, tc.stored, *view.HeaderOverride)
			view.HeaderOverride = common.GetPointer(tc.saved)
			require.NoError(t, restoreChannelSecrets(&view, &stored))
			clearChannelInfo(&view)
			require.JSONEq(t, tc.saved, *view.HeaderOverride)
		})
	}
}

func TestChannelWildcardDoesNotExposePrivateHeaderOverrides(t *testing.T) {
	raw := `{"*":true,"X-Custom":"private-fixture"}`
	stored := model.Channel{Id: 7, HeaderOverride: &raw}
	view := stored
	clearChannelInfo(&view)
	require.NotContains(t, *view.HeaderOverride, "private-fixture")
	require.NoError(t, restoreChannelSecrets(&view, &stored))
	require.Equal(t, raw, *view.HeaderOverride)
}
