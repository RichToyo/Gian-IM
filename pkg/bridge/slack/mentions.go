package slack

import (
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
