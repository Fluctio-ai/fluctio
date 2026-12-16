package agent

import (
	"strings"
	"testing"
)

// TestMemorySectionsRoundTrip pins the byte-for-byte invariant: joining the
// sections in order must reproduce the input exactly, across a file with no
// headers, one with only a level-1 header, and one with no trailing newline.
func TestMemorySectionsRoundTrip(t *testing.T) {
	cases := []struct {
		name string
		text string
	}{
		{"no headers", "- a\n- b\n"},
		{"only level-1 header", "# Title\n\n- a\n- b\n"},
		{"no trailing newline", "## Auto-persisted: 2026-01-01 15:04\n- a\n- b"},
		{"BOM and indented header", "\uFEFF# Title\n\n- a\n  ## Section\n- b\n"},
		{"balanced fence", "## A\n```\n## B\n- inside\n```\n- after\n"},
	}
	for _, tc := range cases {
		t.Run(tc.name, func(t *testing.T) {
			got := strings.Join(memorySections(tc.text), "")
			if got != tc.text {
				t.Fatalf("round-trip mismatch:\ngot:  %q\nwant: %q", got, tc.text)
			}
		})
	}
}

// TestFilterEntryEditsKeepsAutoPersisted: an unambiguous target inside the
// machine section survives the filter.
func TestFilterEntryEditsKeepsAutoPersisted(t *testing.T) {
	text := "## Auto-persisted: 2026-01-01 15:04\n- stale entry one\n- stale entry two\n"
	kept, dropped := FilterEntryEditsToAutoPersisted(text, []EntryEdit{
		{Op: "remove", Target: "stale entry one"},
	})
	if len(kept) != 1 || len(dropped) != 0 {
		t.Fatalf("machine-section op must be kept: kept=%v dropped=%v", kept, dropped)
	}
}

// TestFilterEntryEditsDropsCurated: an unambiguous target in a curated
// section is dropped.
func TestFilterEntryEditsDropsCurated(t *testing.T) {
	text := "## Preferences\n- User uses Vim\n"
	kept, dropped := FilterEntryEditsToAutoPersisted(text, []EntryEdit{
		{Op: "remove", Target: "User uses Vim"},
	})
	if len(kept) != 0 || len(dropped) != 1 {
		t.Fatalf("curated-section op must be dropped: kept=%v dropped=%v", kept, dropped)
	}
}

// TestFilterEntryEditsDropsHeaderlessFile: a file with no headers is a
// single non-machine section, so every op is dropped.
func TestFilterEntryEditsDropsHeaderlessFile(t *testing.T) {
	text := "- a\n- b\n"
	kept, dropped := FilterEntryEditsToAutoPersisted(text, []EntryEdit{
		{Op: "remove", Target: "- a"},
	})
	if len(kept) != 0 || len(dropped) != 1 {
		t.Fatalf("headerless-file op must be dropped: kept=%v dropped=%v", kept, dropped)
	}
}

// TestFilterEntryEditsHeaderTargets: a header line belongs to the section
// it opens — the machine header may be removed, curated headers may not.
func TestFilterEntryEditsHeaderTargets(t *testing.T) {
	kept, dropped := FilterEntryEditsToAutoPersisted(
		"## Auto-persisted: 2026-01-01 15:04\n- entry\n",
		[]EntryEdit{{Op: "remove", Target: "## Auto-persisted: 2026-01-01 15:04"}})
	if len(kept) != 1 || len(dropped) != 0 {
		t.Fatalf("machine header removal must be kept: kept=%v dropped=%v", kept, dropped)
	}

	for _, target := range []string{"# Title", "## Preferences"} {
		kept, dropped := FilterEntryEditsToAutoPersisted(
			"# Title\n\n## Preferences\n- entry\n",
			[]EntryEdit{{Op: "remove", Target: target}})
		if len(kept) != 0 || len(dropped) != 1 {
			t.Fatalf("curated header %q must be dropped: kept=%v dropped=%v", target, kept, dropped)
		}
	}
}

