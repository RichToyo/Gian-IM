package model

import (
	"encoding/json"
	"strings"
	"testing"
)

func TestStripMemberInlineAvatars(t *testing.T) {
	bigDataURL := "data:image/png;base64," + strings.Repeat("A", 16*1024)
	smallDataURL := "data:image/png;base64,iVBORw0KGgo="
	httpsAvatar := "https://gian-remote.fun/v1/web/logos/abc.png"
	bigAvatarDataURL := "DATA:image/webp;base64," + strings.Repeat("B", 8*1024)

	lookJSON, err := json.Marshal(map[string]any{
		"kind":    "image",
		"color":   "azure",
		"letter":  "Z",
		"dataUrl": bigDataURL,
	})
	if err != nil {
		t.Fatal(err)
	}

	rawMeta, err := json.Marshal(map[string]any{
		"local_bot_id":            "bot-local-1",
		"dm_visibility":           "all",
		"allow_external_channels": true,
		"host_machine_id":         "mac-01",
		"look": map[string]any{
			"kind":    "image",
			"color":   "teal",
			"letter":  "T",
			"dataUrl": bigDataURL,
		},
		"look_json":  string(lookJSON),
		"small_icon": smallDataURL,
		"notes":      strings.Repeat("ordinary text ", 400),
	})
	if err != nil {
		t.Fatal(err)
	}
	origMetaCopy := append(json.RawMessage(nil), rawMeta...)

	orig := Member{
		ID:        "mem_1",
		Kind:      MemberKindBot,
		Handle:    "bot-1",
		AvatarURL: &bigAvatarDataURL,
		Metadata:  rawMeta,
	}

	stripped := StripMemberInlineAvatars(orig, DefaultMaxInlineDataURLBytes)

	if stripped.AvatarURL != nil {
		t.Fatalf("expected oversized data: avatar_url to be stripped, got %q", *stripped.AvatarURL)
	}
	if orig.AvatarURL == nil || *orig.AvatarURL != bigAvatarDataURL {
		t.Fatalf("input Member.AvatarURL was mutated")
	}
	if string(orig.Metadata) != string(origMetaCopy) {
		t.Fatalf("input Member.Metadata was mutated")
	}
	if len(stripped.Metadata) >= 12*1024 {
		t.Fatalf("expected stripped metadata to be small, got %d bytes", len(stripped.Metadata))
	}

	var parsed map[string]any
	if err := json.Unmarshal(stripped.Metadata, &parsed); err != nil {
		t.Fatalf("unmarshal stripped metadata: %v", err)
	}
	if parsed["local_bot_id"] != "bot-local-1" || parsed["dm_visibility"] != "all" || parsed["allow_external_channels"] != true || parsed["host_machine_id"] != "mac-01" {
		t.Fatalf("lightweight fields not preserved: %+v", parsed)
	}
	if parsed["small_icon"] != smallDataURL {
		t.Fatalf("small data URL (<=4KiB) should be preserved, got %v", parsed["small_icon"])
	}
	if _, ok := parsed["notes"].(string); !ok {
		t.Fatalf("ordinary oversized non-data string should be preserved")
	}
	look, ok := parsed["look"].(map[string]any)
	if !ok {
		t.Fatalf("expected metadata.look object, got %T", parsed["look"])
	}
	if look["kind"] != "image" || look["color"] != "teal" || look["letter"] != "T" {
		t.Fatalf("look lightweight fields lost: %+v", look)
	}
	if _, hasData := look["dataUrl"]; hasData {
		t.Fatalf("oversized look.dataUrl should be stripped")
	}

	lookJSONStr, ok := parsed["look_json"].(string)
	if !ok {
		t.Fatalf("expected look_json string to be preserved without dataUrl, got %T", parsed["look_json"])
	}
	var parsedLookJSON map[string]any
	if err := json.Unmarshal([]byte(lookJSONStr), &parsedLookJSON); err != nil {
		t.Fatalf("unmarshal look_json: %v", err)
	}
	if parsedLookJSON["color"] != "azure" || parsedLookJSON["letter"] != "Z" {
		t.Fatalf("look_json lightweight fields lost: %+v", parsedLookJSON)
	}
	if _, hasData := parsedLookJSON["dataUrl"]; hasData {
		t.Fatalf("oversized look_json.dataUrl should be stripped")
	}

	// Non-data HTTPS avatar_url and small metadata should be preserved verbatim.
	small := Member{
		ID:        "mem_2",
		AvatarURL: &httpsAvatar,
		Metadata:  json.RawMessage(`{"look":{"kind":"image","dataUrl":"` + smallDataURL + `"}}`),
	}
	smallOut := StripMemberInlineAvatars(small, DefaultMaxInlineDataURLBytes)
	if smallOut.AvatarURL == nil || *smallOut.AvatarURL != httpsAvatar {
		t.Fatalf("https avatar_url should be preserved")
	}
	if string(smallOut.Metadata) != string(small.Metadata) {
		t.Fatalf("small metadata should be preserved verbatim, got %s", string(smallOut.Metadata))
	}
}
