package slack

import (
	"fmt"
	"regexp"
	"strings"
	"unicode"
	"unicode/utf8"
)

// maxSlackMarkdownBlockChars stays safely below Slack's 12,000-character limit per markdown block.
const maxSlackMarkdownBlockChars = 11500

// MarkdownBlock represents a Slack Block Kit markdown block.
type MarkdownBlock struct {
	Type string `json:"type"`
	Text string `json:"text"`
}

// BuildSlackMarkdownBlocks converts standard GFM Markdown into one or more Slack Block Kit
// markdown blocks, splitting along paragraph/line boundaries when content exceeds
// maxSlackMarkdownBlockChars while keeping fenced code blocks intact.
func BuildSlackMarkdownBlocks(md string) []MarkdownBlock {
	normalized := normalizeNewlines(md)
	if strings.TrimSpace(normalized) == "" {
		return nil
	}
	chunks := splitMarkdownChunks(normalized, maxSlackMarkdownBlockChars)
	if len(chunks) == 0 {
		return nil
	}
	blocks := make([]MarkdownBlock, 0, len(chunks))
	for _, ch := range chunks {
		if strings.TrimSpace(ch) == "" {
			continue
		}
		blocks = append(blocks, MarkdownBlock{
			Type: "markdown",
			Text: ch,
		})
	}
	if len(blocks) == 0 {
		return nil
	}
	return blocks
}

func normalizeNewlines(s string) string {
	s = strings.ReplaceAll(s, "\r\n", "\n")
	s = strings.ReplaceAll(s, "\r", "\n")
	return s
}

type mdSegment struct {
	isCode    bool
	fenceChar byte
	fenceLen  int
	fenceOpen string // full opening fence line, e.g. "```go"
	fenceClose string // closing fence line, e.g. "```"
	text      string
}

// parseFencedSegments splits text into alternating normal-text and fenced-code-block segments.
func parseFencedSegments(s string) []mdSegment {
	lines := strings.Split(s, "\n")
	var segs []mdSegment
	var cur []string

	flushNormal := func() {
		if len(cur) == 0 {
			return
		}
		segs = append(segs, mdSegment{
			isCode: false,
			text:   strings.Join(cur, "\n"),
		})
		cur = nil
	}

	for i := 0; i < len(lines); i++ {
		if fChar, fLen, ok := parseFenceOpen(lines[i]); ok {
			flushNormal()
			openLine := lines[i]
			codeLines := []string{openLine}
			closed := false
			closeLine := strings.Repeat(string(fChar), fLen)
			for j := i + 1; j < len(lines); j++ {
				codeLines = append(codeLines, lines[j])
				if isFenceClose(lines[j], fChar, fLen) {
					closeLine = strings.TrimSpace(lines[j])
					i = j
					closed = true
					break
				}
			}
			if !closed {
				i = len(lines) - 1
			}
			segs = append(segs, mdSegment{
				isCode:     true,
				fenceChar:  fChar,
				fenceLen:   fLen,
				fenceOpen:  openLine,
				fenceClose: closeLine,
				text:       strings.Join(codeLines, "\n"),
			})
			continue
		}
		cur = append(cur, lines[i])
	}
	flushNormal()
	return segs
}

func parseFenceOpen(line string) (byte, int, bool) {
	spaces := 0
	for spaces < len(line) && line[spaces] == ' ' && spaces < 3 {
		spaces++
	}
	rest := line[spaces:]
	if len(rest) < 3 {
		return 0, 0, false
	}
	ch := rest[0]
	if ch != '`' && ch != '~' {
		return 0, 0, false
	}
	n := 0
	for n < len(rest) && rest[n] == ch {
		n++
	}
	if n < 3 {
		return 0, 0, false
	}
	// CommonMark: backtick fence info strings cannot contain backticks.
	if ch == '`' && strings.ContainsRune(rest[n:], '`') {
		return 0, 0, false
	}
	return ch, n, true
}

func isFenceClose(line string, fenceChar byte, minLen int) bool {
	spaces := 0
	for spaces < len(line) && line[spaces] == ' ' && spaces < 3 {
		spaces++
	}
	rest := line[spaces:]
	n := 0
	for n < len(rest) && rest[n] == fenceChar {
		n++
	}
	if n < minLen {
		return false
	}
	return strings.TrimSpace(rest[n:]) == ""
}

