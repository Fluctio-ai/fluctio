package agent

import (
	"log/slog"
	"strings"
	"unicode/utf8"
)

// memoryInjectMaxBytes caps how much of MEMORY.md is injected into the
// system prompt. 16KB ≈ 4–5K tokens of the mixed Chinese/English content
// this repo's memory files hold (~0.53 chars/byte), and leaves the current
// 8.3KB file about 1.9× headroom. Capping by bytes — not characters —
// keeps the token ceiling from drifting with the content language.
const memoryInjectMaxBytes = 16 * 1024

// memoryInjectMarker stands in for omitted content; its bytes count
// against memoryInjectMaxBytes. It points at read_file, which keeps the
// full file reachable in agent mode.
const memoryInjectMarker = "\n[...MEMORY.md 超出注入预算,部分内容已省略;完整记忆用 read_file('MEMORY.md') 读取]\n"

// capMemoryInjection bounds mem to memoryInjectMaxBytes for the agent-mode
// system prompt. Only the injected copy changes — the stored file is never
// touched. Oversized content drops "## Auto-persisted:" machine sections
// first (earliest in file order), the lowest-value tier; whatever still
// overflows keeps its head and tail and loses the middle — a plain tail
// cut would hide the newest entries, since both auto-persist and hand
// edits append at the end.
func capMemoryInjection(mem string) string {
	if len(mem) <= memoryInjectMaxBytes {
		return mem
	}
	budget := memoryInjectMaxBytes - len(memoryInjectMarker)
	dropped, kept := dropAutoPersistedSections(mem, budget)
	out := kept + memoryInjectMarker
	if len(kept) > budget {
		out = keepMemoryHeadAndTail(kept, budget)
	}
	slog.Info("memory injection capped", "before", len(mem), "after", len(out), "dropped_sections", dropped)
	return out
}

// dropAutoPersistedSections removes machine sections from the front of the
// file (earliest first) until the remainder fits in budget or none are
// left, returning how many were dropped and the remaining text. Curated
// sections survive byte-for-byte.
func dropAutoPersistedSections(mem string, budget int) (dropped int, kept string) {
	sections := memorySections(mem)
	if sections == nil { // untrustworthy layout: nothing counts as machine-written
		return 0, mem
	}
	remaining := len(mem)
	keptParts := make([]string, 0, len(sections))
	for _, sec := range sections {
		if isAutoPersistedSection(sec) && remaining > budget {
			dropped++
			remaining -= len(sec)
			continue
		}
		keptParts = append(keptParts, sec)
	}
	return dropped, strings.Join(keptParts, "")
}

// keepMemoryHeadAndTail keeps the first 40% of the budget from the start
// and as much as fits from the end, with the marker standing in for the
// omitted middle. Both cut points sit on line starts — the head's right
// before an entry start, the tail's right at one — so no entry (bullet
// plus its indented continuation lines) is ever split. The tail budget
// leaves one spare byte: mem is over budget, so the tail's earliest
// possible start then lands past the head's end and the two cannot overlap.
func keepMemoryHeadAndTail(mem string, budget int) string {
	headEnd := findLastEntryStart(mem, budget*2/5)
	// A cut right before a section's first entry would strand that
	// section's header at the end of the head, looking empty: back up over
	// blank lines and header lines.
	for headEnd > 0 {
		start := strings.LastIndexByte(mem[:headEnd-1], '\n') + 1
		if line := strings.TrimSpace(mem[start : headEnd-1]); line != "" && !strings.HasPrefix(line, "#") {
			break
		}
		headEnd = start
	}
	head := mem[:headEnd]
	tailFrom := len(mem) - (budget - len(head) - 1)
	tailStart := findLineStart(mem, tailFrom, isMemoryEntryStart)
	if tailStart < 0 {
		tailStart = runeBoundaryAtOrAfter(mem, tailFrom)
	}
	return head + memoryInjectMarker + mem[tailStart:]
}

// isMemoryEntryStart reports whether a line opens a new memory entry: a
// markdown header (any level) or a top-level bullet. Indented continuation
// lines belong to the entry above them.
func isMemoryEntryStart(line string) bool {
	return strings.HasPrefix(line, "#") || strings.HasPrefix(line, "- ") || strings.HasPrefix(line, "* ")
}

// findLastEntryStart returns the offset of the last entry start at or
// before limit, or 0 when there is none. Cutting right before an entry
// start keeps every earlier entry whole; the result is always a line start.
func findLastEntryStart(text string, limit int) int {
	last := 0
	for start := 0; start <= limit && start < len(text); {
		line := text[start:]
		if nl := strings.IndexByte(line, '\n'); nl >= 0 {
			line = line[:nl]
		}
		if isMemoryEntryStart(line) {
			last = start
		}
		nl := strings.IndexByte(text[start:], '\n')
		if nl < 0 {
			break
		}
		start += nl + 1
	}
	return last
}

// nextLineStart returns the offset of the first line starting at or after
// from, or -1 if from is past the end. A line starts at offset 0 or just
// after a newline; from inside a line advances to the following line.
func nextLineStart(text string, from int) int {
	if from < 0 {
		from = 0
	}
	if from >= len(text) {
		return -1
	}
	if from == 0 || text[from-1] == '\n' {
		return from
	}
	if nl := strings.IndexByte(text[from:], '\n'); nl >= 0 {
		return from + nl + 1
	}
	return -1
}

// findLineStart returns the offset of the first line at or after from
// whose full line matches pred, or -1.
func findLineStart(text string, from int, pred func(string) bool) int {
	start := nextLineStart(text, from)
	for start >= 0 {
		end := strings.IndexByte(text[start:], '\n')
		var line string
		if end >= 0 {
			line = text[start : start+end]
		} else {
			line = text[start:]
		}
		if pred(line) {
			return start
		}
		if end < 0 {
			return -1
		}
		start = start + end + 1
	}
	return -1
}

// runeBoundaryAtOrAfter returns the smallest offset >= n that is a rune
// start, or len(s) when the remainder has none.
func runeBoundaryAtOrAfter(s string, n int) int {
	if n <= 0 {
		return 0
	}
	if n >= len(s) {
		return len(s)
	}
	for n < len(s) && !utf8.RuneStart(s[n]) {
		n++
	}
	return n
}
