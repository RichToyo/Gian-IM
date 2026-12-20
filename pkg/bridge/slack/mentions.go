package slack

import (
	"regexp"
	"sort"
	"strings"
	"unicode"
	"unicode/utf8"

	c "github.com/RichToyo/Gian-IM/pkg/contract"
)

type mentionCandidate struct {
	token  string
	lower  string
	member MemberProfile
}

// ParseMentions matches @DisplayName and @handle tokens in text against known Gian-IM members.
// Longer names are matched before shorter prefixes so names containing spaces and dots
// (such as "@Gian 0.8.X") resolve accurately.
func ParseMentions(text string, members []MemberProfile) []c.Actor {
	if text == "" || len(members) == 0 {
		return nil
	}
	candidates := make([]mentionCandidate, 0, len(members)*2)
	for _, m := range members {
		if strings.TrimSpace(m.ID) == "" {
			continue
		}
		if dn := strings.TrimSpace(m.DisplayName); dn != "" {
			candidates = append(candidates, mentionCandidate{
				token:  dn,
				lower:  strings.ToLower(dn),
				member: m,
			})
		}
		if h := strings.TrimSpace(m.Handle); h != "" && !strings.EqualFold(h, strings.TrimSpace(m.DisplayName)) {
			candidates = append(candidates, mentionCandidate{
				token:  h,
				lower:  strings.ToLower(h),
				member: m,
			})
		}
	}
	// Longest token first to avoid matching "@Gian" before "@Gian 0.8.X".
	sort.SliceStable(candidates, func(i, j int) bool {
		if len(candidates[i].lower) != len(candidates[j].lower) {
			return len(candidates[i].lower) > len(candidates[j].lower)
		}
		return candidates[i].lower < candidates[j].lower
	})

	lowerText := strings.ToLower(text)
	seen := make(map[string]struct{})
	var mentions []c.Actor

	for i := 0; i < len(lowerText); i++ {
		if lowerText[i] != '@' {
			continue
		}
		// Ignore '@' inside emails or words (e.g. user@example.com).
		if i > 0 {
			prev, _ := utf8.DecodeLastRuneInString(lowerText[:i])
			if unicode.IsLetter(prev) || unicode.IsDigit(prev) || prev == '_' {
				continue
			}
		}
		rest := lowerText[i+1:]
		for _, cand := range candidates {
			if !strings.HasPrefix(rest, cand.lower) {
				continue
			}
			afterIdx := len(cand.lower)
			if afterIdx < len(rest) {
				nextRune, _ := utf8.DecodeRuneInString(rest[afterIdx:])
				if isMentionWordContinue(nextRune) {
					continue
				}
			}
			if _, ok := seen[cand.member.ID]; !ok {
				seen[cand.member.ID] = struct{}{}
				mentions = append(mentions, cand.member.Actor())
			}
			i += afterIdx // advance past matched mention
			break
		}
	}
	return mentions
}

func isMentionWordContinue(r rune) bool {
	return unicode.IsLetter(r) || unicode.IsDigit(r) || r == '_' || r == '-'
}

var reSlackUserMention = regexp.MustCompile(`<@([A-Za-z0-9_]+)(?:\|[^>]*)?>`)

type slackBotMentionTarget struct {
	actor c.Actor
	label string
}

// RewriteSlackUserMentions replaces native Slack <@U_BOT_USER_ID> mentions for configured
// per-bot apps with @DisplayName (or @handle) outside code blocks/spans, and returns the
// matched Gian-IM bot actors.
func RewriteSlackUserMentions(text string, members []MemberProfile, botApps []BotAppConfig) (string, []c.Actor) {
	if text == "" || len(botApps) == 0 {
		return text, nil
	}
	membersByID := make(map[string]MemberProfile, len(members))
	for _, m := range members {
		if strings.TrimSpace(m.ID) != "" {
			membersByID[m.ID] = m
		}
	}
	bySlackUser := make(map[string]slackBotMentionTarget, len(botApps))
	for _, ba := range botApps {
		uid := strings.TrimSpace(ba.SlackBotUserID)
		mid := strings.TrimSpace(ba.GianMemberID)
		if uid == "" || mid == "" {
			continue
		}
		prof, ok := membersByID[mid]
		if !ok {
			prof = MemberProfile{
				ID:          mid,
				Kind:        c.Bot,
				DisplayName: strings.TrimSpace(ba.DisplayName),
			}
		} else if prof.Kind == "" {
			prof.Kind = c.Bot
		}
		label := strings.TrimSpace(prof.DisplayName)
		if label == "" {
			label = strings.TrimSpace(ba.DisplayName)
		}
		if label == "" {
			label = strings.TrimSpace(prof.Handle)
		}
		if label == "" {
			label = mid
		}
		bySlackUser[uid] = slackBotMentionTarget{
			actor: prof.Actor(),
			label: label,
		}
	}
	if len(bySlackUser) == 0 {
		return text, nil
	}

	seen := make(map[string]struct{})
	var actors []c.Actor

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
		ph := newPlaceholderStore(seg.text)
		s := protectInlineCode(seg.text, ph)
		s = reSlackUserMention.ReplaceAllStringFunc(s, func(match string) string {
			sub := reSlackUserMention.FindStringSubmatch(match)
			if len(sub) < 2 {
				return match
			}
			target, ok := bySlackUser[sub[1]]
			if !ok {
				return match
			}
			if _, exists := seen[target.actor.ID]; !exists {
				seen[target.actor.ID] = struct{}{}
				actors = append(actors, target.actor)
			}
			return "@" + target.label
		})
		out.WriteString(ph.restore(s))
	}
	return out.String(), actors
}

