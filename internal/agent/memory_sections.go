package agent

import "strings"

// memorySections splits a memory markdown file into sections at
// first/second-level header lines ("# " / "## " prefixed). Content before
// the first header is section 0; each section starts at its header line
// and runs to the next header line. Concatenating the returned sections in
// order reproduces the input byte-for-byte, so a byte offset can be mapped
// back to its section without re-reading the file. "### " subheaders do
// not split a section — only top-level (# / ##) headers do.
func memorySections(text string) []string {
	if text == "" {
		return nil
	}
	var starts []int
	lineStart := 0
	for i := 0; i <= len(text); i++ {
		if i == len(text) || text[i] == '\n' {
			if isTopHeaderLine(text[lineStart:i]) {
				starts = append(starts, lineStart)
			}
			lineStart = i + 1
		}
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
// header ("# " / "## " prefix). "### " and deeper subheaders are not top
// headers and must not start a new section.
func isTopHeaderLine(line string) bool {
	return strings.HasPrefix(line, "# ") || strings.HasPrefix(line, "## ")
}

// isAutoPersistedSection reports whether sec is the machine-written
// section: its first line is the "## Auto-persisted:" header that
// auto-persist appends to. Only entries inside this section are tidy's
// to edit.
func isAutoPersistedSection(sec string) bool {
	return strings.HasPrefix(sec, "## Auto-persisted:")
}

// FilterEntryEditsToAutoPersisted drops edits whose target lies outside an
// auto-persisted section, leaving kept to be applied fail-closed by
// ApplyEntryEdits. A target that is absent or ambiguous (not exactly one
// occurrence) is kept so ApplyEntryEdits applies its own skip rules; an
// unambiguous target is kept only when BOTH its first and its last byte
// fall inside a "## Auto-persisted:" section — a multiline target that
// starts in a machine section but runs on into the next curated one would
// delete curated content with it. Header lines belong to the section they
// open, so removing a machine section header is allowed while removing a
// curated header is dropped.
func FilterEntryEditsToAutoPersisted(text string, edits []EntryEdit) (kept, dropped []EntryEdit) {
	sections := memorySections(text)
	for _, e := range edits {
		target := strings.TrimSpace(e.Target)
		if target == "" || strings.Count(text, target) != 1 {
			kept = append(kept, e)
			continue
		}
		start := strings.Index(text, target)
		if isAutoPersistedSection(sectionAt(sections, start)) &&
			isAutoPersistedSection(sectionAt(sections, start+len(target)-1)) {
			kept = append(kept, e)
		} else {
			dropped = append(dropped, e)
		}
	}
	return kept, dropped
}

// sectionAt returns the section containing byte offset idx. sections come
// from memorySections, so their concatenation equals the original text and
// every in-range offset lands in exactly one section.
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
