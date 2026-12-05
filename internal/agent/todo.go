package agent

import (
	"context"
	"encoding/json"
	"fmt"
	"log/slog"
	"strings"
	"time"

	"github.com/fluctio-ai/fluctio/internal/agent/tools"
	"github.com/fluctio-ai/fluctio/internal/provider"
)

// todoFileName is the session-relative checklist file the agent maintains
// on multi-step turns ("Progress tracking via todo.md" in the system
// prompt). The chat UI parses it into the live progress panel.
const todoFileName = "todo.md"

// maxTodoReconcileRounds bounds the extra ReAct rounds a turn may spend on
// todo.md reconciliation: one to tick what was finished and cancel what was
// dropped, one for a slip-up. Past that the model has had its chance and
// the list stays behind as an honest record of what is still open.
const maxTodoReconcileRounds = 2

// TodoItem is one checkbox line of todo.md.
type TodoItem struct {
	Text      string
	Done      bool
	Cancelled bool // [-] / [~]: skipped or aborted — terminal, like Done

	// line is the checkbox line as it appears in the file (indentation
	// trimmed), so reconciliation hints can quote it verbatim.
	line string
}

// Line returns the item's checkbox line as it appears in the file.
func (it TodoItem) Line() string { return it.line }

// WithBox renders the item's line with its checkbox replaced by box
// (" ", "x" or "-").
func (it TodoItem) WithBox(box string) string {
	if len(it.line) < 5 {
		return "- [" + box + "] " + it.Text
	}
	return it.line[:3] + box + it.line[4:]
}

// ParseTodoItems extracts the checkbox items from a todo.md body. It is
// the one grammar the chat UI's progress panel and the runtime's
// end-of-turn gate both read, so they always agree on what is open:
//
//   - [ ] text  → pending
//   - [x] / [X] text → completed
//   - [-] / [~] text → cancelled / skipped
//
// Anything else (headings, prose, plain bullets) is ignored — todo.md
// doubles as a human-readable plan. Duplicate text is merged into one
// slot with progress kept: a stacked second list must neither show a step
// twice nor un-tick one. Done wins over cancelled so an item can never
// count as both (that would keep the panel from ever reaching "all
// terminal").
func ParseTodoItems(body string) []TodoItem {
	var out []TodoItem
	idx := map[string]int{}
	for _, line := range strings.Split(body, "\n") {
		trim := strings.TrimLeft(line, " \t")
		if !strings.HasPrefix(trim, "- [") && !strings.HasPrefix(trim, "* [") {
			continue
		}
		if len(trim) < 6 {
			continue
		}
		text := strings.TrimSpace(trim[5:])
		if text == "" {
			continue
		}
		box := trim[3]
		item := TodoItem{
			Text:      text,
			Done:      box == 'x' || box == 'X',
			Cancelled: box == '-' || box == '~',
			line:      trim,
		}
		if item.Done {
			item.Cancelled = false
		}
		if i, ok := idx[text]; ok {
			out[i].Done = out[i].Done || item.Done
			out[i].Cancelled = (out[i].Cancelled || item.Cancelled) && !out[i].Done
			continue
		}
		idx[text] = len(out)
		out = append(out, item)
	}
	return out
}

// OpenTodoItems returns the items that are neither done nor cancelled.
func OpenTodoItems(items []TodoItem) []TodoItem {
	var open []TodoItem
	for _, it := range items {
		if !it.Done && !it.Cancelled {
			open = append(open, it)
		}
	}
	return open
}

// readSessionTodo reads the session's todo.md through the same file tool
// the model uses, so the runtime sees exactly what its write_file /
// edit_file calls produced — the store-vs-sandbox routing is whatever the
// deployment routes the model's calls through. False when there is nothing
// to read: no file yet, or the agent has no file tools.
func (a *Agent) readSessionTodo(ctx context.Context) (string, bool) {
	if a.registry == nil {
		return "", false
	}
	fn := a.registry.GetFunc("read_file")
	if fn == nil {
		return "", false
	}
	out, err := fn(ctx, json.RawMessage(`{"path":"todo.md"}`))
	if err != nil {
		return "", false // not written yet — nothing to track
	}
	return strings.TrimPrefix(out, tools.MetaSandboxPrefix), true
}

// writeSessionFile writes a session-relative workspace file through the
// model's write_file tool (same routing guarantee as readSessionTodo).
func (a *Agent) writeSessionFile(ctx context.Context, path, content string) error {
	if a.registry == nil {
		return fmt.Errorf("no tool registry")
	}
	fn := a.registry.GetFunc("write_file")
	if fn == nil {
		return fmt.Errorf("write_file tool unavailable")
	}
	args, err := json.Marshal(map[string]string{"path": path, "content": content})
	if err != nil {
		return err
	}
	_, err = fn(ctx, args)
	return err
}

