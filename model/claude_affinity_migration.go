package model

import (
	"encoding/json"
	"slices"

	"github.com/QuantumNous/new-api/setting/operation_setting"
	"gorm.io/gorm"
	"gorm.io/gorm/clause"
)

const claudeAffinityMigrationKey = "ClaudePromptAffinityMigrationV1"
const affinityRulesKey = "channel_affinity_setting.rules"

// MigrateClaudePromptAffinity runs once so a later removal by an administrator
// survives a restart. A primary-key upsert and row locks serialize other masters.
func MigrateClaudePromptAffinity() error {
	return DB.Transaction(func(tx *gorm.DB) error {
		marker := Option{Key: claudeAffinityMigrationKey, Value: "pending"}
		if err := tx.Clauses(clause.OnConflict{DoNothing: true}).Create(&marker).Error; err != nil {
			return err
		}
		lock := clause.Locking{Strength: "UPDATE"}
		if err := tx.Clauses(lock).First(&marker, &Option{Key: claudeAffinityMigrationKey}).Error; err != nil {
			return err
		}
		if marker.Value == "done" {
			return nil
		}
		var option Option
		result := tx.Clauses(lock).Where(&Option{Key: affinityRulesKey}).Limit(1).Find(&option)
		if result.Error != nil {
			return result.Error
		}
		if result.RowsAffected > 0 {
			value, err := upgradeClaudeAffinityRules(option.Value)
			if err != nil {
				return err
			}
			if value != option.Value {
				if err := tx.Model(&option).Update("value", value).Error; err != nil {
					return err
				}
			}
		}
		return tx.Model(&marker).Update("value", "done").Error
	})
}

func upgradeClaudeAffinityRules(value string) (string, error) {
	var rules []json.RawMessage
	if err := json.Unmarshal([]byte(value), &rules); err != nil {
		return value, err
	}
	fallback := operation_setting.DefaultClaudePromptAffinityRule()
	legacy := false
	for _, raw := range rules {
		var rule operation_setting.ChannelAffinityRule
		if err := json.Unmarshal(raw, &rule); err != nil {
			return value, err
		}
		if rule.Name == fallback.Name {
			return value, nil
		}
		// A provider-specific rule or a restricted client policy does not
		// authorize widening its scope to every native Claude request.
		if !slices.Equal(rule.ModelRegex, fallback.ModelRegex) || len(rule.UserAgentInclude) > 0 || rule.ValueRegex != "" {
			continue
		}
		if len(rule.PathRegex) > 0 && !slices.Equal(rule.PathRegex, fallback.PathRegex) && !slices.Equal(rule.PathRegex, []string{"/v1/messages"}) {
			continue
		}
		for _, src := range rule.KeySources {
			if src.Type == "gjson_sha256" && src.Path == "messages.0.content" {
				return value, nil
			}
			if src.Type == "gjson" && src.Path == "metadata.user_id" && rule.SessionMode != "off" {
				legacy = true
			}
		}
	}
	if !legacy {
		return value, nil
	}
	// Keep unknown rule fields and the original ordering of operator overrides.
	raw, err := json.Marshal(fallback)
	if err != nil {
		return value, err
	}
	updated, err := json.Marshal(append(rules, raw))
	return string(updated), err
}
