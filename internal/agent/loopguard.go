package agent

// Streaming repetition-loop detection for LLM replies.
//
// A model can fall into a loop it never leaves: its reasoning or text goes on
// as "Now." "Writing." "Go." "Let me write." … with a word or two changing
// between rounds until the reply's token limit. The guard reads a reply's
// reasoning and text as they stream and says when either has become such a
// loop, so the caller can end the stream instead of burning the whole output
// budget.
//
// Ported from MiniMax Code's MIT-licensed LLMReplyLoopGuard
// (github.com/MiniMax-AI/minimax-code, agent-core/pi-turn-runner), with two
// documented simplifications: UTF-16 lengths become rune lengths, and the
// Unicode Extended_Pictographic set is approximated by the ranges that
// matter for loop detection (see isPictographic). Both err toward
// under-detection, never toward cutting valid output.
//
// The reply is cut into units — its lines and sentences. A loop is a long run
// of units that are nearly all the same few: of the last loopWindow units of a
// channel, no more than loopDistinct different ones. Code, a table, a list or
// a log differ line to line in their names, numbers and cells, and a unit
// with no word and no emoji in it (a brace, a rule, a row of hex or numbers)
// is not counted at all. An emoji counts as a word: a reply stuck emitting
// the same emoji is a loop like any other. A loop with no break in it
// ("mcp mcp mcp …", "🤯🤯🤯…") is read on its own once a unit grows to
// unitMost runes. Such a run may also be marks alone, with no letter, digit
// or emoji (">>>>…", "⇒⇒⇒…"); those are read as a loop only when one short
// piece repeats exactly, since a long line of a few marks can be a real
// answer (Morse code, a Brainfuck program).

import (
	"fmt"
	"sort"
	"strings"
	"unicode"
)

// Guard tunables, mirroring the upstream defaults.
const (
	// Units of a channel looked at.
	loopWindow = 256
	// Most different units the window may hold and still be a loop; kept low
	// so ordinary repetitive output stays further from the line.
	loopDistinct = 16
	// How long a unit grows without a break before it is taken whole.
	unitMost = 4096
	// How much of a unit tells it apart.
	unitKept = 256
	// Units in a row cut at unitMost, each the same few words, that are a loop.
	runOnUnits = 3
	// Most different words a run-on loop has.
	runOnDistinct = 8
)

// LLMReplyLoopTrip describes one detected loop.
type LLMReplyLoopTrip struct {
	// The loop was in the reasoning channel, not the text channel.
	Reasoning bool
	// The different units (or run-on words), most frequent first, at most
	// 40 runes each — short quotes for the error message only.
	Units []string
	// Window size the verdict was read on: units for a broken loop, runes
	// for a run-on one.
	Window int
	// The loop had no break: Units are its words and Window its length in runes.
	RunOn bool
}

// Message describes a trip for the user-facing error and the logs. Never
// carries more than a few short quotes.
func (t *LLMReplyLoopTrip) Message() string {
	what := "text"
	if t.Reasoning {
		what = "reasoning"
	}
	quoted := make([]string, 0, len(t.Units))
	for i, unit := range t.Units {
		if i == 6 {
			quoted = append(quoted, "…")
			break
		}
		quoted = append(quoted, fmt.Sprintf("%q", unit))
	}
	if t.RunOn {
		return fmt.Sprintf(
			"The reply was stopped: the model's %s was stuck in a loop, its last %d characters "+
				"the same few words over and over without a break (%s), and would have run on to its "+
				"output limit. Ask again.",
			what, t.Window, strings.Join(quoted, " "))
	}
	return fmt.Sprintf(
		"The reply was stopped: the model's %s was stuck in a loop, its last %d lines and "+
			"sentences all among the same %d (%s), and would have run on to its output limit. Ask again.",
		what, t.Window, len(t.Units), strings.Join(quoted, " "))
}

// LLMReplyLoopGuard reads one reply's stream events; one guard per physical
// attempt. Feed the reasoning and text deltas as they arrive.
type LLMReplyLoopGuard struct {
	think unitRun
	text  unitRun
}

// FeedReasoning reads a reasoning delta; a non-nil trip ends the reply.
func (g *LLMReplyLoopGuard) FeedReasoning(delta string) *LLMReplyLoopTrip {
	trip := g.think.add(delta)
	if trip == nil {
		return nil
	}
	trip.Reasoning = true
	return trip
}

// FeedText reads a text delta; a non-nil trip ends the reply.
func (g *LLMReplyLoopGuard) FeedText(delta string) *LLMReplyLoopTrip {
	return g.text.add(delta)
}

