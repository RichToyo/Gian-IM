package model

import (
	"bytes"
	"encoding/json"
	"strings"
)

// DefaultMaxInlineDataURLBytes is the maximum length (in bytes) of an inline
// data: URL allowed in member directory list responses before it is stripped.
const DefaultMaxInlineDataURLBytes = 4096

// StripMemberInlineAvatars returns a shallow copy of m with oversized inline
// data: URLs (> maxBytes) removed from avatar_url and metadata JSON fields
// (such as metadata.look.dataUrl or JSON-encoded metadata.look_json).
// All lightweight fields (handle, display_name, host_device_id, host_label,
// status, local_bot_id, dm_visibility, allow_external_channels,
// host_machine_id, look.kind/letter/color, etc.) are preserved intact.
// It never mutates the input Member or its underlying Metadata slice.
func StripMemberInlineAvatars(m Member, maxBytes int) Member {
	if maxBytes <= 0 {
		maxBytes = DefaultMaxInlineDataURLBytes
	}
	if m.AvatarURL != nil && isOversizedDataURL(*m.AvatarURL, maxBytes) {
		m.AvatarURL = nil
	}
	if len(m.Metadata) <= maxBytes {
		return m
	}
	if !containsASCIICaseInsensitive(m.Metadata, "data:") {
		return m
	}
	cleaned, changed := stripOversizedDataURLsJSON(m.Metadata, maxBytes)
	if !changed {
		return m
	}
	m.Metadata = cleaned
	return m
}

// StripMembersInlineAvatars returns a new slice with StripMemberInlineAvatars
// applied to each member.
func StripMembersInlineAvatars(members []Member, maxBytes int) []Member {
	if len(members) == 0 {
		return members
	}
	out := make([]Member, len(members))
	for i := range members {
		out[i] = StripMemberInlineAvatars(members[i], maxBytes)
	}
	return out
}

func isOversizedDataURL(s string, maxBytes int) bool {
	if len(s) <= maxBytes {
		return false
	}
	trimmed := strings.TrimSpace(s)
	return len(trimmed) >= 5 && strings.EqualFold(trimmed[:5], "data:")
}

// containsASCIICaseInsensitive reports whether hay contains ASCII lowercase needle
// without allocating.
func containsASCIICaseInsensitive(hay []byte, needle string) bool {
	n := len(needle)
	if n == 0 {
		return true
	}
	if len(hay) < n {
		return false
	}
	firstLower := needle[0]
	firstUpper := firstLower
	if firstLower >= 'a' && firstLower <= 'z' {
		firstUpper = firstLower - ('a' - 'A')
	}
	limit := len(hay) - n
	for i := 0; i <= limit; i++ {
		c := hay[i]
		if c != firstLower && c != firstUpper {
			continue
		}
		match := true
		for j := 1; j < n; j++ {
			hc := hay[i+j]
			if hc >= 'A' && hc <= 'Z' {
				hc += 'a' - 'A'
			}
			if hc != needle[j] {
				match = false
				break
			}
		}
		if match {
			return true
		}
	}
	return false
}

func stripOversizedDataURLsJSON(raw json.RawMessage, maxBytes int) (json.RawMessage, bool) {
	dec := json.NewDecoder(bytes.NewReader(raw))
	dec.UseNumber()
	var v any
	if err := dec.Decode(&v); err != nil {
		return raw, false
	}
	cleaned, changed, drop := sanitizeJSONValue(v, maxBytes)
	if !changed {
		return raw, false
	}
	if drop || cleaned == nil {
		return nil, true
	}
	encoded, err := json.Marshal(cleaned)
	if err != nil {
		return raw, false
	}
	return json.RawMessage(encoded), true
}

func sanitizeJSONValue(v any, maxBytes int) (any, bool, bool) {
	switch val := v.(type) {
	case string:
		if len(val) <= maxBytes {
			return val, false, false
		}
		if isOversizedDataURL(val, maxBytes) {
			return nil, true, true
		}
		// Handle JSON-encoded nested strings such as metadata.look_json containing a data: URL.
		rawBytes := []byte(val)
		if containsASCIICaseInsensitive(rawBytes, "data:") {
			trimmed := strings.TrimSpace(val)
			if len(trimmed) > 0 && (trimmed[0] == '{' || trimmed[0] == '[') {
				if nested, changed := stripOversizedDataURLsJSON(json.RawMessage(trimmed), maxBytes); changed {
					if len(nested) == 0 {
						return nil, true, true
					}
					return string(nested), true, false
				}
			}
			if containsASCIICaseInsensitive(rawBytes, ";base64,") {
				return nil, true, true
			}
		}
		return val, false, false

	case map[string]any:
		changed := false
		out := make(map[string]any, len(val))
		for k, item := range val {
			cleaned, itemChanged, drop := sanitizeJSONValue(item, maxBytes)
			if itemChanged {
				changed = true
			}
			if drop {
				changed = true
				continue
			}
			out[k] = cleaned
		}
		if !changed {
			return val, false, false
		}
		return out, true, false

	case []any:
		changed := false
		out := make([]any, 0, len(val))
		for _, item := range val {
			cleaned, itemChanged, drop := sanitizeJSONValue(item, maxBytes)
			if itemChanged {
				changed = true
			}
			if drop {
				changed = true
				continue
			}
			out = append(out, cleaned)
		}
		if !changed {
			return val, false, false
		}
		return out, true, false

	default:
		return v, false, false
	}
}
