package model

import (
	"encoding/json"
	"github.com/stretchr/testify/require"
	"github.com/tidwall/gjson"
	"testing"
)

func TestClaudeAffinityMigration(t *testing.T) {
	const legacy = `[{"name":"my custom rule","model_regex":["^claude-.*$"],"path_regex":["/v1/messages"],"key_sources":[{"type":"gjson","path":"metadata.user_id"}],"extra":{"keep":true}}]`
	for _, dialect := range []string{"sqlite", "mysql", "postgres"} {
		t.Run(dialect, func(t *testing.T) {
			db := useSystemTaskMatrixDB(t, dialect)
			require.NoError(t, db.AutoMigrate(&Option{}))
			t.Cleanup(func() { require.NoError(t, db.Migrator().DropTable(&Option{})) })
			// A fresh instance has no persisted rules and uses the binary defaults.
			require.NoError(t, MigrateClaudePromptAffinity())
			require.NoError(t, MigrateClaudePromptAffinity())
			var count int64
			require.NoError(t, db.Model(&Option{}).Where(&Option{Key: affinityRulesKey}).Count(&count).Error)
			require.Zero(t, count)
			require.NoError(t, db.Delete(&Option{Key: claudeAffinityMigrationKey}).Error)
			require.NoError(t, db.Create(&Option{Key: affinityRulesKey, Value: "invalid"}).Error)
			require.Error(t, MigrateClaudePromptAffinity())
			require.NoError(t, db.Model(&Option{Key: affinityRulesKey}).Update("value", legacy).Error)
			require.NoError(t, MigrateClaudePromptAffinity())
			require.NoError(t, MigrateClaudePromptAffinity())
			value := requireOptionValue(t, db, affinityRulesKey)
			var rules []json.RawMessage
			require.NoError(t, json.Unmarshal([]byte(value), &rules))
			require.Len(t, rules, 2)
			require.JSONEq(t, gjson.Get(legacy, "0").Raw, string(rules[0]))
			require.Equal(t, "messages.0.content", gjson.GetBytes(rules[1], "key_sources.0.path").String())
			require.NoError(t, db.Model(&Option{Key: affinityRulesKey}).Update("value", legacy).Error)
			require.NoError(t, MigrateClaudePromptAffinity())
			require.Equal(t, legacy, requireOptionValue(t, db, affinityRulesKey))
		})
	}
}

func TestClaudeAffinityMigrationKeepsOperatorRules(t *testing.T) {
	for _, raw := range []string{
		`[]`,
		`[{"name":"custom only"}]`,
		`[{"model_regex":["^gpt-.*$"],"key_sources":[{"type":"gjson","path":"metadata.user_id"}]}]`,
		`[{"session_mode":"off","model_regex":["^claude-.*$"],"key_sources":[{"type":"gjson","path":"metadata.user_id"}]}]`,
		`[{"name":"claude prompt","session_mode":"off"}]`,
		`[{"model_regex":["^claude-.*$"],"key_sources":[{"type":"gjson","path":"metadata.user_id"}]},{"name":"fallback","model_regex":["^claude-.*$"],"key_sources":[{"type":"gjson_sha256","path":"messages.0.content"}]}]`,
	} {
		got, err := upgradeClaudeAffinityRules(raw)
		require.NoError(t, err)
		require.Equal(t, raw, got)
	}
}
