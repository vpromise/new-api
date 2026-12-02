package controller

import (
	"encoding/json"
	"errors"
	"net/http"
	"net/url"
	"slices"
	"sort"
	"strconv"
	"strings"
	"time"

	"github.com/QuantumNous/new-api/common"
	"github.com/QuantumNous/new-api/constant"
	"github.com/QuantumNous/new-api/middleware"
	"github.com/QuantumNous/new-api/model"
	"github.com/QuantumNous/new-api/relay/helper"
	"github.com/QuantumNous/new-api/relaykit/dto"
	"github.com/QuantumNous/new-api/setting/operation_setting"
	"github.com/gin-gonic/gin"
	"gorm.io/gorm/clause"
)

type claudeModelRecord struct {
	ID          string          `json:"id"`
	CanonicalID string          `json:"canonical_id"`
	CreatedAt   string          `json:"created_at"`
	Lifecycle   string          `json:"lifecycle"`
	Wire        json.RawMessage `json:"-"`
	official    bool
}

func syncClaudeChannelCatalog(channel *model.Channel, settings *dto.ChannelOtherSettings) ([]string, error) {
	// Routing selects a key independently for each request. A single key's
	// model removals cannot safely change the shared routing abilities.
	if channel.ChannelInfo.IsMultiKey {
		return nil, errors.New("Claude model mirroring requires a single-key channel; configured models were preserved")
	}
	key, _, apiErr := channel.GetNextEnabledKey()
	if apiErr != nil {
		return nil, apiErr
	}
	headers, err := buildFetchModelsHeaders(channel, key)
	if err != nil {
		return nil, sanitizeFetchModelsError(err, key)
	}
	base := strings.TrimRight(channel.GetBaseURL(), "/")
	if base == "" {
		base = constant.GetChannelBaseURL(channel.Type)
	}
	endpoint := base + "/v1/models?include_aliases=true&limit=1000"
	next := endpoint
	wire := make(map[string]json.RawMessage)
	var ids []string
	for {
		body, err := getFetchModelsResponseBody(http.MethodGet, next, channel, headers)
		if err != nil {
			return nil, sanitizeFetchModelsError(err, key)
		}
		var page struct {
			Data    []json.RawMessage `json:"data"`
			HasMore *bool             `json:"has_more"`
			LastID  string            `json:"last_id"`
		}
		if err := common.Unmarshal(body, &page); err != nil {
			return nil, err
		}
		if len(page.Data) == 0 || page.HasMore == nil {
			return nil, errors.New("upstream Claude model catalog is empty or incomplete")
		}
		for _, raw := range page.Data {
			var entry claudeModelRecord
			if err := common.Unmarshal(raw, &entry); err != nil || !strings.HasPrefix(entry.ID, "claude-") || wire[entry.ID] != nil {
				return nil, errors.New("upstream Claude model catalog has an invalid or duplicate entry")
			}
			wire[entry.ID] = raw
			ids = append(ids, entry.ID)
		}
		if !*page.HasMore {
			break
		}
		if page.LastID != ids[len(ids)-1] {
			return nil, errors.New("upstream Claude model catalog has an invalid page cursor")
		}
		next = endpoint + "&after_id=" + url.QueryEscape(page.LastID)
	}
	settings.ClaudeModelCatalog = wire
	return normalizeModelNames(ids), nil
}

func groupValues(groups []string) []any {
	values := make([]any, len(groups))
	for i, group := range groups {
		values[i] = group
	}
	return values
}

