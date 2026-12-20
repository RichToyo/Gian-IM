package slack

import (
	"context"
	"encoding/json"
	"net/http"
	"net/http/httptest"
	"strings"
	"sync/atomic"
	"testing"
	"unicode/utf8"

	c "github.com/RichToyo/Gian-IM/pkg/contract"
)

func TestMarkdownToSlackMrkdwn(t *testing.T) {
	tests := []struct {
		name string
		in   string
		want string
	}{
		{
			name: "headings",
			in:   "# Main Title\n## Sub Section\n### **Already Bold**\n#hashtag stays",
			want: "*Main Title*\n*Sub Section*\n*Already Bold*\n#hashtag stays",
		},
		{
			name: "bold_and_italic_english",
			in:   "Hello **world** and __team__, this is *italic*, _also italic_, and ***both***.",
			want: "Hello *world* and *team*, this is _italic_, _also italic_, and *_both_*.",
		},
		{
			name: "bold_cjk_boundaries",
			// Using Unicode escapes to avoid literal CJK runes in source files.
			// "\u8fd9\u662f**\u91cd\u70b9**\u5185\u5bb9\u3002"
			in:   "\u8fd9\u662f**\u91cd\u70b9**\u5185\u5bb9\u3002",
			want: "\u8fd9\u662f *\u91cd\u70b9* \u5185\u5bb9\u3002",
		},
		{
			name: "bold_cjk_punctuation_adjacent",
			in:   "**\u91cd\u70b9**\uff1a\u8bf4\u660e\u548c**\u7ed3\u8bba**\u3002",
			want: "*\u91cd\u70b9* \uff1a\u8bf4\u660e\u548c *\u7ed3\u8bba* \u3002",
		},
		{
			name: "bold_cjk_with_existing_spaces",
			in:   "\u6d4b\u8bd5 **\u91cd\u70b9** \u6587\u672c",
			want: "\u6d4b\u8bd5 *\u91cd\u70b9* \u6587\u672c",
		},
		{
			name: "strikethrough_english_and_cjk",
			in:   "Remove ~~old~~ and \u6d4b\u8bd5~~\u5220\u9664~~\u6587\u672c",
			want: "Remove ~old~ and \u6d4b\u8bd5 ~\u5220\u9664~ \u6587\u672c",
		},
		{
			name: "links_and_bare_urls",
			in:   "Check [Gian Docs](https://gian.ai/docs?a=1&b=2) and https://example.com/foo_bar_baz?x=1&y=2.",
			want: "Check <https://gian.ai/docs?a=1&b=2|Gian Docs> and https://example.com/foo_bar_baz?x=1&y=2.",
		},
		{
			name: "link_with_special_chars_in_label",
			in:   "See [A & B <v2>](https://example.com/ab) now",
			want: "See <https://example.com/ab|A &amp; B &lt;v2&gt;> now",
		},
		{
			name: "inline_code_protected",
			in:   "Run `**not bold** & <tag> [x](https://a.com)` and ``code with `tick` & **stars**``.",
			want: "Run `**not bold** & <tag> [x](https://a.com)` and ``code with `tick` & **stars**``.",
		},
		{
			name: "fenced_code_block_protected",
			in:   "Before **bold**\n```go\n// **not bold** & <tag>\nurl := \"[a](https://example.com)\"\n```\nAfter ~~strike~~",
			want: "Before *bold*\n```go\n// **not bold** & <tag>\nurl := \"[a](https://example.com)\"\n```\nAfter ~strike~",
		},
		{
			name: "nested_lists_and_math",
			in:   "* Item 1\n  - Nested **item**\n    - Deep *item*\nResult: 2 * 3 * 4 = 24 and foo__bar__baz",
			want: "* Item 1\n  - Nested *item*\n    - Deep _item_\nResult: 2 * 3 * 4 = 24 and foo__bar__baz",
		},
		{
			name: "blockquotes_and_html_escaping",
			in:   "> Quote with **bold** & a < b > c\n>> Nested quote\nPlain 1 < 2 && 3 > 2",
			want: "> Quote with *bold* &amp; a &lt; b &gt; c\n>> Nested quote\nPlain 1 &lt; 2 &amp;&amp; 3 &gt; 2",
		},
		{
			name: "existing_slack_mentions_preserved",
			in:   "Ping <@U12345> in <#C999|general> and <!here> with a & b",
			want: "Ping <@U12345> in <#C999|general> and <!here> with a &amp; b",
		},
	}

	for _, tc := range tests {
		t.Run(tc.name, func(t *testing.T) {
			got := MarkdownToSlackMrkdwn(tc.in)
			if got != tc.want {
				t.Fatalf("MarkdownToSlackMrkdwn mismatch:\n  in:   %q\n  got:  %q\n  want: %q", tc.in, got, tc.want)
			}
		})
	}
}