// splitMarkdownChunks splits normalized Markdown into chunks <= maxChars.
// It preserves paragraph boundaries where possible and keeps fenced code blocks intact.
func splitMarkdownChunks(s string, maxChars int) []string {
	if len(s) <= maxChars {
		return []string{s}
	}

	segs := parseFencedSegments(s)
	var chunks []string
	var cur strings.Builder

	flush := func() {
		if cur.Len() == 0 {
			return
		}
		out := strings.Trim(cur.String(), "\n")
		if out != "" {
			chunks = append(chunks, out)
		}
		cur.Reset()
	}

	appendWithSep := func(piece, sep string) {
		if cur.Len() == 0 {
			cur.WriteString(piece)
			return
		}
		if cur.Len()+len(sep)+len(piece) <= maxChars {
			cur.WriteString(sep)
			cur.WriteString(piece)
			return
		}
		flush()
		cur.WriteString(piece)
	}

	for _, seg := range segs {
		if seg.isCode {
			if len(seg.text) <= maxChars {
				appendWithSep(seg.text, "\n")
				continue
			}
			// Oversized single fenced code block: split cleanly while closing/reopening fences.
			flush()
			chunks = append(chunks, splitOversizedCodeBlock(seg, maxChars)...)
			continue
		}

		// Split normal segment into paragraphs separated by blank lines.
		paragraphs := splitParagraphs(seg.text)
		for _, para := range paragraphs {
			if para == "" {
				continue
			}
			if len(para) <= maxChars {
				sep := "\n\n"
				if cur.Len() == 0 {
					sep = ""
				}
				appendWithSep(para, sep)
				continue
			}
			// Paragraph exceeds maxChars: split by lines.
			lines := strings.Split(para, "\n")
			for _, line := range lines {
				if len(line) <= maxChars {
					appendWithSep(line, "\n")
					continue
				}
				// Single line exceeds maxChars: split at rune/space boundaries.
				flush()
				chunks = append(chunks, splitLongLine(line, maxChars)...)
			}
		}
	}
	flush()
	return chunks
}

func splitParagraphs(s string) []string {
	lines := strings.Split(s, "\n")
	var paras []string
	var cur []string
	for _, line := range lines {
		if strings.TrimSpace(line) == "" {
			if len(cur) > 0 {
				paras = append(paras, strings.Join(cur, "\n"))
				cur = nil
			}
			continue
		}
		cur = append(cur, line)
	}
	if len(cur) > 0 {
		paras = append(paras, strings.Join(cur, "\n"))
	}
	return paras
}

func splitOversizedCodeBlock(seg mdSegment, maxChars int) []string {
	lines := strings.Split(seg.text, "\n")
	if len(lines) <= 2 {
		return splitLongLine(seg.text, maxChars)
	}
	openFence := seg.fenceOpen
	closeFence := seg.fenceClose
	inner := lines[1:]
	if len(inner) > 0 && isFenceClose(inner[len(inner)-1], seg.fenceChar, seg.fenceLen) {
		inner = inner[:len(inner)-1]
	}

	overhead := len(openFence) + 1 + 1 + len(closeFence)
	bodyLimit := maxChars - overhead
	if bodyLimit < 64 {
		return splitLongLine(seg.text, maxChars)
	}

	var out []string
	var cur strings.Builder
	flushCode := func() {
		if cur.Len() == 0 {
			return
		}
		out = append(out, openFence+"\n"+cur.String()+"\n"+closeFence)
		cur.Reset()
	}

	for _, line := range inner {
		if len(line) > bodyLimit {
			flushCode()
			for _, part := range splitLongLine(line, bodyLimit) {
				out = append(out, openFence+"\n"+part+"\n"+closeFence)
			}
			continue
		}
		if cur.Len() == 0 {
			cur.WriteString(line)
			continue
		}
		if cur.Len()+1+len(line) <= bodyLimit {
			cur.WriteByte('\n')
			cur.WriteString(line)
			continue
		}
		flushCode()
		cur.WriteString(line)
	}
	flushCode()
	return out
}

func splitLongLine(line string, maxChars int) []string {
	if maxChars <= 0 || len(line) <= maxChars {
		return []string{line}
	}
	var parts []string
	for len(line) > maxChars {
		cut := maxChars
		// Back off to a valid UTF-8 rune start.
		for cut > 0 && !utf8.RuneStart(line[cut]) {
			cut--
		}
		if cut == 0 {
			_, size := utf8.DecodeRuneInString(line)
			cut = size
		}
		// Prefer splitting on whitespace if one exists in the latter half.
		if sp := strings.LastIndexByte(line[:cut], ' '); sp > cut/2 {
			parts = append(parts, line[:sp])
			line = strings.TrimLeft(line[sp+1:], " ")
			continue
		}
		parts = append(parts, line[:cut])
		line = line[cut:]
	}
	if line != "" {
		parts = append(parts, line)
	}
	return parts
}