// ResolveSlackMentions converts a Slack message body into Gian-IM Markdown and extracts
// all mentioned Gian-IM actors from both native <@U_BOT_USER_ID> mentions and plain @Name/@handle mentions.
func ResolveSlackMentions(slackText string, members []MemberProfile, botApps []BotAppConfig) (string, []c.Actor) {
	rewritten, nativeActors := RewriteSlackUserMentions(slackText, members, botApps)
	body := SlackMrkdwnToMarkdown(rewritten)
	textActors := ParseMentions(body, members)
	return body, mergeActors(nativeActors, textActors)
}

func mergeActors(groups ...[]c.Actor) []c.Actor {
	seen := make(map[string]struct{})
	var out []c.Actor
	for _, g := range groups {
		for _, a := range g {
			if strings.TrimSpace(a.ID) == "" {
				continue
			}
			if _, ok := seen[a.ID]; ok {
				continue
			}
			seen[a.ID] = struct{}{}
			out = append(out, a)
		}
	}
	return out
}

type outboundMentionCandidate struct {
	lower       string
	slackUserID string
}

// RewriteGianMentionsForSlack replaces @DisplayName and @handle mentions in Gian-IM text
// with native Slack <@U_BOT_USER_ID> mentions for bots that have a configured SlackBotUserID,
// leaving fenced code blocks and inline code spans untouched.
func RewriteGianMentionsForSlack(text string, members []MemberProfile, botApps []BotAppConfig) string {
	if text == "" || len(botApps) == 0 {
		return text
	}
	membersByID := make(map[string]MemberProfile, len(members))
	for _, m := range members {
		if strings.TrimSpace(m.ID) != "" {
			membersByID[m.ID] = m
		}
	}
	var candidates []outboundMentionCandidate
	seenTok := make(map[string]struct{})
	addCand := func(tok, slackUserID string) {
		tok = strings.TrimSpace(tok)
		if tok == "" {
			return
		}
		lower := strings.ToLower(tok)
		if _, ok := seenTok[lower]; ok {
			return
		}
		seenTok[lower] = struct{}{}
		candidates = append(candidates, outboundMentionCandidate{
			lower:       lower,
			slackUserID: slackUserID,
		})
	}
	for _, ba := range botApps {
		uid := strings.TrimSpace(ba.SlackBotUserID)
		mid := strings.TrimSpace(ba.GianMemberID)
		if uid == "" || mid == "" {
			continue
		}
		if prof, ok := membersByID[mid]; ok {
			addCand(prof.DisplayName, uid)
			addCand(prof.Handle, uid)
		}
		addCand(ba.DisplayName, uid)
	}
	if len(candidates) == 0 {
		return text
	}
	sort.SliceStable(candidates, func(i, j int) bool {
		if len(candidates[i].lower) != len(candidates[j].lower) {
			return len(candidates[i].lower) > len(candidates[j].lower)
		}
		return candidates[i].lower < candidates[j].lower
	})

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
		ph := newPlaceholderStore(seg.text)
		s := protectInlineCode(seg.text, ph)
		s = rewriteNormalMentionsForSlack(s, candidates)
		out.WriteString(ph.restore(s))
	}
	return out.String()
}

func rewriteNormalMentionsForSlack(s string, candidates []outboundMentionCandidate) string {
	lowerText := strings.ToLower(s)
	var out strings.Builder
	out.Grow(len(s))

	i := 0
	for i < len(s) {
		if s[i] != '@' {
			out.WriteByte(s[i])
			i++
			continue
		}
		if i > 0 {
			prev, _ := utf8.DecodeLastRuneInString(s[:i])
			if unicode.IsLetter(prev) || unicode.IsDigit(prev) || prev == '_' {
				out.WriteByte(s[i])
				i++
				continue
			}
		}
		restLower := lowerText[i+1:]
		matched := false
		for _, cand := range candidates {
			if !strings.HasPrefix(restLower, cand.lower) {
				continue
			}
			afterIdx := len(cand.lower)
			if afterIdx < len(restLower) {
				nextRune, _ := utf8.DecodeRuneInString(restLower[afterIdx:])
				if isMentionWordContinue(nextRune) {
					continue
				}
			}
			out.WriteString("<@" + cand.slackUserID + ">")
			i += 1 + afterIdx
			matched = true
			break
		}
		if !matched {
			out.WriteByte(s[i])
			i++
		}
	}
	return out.String()
}