// enforceTodoGate is the runtime half of the todo.md lifecycle. The system
// prompt tells the model to tick items as it goes and to archive the list
// once it is terminal; weaker models routinely skip both, and the progress
// panel then stays pinned over the chat with unchecked steps long after the
// work is done. This runs every time the model produces a final answer:
//
//   - no checklist, or one with nothing left open → the runtime archives a
//     terminal list itself (dated snapshot, then todo.md cleared) so the
//     panel hides, and the turn may end;
//   - items still open, reconciliation allowed and rounds left → returns a
//     reminder; the loop feeds the answer back with it and runs another
//     round so the model ticks what it finished and cancels what it
//     dropped;
//   - otherwise → nil: the turn ends, and the list stays as the record of
//     what is genuinely not done.
//
// rounds is how many reconciliation rounds this turn already spent.
// canEdit is false when the model has no edit_file this turn (chat-only
// mode) — asking it to reconcile then would only burn rounds — so the gate
// only archives.
func (a *Agent) enforceTodoGate(ctx context.Context, chatterUID string, rounds int, canEdit bool) *provider.Message {
	body, ok := a.readSessionTodo(ctx)
	if !ok {
		return nil
	}
	items := ParseTodoItems(body)
	if len(items) == 0 {
		return nil
	}
	open := OpenTodoItems(items)
	if len(open) == 0 {
		a.archiveSessionTodo(ctx, chatterUID, body, items)
		return nil
	}
	if !canEdit || rounds >= maxTodoReconcileRounds {
		return nil
	}
	slog.Info("todo.md still has open items at end of turn — requesting reconciliation",
		"agent", a.name, "open", len(open), "round", rounds+1)
	return todoReconcileReminder(open)
}

// archiveTodoIfTerminal archives and clears a terminal checklist without a
// reconciliation round — for paths that cannot run one (the API's single
// streaming response can only carry one answer).
func (a *Agent) archiveTodoIfTerminal(ctx context.Context, chatterUID string) {
	body, ok := a.readSessionTodo(ctx)
	if !ok {
		return
	}
	items := ParseTodoItems(body)
	if len(items) == 0 || len(OpenTodoItems(items)) > 0 {
		return
	}
	a.archiveSessionTodo(ctx, chatterUID, body, items)
}

// archiveSessionTodo snapshots a terminal checklist to a dated file and
// clears the live one — the steps the prompt asks the model to do itself.
// The snapshot is named .done.md when at least one step was completed and
// .cancelled.md when the whole plan was called off. If the snapshot cannot
// be written the live list is left in place: losing the record is worse
// than a panel that stays up.
func (a *Agent) archiveSessionTodo(ctx context.Context, chatterUID, body string, items []TodoItem) {
	var loc *time.Location
	if a.ctxBuilder != nil {
		loc, _ = a.ctxBuilder.chatterLocation(chatterUID)
	}
	if loc == nil {
		loc = time.Local
	}
	state := "cancelled"
	for _, it := range items {
		if it.Done {
			state = "done"
			break
		}
	}
	snapshot := fmt.Sprintf("todo.%s.%s.md", time.Now().In(loc).Format("2006-01-02T15-04-05"), state)
	if err := a.writeSessionFile(ctx, snapshot, body); err != nil {
		slog.Warn("todo.md archive snapshot failed; leaving the live list in place",
			"agent", a.name, "file", snapshot, "error", err)
		return
	}
	if err := a.writeSessionFile(ctx, todoFileName, ""); err != nil {
		slog.Warn("clearing todo.md after archive failed", "agent", a.name, "error", err)
	}
	slog.Info("archived terminal todo.md", "agent", a.name, "items", len(items), "snapshot", snapshot)
}

// todoReconcileReminder is the transient system message that sends the
// model back to its checklist. It quotes every open line verbatim and the
// exact edit_file call shape, because transcribing a long item from
// memory is where weaker models lose the edit (old_string mismatch, then
// they give up and leave the box unticked).
func todoReconcileReminder(open []TodoItem) *provider.Message {
	var b strings.Builder
	b.WriteString("[todo.md check — required before this turn can end]\n")
	fmt.Fprintf(&b, "You just gave a final answer, but todo.md still has %d item(s) that are neither done nor cancelled:\n", len(open))
	for _, it := range open {
		fmt.Fprintf(&b, "%s\n", it.Line())
	}
	b.WriteString(`
The chat keeps showing the progress panel until the checklist is reconciled, so reconcile it NOW, with tool calls:
- For every item whose work you ALREADY finished in this turn, tick it: edit_file(path="todo.md", old_string="<its line above, exactly>", new_string="<the same line with [x]>").
- For every item that is genuinely NOT finished: either finish it now and then tick it, or — if it is being dropped or deferred — cancel it with the same edit and [-] in place of the box.
Rules: use edit_file only. Do NOT call write_file on todo.md, do not start a new plan, and do not touch items you already ticked. Archiving and clearing todo.md is done for you automatically once every item is [x] or [-] — do not snapshot or clear it yourself. Do not repeat your previous answer; after the edits, reply with one short line saying what was ticked or cancelled.
`)
	return &provider.Message{Role: "system", Content: b.String()}
}