// --- GFM Markdown -> Slack mrkdwn ---

var (
	reSlackSpecialToken = regexp.MustCompile(`<([@#!]?[A-Za-z0-9._:/?&=+%~-]+(?:\|[^>\n]*)?)>`)
	reMarkdownImage     = regexp.MustCompile(`!\[([^\]]*)\]\(([^)\s]+)\)`)
	reMarkdownLink      = regexp.MustCompile(`\[([^\]]+)\]\(([^)\s]+)\)`)
	reBareURL           = regexp.MustCompile(`https?://[^\s<>()]+(?:\([^\s<>()]*\)[^\s<>()]*)*`)
	reHeadingLine       = regexp.MustCompile(`^(\s{0,3})#{1,6}[ \t]+(.+?)[ \t]*#*[ \t]*$`)
	reBlockquotePrefix  = regexp.MustCompile(`^(\s{0,3}(?:>[ \t]?)+)(.*)$`)
)

// MarkdownToSlackMrkdwn converts standard GFM Markdown into Slack mrkdwn suitable for
// notification previews, accessibility, and fallback when Block Kit markdown blocks are rejected.
func MarkdownToSlackMrkdwn(md string) string {
	if md == "" {
		return ""
	}
	normalized := normalizeNewlines(md)
	segs := parseFencedSegments(normalized)

	var out strings.Builder
	for i, seg := range segs {
		if i > 0 {
			out.WriteByte('\n')
		}
		if seg.isCode {
			out.WriteString(seg.text)
			continue
		}
		out.WriteString(convertNormalMarkdownToMrkdwn(seg.text))
	}
	return out.String()
}

type placeholderStore struct {
	prefix string
	items  []string
}

func newPlaceholderStore(input string) *placeholderStore {
	prefix := "\x00SLKPH"
	for strings.Contains(input, prefix) {
		prefix += "_"
	}
	return &placeholderStore{prefix: prefix}
}

func (p *placeholderStore) add(val string) string {
	idx := len(p.items)
	p.items = append(p.items, val)
	return fmt.Sprintf("%s%d\x00", p.prefix, idx)
}

func (p *placeholderStore) restore(s string) string {
	for i := len(p.items) - 1; i >= 0; i-- {
		token := fmt.Sprintf("%s%d\x00", p.prefix, i)
		s = strings.ReplaceAll(s, token, p.items[i])
	}
	return s
}

func convertNormalMarkdownToMrkdwn(s string) string {
	ph := newPlaceholderStore(s)

	// 1. Protect inline code spans (`...` or ``...``) verbatim.
	s = protectInlineCode(s, ph)

	// 2. Protect existing Slack tokens (<@U...>, <#C...|name>, <!here>, <https://...|...>).
	s = reSlackSpecialToken.ReplaceAllStringFunc(s, func(match string) string {
		inner := match[1 : len(match)-1]
		if isSlackTokenInner(inner) {
			return ph.add(match)
		}
		return match
	})

	// 3. Convert Markdown images ![alt](url) -> <url|alt> (or <url>).
	s = reMarkdownImage.ReplaceAllStringFunc(s, func(match string) string {
		sub := reMarkdownImage.FindStringSubmatch(match)
		if len(sub) != 3 {
			return match
		}
		alt := strings.TrimSpace(sub[1])
		href := sub[2]
		if alt == "" {
			return ph.add("<" + href + ">")
		}
		return ph.add("<" + href + "|" + escapeSlackMrkdwnText(alt) + ">")
	})

	// 4. Convert Markdown links [label](url) -> <url|label>.
	s = reMarkdownLink.ReplaceAllStringFunc(s, func(match string) string {
		sub := reMarkdownLink.FindStringSubmatch(match)
		if len(sub) != 3 {
			return match
		}
		label := sub[1]
		href := sub[2]
		return ph.add("<" + href + "|" + escapeSlackMrkdwnText(label) + ">")
	})

	// 5. Protect bare URLs so underscores/asterisks/ampersands inside URLs are never mangled.
	s = reBareURL.ReplaceAllStringFunc(s, func(match string) string {
		trimmed, suffix := trimURLTrailingPunct(match)
		if trimmed == "" {
			return match
		}
		return ph.add(trimmed) + suffix
	})

	// 6. Process line-by-line for blockquotes, headings, and HTML entity escaping.
	lines := strings.Split(s, "\n")
	for i, line := range lines {
		lines[i] = convertLineToMrkdwn(line)
	}
	s = strings.Join(lines, "\n")

	// 7. Restore protected placeholders in reverse order.
	return ph.restore(s)
}