func TestBuildSlackMarkdownBlocksShortAndEmpty(t *testing.T) {
	if got := BuildSlackMarkdownBlocks("   \n\t  "); got != nil {
		t.Fatalf("expected nil blocks for whitespace-only input, got %+v", got)
	}
	md := "# Hello\n\n**World**"
	blocks := BuildSlackMarkdownBlocks(md)
	if len(blocks) != 1 {
		t.Fatalf("expected 1 block, got %d", len(blocks))
	}
	if blocks[0].Type != "markdown" || blocks[0].Text != md {
		t.Fatalf("unexpected block: %+v", blocks[0])
	}
}

func TestBuildSlackMarkdownBlocksSplitsLongContentAndPreservesFencedCode(t *testing.T) {
	para := strings.Repeat("Paragraph sentence with **markdown** formatting. ", 40) // ~1960 chars
	codeBlock := "```go\n" + strings.Repeat("fmt.Println(\"keep fenced code intact\")\n", 40) + "```"

	// Build a document > 15,000 chars with a fenced code block right across the 11,500-char boundary.
	var parts []string
	for i := 0; i < 6; i++ {
		parts = append(parts, para)
	}
	parts = append(parts, codeBlock)
	for i := 0; i < 3; i++ {
		parts = append(parts, para)
	}
	doc := strings.Join(parts, "\n\n")
	if len(doc) <= 12000 {
		t.Fatalf("test fixture too short: %d", len(doc))
	}

	blocks := BuildSlackMarkdownBlocks(doc)
	if len(blocks) < 2 {
		t.Fatalf("expected multiple blocks for %d-char doc, got %d", len(doc), len(blocks))
	}

	foundCodeBlock := false
	for i, b := range blocks {
		if b.Type != "markdown" {
			t.Fatalf("block %d has unexpected type %q", i, b.Type)
		}
		if len(b.Text) > maxSlackMarkdownBlockChars {
			t.Fatalf("block %d exceeds %d chars: %d", i, maxSlackMarkdownBlockChars, len(b.Text))
		}
		if !utf8.ValidString(b.Text) {
			t.Fatalf("block %d contains invalid UTF-8", i)
		}
		if strings.Contains(b.Text, codeBlock) {
			foundCodeBlock = true
		}
		// Every block must have balanced fenced code blocks.
		if strings.Count(b.Text, "```")%2 != 0 {
			t.Fatalf("block %d has unbalanced code fences:\n%s", i, b.Text)
		}
	}
	if !foundCodeBlock {
		t.Fatalf("expected the fenced code block to remain completely intact in one block")
	}
}

func TestBuildSlackMarkdownBlocksSplitsOversizedFencedCodeBlock(t *testing.T) {
	// A single fenced code block larger than 12,000 chars should split cleanly with balanced fences.
	line := "const payload = \"0123456789abcdef0123456789abcdef0123456789abcdef\";\n"
	bigCode := "```ts\n" + strings.Repeat(line, 250) + "```"
	if len(bigCode) <= 12000 {
		t.Fatalf("fixture too short: %d", len(bigCode))
	}

	blocks := BuildSlackMarkdownBlocks(bigCode)
	if len(blocks) < 2 {
		t.Fatalf("expected >= 2 blocks for oversized code block, got %d", len(blocks))
	}
	for i, b := range blocks {
		if len(b.Text) > maxSlackMarkdownBlockChars {
			t.Fatalf("block %d exceeds limit: %d", i, len(b.Text))
		}
		if !strings.HasPrefix(b.Text, "```ts\n") || !strings.HasSuffix(b.Text, "\n```") {
			t.Fatalf("block %d did not preserve balanced ```ts ... ``` fences", i)
		}
	}
}

