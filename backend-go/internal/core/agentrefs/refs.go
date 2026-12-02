// Package agentrefs implements image reference parsing, @mention rewriting, and streaming <ref/> tag stripping for the Agent subsystem.
package agentrefs

import (
	"fmt"
	"regexp"
	"strconv"
	"strings"
	"unicode"
	"unicode/utf8"
)

const (
	PromptSummaryChars = 1200
	maxHeldTagChars    = 200
)

var (
	labelPatternStr = `round-\d+-(?:image|input)-\d+`
	labelRe         = regexp.MustCompile(`^` + labelPatternStr + `$`)
	refTagRe        = regexp.MustCompile(`<ref\s+id="(` + labelPatternStr + `)"\s*/>`)
	anyRefTagRe     = regexp.MustCompile(`<(?:removed_)?ref\b[^>]*>`)
	// RE2-compatible matchers: negative lookahead/lookbehind enforced in Go helpers below.
	mentionCanonicalOrChineseRe = regexp.MustCompile(`@(` + labelPatternStr + `)|@第?(\d{1,10})轮图(\d{1,10})`)
	branchChineseMentionRe      = regexp.MustCompile(`@第?(\d+)轮图(\d+)`)
)

// OutputLabel formats the canonical label `round-N-image-M`.
func OutputLabel(roundNo, imageIndex int) string {
	return fmt.Sprintf("round-%d-image-%d", roundNo, imageIndex)
}

// IsValidLabel reports whether value matches `round-N-(image|input)-M`.
func IsValidLabel(value string) bool {
	return labelRe.MatchString(value)
}

// ToRefTag formats `<ref id="..."/>`.
func ToRefTag(label string) string {
	return `<ref id="` + label + `"/>`
}

// ToRemovedRefTag formats `<removed_ref id="..."/>`.
func ToRemovedRefTag(label string) string {
	return `<removed_ref id="` + label + `"/>`
}

func isASCIIDigitAt(s string, idx int) bool {
	if idx < 0 || idx >= len(s) {
		return false
	}
	b := s[idx]
	return b >= '0' && b <= '9'
}

type mentionMatch struct {
	start int
	end   int
	label string
}

// findMentions mirrors Python MENTION_RE = r"@(round-\d+-(?:image|input)-\d+)|@第?(\d{1,10})轮图(\d{1,10})(?!\d)".
func findMentions(text string) []mentionMatch {
	var out []mentionMatch
	pos := 0
	for pos < len(text) {
		loc := mentionCanonicalOrChineseRe.FindStringSubmatchIndex(text[pos:])
		if loc == nil {
			break
		}
		absStart := pos + loc[0]
		absEnd := pos + loc[1]
		if loc[2] != -1 {
			label := text[pos+loc[2] : pos+loc[3]]
			out = append(out, mentionMatch{start: absStart, end: absEnd, label: label})
			pos = absEnd
			continue
		}
		// Chinese form: enforce negative lookahead (?!\d)
		if isASCIIDigitAt(text, absEnd) {
			pos = absStart + 1
			continue
		}
		rNo, err1 := strconv.Atoi(text[pos+loc[4] : pos+loc[5]])
		imgIdx, err2 := strconv.Atoi(text[pos+loc[6] : pos+loc[7]])
		if err1 == nil && err2 == nil {
			out = append(out, mentionMatch{start: absStart, end: absEnd, label: OutputLabel(rNo, imgIdx)})
		}
		pos = absEnd
	}
	return out
}

// ParseUserMentions returns mentioned canonical labels in first-appearance order.
func ParseUserMentions(text string) []string {
	matches := findMentions(text)
	labels := make([]string, 0, len(matches))
	seen := make(map[string]struct{}, len(matches))
	for _, m := range matches {
		if _, dup := seen[m.label]; dup {
			continue
		}
		seen[m.label] = struct{}{}
		labels = append(labels, m.label)
	}
	return labels
}

// RewriteMentionsToRefTags replaces `@round-...` and `@第?N轮图M` mentions with `<ref id="..."/>`.
func RewriteMentionsToRefTags(text string) string {
	matches := findMentions(text)
	if len(matches) == 0 {
		return text
	}
	var b strings.Builder
	b.Grow(len(text))
	cur := 0
	for _, m := range matches {
		b.WriteString(text[cur:m.start])
		b.WriteString(ToRefTag(m.label))
		cur = m.end
	}
	b.WriteString(text[cur:])
	return b.String()
}

// ExtractRefTags returns referenced labels inside `<ref id="..."/>` in first-appearance order.
func ExtractRefTags(prompt string) []string {
	all := refTagRe.FindAllStringSubmatch(prompt, -1)
	labels := make([]string, 0, len(all))
	seen := make(map[string]struct{}, len(all))
	for _, m := range all {
		if len(m) < 2 {
			continue
		}
		if _, dup := seen[m[1]]; dup {
			continue
		}
		seen[m[1]] = struct{}{}
		labels = append(labels, m[1])
	}
	return labels
}

// StripRefTags removes `<ref ...>` and `<removed_ref ...>` tags from text.
func StripRefTags(text string) string {
	return anyRefTagRe.ReplaceAllString(text, "")
}