func isSlackTokenInner(inner string) bool {
	if inner == "" {
		return false
	}
	if strings.HasPrefix(inner, "@") || strings.HasPrefix(inner, "#") || strings.HasPrefix(inner, "!") {
		return true
	}
	lower := strings.ToLower(inner)
	return strings.HasPrefix(lower, "http://") || strings.HasPrefix(lower, "https://") || strings.HasPrefix(lower, "mailto:")
}

func protectInlineCode(s string, ph *placeholderStore) string {
	var out strings.Builder
	i := 0
	for i < len(s) {
		if s[i] != '`' {
			out.WriteByte(s[i])
			i++
			continue
		}
		// Count opening backticks.
		tickCount := 0
		for i+tickCount < len(s) && s[i+tickCount] == '`' {
			tickCount++
		}
		delim := s[i : i+tickCount]
		searchStart := i + tickCount
		closeRel := -1
		for pos := searchStart; pos < len(s); {
			idx := strings.Index(s[pos:], delim)
			if idx < 0 {
				break
			}
			abs := pos + idx
			// Ensure exact match (not part of a longer backtick run).
			after := abs + tickCount
			if (abs == searchStart || s[abs-1] != '`') && (after == len(s) || s[after] != '`') {
				closeRel = after
				break
			}
			pos = abs + 1
		}
		if closeRel < 0 {
			// Unclosed backtick run: treat as literal.
			out.WriteString(delim)
			i += tickCount
			continue
		}
		span := s[i:closeRel]
		// Inline code spans do not cross blank lines.
		if strings.Contains(span, "\n\n") {
			out.WriteString(delim)
			i += tickCount
			continue
		}
		out.WriteString(ph.add(span))
		i = closeRel
	}
	return out.String()
}

func trimURLTrailingPunct(raw string) (string, string) {
	end := len(raw)
	for end > 0 {
		ch := raw[end-1]
		switch ch {
		case '.', ',', ';', ':', '!', '?':
			end--
		case ')':
			// Only strip ')' if unbalanced inside the URL.
			if strings.Count(raw[:end], "(") < strings.Count(raw[:end], ")") {
				end--
			} else {
				return raw[:end], raw[end:]
			}
		default:
			return raw[:end], raw[end:]
		}
	}
	return raw[:end], raw[end:]
}

func escapeSlackMrkdwnText(s string) string {
	s = strings.ReplaceAll(s, "&", "&amp;")
	s = strings.ReplaceAll(s, "<", "&lt;")
	s = strings.ReplaceAll(s, ">", "&gt;")
	return s
}

func convertLineToMrkdwn(line string) string {
	// Preserve leading blockquote '>' markers unescaped.
	if sub := reBlockquotePrefix.FindStringSubmatch(line); len(sub) == 3 {
		prefix := sub[1]
		rest := convertLineBodyToMrkdwn(sub[2])
		return prefix + rest
	}
	return convertLineBodyToMrkdwn(line)
}

func convertLineBodyToMrkdwn(body string) string {
	// Headings: ^#{1,6}\s+(.+)$ -> *heading*
	if sub := reHeadingLine.FindStringSubmatch(body); len(sub) == 3 {
		indent := sub[1]
		content := escapeSlackMrkdwnText(sub[2])
		content = convertInlineFormatting(content)
		// Avoid double wrapping if the entire heading was already bolded.
		trimmed := strings.TrimSpace(content)
		if len(trimmed) >= 2 && strings.HasPrefix(trimmed, "*") && strings.HasSuffix(trimmed, "*") && !strings.Contains(trimmed[1:len(trimmed)-1], "*") {
			return indent + trimmed
		}
		return indent + "*" + trimmed + "*"
	}

	escaped := escapeSlackMrkdwnText(body)
	return convertInlineFormatting(escaped)
}

