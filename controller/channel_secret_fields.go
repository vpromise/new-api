package controller

import (
	"encoding/json"
	"errors"
	"fmt"

	"reflect"
	"regexp"
	"strings"

	"github.com/QuantumNous/new-api/common"
	"github.com/QuantumNous/new-api/model"
	"github.com/tidwall/gjson"
)

// A marker can retain a value on this channel, in this field, only while the
// stored value is still current. It cannot disclose the value. Using a keyed
// digest also avoids publishing a guessable password hash.
const storedChannelValuePrefix = "https://stored-"
const storedChannelValueSuffix = ".redacted.invalid"

type channelSecretFields struct {
	channelID int
	originals map[string]string
	restore   bool
	err       error
}

func isStoredChannelValue(s string) bool {
	return strings.HasPrefix(s, storedChannelValuePrefix) && strings.HasSuffix(s, storedChannelValueSuffix)
}

func (s *channelSecretFields) value(field, value string) string {
	if s.restore {
		if !isStoredChannelValue(value) {
			return value
		}
		if original, ok := s.originals[field+"\x00"+value]; ok {
			return original
		}
		s.err = errors.New("stored channel configuration has changed; reload the channel before saving")
		return value
	}
	digest := common.HmacSha256(fmt.Sprintf("channel-config\x00%d\x00%s\x00%s", s.channelID, field, value), common.SessionSecret)
	marker := storedChannelValuePrefix + digest[:32] + storedChannelValueSuffix
	if s.originals != nil {
		s.originals[field+"\x00"+marker] = value
	}
	return marker
}

const storedObjectKey = "__stored_channel_config__"

var channelConfigMarker = regexp.MustCompile(`https://stored-[a-f0-9]{32}\.redacted\.invalid`)
var publicHeaderReference = regexp.MustCompile(`^(?:\{api_key\}|Bearer \{api_key\}|\{client_header:[A-Za-z0-9_-]+\})$`)

// gjson visits each wire member, including duplicates that Unmarshal would
// fold into a single map entry. Never return the raw bytes of such an object.
func hasRepeatedChannelField(value gjson.Result) bool {
	if !value.IsObject() && !value.IsArray() {
		return false
	}
	var seen map[string]bool
	if value.IsObject() {
		seen = map[string]bool{}
	}
	repeated := false
	value.ForEach(func(key, child gjson.Result) bool {
		if seen != nil {
			name := strings.ToLower(key.Str)
			if seen[name] {
				repeated = true
				return false
			}
			seen[name] = true
		}
		repeated = hasRepeatedChannelField(child)
		return !repeated
	})
	return repeated
}

func headersOnlyReferenceCredentials(raw string) bool {
	if !gjson.Valid(raw) || hasRepeatedChannelField(gjson.Parse(raw)) {
		return false
	}

	var headers map[string]any
	if common.UnmarshalJsonStr(raw, &headers) != nil {
		return false
	}
	for name, value := range headers {
		switch v := value.(type) {
		case nil:
		case string:
			if v != "" && !publicHeaderReference.MatchString(v) {
				return false
			}
		case bool:
			// The editor writes a boolean for the wildcard passthrough rule.
			if strings.TrimSpace(name) != "*" {
				return false
			}
		default:
			return false
		}
	}
	return true
}

// Opaque fields can contain arbitrary credential names and formats. Return a
// valid JSON object so JSON editors can round-trip or explicitly replace it.
func (s *channelSecretFields) opaque(field, raw string) string {
	if raw == "" || strings.TrimSpace(raw) == "{}" || strings.TrimSpace(raw) == "null" {
		return raw
	}
	if s.restore {
		var marker map[string]string
		if json.Unmarshal([]byte(raw), &marker) == nil && len(marker) == 1 && isStoredChannelValue(marker[storedObjectKey]) {
			return s.value(field, marker[storedObjectKey])
		}
		return raw
	}
	v, _ := json.Marshal(map[string]string{storedObjectKey: s.value(field, raw)})
	return string(v)
}

func (s *channelSecretFields) settings(field, raw string) string {
	if raw == "" {
		return raw
	}
	if !s.restore && hasRepeatedChannelField(gjson.Parse(raw)) {
		return s.opaque(field, raw)
	}
	var obj map[string]json.RawMessage
	if json.Unmarshal([]byte(raw), &obj) != nil {
		return s.opaque(field, raw)
	}
	if _, ok := obj[storedObjectKey]; ok {
		return s.opaque(field, raw)
	}
	changed := false
	for key, val := range obj {
		// encoding/json also accepts case-insensitive keys for tagged structs.
		switch {
		case field == "setting" && strings.EqualFold(key, "proxy"):
			var v string
			if json.Unmarshal(val, &v) != nil {
				return s.opaque(field, raw)
			}
			if common.URLContainsPrivateComponents(v) || isStoredChannelValue(v) {
				obj[key], _ = json.Marshal(s.value(field+".proxy", v))
				changed = true
			}
		case field == "settings" && strings.EqualFold(key, "plugin_config"):
			projected := s.opaque(field+".plugin_config", string(val))
			if projected != string(val) {
				obj[key] = json.RawMessage(projected)
				changed = true
			}
		case field == "settings" && strings.EqualFold(key, "advanced_custom"):
			projected, ok := s.advancedRoutes(val)
			if !ok {
				return s.opaque(field, raw)
			}
			if projected != string(val) {
				obj[key] = json.RawMessage(projected)
				changed = true
			}
		}
	}
	if !changed {
		return raw
	}
	out, _ := json.Marshal(obj)
	return string(out)
}