// TestFilterEntryEditsSubheaderIsInSection: a "### " subheader does not
// split a section, so an entry under it still counts as machine-owned.
func TestFilterEntryEditsSubheaderIsInSection(t *testing.T) {
	text := "## Auto-persisted: 2026-01-01 15:04\n### sub\n- deep entry\n"
	kept, dropped := FilterEntryEditsToAutoPersisted(text, []EntryEdit{
		{Op: "remove", Target: "deep entry"},
	})
	if len(kept) != 1 || len(dropped) != 0 {
		t.Fatalf("subheader entry must be kept: kept=%v dropped=%v", kept, dropped)
	}
}

// TestFilterEntryEditsCrossSectionTarget: a multiline target must be
// machine-owned at BOTH ends. One that starts in the machine section but
// runs on into the next curated section would delete curated content with
// it, so it is dropped; one spanning two adjacent machine sections is kept.
func TestFilterEntryEditsCrossSectionTarget(t *testing.T) {
	crossing := "## Auto-persisted: 2026-01-01 15:04\n- machine entry\n\n## Preferences\n- curated entry\n"
	kept, dropped := FilterEntryEditsToAutoPersisted(crossing, []EntryEdit{
		{Op: "remove", Target: "machine entry\n\n## Preferences\n- curated entry"},
	})
	if len(kept) != 0 || len(dropped) != 1 {
		t.Fatalf("cross-section target must be dropped: kept=%v dropped=%v", kept, dropped)
	}

	twoMachine := "## Auto-persisted: 2026-01-01 15:04\n- one\n\n## Auto-persisted: 2026-01-02 15:04\n- two\n"
	kept, dropped = FilterEntryEditsToAutoPersisted(twoMachine, []EntryEdit{
		{Op: "remove", Target: "one\n\n## Auto-persisted: 2026-01-02 15:04\n- two"},
	})
	if len(kept) != 1 || len(dropped) != 0 {
		t.Fatalf("target spanning two machine sections must be kept: kept=%v dropped=%v", kept, dropped)
	}
}

// TestFilterEntryEditsSandwichTarget: a multiline target that starts and
// ends in machine sections but runs through a curated one in between is
// dropped — judging only the two endpoints would let it through, and the
// removal would take the curated section along.
func TestFilterEntryEditsSandwichTarget(t *testing.T) {
	text := "## Auto-persisted: 2026-01-01 15:04\n- machine start\n\n## Preferences\n- curated entry\n\n## Auto-persisted: 2026-01-02 15:04\n- machine end\n"
	kept, dropped := FilterEntryEditsToAutoPersisted(text, []EntryEdit{
		{Op: "remove", Target: "machine start\n\n## Preferences\n- curated entry\n\n## Auto-persisted: 2026-01-02 15:04\n- machine end"},
	})
	if len(kept) != 0 || len(dropped) != 1 {
		t.Fatalf("sandwich target must be dropped: kept=%v dropped=%v", kept, dropped)
	}
}

// TestFilterEntryEditsHeaderShape: only a "## Auto-persisted:" header that
// carries the timestamp auto-persist writes marks a machine section. A
// fenced example or a hand-typed variant leaves the entries after it
// curated; an indented curated header ends the machine section above it; a
// BOM in front of the first header does not hide it.
func TestFilterEntryEditsHeaderShape(t *testing.T) {
	cases := []struct {
		name, text, target string
		keep               bool
	}{
		{"fenced example header is not machine-owned",
			"## Notes\n```\n## Auto-persisted: example\n```\n- owner rule\n",
			"owner rule", false},
		{"fenced example with a real timestamp is not machine-owned",
			"## Notes\n```\n## Auto-persisted: 2006-01-02 15:04\n```\n- owner rule\n",
			"owner rule", false},
		{"header without timestamp is not machine-owned",
			"## Auto-persisted: misc\n- hand-written entry\n",
			"hand-written entry", false},
		{"indented curated header ends the machine section",
			"## Auto-persisted: 2026-01-01 15:04\n- machine entry\n  ## Owner\n- owner rule\n",
			"owner rule", false},
		{"tab-indented curated header ends the machine section",
			"## Auto-persisted: 2026-01-01 15:04\n- machine entry\n\t## Owner\n- owner rule\n",
			"owner rule", false},
		{"BOM before the first machine header",
			"\uFEFF## Auto-persisted: 2026-01-01 15:04\n- machine entry\n",
			"machine entry", true},
	}
	for _, tc := range cases {
		t.Run(tc.name, func(t *testing.T) {
			kept, dropped := FilterEntryEditsToAutoPersisted(tc.text, []EntryEdit{{Op: "remove", Target: tc.target}})
			if tc.keep && (len(kept) != 1 || len(dropped) != 0) {
				t.Fatalf("op must be kept: kept=%v dropped=%v", kept, dropped)
			}
			if !tc.keep && (len(kept) != 0 || len(dropped) != 1) {
				t.Fatalf("op must be dropped: kept=%v dropped=%v", kept, dropped)
			}
		})
	}
}