func convertInlineFormatting(s string) string {
	// Protect bold-italic ***text*** first -> placeholder-free marker or direct pass.
	// Order:
	// 1. ***bold italic*** -> *_bold italic_* (using temporary sentinel so later passes don't re-match)
	// 2. **bold** and __bold__ -> temporary bold sentinel
	// 3. *italic* -> _italic_
	// 4. ~~strike~~ -> ~strike~
	// 5. Restore bold sentinels with CJK boundary spacing.
	const (
		boldOpen  = "\x01BO\x01"
		boldClose = "\x01BC\x01"
	)

	// Step 1: ***text*** -> boldOpen + _text_ + boldClose
	s = replaceDelimited(s, "***", false, func(inner string) string {
		return boldOpen + "_" + inner + "_" + boldClose
	})

	// Step 2: **text** -> boldOpen + text + boldClose
	s = replaceDelimited(s, "**", false, func(inner string) string {
		return boldOpen + inner + boldClose
	})

	// Step 3: __text__ -> boldOpen + text + boldClose (only outside word identifiers)
	s = replaceDelimited(s, "__", true, func(inner string) string {
		return boldOpen + inner + boldClose
	})

	// Step 4: *italic* -> _italic_ (avoid list bullets "* item" and math "2 * 3 * 4")
	s = replaceDelimited(s, "*", false, func(inner string) string {
		return "_" + inner + "_"
	})

	// Step 5: ~~strike~~ -> ~strike~ (with CJK boundary spacing)
	s = replaceDelimitedWithCJKSpacing(s, "~~", "~")

	// Step 6: Replace boldOpen/boldClose with '*' and CJK boundary spacing.
	s = applyMarkerWithCJKSpacing(s, boldOpen, boldClose, "*")
	return s
}

func replaceDelimited(s, delim string, requireWordBoundary bool, wrap func(inner string) string) string {
	dLen := len(delim)
	if len(s) < dLen*2+1 {
		return s
	}
	var out strings.Builder
	i := 0
	for i < len(s) {
		if !strings.HasPrefix(s[i:], delim) {
			out.WriteByte(s[i])
			i++
			continue
		}
		// Reject if preceded by the same delimiter char (avoid partial matches).
		if i > 0 && s[i-1] == delim[0] {
			out.WriteByte(s[i])
			i++
			continue
		}
		if requireWordBoundary && i > 0 {
			prev, _ := utf8.DecodeLastRuneInString(s[:i])
			if isASCIIWordRune(prev) {
				out.WriteByte(s[i])
				i++
				continue
			}
		}
		start := i + dLen
		if start >= len(s) {
			out.WriteString(delim)
			break
		}
		// Opening delimiter must not be followed by whitespace or same delimiter char.
		firstRune, _ := utf8.DecodeRuneInString(s[start:])
		if unicode.IsSpace(firstRune) || s[start] == delim[0] {
			out.WriteString(delim)
			i = start
			continue
		}

		// Find matching closing delimiter on the same line.
		closeIdx := -1
		for pos := start; pos < len(s); {
			rel := strings.Index(s[pos:], delim)
			if rel < 0 {
				break
			}
			cand := pos + rel
			after := cand + dLen
			prevRune, _ := utf8.DecodeLastRuneInString(s[:cand])
			validClose := cand > start && !unicode.IsSpace(prevRune)
			if validClose && after < len(s) && s[after] == delim[0] {
				validClose = false
			}
			if validClose && requireWordBoundary && after < len(s) {
				nextRune, _ := utf8.DecodeRuneInString(s[after:])
				if isASCIIWordRune(nextRune) {
					validClose = false
				}
			}
			if validClose {
				closeIdx = cand
				break
			}
			pos = cand + 1
		}
		if closeIdx < 0 {
			out.WriteString(delim)
			i = start
			continue
		}
		inner := s[start:closeIdx]
		out.WriteString(wrap(inner))
		i = closeIdx + dLen
	}
	return out.String()
}

func replaceDelimitedWithCJKSpacing(s, delim, marker string) string {
	const (
		openTok  = "\x02SO\x02"
		closeTok = "\x02SC\x02"
	)
	s = replaceDelimited(s, delim, false, func(inner string) string {
		return openTok + inner + closeTok
	})
	return applyMarkerWithCJKSpacing(s, openTok, closeTok, marker)
}

