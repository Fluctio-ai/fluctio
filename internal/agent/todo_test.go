package agent

import (
	"context"
	"os"
	"path/filepath"
	"strings"
	"testing"

	"github.com/fluctio-ai/fluctio/internal/agent/tools"
	"github.com/fluctio-ai/fluctio/internal/provider"
)

func TestParseTodoItems(t *testing.T) {
	cases := []struct {
		name string
		in   string
		want []TodoItem
	}{
		{
			name: "pending, done and cancelled",
			in:   "- [ ] alpha\n- [x] beta\n- [X] gamma\n- [-] dropped\n- [~] skipped\n",
			want: []TodoItem{
				{Text: "alpha"},
				{Text: "beta", Done: true},
				{Text: "gamma", Done: true},
				{Text: "dropped", Cancelled: true},
				{Text: "skipped", Cancelled: true},
			},
		},
		{
			name: "prose, headings and plain bullets are ignored",
			in:   "# Plan\nsome prose\n- not a checkbox\n* [x] built\n",
			want: []TodoItem{{Text: "built", Done: true}},
		},
		{
			name: "duplicate text merges and progress is kept",
			in:   "- [ ] step\n- [x] step\n- [ ] other\n- [-] other\n",
			want: []TodoItem{
				{Text: "step", Done: true},
				{Text: "other", Cancelled: true},
			},
		},
		{
			// Counting as both would make done+cancelled exceed the total,
			// and the panel's "all terminal" check would never pass.
			name: "done wins over cancelled so an item is never both",
			in:   "- [-] step\n- [x] step\n",
			want: []TodoItem{{Text: "step", Done: true}},
		},
		{
			name: "empty text and malformed boxes are skipped",
			in:   "- [ ]\n- [x]\n- [ ] real\n",
			want: []TodoItem{{Text: "real"}},
		},
	}
	for _, tc := range cases {
		t.Run(tc.name, func(t *testing.T) {
			got := ParseTodoItems(tc.in)
			if len(got) != len(tc.want) {
				t.Fatalf("len = %d, want %d (got %+v)", len(got), len(tc.want), got)
			}
			for i, w := range tc.want {
				if got[i].Text != w.Text || got[i].Done != w.Done || got[i].Cancelled != w.Cancelled {
					t.Fatalf("item %d = %+v, want %+v", i, got[i], w)
				}
			}
		})
	}
}

func TestTodoItemKeepsItsLineForEditHints(t *testing.T) {
	items := ParseTodoItems("* [ ] ship   it  (keep spacing)\n")
	if len(items) != 1 {
		t.Fatalf("items = %+v", items)
	}
	// The hint must quote the line exactly as the file has it — the model
	// pastes it into edit_file's old_string — but normalize the text used
	// for matching and display.
	if got, want := items[0].Line(), "* [ ] ship   it  (keep spacing)"; got != want {
		t.Fatalf("Line() = %q, want %q", got, want)
	}
	if got, want := items[0].WithBox("x"), "* [x] ship   it  (keep spacing)"; got != want {
		t.Fatalf("WithBox(x) = %q, want %q", got, want)
	}
	if got, want := items[0].Text, "ship   it  (keep spacing)"; got != want {
		t.Fatalf("Text = %q, want %q", got, want)
	}
}

// newTodoTestAgent builds an Agent whose file tools write straight to a
// temp workspace — the no-store, no-sandbox layout, so the gate's reads and
// archive writes are real file operations on real tool code paths.
func newTodoTestAgent(t *testing.T) (*Agent, string) {
	t.Helper()
	root := t.TempDir()
	a := &Agent{name: "todo-test", registry: tools.NewRegistry(root, root)}
	return a, root
}

func writeTodoFile(t *testing.T, root, body string) {
	t.Helper()
	if err := os.WriteFile(filepath.Join(root, "todo.md"), []byte(body), 0o644); err != nil {
		t.Fatalf("write todo.md: %v", err)
	}
}

func readTodoFile(t *testing.T, root string) string {
	t.Helper()
	data, err := os.ReadFile(filepath.Join(root, "todo.md"))
	if err != nil {
		t.Fatalf("read todo.md: %v", err)
	}
	return string(data)
}

// archivedSnapshots lists the todo.<TS>.<state>.md files in root.
func archivedSnapshots(t *testing.T, root string) map[string]string {
	t.Helper()
	entries, err := os.ReadDir(root)
	if err != nil {
		t.Fatalf("read dir: %v", err)
	}
	out := map[string]string{}
	for _, e := range entries {
		name := e.Name()
		if strings.HasPrefix(name, "todo.") && name != "todo.md" && strings.HasSuffix(name, ".md") {
			data, _ := os.ReadFile(filepath.Join(root, name))
			out[name] = string(data)
		}
	}
	return out
}

func TestEnforceTodoGateNoChecklist(t *testing.T) {
	a, _ := newTodoTestAgent(t)
	if r := a.enforceTodoGate(context.Background(), "", 0, true); r != nil {
		t.Fatalf("no todo.md must end the turn, got reminder %q", r.Content)
	}
}

