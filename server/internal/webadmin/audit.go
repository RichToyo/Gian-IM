package webadmin

import (
	"encoding/json"
	"strings"
)

func SanitizeChanges(changes map[string]any) map[string]any {
	if len(changes) == 0 {
		return map[string]any{}
	}
	clean, ok := sanitizeValue("changes", changes).(map[string]any)
	if !ok {
		return map[string]any{}
	}
	return clean
}

func sanitizeValue(key string, value any) any {
	if sensitiveKey(key) {
		return "[redacted]"
	}
	switch v := value.(type) {
	case map[string]any:
		out := make(map[string]any, len(v))
		for childKey, childValue := range v {
			out[childKey] = sanitizeValue(childKey, childValue)
		}
		return out
	case []string:
		out := make([]any, len(v))
		for i, item := range v {
			out[i] = sanitizeValue(key, item)
		}
		return out
	case []any:
		out := make([]any, len(v))
		for i, item := range v {
			out[i] = sanitizeValue(key, item)
		}
		return out
	default:
		return value
	}
}

func sensitiveKey(key string) bool {
	normalized := strings.ToLower(strings.ReplaceAll(strings.ReplaceAll(key, "-", "_"), " ", "_"))
	if normalized == "code" || normalized == "invite" {
		return true
	}
	for _, fragment := range []string{"password", "passwd", "secret", "totp", "recovery", "token", "plaintext", "code_hash", "invite_code", "message_body", "prompt", "memory", "p8", "private_key", "dsn", "authorization", "cookie"} {
		if strings.Contains(normalized, fragment) {
			return true
		}
	}
	return false
}

func redactEvents(events []AuditEvent) []AuditEvent {
	for i := range events {
		if len(events[i].Changes) == 0 {
			events[i].Changes = json.RawMessage(`{}`)
			continue
		}
		var changes map[string]any
		if json.Unmarshal(events[i].Changes, &changes) != nil {
			events[i].Changes = json.RawMessage(`{}`)
			continue
		}
		encoded, err := json.Marshal(SanitizeChanges(changes))
		if err != nil {
			events[i].Changes = json.RawMessage(`{}`)
		} else {
			events[i].Changes = encoded
		}
	}
	return events
}