func applyMarkerWithCJKSpacing(s, openTok, closeTok, marker string) string {
	if !strings.Contains(s, openTok) {
		return s
	}
	var out strings.Builder
	i := 0
	for i < len(s) {
		idx := strings.Index(s[i:], openTok)
		if idx < 0 {
			out.WriteString(s[i:])
			break
		}
		absOpen := i + idx
		out.WriteString(s[i:absOpen])
		contentStart := absOpen + len(openTok)
		closeRel := strings.Index(s[contentStart:], closeTok)
		if closeRel < 0 {
			out.WriteString(s[absOpen:])
			break
		}
		absClose := contentStart + closeRel
		inner := s[contentStart:absClose]
		afterClose := absClose + len(closeTok)

		// If directly touching a CJK character or CJK punctuation on the left, insert a space
		// so Slack's mrkdwn parser recognizes the opening marker.
		if out.Len() > 0 {
			prev, _ := utf8.DecodeLastRuneInString(out.String())
			if isCJKOrFullwidth(prev) {
				out.WriteByte(' ')
			}
		}

		out.WriteString(marker)
		out.WriteString(inner)
		out.WriteString(marker)

		// If directly touching a CJK character or CJK punctuation on the right, insert a space.
		if afterClose < len(s) {
			next, _ := utf8.DecodeRuneInString(s[afterClose:])
			if isCJKOrFullwidth(next) {
				out.WriteByte(' ')
			}
		}

		i = afterClose
	}
	return out.String()
}

func isASCIIWordRune(r rune) bool {
	return (r >= 'a' && r <= 'z') || (r >= 'A' && r <= 'Z') || (r >= '0' && r <= '9') || r == '_'
}

func isCJKOrFullwidth(r rune) bool {
	if unicode.Is(unicode.Han, r) || unicode.Is(unicode.Hiragana, r) || unicode.Is(unicode.Katakana, r) || unicode.Is(unicode.Hangul, r) {
		return true
	}
	// CJK symbols & punctuation (U+3000..U+303F) and halfwidth/fullwidth forms (U+FF00..U+FFEF).
	if (r >= 0x3000 && r <= 0x303F) || (r >= 0xFF00 && r <= 0xFFEF) {
		return true
	}
	return false
}

// --- Slack mrkdwn -> Gian-IM Markdown (Reverse Formatting) ---

var reSlackLink = regexp.MustCompile(`<((?:https?://|mailto:)[^>|]+)(?:\|([^>]*))?>`)

// SlackMrkdwnToMarkdown converts Slack-formatted links and HTML entities back to clean
// Markdown for Gian-IM while preserving fenced code blocks, inline code, and @mentions.
func SlackMrkdwnToMarkdown(text string) string {
	if text == "" {
		return ""
	}
	normalized := normalizeNewlines(text)
	segs := parseFencedSegments(normalized)

	var out strings.Builder
	for i, seg := range segs {
		if i > 0 {
			out.WriteByte('\n')
		}
		if seg.isCode {
			out.WriteString(seg.text)
			continue
		}
		out.WriteString(convertSlackNormalToMarkdown(seg.text))
	}
	return out.String()
}

func convertSlackNormalToMarkdown(s string) string {
	ph := newPlaceholderStore(s)

	// 1. Protect inline code spans verbatim.
	s = protectInlineCode(s, ph)

	// 2. Convert Slack links: <https://example.com|label> -> [label](https://example.com),
	//    <https://example.com> -> https://example.com.
	s = reSlackLink.ReplaceAllStringFunc(s, func(match string) string {
		sub := reSlackLink.FindStringSubmatch(match)
		if len(sub) != 3 {
			return match
		}
		rawURL := unescapeSlackEntities(sub[1])
		label := unescapeSlackEntities(sub[2])
		if label == "" || label == rawURL {
			if strings.HasPrefix(strings.ToLower(rawURL), "mailto:") && label == "" {
				return ph.add(strings.TrimPrefix(rawURL, "mailto:"))
			}
			return ph.add(rawURL)
		}
		return ph.add("[" + label + "](" + rawURL + ")")
	})

	// 3. Unescape Slack HTML entities (&lt;, &gt;, &amp;).
	s = unescapeSlackEntities(s)

	// 4. Restore protected spans.
	return ph.restore(s)
}

func unescapeSlackEntities(s string) string {
	s = strings.ReplaceAll(s, "&lt;", "<")
	s = strings.ReplaceAll(s, "&gt;", ">")
	s = strings.ReplaceAll(s, "&amp;", "&")
	return s
}
