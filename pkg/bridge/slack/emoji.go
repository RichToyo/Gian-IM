package slack

import (
	"hash/fnv"
	"strings"
)

type emojiPair struct {
	unicode   string
	shortcode string
}

var canonicalEmojiPairs = []emojiPair{
	{"👍", "+1"},
	{"👎", "-1"},
	{"❤️", "heart"},
	{"🎉", "tada"},
	{"🔥", "fire"},
	{"👀", "eyes"},
	{"✅", "white_check_mark"},
	{"😂", "joy"},
	{"🚀", "rocket"},
	{"🙏", "pray"},
	{"👏", "clap"},
	{"💯", "100"},
	{"🤔", "thinking_face"},
	{"😍", "heart_eyes"},
	{"😢", "cry"},
	{"😮", "open_mouth"},
	{"😎", "sunglasses"},
	{"✨", "sparkles"},
	{"💡", "bulb"},
	{"❌", "x"},
	{"⚠️", "warning"},
	{"😊", "blush"},
	{"🙌", "raised_hands"},
	{"👌", "ok_hand"},
	{"💪", "muscle"},
	{"🤯", "exploding_head"},
	{"🥳", "partying_face"},
	{"🫡", "saluting_face"},
	{"😅", "sweat_smile"},
	{"😭", "sob"},
}

var (
	unicodeToShortcode map[string]string
	shortcodeToUnicode map[string]string
)

func init() {
	unicodeToShortcode = make(map[string]string, len(canonicalEmojiPairs)+4)
	shortcodeToUnicode = make(map[string]string, len(canonicalEmojiPairs)+4)
	for _, p := range canonicalEmojiPairs {
		unicodeToShortcode[p.unicode] = p.shortcode
		shortcodeToUnicode[p.shortcode] = p.unicode
		// Also accept variation-selector-stripped Unicode forms (e.g. ❤ / ⚠).
		stripped := strings.ReplaceAll(p.unicode, "\ufe0f", "")
		if stripped != p.unicode {
			unicodeToShortcode[stripped] = p.shortcode
		}
	}
	// Common Slack aliases.
	shortcodeToUnicode["thumbsup"] = "👍"
	shortcodeToUnicode["thumbsdown"] = "👎"
	shortcodeToUnicode["heavy_check_mark"] = "✅"
}

// UnicodeToSlackShortcode converts a Unicode emoji (or :shortcode:) to a Slack reaction name
// without surrounding colons.
func UnicodeToSlackShortcode(emoji string) string {
	e := strings.TrimSpace(emoji)
	if e == "" {
		return ""
	}
	if sc, ok := unicodeToShortcode[e]; ok {
		return sc
	}
	stripped := strings.ReplaceAll(e, "\ufe0f", "")
	if sc, ok := unicodeToShortcode[stripped]; ok {
		return sc
	}
	// Fallback: strip colons if caller already stored a shortcode.
	return strings.Trim(e, ":")
}

// SlackShortcodeToUnicode converts a Slack reaction shortcode (e.g. "+1" or "+1::skin-tone-2")
// into its canonical Unicode emoji. Unknown shortcodes are returned as-is.
func SlackShortcodeToUnicode(name string) string {
	n := strings.Trim(strings.TrimSpace(name), ":")
	if n == "" {
		return ""
	}
	// Drop skin-tone modifier suffix if present (e.g. "+1::skin-tone-2").
	if idx := strings.Index(n, "::"); idx > 0 {
		n = n[:idx]
	}
	if u, ok := shortcodeToUnicode[strings.ToLower(n)]; ok {
		return u
	}
	return n
}

var fallbackBotEmojis = []string{
	":robot_face:",
	":zap:",
	":sparkles:",
	":gear:",
	":rocket:",
	":compass:",
	":bulb:",
	":satellite:",
	":crystal_ball:",
	":wrench:",
}

// DeterministicBotEmoji returns a stable Slack icon_emoji fallback for a bot member ID.
func DeterministicBotEmoji(memberID string) string {
	h := fnv.New32a()
	_, _ = h.Write([]byte(memberID))
	idx := int(h.Sum32()) % len(fallbackBotEmojis)
	return fallbackBotEmojis[idx]
}