// loopUnitCount is one distinct unit's running count inside the window.
type loopUnitCount struct {
	n    int
	text string // as first written, for the error to quote
	at   int    // when it first came, to quote them in order
}

// unitRun tracks one channel (reasoning or text) of one reply.
type unitRun struct {
	cur      strings.Builder
	runes    int  // rune length of cur; byte length would trip unitMost early on CJK
	stop     bool // cur ends in a sentence's stop: a space after it ends the unit
	lettered bool // cur has a letter, for a stop after it to end a sentence
	ring     [loopWindow]string
	n        int
	counts   map[string]*loopUnitCount
	// units in a row cut at unitMost, each the same few words over and over
	runOn int
}

func (u *unitRun) add(s string) *LLMReplyLoopTrip {
	for _, c := range s {
		if c == '\n' || (u.stop && isUnicodeSpace(c)) {
			if trip := u.end(); trip != nil {
				return trip
			}
			continue
		}
		u.cur.WriteRune(c)
		u.runes++
		if c == '.' || c == '!' || c == '?' {
			// A sentence's stop, not a list's number (1.) or a decimal.
			u.stop = u.lettered
		} else if c == '。' || c == '！' || c == '？' {
			// CJK stops end a sentence on their own; no space is needed after them.
			if trip := u.end(); trip != nil {
				return trip
			}
			continue
		} else {
			u.stop = false
			u.lettered = u.lettered || unicode.IsLetter(c)
		}
		if u.runes >= unitMost {
			cur := u.cur.String()
			if words := runOnWords(cur); words != nil {
				u.runOn++
				if u.runOn >= runOnUnits {
					return &LLMReplyLoopTrip{
						Units:  words,
						Window: u.runOn * unitMost,
						RunOn:  true,
					}
				}
			} else {
				u.runOn = 0
			}
			if trip := u.end(); trip != nil {
				return trip
			}
		}
	}
	return nil
}

// end takes the unit written so far and says whether the window has become a
// loop with it.
func (u *unitRun) end() *LLMReplyLoopTrip {
	raw := u.cur.String()
	runes := u.runes
	if runes < unitMost {
		// A break; a long unit before it that still runs on keeps the count.
		if runes < unitMost/8 || runOnWords(raw) == nil {
			u.runOn = 0
		}
	}
	u.cur.Reset()
	u.runes = 0
	u.stop = false
	u.lettered = false
	if u.counts == nil {
		u.counts = make(map[string]*loopUnitCount)
	}
	key, counted := unitKey(raw)
	if !counted {
		return nil
	}
	slot := u.n % loopWindow
	if u.n >= loopWindow {
		if old := u.ring[slot]; old != "" {
			if count, ok := u.counts[old]; ok {
				count.n--
				if count.n == 0 {
					delete(u.counts, old)
				}
			}
		}
	}
	u.ring[slot] = key
	count, ok := u.counts[key]
	if !ok {
		trimmed := strings.TrimSpace(raw)
		r := []rune(trimmed)
		quote := trimmed
		if len(r) > 40 {
			quote = string(r[:40]) + "…"
		}
		count = &loopUnitCount{text: quote, at: u.n}
		u.counts[key] = count
	}
	count.n++
	u.n++
	if u.n < loopWindow || len(u.counts) > loopDistinct {
		return nil
	}
	all := make([]*loopUnitCount, 0, len(u.counts))
	for _, c := range u.counts {
		all = append(all, c)
	}
	sort.Slice(all, func(i, j int) bool {
		if all[i].n != all[j].n {
			return all[i].n > all[j].n
		}
		return all[i].at < all[j].at
	})
	units := make([]string, len(all))
	for i, c := range all {
		units[i] = c.text
	}
	return &LLMReplyLoopTrip{Units: units, Window: loopWindow}
}

// unitKey is what tells a unit apart, and whether it counts: its words,
// without case or its closing stop. A unit with no word and no emoji in it is
// no sentence and is left out.
func unitKey(raw string) (string, bool) {
	s := strings.TrimFunc(strings.TrimSpace(raw), func(r rune) bool {
		switch r {
		case '.', '!', '?', '。', '！', '？', ',', '，', ';', '；', ':', '：', '…':
			return true
		}
		return isUnicodeSpace(r)
	})
	if !hasWordOrEmoji(s) {
		return "", false
	}
	lower := strings.ToLower(s)
	if r := []rune(lower); len(r) > unitKept {
		return string(r[:unitKept]), true
	}
	return lower, true
}