// TestFencedHeaderIsNotStructure: a header inside a balanced code fence is
// an example, while a real machine section after the fence still counts.
func TestFencedHeaderIsNotStructure(t *testing.T) {
	text := "## Notes\n```\n## Auto-persisted: 2006-01-02 15:04\n- example entry\n```\n- owner rule\n\n## Auto-persisted: 2026-01-01 15:04\n- machine entry\n"
	if got := strings.Join(memorySections(text), ""); got != text {
		t.Fatalf("round-trip mismatch:\ngot:  %q\nwant: %q", got, text)
	}
	kept, dropped := FilterEntryEditsToAutoPersisted(text, []EntryEdit{
		{Op: "remove", Target: "example entry"},
		{Op: "remove", Target: "owner rule"},
		{Op: "remove", Target: "machine entry"},
	})
	if len(kept) != 1 || kept[0].Target != "machine entry" || len(dropped) != 2 {
		t.Fatalf("only the real machine entry may be edited: kept=%v dropped=%v", kept, dropped)
	}
}

// TestUnclosedFenceFailsClosed: a fence left open makes the layout
// untrustworthy, so nothing counts as machine-written.
func TestUnclosedFenceFailsClosed(t *testing.T) {
	text := "```\n## Auto-persisted: 2026-01-01 15:04\n- machine entry\n"
	if sections := memorySections(text); sections != nil {
		t.Fatalf("an unclosed fence must yield no sections, got %q", sections)
	}
	if HasAutoPersistedSection(text) {
		t.Fatalf("an unclosed fence leaves nothing editable")
	}
	kept, dropped := FilterEntryEditsToAutoPersisted(text, []EntryEdit{{Op: "remove", Target: "machine entry"}})
	if len(kept) != 0 || len(dropped) != 1 {
		t.Fatalf("every op must be dropped: kept=%v dropped=%v", kept, dropped)
	}
}

// TestHasAutoPersistedSection: the tidy skips files with nothing editable.
func TestHasAutoPersistedSection(t *testing.T) {
	if HasAutoPersistedSection("## Preferences\n- hand-written entry\n") {
		t.Fatalf("a file without a machine section has nothing editable")
	}
	if !HasAutoPersistedSection("## Preferences\n- hand-written entry\n\n## Auto-persisted: 2026-01-01 15:04\n- machine entry\n") {
		t.Fatalf("a file with a machine section is editable")
	}
}

// TestFilterEntryEditsKeepsAmbiguousTarget: a target that appears more than
// once is kept for ApplyEntryEdits' own fail-closed skip.
func TestFilterEntryEditsKeepsAmbiguousTarget(t *testing.T) {
	text := "## Preferences\n- same fact\n- same fact\n"
	kept, dropped := FilterEntryEditsToAutoPersisted(text, []EntryEdit{
		{Op: "remove", Target: "same fact"},
	})
	if len(kept) != 1 || len(dropped) != 0 {
		t.Fatalf("ambiguous target must be kept: kept=%v dropped=%v", kept, dropped)
	}
}
