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
