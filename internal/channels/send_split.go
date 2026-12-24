package channels

import (
	"strings"
	"unicode/utf8"
)

// splitText splits text into chunks that fit limit, preserving every
// rune (join(chunks) == text). Boundaries prefer natural breaks near
// the end of the window (paragraph, newline, sentence punctuation,
// whitespace) and fall back to a rune-safe hard cut. A boundary is only
// accepted in the latter half of the window so chunks don't collapse
// into tiny fragments.
func splitText(text string, limit TextLimit) []string {
	if text == "" {
		return []string{""}
	}
	if textFitsLimit(text, limit) {
		return []string{text}
	}
	var chunks []string
	rem := text
	for len(rem) > 0 {
		end := maxTextEnd(rem, limit)
		if end <= 0 { // single rune larger than limit; emit it to make progress
			_, size := utf8.DecodeRuneInString(rem)
			chunks = append(chunks, rem[:size])
			rem = rem[size:]
			continue
		}
		if end >= len(rem) {
			chunks = append(chunks, rem)
			break
		}
		cut := naturalBreak(rem[:end])
		chunks = append(chunks, rem[:cut])
		rem = rem[cut:]
	}
	return chunks
}

func textFitsLimit(s string, limit TextLimit) bool {
	if limit.Max <= 0 {
		return true
	}
	if limit.Unit == TextUnitBytes {
		return len(s) <= limit.Max
	}
	return utf8.RuneCountInString(s) <= limit.Max
}

// maxTextEnd returns the byte offset of the longest prefix of s that
// fits limit. Always returns a rune boundary.
func maxTextEnd(s string, limit TextLimit) int {
	if limit.Max <= 0 {
		return len(s)
	}
	if limit.Unit == TextUnitBytes {
		if len(s) <= limit.Max {
			return len(s)
		}
		end := limit.Max
		for end > 0 && !utf8.RuneStart(s[end]) {
			end--
		}
		return end
	}
	count := 0
	for i := 0; i < len(s); {
		_, size := utf8.DecodeRuneInString(s[i:])
		if count+1 > limit.Max {
			return i
		}
		count++
		i += size
	}
	return len(s)
}

// naturalBreak picks a cut offset inside s (s already fits the limit).
// Prefers the last strong boundary in the second half of the window;
// returns len(s) when no good boundary exists.
func naturalBreak(s string) int {
	n := len(s)
	if n == 0 {
		return 0
	}
	if cut := cutAfterLast(s, "\n\n", n/2); cut > 0 {
		return cut
	}
	if cut := cutAfterLast(s, "\n", n/2); cut > 0 {
		return cut
	}
	if cut := cutAfterAnyRune(s, "。！？.!?；;", n*3/5); cut > 0 {
		return cut
	}
	if cut := cutAfterAnyRune(s, " \t，,、", n*3/5); cut > 0 {
		return cut
	}
	return n
}

func cutAfterLast(s, sep string, minPos int) int {
	idx := strings.LastIndex(s, sep)
	if idx < 0 {
		return 0
	}
	cut := idx + len(sep)
	if cut <= minPos {
		return 0
	}
	return cut
}

func cutAfterAnyRune(s, chars string, minPos int) int {
	idx := strings.LastIndexAny(s, chars)
	if idx < 0 {
		return 0
	}
	_, size := utf8.DecodeRuneInString(s[idx:])
	cut := idx + size
	if cut < minPos {
		return 0
	}
	return cut
}

// splitOutboundTexts applies the SplitMessageMarker rules and then
// splits each logical bubble by the channel text limit. When AllowSplit
// is false any stray marker collapses to a newline exactly like the old
// dispatchOutbound path.
func splitOutboundTexts(text string, allowSplit bool, limit TextLimit) []string {
	bubbles := []string{text}
	if strings.Contains(text, SplitMessageMarker) {
		if allowSplit {
			bubbles = SplitOutboundText(text)
		} else {
			bubbles = []string{strings.ReplaceAll(text, SplitMessageMarker, "\n")}
		}
	}
	if len(bubbles) == 0 {
		return nil
	}
	out := make([]string, 0, len(bubbles))
	for _, b := range bubbles {
		out = append(out, splitText(b, limit)...)
	}
	return out
}

// mergeStringsToMax greedily merges adjacent bubbles (joined with a
// newline) while the combined text still fits limit, until at most
// maxParts remain. Used to keep multi-bubble replies inside a
// per-turn quota instead of overflowing to active messages or deferral.
func mergeStringsToMax(parts []string, limit TextLimit, maxParts int) []string {
	if maxParts <= 0 || len(parts) <= maxParts {
		return parts
	}
	mergesAllowed := len(parts) - maxParts
	out := make([]string, 0, len(parts))
	for _, part := range parts {
		if mergesAllowed > 0 && len(out) > 0 {
			joined := out[len(out)-1] + "\n" + part
			if textFitsLimit(joined, limit) {
				out[len(out)-1] = joined
				mergesAllowed--
				continue
			}
		}
		out = append(out, part)
	}
	return out
}
