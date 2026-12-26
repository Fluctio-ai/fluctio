package kb

import (
	"strings"
	"testing"
)

// TestChunkTextPreservesParagraphSeparators pins the v2 chunker contract:
// paragraph separators inside a chunk are the source's own "\n\n", because
// chunk text is what the article view renders (chunks re-joined by blank
// lines) and what recall hands the model — a single newline would glue a
// paragraph onto the list/quote/table row above it (159 paragraphs got
// swallowed into lists on a Wikipedia page in the measured corpus).
func TestChunkTextPreservesParagraphSeparators(t *testing.T) {
	const text = "Intro paragraph one.\n\n- one\n- two\n\nFollow-up paragraph after the list."
	chunks := ChunkText(text, 0, 0)
	var sb strings.Builder
	for i, c := range chunks {
		if i > 0 {
			sb.WriteString("\n\n")
		}
		sb.WriteString(c.Content)
	}
	if !strings.Contains(sb.String(), "- two\n\nFollow-up paragraph") {
		t.Fatalf("paragraph separator lost around a list:\n%s", sb.String())
	}
}