func TestSlackClientPostAndUpdateBlocksAndInvalidBlocksFallback(t *testing.T) {
	t.Run("sends_blocks_and_mrkdwn_fallback_text", func(t *testing.T) {
		var gotPost map[string]any
		var gotUpdate map[string]any
		srv := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
			var body map[string]any
			if err := json.NewDecoder(r.Body).Decode(&body); err != nil {
				t.Errorf("decode request: %v", err)
			}
			switch r.URL.Path {
			case "/chat.postMessage":
				gotPost = body
				_ = json.NewEncoder(w).Encode(map[string]any{"ok": true, "ts": "1700000001.000100"})
			case "/chat.update":
				gotUpdate = body
				_ = json.NewEncoder(w).Encode(map[string]any{"ok": true})
			default:
				http.NotFound(w, r)
			}
		}))
		defer srv.Close()

		client := NewSlackClient(srv.URL, "xoxb-bot", "", "xoxp-user", srv.Client())
		md := "## Release\n\nShip **v2** via [docs](https://example.com)!"

		ts, kind, err := client.PostMessage(context.Background(), PostMessageRequest{
			Channel:  "C123",
			Text:     md,
			Username: "Gian Bot",
		})
		if err != nil {
			t.Fatalf("PostMessage error: %v", err)
		}
		if ts != "1700000001.000100" || kind != TokenKindBot {
			t.Fatalf("unexpected post result: ts=%q kind=%q", ts, kind)
		}
		if gotPost["text"] != "*Release*\n\nShip *v2* via <https://example.com|docs>!" {
			t.Fatalf("unexpected mrkdwn fallback text: %#v", gotPost["text"])
		}
		blocks, ok := gotPost["blocks"].([]any)
		if !ok || len(blocks) != 1 {
			t.Fatalf("expected 1 markdown block, got %#v", gotPost["blocks"])
		}
		blk := blocks[0].(map[string]any)
		if blk["type"] != "markdown" || blk["text"] != md {
			t.Fatalf("unexpected block payload: %#v", blk)
		}

		updatedMD := "Updated **body** with ~~old~~"
		if err := client.UpdateMessage(context.Background(), UpdateMessageRequest{
			Channel: "C123",
			TS:      ts,
			Text:    updatedMD,
		}); err != nil {
			t.Fatalf("UpdateMessage error: %v", err)
		}
		if gotUpdate["text"] != "Updated *body* with ~old~" {
			t.Fatalf("unexpected update mrkdwn text: %#v", gotUpdate["text"])
		}
		updBlocks, ok := gotUpdate["blocks"].([]any)
		if !ok || len(updBlocks) != 1 {
			t.Fatalf("expected 1 update markdown block, got %#v", gotUpdate["blocks"])
		}
		if updBlocks[0].(map[string]any)["text"] != updatedMD {
			t.Fatalf("unexpected update block text: %#v", updBlocks[0])
		}
	})

	t.Run("automatic_fallback_on_invalid_blocks", func(t *testing.T) {
		var postCalls atomic.Int32
		var updateCalls atomic.Int32
		var lastPost map[string]any
		var lastUpdate map[string]any

		srv := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
			var body map[string]any
			if err := json.NewDecoder(r.Body).Decode(&body); err != nil {
				t.Errorf("decode request: %v", err)
			}
			_, hasBlocks := body["blocks"]
			switch r.URL.Path {
			case "/chat.postMessage":
				postCalls.Add(1)
				lastPost = body
				if hasBlocks {
					_ = json.NewEncoder(w).Encode(map[string]any{"ok": false, "error": "invalid_blocks"})
					return
				}
				_ = json.NewEncoder(w).Encode(map[string]any{"ok": true, "ts": "1700000002.000200"})
			case "/chat.update":
				updateCalls.Add(1)
				lastUpdate = body
				if hasBlocks {
					_ = json.NewEncoder(w).Encode(map[string]any{"ok": false, "error": "invalid_blocks_format"})
					return
				}
				_ = json.NewEncoder(w).Encode(map[string]any{"ok": true})
			default:
				http.NotFound(w, r)
			}
		}))
		defer srv.Close()

		client := NewSlackClient(srv.URL, "xoxb-bot", "", "xoxp-user", srv.Client())
		ts, kind, err := client.PostMessage(context.Background(), PostMessageRequest{
			Channel:      "C123",
			Text:         "Hello **fallback** [link](https://example.com)",
			UseUserToken: true,
		})
		if err != nil {
			t.Fatalf("expected PostMessage fallback to succeed, got error: %v", err)
		}
		if ts != "1700000002.000200" || kind != TokenKindUser {
			t.Fatalf("unexpected fallback post result: ts=%q kind=%q", ts, kind)
		}
		if postCalls.Load() != 2 {
			t.Fatalf("expected 2 post calls (initial + fallback), got %d", postCalls.Load())
		}
		if _, hasBlocks := lastPost["blocks"]; hasBlocks {
			t.Fatalf("fallback post should omit blocks, got %#v", lastPost["blocks"])
		}
		if lastPost["text"] != "Hello *fallback* <https://example.com|link>" {
			t.Fatalf("unexpected fallback post text: %#v", lastPost["text"])
		}

		if err := client.UpdateMessage(context.Background(), UpdateMessageRequest{
			Channel:      "C123",
			TS:           ts,
			Text:         "Edited **fallback**",
			UseUserToken: true,
		}); err != nil {
			t.Fatalf("expected UpdateMessage fallback to succeed, got error: %v", err)
		}
		if updateCalls.Load() != 2 {
			t.Fatalf("expected 2 update calls (initial + fallback), got %d", updateCalls.Load())
		}
		if _, hasBlocks := lastUpdate["blocks"]; hasBlocks {
			t.Fatalf("fallback update should omit blocks, got %#v", lastUpdate["blocks"])
		}
		if lastUpdate["text"] != "Edited *fallback*" {
			t.Fatalf("unexpected fallback update text: %#v", lastUpdate["text"])
		}
	})
}

