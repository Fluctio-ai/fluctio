package channels

import (
	"strings"
	"testing"
	"unicode/utf8"
)

func TestSplitTextPreservesContentWithinRuneLimit(t *testing.T) {
	text := strings.Repeat("第一段内容，包含标点。", 8) + "\n\n" + strings.Repeat("第二段内容 abc def ", 10)
	limit := TextLimit{Max: 40, Unit: TextUnitRunes}
	chunks := splitText(text, limit)
	if got := strings.Join(chunks, ""); got != text {
		t.Fatalf("reconstructed text differs from original")
	}
	for i, c := range chunks {
		if n := utf8.RuneCountInString(c); n > limit.Max {
			t.Errorf("chunk %d has %d runes > %d", i, n, limit.Max)
		}
	}
}

func TestSplitTextByteLimitAndEmoji(t *testing.T) {
	text := strings.Repeat("你好🙂世界", 30)
	limit := TextLimit{Max: 50, Unit: TextUnitBytes}
	chunks := splitText(text, limit)
	if strings.Join(chunks, "") != text {
		t.Fatalf("byte split changed content")
	}
	for i, c := range chunks {
		if len(c) > limit.Max {
			t.Errorf("chunk %d is %d bytes > %d", i, len(c), limit.Max)
		}
		if !utf8.ValidString(c) {
			t.Errorf("chunk %d is invalid UTF-8", i)
		}
	}
}

func TestSplitTextPrefersParagraphBoundaryAndAvoidsTinyFragments(t *testing.T) {
	first := "短首段\n"
	body := strings.Repeat("正文内容。", 30)
	text := first + "\n" + body
	limit := TextLimit{Max: 100, Unit: TextUnitRunes}
	chunks := splitText(text, limit)
	if len(chunks) < 2 {
		t.Fatalf("expected multiple chunks, got %d", len(chunks))
	}
	// The first boundary inside the window is early (~1/3); it must not be
	// chosen, otherwise we'd emit a tiny fragment.
	if utf8.RuneCountInString(chunks[0]) < limit.Max/2 {
		t.Errorf("first chunk too small: %d runes (limit %d)", utf8.RuneCountInString(chunks[0]), limit.Max)
	}
	if strings.Join(chunks, "") != text {
		t.Fatalf("content lost while splitting")
	}
}

func TestSplitOutboundTextsMarkerRules(t *testing.T) {
	text := "一" + SplitMessageMarker + "二" + SplitMessageMarker + "三"
	allow := splitOutboundTexts(text, true, TextLimit{Max: 100, Unit: TextUnitRunes})
	if len(allow) != 3 || allow[0] != "一" || allow[1] != "二" || allow[2] != "三" {
		t.Fatalf("AllowSplit=true got %q", allow)
	}
	deny := splitOutboundTexts(text, false, TextLimit{Max: 100, Unit: TextUnitRunes})
	if len(deny) != 1 {
		t.Fatalf("AllowSplit=false should collapse to one text, got %q", deny)
	}
	if strings.Contains(deny[0], SplitMessageMarker) || !strings.Contains(deny[0], "一\n二\n三") {
		t.Fatalf("marker not collapsed to newline: %q", deny[0])
	}
}

func TestSplitOutboundTextsMarkerOnlyReturnsNil(t *testing.T) {
	if got := splitOutboundTexts(" "+SplitMessageMarker+" ", true, TextLimit{}); got != nil {
		t.Fatalf("marker-only text should produce no sends, got %q", got)
	}
}

func TestMergeStringsToMaxRespectsLimit(t *testing.T) {
	parts := []string{"aaaa", "bbbb", "cccc", "dddd"}
	merged := mergeStringsToMax(parts, TextLimit{Max: 10, Unit: TextUnitRunes}, 2)
	if len(merged) != 2 {
		t.Fatalf("want 2 merged parts, got %q", merged)
	}
	if strings.Join(merged, "\n") != strings.Join(parts, "\n") {
		t.Fatalf("merge lost content: %q", merged)
	}
	for _, p := range merged {
		if n := utf8.RuneCountInString(p); n > 10 {
			t.Errorf("merged part %q has %d runes > limit", p, n)
		}
	}
}