// runOnWords says whether s, written with no break, is the same few words,
// emoji or marks over and over, and which. A long line of prose, code, JSON,
// base64 or a table row has many different words (its names, numbers and
// cells) or none; marks alone count only as one short piece repeated exactly.
func runOnWords(s string) []string {
	worded := hasWordOrEmoji(s)
	// Otherwise marks alone (">>>", "⇒ ⇒", "✗ ✗"): no letter or digit, and not blank.
	if !worded && (hasLetterOrDigit(s) || !isVisible(s)) {
		return nil
	}
	rs := []rune(s)
	// One piece repeated: a word or a few with no space between.
	for p := 1; p <= 64 && 4*p <= len(rs); p++ {
		i := p
		for i < len(rs) && rs[i] == rs[i-p] {
			i++
		}
		if i == len(rs) {
			end := 3 * p
			if end > len(rs) {
				end = len(rs)
			}
			return []string{strings.TrimSpace(string(rs[:end]))}
		}
	}
	if !worded {
		return nil
	}
	type wordCount struct {
		word  string
		count int
	}
	var order []wordCount
	byWord := make(map[string]int)
	words := 0
	for _, tok := range wordsAndEmoji(rs) {
		lower := strings.ToLower(tok)
		words++
		if _, seen := byWord[lower]; !seen {
			order = append(order, wordCount{word: lower})
		}
		byWord[lower]++
		if len(byWord) > runOnDistinct {
			return nil
		}
	}
	// A few long words: not read as a loop.
	if words*32 < len(rs) {
		return nil
	}
	for i := range order {
		order[i].count = byWord[order[i].word]
	}
	sort.SliceStable(order, func(i, j int) bool { return order[i].count > order[j].count })
	out := make([]string, len(order))
	for i, wc := range order {
		out[i] = wc.word
	}
	return out
}

// wordsAndEmoji splits runes into words (runs of letters, digits and
// underscores) and single pictographs.
func wordsAndEmoji(rs []rune) []string {
	var out []string
	start := -1
	flush := func(i int) {
		if start >= 0 {
			out = append(out, string(rs[start:i]))
			start = -1
		}
	}
	for i, r := range rs {
		if isWordRune(r) {
			if start < 0 {
				start = i
			}
			continue
		}
		flush(i)
		if isPictographic(r) {
			out = append(out, string(r))
		}
	}
	flush(len(rs))
	return out
}

func isWordRune(r rune) bool {
	return unicode.IsLetter(r) || unicode.IsDigit(r) || r == '_'
}

func hasWordOrEmoji(s string) bool {
	if hasWord(s) {
		return true
	}
	for _, r := range s {
		if isPictographic(r) {
			return true
		}
	}
	return false
}

func hasLetterOrDigit(s string) bool {
	for _, r := range s {
		if unicode.IsLetter(r) || unicode.IsDigit(r) {
			return true
		}
	}
	return false
}

func isVisible(s string) bool {
	for _, r := range s {
		if !isUnicodeSpace(r) {
			return true
		}
	}
	return false
}

func isUnicodeSpace(r rune) bool {
	return unicode.IsSpace(r)
}

// hasWord reports whether s contains a run of letters with no digit in it
// ("Now", "Writing", "好"), not "0x00", "v2" or a hash.
func hasWord(s string) bool {
	letters, digits := false, false
	for _, c := range s + " " {
		if isWordRune(c) {
			letters = letters || unicode.IsLetter(c)
			digits = digits || unicode.IsDigit(c)
			continue
		}
		if letters && !digits {
			return true
		}
		letters, digits = false, false
	}
	return false
}

// isPictographic approximates Unicode Extended_Pictographic with the ranges
// that matter for loop detection: the emoji planes and the common symbol and
// dingbat blocks. Intentionally conservative — an emoji loop the ranges miss
// merely goes undetected, while a wrong extra range could cut valid output.
func isPictographic(r rune) bool {
	switch {
	case r >= 0x1F000 && r <= 0x1FAFF: // emoji planes (incl. regional indicators)
	case r >= 0x2600 && r <= 0x27BF: // misc symbols + dingbats (☀☕★✓✗…)
	case r >= 0x2194 && r <= 0x21AA: // the Extended_Pictographic arrow subset (↔↕↗…); ⇒ etc. stay marks
	case r >= 0x2300 && r <= 0x23FF: // misc technical (⌚⏏⏳…)
	case r >= 0x25A0 && r <= 0x25FF: // geometric shapes (▶◀■…)
	case r >= 0x2B00 && r <= 0x2BFF: // misc symbols and arrows (⬅⭐⭕…)
	case r == 0x00A9 || r == 0x00AE || r == 0x203C || r == 0x2049 ||
		r == 0x2122 || r == 0x2139 || r == 0x24C2 || r == 0x3030 ||
		r == 0x303D || r == 0x3297 || r == 0x3299 || r == 0xFE0F:
	default:
		return false
	}
	return true
}