func TestEnforceTodoGateOpenItemsRequestReconciliation(t *testing.T) {
	a, root := newTodoTestAgent(t)
	writeTodoFile(t, root, "# Plan\n\n- [x] fetched the data\n- [ ] write the summary\n* [ ]   notify the user  \n")

	r := a.enforceTodoGate(context.Background(), "", 0, true)
	if r == nil {
		t.Fatal("open items must send the turn back for reconciliation")
	}
	if r.Role != "system" {
		t.Fatalf("reminder role = %q, want system", r.Role)
	}
	// Every open line is quoted verbatim; the finished one is not re-listed.
	for _, want := range []string{"- [ ] write the summary", "* [ ]   notify the user"} {
		if !strings.Contains(r.Content, want) {
			t.Fatalf("reminder does not quote the open line %q:\n%s", want, r.Content)
		}
	}
	if strings.Contains(r.Content, "- [x] fetched the data") {
		t.Fatalf("reminder re-lists an item that is already done:\n%s", r.Content)
	}
	if !strings.Contains(r.Content, "edit_file") || !strings.Contains(r.Content, "Do NOT call write_file") {
		t.Fatalf("reminder must prescribe edit_file and forbid write_file:\n%s", r.Content)
	}

	// The budget is per turn: once spent, the same list ends the turn.
	if r := a.enforceTodoGate(context.Background(), "", maxTodoReconcileRounds, true); r != nil {
		t.Fatal("budget exhausted must end the turn")
	}
	// A reminder alone must not touch the file.
	if got := readTodoFile(t, root); !strings.Contains(got, "- [ ] write the summary") {
		t.Fatalf("todo.md was modified by a reminder-only pass:\n%s", got)
	}
}

func TestEnforceTodoGateTerminalListIsArchivedAndCleared(t *testing.T) {
	a, root := newTodoTestAgent(t)
	body := "# Plan\n\n- [x] fetched the data\n- [x] wrote the summary\n"
	writeTodoFile(t, root, body)

	if r := a.enforceTodoGate(context.Background(), "", 0, true); r != nil {
		t.Fatalf("a terminal list must end the turn, got reminder %q", r.Content)
	}
	if got := readTodoFile(t, root); got != "" {
		t.Fatalf("todo.md = %q, want it cleared so the progress panel hides", got)
	}
	snaps := archivedSnapshots(t, root)
	if len(snaps) != 1 {
		t.Fatalf("snapshots = %v, want exactly one", snaps)
	}
	for name, content := range snaps {
		if !strings.HasPrefix(name, "todo.") || !strings.HasSuffix(name, ".done.md") {
			t.Fatalf("snapshot name = %q, want todo.<TS>.done.md", name)
		}
		if content != body {
			t.Fatalf("snapshot content = %q, want the checklist verbatim", content)
		}
	}
}

func TestEnforceTodoGateCancelledPlanArchivesAsCancelled(t *testing.T) {
	a, root := newTodoTestAgent(t)
	writeTodoFile(t, root, "- [-] step one\n- [~] step two\n")
	if r := a.enforceTodoGate(context.Background(), "", 0, true); r != nil {
		t.Fatalf("a fully cancelled list is terminal, got reminder %q", r.Content)
	}
	snaps := archivedSnapshots(t, root)
	if len(snaps) != 1 {
		t.Fatalf("snapshots = %v, want exactly one", snaps)
	}
	for name := range snaps {
		if !strings.HasSuffix(name, ".cancelled.md") {
			t.Fatalf("snapshot name = %q, want todo.<TS>.cancelled.md", name)
		}
	}
}

func TestEnforceTodoGateWithoutEditToolOnlyArchives(t *testing.T) {
	a, root := newTodoTestAgent(t)
	body := "- [ ] something left\n"
	writeTodoFile(t, root, body)

	// canEdit=false is a chat-only turn: no edit_file, so asking is useless.
	if r := a.enforceTodoGate(context.Background(), "", 0, false); r != nil {
		t.Fatalf("chat-only turn must not be asked to reconcile, got %q", r.Content)
	}
	if got := readTodoFile(t, root); got != body {
		t.Fatalf("open list must be left alone, got %q", got)
	}
	if len(archivedSnapshots(t, root)) != 0 {
		t.Fatal("an open list must not be archived")
	}
}

func TestArchiveTodoIfTerminal(t *testing.T) {
	a, root := newTodoTestAgent(t)

	writeTodoFile(t, root, "- [x] done thing\n- [ ] open thing\n")
	a.archiveTodoIfTerminal(context.Background(), "")
	if got := readTodoFile(t, root); !strings.Contains(got, "- [ ] open thing") {
		t.Fatalf("open list was cleared by the archive-only path:\n%s", got)
	}

	writeTodoFile(t, root, "- [x] done thing\n")
	a.archiveTodoIfTerminal(context.Background(), "")
	if got := readTodoFile(t, root); got != "" {
		t.Fatalf("terminal list was not cleared: %q", got)
	}
	if len(archivedSnapshots(t, root)) != 1 {
		t.Fatal("terminal list was not snapshotted")
	}
}

// TestToolOffered: the todo gate only asks for reconciliation when
// edit_file is in the list the model will actually be given — tools can be
// dropped mid-turn while the registry still has them.
func TestToolOffered(t *testing.T) {
	defs := []provider.Tool{
		{Function: provider.ToolFunction{Name: "read_file"}},
		{Function: provider.ToolFunction{Name: "edit_file"}},
	}
	if !toolOffered(defs, "edit_file") {
		t.Fatal("edit_file is in the list")
	}
	hidden, _ := hideTrippedTools(defs, map[string]int{"edit_file": 5}, 5, nil)
	if toolOffered(hidden, "edit_file") {
		t.Fatal("a tripped edit_file must read as not offered")
	}
	if toolOffered(nil, "edit_file") || toolOffered(defs, "write_file") {
		t.Fatal("an absent tool must read as not offered")
	}
}