func TestSlackMrkdwnToMarkdownAndMentions(t *testing.T) {
	tests := []struct {
		name string
		in   string
		want string
	}{
		{
			name: "labeled_and_bare_slack_links",
			in:   "Read <https://example.com/docs|the docs> or <https://example.com/raw> and <https://example.com/same|https://example.com/same>",
			want: "Read [the docs](https://example.com/docs) or https://example.com/raw and https://example.com/same",
		},
		{
			name: "html_entities_in_text_and_links",
			in:   "Check <https://example.com?a=1&amp;b=2|A &amp; B> when x &lt; y &amp;&amp; y &gt; z (&amp;lt;)",
			want: "Check [A & B](https://example.com?a=1&b=2) when x < y && y > z (&lt;)",
		},
		{
			name: "escaped_angle_brackets_not_linkified",
			in:   "Literal &lt;https://example.com&gt; stays literal",
			want: "Literal <https://example.com> stays literal",
		},
		{
			name: "code_blocks_and_inline_code_preserved",
			in:   "Use `<https://example.com|inline>` and:\n```go\n// <https://example.com|fenced> &amp; raw\n```\nAnd <https://example.com|outside>",
			want: "Use `<https://example.com|inline>` and:\n```go\n// <https://example.com|fenced> &amp; raw\n```\nAnd [outside](https://example.com)",
		},
	}

	for _, tc := range tests {
		t.Run(tc.name, func(t *testing.T) {
			got := SlackMrkdwnToMarkdown(tc.in)
			if got != tc.want {
				t.Fatalf("SlackMrkdwnToMarkdown mismatch:\n  in:   %q\n  got:  %q\n  want: %q", tc.in, got, tc.want)
			}
		})
	}

	// Verify @handle / @DisplayName mention resolution works cleanly after reverse formatting.
	members := []MemberProfile{
		{ID: "bot-gian", Kind: c.Bot, Handle: "gian", DisplayName: "Gian 0.8.X"},
		{ID: "bot-ops", Kind: c.Bot, Handle: "ops-bot", DisplayName: "Ops Bot"},
	}
	slackText := "Hey @Gian 0.8.X &amp; @ops-bot please inspect <https://example.com/pr/1|PR #1>"
	converted := SlackMrkdwnToMarkdown(slackText)
	wantConverted := "Hey @Gian 0.8.X & @ops-bot please inspect [PR #1](https://example.com/pr/1)"
	if converted != wantConverted {
		t.Fatalf("unexpected converted text: got %q, want %q", converted, wantConverted)
	}
	mentions := ParseMentions(converted, members)
	if len(mentions) != 2 || mentions[0].ID != "bot-gian" || mentions[1].ID != "bot-ops" {
		t.Fatalf("expected both mentions resolved, got %+v", mentions)
	}
}