func serveMirroredClaudeModels(c *gin.Context, name string) bool {
	groups, err := getModelListGroups(c)
	if err != nil {
		common.WriteClaudeProtocolError(c, http.StatusInternalServerError, "Unable to load model catalog")
		return true
	}
	if len(groups.ownerGroups) == 0 {
		if name != "" {
			common.WriteClaudeProtocolError(c, http.StatusNotFound, "model: "+name)
		} else {
			common.ClaudeProtocolRequestID(c)
			writeMirroredClaudeModelList(c, nil)
		}
		return true
	}
	groupFilter := clause.IN{Column: clause.Column{Table: "abilities", Name: "group"}, Values: groupValues(groups.ownerGroups)}
	groupAbilities := model.DB.Model(&model.Ability{}).Where(groupFilter).Where("abilities.enabled = ?", true)
	var channels []model.Channel
	if err := model.DB.Model(&model.Channel{}).
		Select("id", "settings", "channel_info").
		Where("type = ? AND status = ? AND id IN (?)", constant.ChannelTypeAnthropic, common.ChannelStatusEnabled, groupAbilities.Select("channel_id")).
		Order("id").Find(&channels).Error; err != nil {
		common.WriteClaudeProtocolError(c, http.StatusInternalServerError, "Unable to load model catalog")
		return true
	}
	catalogs := make(map[int]map[string]json.RawMessage)
	mirrored := false
	for _, channel := range channels {
		settings := channel.GetOtherSettings()
		if settings.UpstreamModelUpdateMirrorEnabled {
			mirrored = true
			if !channel.ChannelInfo.IsMultiKey {
				catalogs[channel.Id] = settings.ClaudeModelCatalog
			}
		}
	}
	if !mirrored {
		return false
	}
	var abilities []model.Ability
	if err := groupAbilities.Select("abilities.channel_id", "abilities.model").
		Joins("JOIN channels ON channels.id = abilities.channel_id").Where("channels.status = ?", common.ChannelStatusEnabled).
		Order("abilities.channel_id").Find(&abilities).Error; err != nil {
		common.WriteClaudeProtocolError(c, http.StatusInternalServerError, "Unable to load model catalog")
		return true
	}
	tokenModelLimitEnabled := common.GetContextKeyBool(c, constant.ContextKeyTokenModelLimitEnabled)
	tokenModelLimit, _ := common.GetContextKeyType[map[string]bool](c, constant.ContextKeyTokenModelLimit)
	acceptUnsetRatioModel := operation_setting.SelfUseModeEnabled
	if !acceptUnsetRatioModel {
		settings, _ := model.GetUserSetting(c.GetInt("id"), false)
		acceptUnsetRatioModel = settings.AcceptUnsetRatioModel
	}
	entries := make(map[string]claudeModelRecord)
	for _, ability := range abilities {
		id := ability.Model
		if tokenModelLimitEnabled && !middleware.TokenModelLimitAllows(tokenModelLimit, id) {
			continue
		}
		if !acceptUnsetRatioModel && !helper.HasModelBillingConfig(id) {
			continue
		}
		existing, seen := entries[id]
		if seen && existing.official {
			continue
		}
		if raw := catalogs[ability.ChannelId][id]; len(raw) != 0 {
			var entry claudeModelRecord
			if common.Unmarshal(raw, &entry) == nil && entry.ID == id {
				entry.Wire, entry.official = raw, true
				entries[id] = entry
				continue
			}
		}
		if !seen {
			// Keep explicitly routed models discoverable across mixed channels
			// and while a newly enabled mirror awaits its first complete catalog.
			created := int64(1626777600)
			if known, ok := openAIModelsMap[id]; ok {
				created = int64(known.Created)
			}
			at := time.Unix(created, 0).UTC().Format(time.RFC3339)
			wire, err := common.Marshal(dto.AnthropicModel{ID: id, DisplayName: id, Type: "model", CreatedAt: at})
			if err != nil {
				common.WriteClaudeProtocolError(c, http.StatusInternalServerError, "Unable to load model catalog")
				return true
			}
			entries[id] = claudeModelRecord{ID: id, CreatedAt: at, Wire: wire}
		}
	}
	// When only an alias is authorized, present it as a directly accessible
	// model without introducing a hidden ID into the response.
	for id, entry := range entries {
		if entry.CanonicalID == "" {
			continue
		}
		if _, ok := entries[entry.CanonicalID]; ok {
			continue
		}
		var record map[string]json.RawMessage
		if err := common.Unmarshal(entry.Wire, &record); err != nil {
			continue
		}
		delete(record, "canonical_id")
		wire, err := common.Marshal(record)
		if err != nil {
			common.WriteClaudeProtocolError(c, http.StatusInternalServerError, "Unable to load model catalog")
			return true
		}
		entry.CanonicalID, entry.Wire = "", wire
		entries[id] = entry
	}
	common.ClaudeProtocolRequestID(c)
	if name != "" {
		entry, ok := entries[name]
		if !ok {
			common.WriteClaudeProtocolError(c, http.StatusNotFound, "model: "+name)
			return true
		}
		if canonical, ok := entries[entry.CanonicalID]; ok {
			entry = canonical
		}
		c.Data(http.StatusOK, "application/json", entry.Wire)
		return true
	}
	writeMirroredClaudeModelList(c, entries)
	return true
}

func writeMirroredClaudeModelList(c *gin.Context, entries map[string]claudeModelRecord) {
	limit := 20
	if raw, ok := c.GetQuery("limit"); ok {
		value, err := strconv.Atoi(raw)
		var message string
		switch {
		case err != nil:
			message = "limit: Input should be a valid integer, unable to parse string as an integer"
		case value < 1:
			message = "limit: Input should be greater than or equal to 1"
		case value > 1000:
			message = "limit: Input should be less than or equal to 1000"
		}
		if message != "" {
			common.WriteClaudeProtocolError(c, http.StatusBadRequest, message)
			return
		}
		limit = value
	}
	if _, exists := c.GetQuery("lifecycle"); exists {
		common.WriteClaudeProtocolError(c, http.StatusBadRequest, "the parameter name is `lifecycle[]`")
		return
	}
	lifecycles := c.QueryArray("lifecycle[]")
	models := make([]claudeModelRecord, 0, len(entries))
	for _, entry := range entries {
		if entry.CanonicalID == "" && (len(lifecycles) == 0 || slices.Contains(lifecycles, entry.Lifecycle)) {
			models = append(models, entry)
		}
	}
	sort.SliceStable(models, func(i, j int) bool {
		if models[i].CreatedAt != models[j].CreatedAt {
			return models[i].CreatedAt > models[j].CreatedAt
		}
		return models[i].ID < models[j].ID
	})
	after, before := c.Query("after_id"), c.Query("before_id")
	if after != "" && before != "" {
		common.WriteClaudeProtocolError(c, http.StatusBadRequest, "cannot specify both `before_id` and `after_id`")
		return
	}
	cursor := after
	if cursor == "" {
		cursor = before
	}
	if cursor != "" {
		offset := -1
		for i, model := range models {
			if model.ID == cursor {
				offset = i
				break
			}
		}
		if offset < 0 {
			common.WriteClaudeProtocolError(c, http.StatusBadRequest, "Model with id "+cursor+" not found")
			return
		}
		if after != "" {
			models = models[offset+1:]
		} else {
			models = models[:offset]
		}
	}
	hasMore := len(models) > limit
	if hasMore {
		if before != "" && after == "" {
			models = models[len(models)-limit:]
		} else {
			models = models[:limit]
		}
	}
	data := make([]json.RawMessage, 0, len(models))
	for _, model := range models {
		data = append(data, model.Wire)
	}
	var first, last any
	if len(models) != 0 {
		first, last = models[0].ID, models[len(models)-1].ID
	}
	c.JSON(http.StatusOK, gin.H{"data": data, "has_more": hasMore, "first_id": first, "last_id": last})
}
