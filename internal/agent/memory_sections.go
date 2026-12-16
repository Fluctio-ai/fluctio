package agent

import (
	"strings"
	"time"
)

// memorySections splits a memory markdown file into sections at
// first/second-level header lines ("# " / "## " prefixed). Content before
// the first header is section 0; each section starts at its header line
// and runs to the next header line. Concatenating the returned sections in
// order reproduces the input byte-for-byte, so a byte offset can be mapped
// back to its section without re-reading the file. "### " subheaders do not
// split a section — only top-level (# / ##) headers do.
//
// Header-looking lines inside a fenced code block are examples, not
// structure, and do not split. A fence left open makes the layout
// untrustworthy: the result is then nil, which every caller must treat as
// "nothing here is machine-written".
func memorySections(text string) []string {
	if text == "" {
		return nil
	}
	var starts []int
	inFence := false
	lineStart := 0
	for i := 0; i <= len(text); i++ {
		if i == len(text) || text[i] == '\n' {
			switch {
			case isFenceLine(text[lineStart:i]):
				inFence = !inFence
			case !inFence && isTopHeaderLine(text[lineStart:i]):
				starts = append(starts, lineStart)
			}
			lineStart = i + 1
		}
	}
	if inFence {
		return nil
	}
	if len(starts) == 0 {
		return []string{text}
	}
	sections := make([]string, 0, len(starts)+1)
	if starts[0] > 0 {
		sections = append(sections, text[:starts[0]])
	}
	for i, start := range starts {
		end := len(text)
		if i+1 < len(starts) {
			end = starts[i+1]
		}
		sections = append(sections, text[start:end])
	}
	return sections
}

// isTopHeaderLine reports whether line is a level-1 or level-2 markdown
// header ("# " / "## " prefix). Leading whitespace and a BOM are tolerated
// so an indented curated header still starts a section; reading too much
// as a header only ever fails safe, since extra sections count as curated.
// "### " and deeper subheaders are not top headers and must not start a
// new section.
func isTopHeaderLine(line string) bool {
	line = strings.TrimLeft(strings.TrimPrefix(line, "\uFEFF"), " \t")
	return strings.HasPrefix(line, "# ") || strings.HasPrefix(line, "## ")
}

// isFenceLine reports whether line opens or closes a fenced code block
// (``` or ~~~), possibly indented.
func isFenceLine(line string) bool {
	line = strings.TrimSpace(strings.TrimPrefix(line, "\uFEFF"))
	return strings.HasPrefix(line, "```") || strings.HasPrefix(line, "~~~")
}

// autoPersistedTimeLayout is the timestamp appendPersisted writes into the
// header of every machine section.
const autoPersistedTimeLayout = "2006-01-02 15:04"

// isAutoPersistedSection reports whether sec is a machine-written section:
// its first line is a "## Auto-persisted:" header carrying the timestamp
// appendPersisted writes. Only entries inside such sections are tidy's to
// edit, so the prefix alone is not enough — a hand-typed example that
// merely spells it must not hand curated entries to the tidy.
func isAutoPersistedSection(sec string) bool {
	header, _, _ := strings.Cut(sec, "\n")
	rest, ok := strings.CutPrefix(strings.TrimPrefix(header, "\uFEFF"), "## Auto-persisted:")
	if !ok {
		return false
	}
	_, err := time.Parse(autoPersistedTimeLayout, strings.TrimSpace(rest))
	return err == nil
}

// HasAutoPersistedSection reports whether text contains any machine
// section — whether there is anything the tidy is allowed to edit at all.
func HasAutoPersistedSection(text string) bool {
	for _, sec := range memorySections(text) {
		if isAutoPersistedSection(sec) {
			return true
		}
	}
	return false
}

// FilterEntryEditsToAutoPersisted drops edits whose target lies outside an
// auto-persisted section, leaving kept to be applied fail-closed by
// ApplyEntryEdits. A target that is absent or ambiguous (not exactly one
// occurrence) is kept so ApplyEntryEdits applies its own skip rules; an
// unambiguous target is kept only when it stays entirely inside machine
// sections: its first byte is in one and it runs through no other kind of
// header. A multiline target that reaches into the next curated section
// would delete curated content with it. Header lines belong to the section
// they open, so removing a machine section header is allowed while
// removing a curated header is dropped.
func FilterEntryEditsToAutoPersisted(text string, edits []EntryEdit) (kept, dropped []EntryEdit) {
	sections := memorySections(text)
	for _, e := range edits {
		target := strings.TrimSpace(e.Target)
		if target == "" || strings.Count(text, target) != 1 {
			kept = append(kept, e)
			continue
		}
		if isAutoPersistedSection(sectionAt(sections, strings.Index(text, target))) && !crossesCuratedHeader(target) {
			kept = append(kept, e)
		} else {
			dropped = append(dropped, e)
		}
	}
	return kept, dropped
}

// crossesCuratedHeader reports whether a multi-line target runs through
// the header of a section that is not machine-written.
func crossesCuratedHeader(target string) bool {
	for _, line := range strings.Split(target, "\n") {
		if isTopHeaderLine(line) && !isAutoPersistedSection(line) {
			return true
		}
	}
	return false
}

// sectionAt returns the section containing byte offset idx. sections come
// from memorySections, so their concatenation equals the original text and
// every in-range offset lands in exactly one section. A nil sections list
// (untrustworthy layout) matches nothing, so the caller reads every offset
// as curated.
func sectionAt(sections []string, idx int) string {
	pos := 0
	for _, s := range sections {
		if idx >= pos && idx < pos+len(s) {
			return s
		}
		pos += len(s)
	}
	return ""
}