// TruncatePrompt collapses whitespace and clips to limit characters (adding ellipsis when clipped).
func TruncatePrompt(prompt string, limit int) string {
	if limit <= 0 {
		limit = PromptSummaryChars
	}
	collapsed := strings.Join(strings.Fields(prompt), " ")
	runes := []rune(collapsed)
	if len(runes) <= limit {
		return collapsed
	}
	cut := limit - 1
	if cut < 0 {
		cut = 0
	}
	trimmed := strings.TrimRightFunc(string(runes[:cut]), unicode.IsSpace)
	return trimmed + "…"
}

func isPythonWordRune(r rune) bool {
	return unicode.IsLetter(r) || unicode.IsNumber(r) || r == '_'
}

// HasAssetAliasMention checks RE2-safely whether text mentions `@alias` matching `(?<!\S)@alias(?![\w-])` (case-insensitive).
func HasAssetAliasMention(text, alias string) bool {
	if alias == "" || text == "" {
		return false
	}
	aliasRuneLen := utf8.RuneCountInString(alias)
	pos := 0
	for pos < len(text) {
		rel := strings.IndexByte(text[pos:], '@')
		if rel < 0 {
			return false
		}
		atIdx := pos + rel
		// Check (?<!\S) immediately before `@`
		okBefore := true
		if atIdx > 0 {
			prevRune, _ := utf8.DecodeLastRuneInString(text[:atIdx])
			okBefore = unicode.IsSpace(prevRune)
		}
		if okBefore {
			endIdx := atIdx + 1
			matchedRunes := 0
			for matchedRunes < aliasRuneLen && endIdx < len(text) {
				_, w := utf8.DecodeRuneInString(text[endIdx:])
				if w <= 0 {
					break
				}
				endIdx += w
				matchedRunes++
			}
			if matchedRunes == aliasRuneLen && strings.EqualFold(text[atIdx+1:endIdx], alias) {
				// Check (?![\w-]) immediately after alias
				okAfter := true
				if endIdx < len(text) {
					nextRune, _ := utf8.DecodeRuneInString(text[endIdx:])
					okAfter = !isPythonWordRune(nextRune) && nextRune != '-'
				}
				if okAfter {
					return true
				}
			}
		}
		pos = atIdx + 1
	}
	return false
}

// NormalizeChineseBranchMentions mirrors branches.py `_branch_text` (`@第?(\d+)轮图(\d+)`).
func NormalizeChineseBranchMentions(text string, resolve func(roundNo, imgIdx string) (string, error)) (string, error) {
	locs := branchChineseMentionRe.FindAllStringSubmatchIndex(text, -1)
	if len(locs) == 0 {
		return text, nil
	}
	var b strings.Builder
	b.Grow(len(text))
	cur := 0
	for _, loc := range locs {
		b.WriteString(text[cur:loc[0]])
		label, err := resolve(text[loc[2]:loc[3]], text[loc[4]:loc[5]])
		if err != nil {
			return "", err
		}
		b.WriteString("@")
		b.WriteString(label)
		cur = loc[1]
	}
	b.WriteString(text[cur:])
	return b.String(), nil
}

// FindCanonicalMentions returns all `@(round-N-(?:image|input)-M)` labels in order of occurrence.
func FindCanonicalMentions(text string) []string {
	re := regexp.MustCompile(`@(` + labelPatternStr + `)`)
	matches := re.FindAllStringSubmatch(text, -1)
	out := make([]string, 0, len(matches))
	for _, m := range matches {
		if len(m) >= 2 {
			out = append(out, m[1])
		}
	}
	return out
}

// RefTagStripper incrementally removes split `<ref .../>` and `<removed_ref .../>` tags across SSE deltas.
type RefTagStripper struct {
	held string
}

var tagHeads = []string{"<ref", "<removed_ref"}

func couldBeTagStart(fragment string) bool {
	for _, head := range tagHeads {
		if strings.HasPrefix(head, fragment) || strings.HasPrefix(fragment, head) {
			return true
		}
	}
	return false
}

// Feed consumes a text delta and returns safe prefix text with any complete `<ref/>` tags removed.
func (s *RefTagStripper) Feed(delta string) string {
	buffer := s.held + delta
	s.held = ""
	var out strings.Builder
	pos := 0
	for pos < len(buffer) {
		rel := strings.IndexByte(buffer[pos:], '<')
		if rel == -1 {
			out.WriteString(buffer[pos:])
			break
		}
		start := pos + rel
		out.WriteString(buffer[pos:start])
		fragment := buffer[start:]
		closeIdx := strings.IndexByte(fragment, '>')
		if closeIdx != -1 {
			candidate := fragment[:closeIdx+1]
			loc := anyRefTagRe.FindStringIndex(candidate)
			if loc != nil && loc[0] == 0 && loc[1] == len(candidate) {
				pos = start + closeIdx + 1
				continue
			}
			out.WriteByte('<')
			pos = start + 1
			continue
		}
		if len([]rune(fragment)) <= maxHeldTagChars && couldBeTagStart(fragment) {
			s.held = fragment
			break
		}
		out.WriteByte('<')
		pos = start + 1
	}
	return out.String()
}

// Flush releases any held partial tag fragment at stream end.
func (s *RefTagStripper) Flush() string {
	held := s.held
	s.held = ""
	return held
}