func (s *channelSecretFields) advancedRoutes(raw json.RawMessage) (string, bool) {
	// Preserve unrecognized fields and numeric precision when redacting an
	// auth value. The route array remains usable by the channel editor.
	var config map[string]json.RawMessage
	if json.Unmarshal(raw, &config) != nil {
		return "", false
	}
	changed := false
	for key, val := range config {
		if !strings.EqualFold(key, "advanced_routes") {
			continue
		}
		var routes []map[string]json.RawMessage
		if json.Unmarshal(val, &routes) != nil {
			return "", false
		}
		for _, route := range routes {
			for k, v := range route {
				if strings.EqualFold(k, "upstream_path") {
					var path string
					if json.Unmarshal(v, &path) != nil {
						return "", false
					}
					if common.URLContainsPrivateComponents(path) || isStoredChannelValue(path) {
						next := s.value("settings.route.upstream_path", path)
						if next != path {
							route[k], _ = json.Marshal(next)
							changed = true
						}
					}
					continue
				}
				if !strings.EqualFold(k, "auth") {
					continue
				}
				var auth map[string]json.RawMessage
				if json.Unmarshal(v, &auth) != nil {
					return "", false
				}
				for a, b := range auth {
					if !strings.EqualFold(a, "value") {
						continue
					}
					var value string
					if json.Unmarshal(b, &value) != nil {
						return "", false
					}
					if value == "" || value == "{api_key}" || value == "Bearer {api_key}" {
						continue
					}
					next := s.value("settings.route.auth.value", value)
					if next != value {
						auth[a], _ = json.Marshal(next)
						route[k], _ = json.Marshal(auth)
						changed = true
					}
				}
			}
		}
		if changed {
			config[key], _ = json.Marshal(routes)
		}
	}
	if !changed {
		return string(raw), true
	}
	out, _ := json.Marshal(config)
	return string(out), true
}

func (s *channelSecretFields) process(c *model.Channel) {
	if c.BaseURL != nil && (common.URLContainsPrivateComponents(*c.BaseURL) || isStoredChannelValue(*c.BaseURL)) {
		c.BaseURL = common.GetPointer(s.value("base_url", *c.BaseURL))
	}
	if c.HeaderOverride != nil && !headersOnlyReferenceCredentials(*c.HeaderOverride) {
		c.HeaderOverride = common.GetPointer(s.opaque("header_override", *c.HeaderOverride))
	}
	if c.ParamOverride != nil {
		c.ParamOverride = common.GetPointer(s.opaque("param_override", *c.ParamOverride))
	}
	if c.Setting != nil {
		c.Setting = common.GetPointer(s.settings("setting", *c.Setting))
	}
	c.OtherSettings = s.settings("settings", c.OtherSettings)
}

// Credential-free edits may come from a JSON editor that changes whitespace or
// object key order. Keep the original bytes for an unchanged restored document:
// sensitive-write checks compare these persisted fields byte for byte.
func originalConfigIfEquivalent(incoming, original string) string {
	decode := func(raw string) (any, error) {
		var value any
		decoder := json.NewDecoder(strings.NewReader(raw))
		decoder.UseNumber()
		err := decoder.Decode(&value)
		return value, err
	}
	if incoming == original || !json.Valid([]byte(incoming)) || !json.Valid([]byte(original)) {
		return incoming
	}
	a, ea := decode(incoming)
	b, eb := decode(original)
	if ea == nil && eb == nil && reflect.DeepEqual(a, b) {
		return original
	}
	return incoming
}

func rejectUnresolvedChannelMarkers(c *model.Channel) error {
	for _, v := range []*string{c.BaseURL, c.Setting, c.HeaderOverride, c.ParamOverride, &c.OtherSettings} {
		if v != nil && channelConfigMarker.MatchString(*v) {
			return errors.New("replace the complete protected field or reload its current value")
		}
	}
	return nil
}

func restoreChannelSecrets(incoming, stored *model.Channel) error {
	fields := channelSecretFields{channelID: stored.Id, originals: make(map[string]string)}
	view := *stored
	fields.process(&view)
	fields.restore = true
	fields.process(incoming)
	if fields.err != nil {
		return fields.err
	}
	if err := rejectUnresolvedChannelMarkers(incoming); err != nil {
		return err
	}
	if incoming.Setting != nil && stored.Setting != nil {
		incoming.Setting = common.GetPointer(originalConfigIfEquivalent(*incoming.Setting, *stored.Setting))
	}
	incoming.OtherSettings = originalConfigIfEquivalent(incoming.OtherSettings, stored.OtherSettings)
	return nil
}
