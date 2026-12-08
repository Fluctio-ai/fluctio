package kb

import (
	"context"
	"testing"
	"time"
)

// TestSaveFlashTodoCRUD walks the full content-type lifecycle: flash/todo
// ingest with type stamped, status defaulting/validation, todo status flow via
// UpdateTodo, ErrTodoNotFound on a miss, and that flashes never leak into
// ListTodos (type='todo' scoped).
func TestSaveFlashTodoCRUD(t *testing.T) {
	db := setupKBVectorTestDB(t)
	store := NewKBStore(db, "sqlite")
	ctx := context.Background()
	const agent = "agt_crud"

	flashID, err := store.SaveFlash(ctx, agent, "第一个灵感\n后面还有细节")
	if err != nil {
		t.Fatalf("SaveFlash: %v", err)
	}

	end := time.Now().UTC().Add(24 * time.Hour).Format(time.RFC3339)
	todoID, err := store.SaveTodo(ctx, agent, "写周报", "", "", end)
	if err != nil {
		t.Fatalf("SaveTodo: %v", err)
	}
	if _, err := store.SaveTodo(ctx, agent, "x", "bogus", "", ""); err == nil {
		t.Fatal("expected error on invalid status")
	}

	// ListSources surfaces the new type column.
	srcs, err := store.ListSources(ctx, agent, 50, 0)
	if err != nil {
		t.Fatalf("ListSources: %v", err)
	}
	got := map[string]string{}
	for _, s := range srcs {
		got[s.ID] = s.Type
	}
	if got[flashID] != "flash" {
		t.Errorf("flash type = %q, want flash", got[flashID])
	}
	if got[todoID] != "todo" {
		t.Errorf("todo type = %q, want todo", got[todoID])
	}

	// ListTodos is todo-only and defaults to pending.
	todos, err := store.ListTodos(ctx, agent, "", 0)
	if err != nil {
		t.Fatalf("ListTodos: %v", err)
	}
	if len(todos) != 1 || todos[0].ID != todoID {
		t.Fatalf("ListTodos = %+v, want 1 todo %s", todos, todoID)
	}
	if todos[0].Status != "pending" {
		t.Errorf("status = %q, want pending", todos[0].Status)
	}
	if todos[0].EndAt == nil {
		t.Error("EndAt nil, want set")
	}
	if todos[0].Title != "写周报" {
		t.Errorf("title = %q, want 写周报", todos[0].Title)
	}

	// pending → in_progress shows up under "active".
	if err := store.UpdateTodo(ctx, agent, todoID, "", "in_progress", "", ""); err != nil {
		t.Fatalf("UpdateTodo in_progress: %v", err)
	}
	active, _ := store.ListTodos(ctx, agent, "active", 0)
	if len(active) != 1 || active[0].Status != "in_progress" {
		t.Fatalf("active after in_progress = %+v", active)
	}

	// done drops out of the active working set.
	if err := store.UpdateTodo(ctx, agent, todoID, "", "done", "", ""); err != nil {
		t.Fatalf("UpdateTodo done: %v", err)
	}
	if active2, _ := store.ListTodos(ctx, agent, "active", 0); len(active2) != 0 {
		t.Errorf("active after done = %d, want 0", len(active2))
	}

	// content edit rewrites the single chunk and re-derives the title.
	if err := store.UpdateTodo(ctx, agent, todoID, "写月度复盘报告", "", "", ""); err != nil {
		t.Fatalf("UpdateTodo content: %v", err)
	}
	var body string
	if err := db.QueryRow(`SELECT content FROM kb_entries WHERE source_id = ? AND agent_id = ? AND chunk_index = 0`, todoID, agent).Scan(&body); err != nil {
		t.Fatalf("read todo entry: %v", err)
	}
	if body != "写月度复盘报告" {
		t.Errorf("entry content = %q, want 写月度复盘报告", body)
	}
	todosAfter, _ := store.ListTodos(ctx, agent, "", 0)
	for _, s := range todosAfter {
		if s.ID == todoID && s.Title != "写月度复盘报告" {
			t.Errorf("title after content edit = %q, want 写月度复盘报告", s.Title)
		}
	}

	// wrong id / foreign type → ErrTodoNotFound.
	if err := store.UpdateTodo(ctx, agent, "nope", "", "done", "", ""); err != ErrTodoNotFound {
		t.Errorf("wrong id err = %v, want ErrTodoNotFound", err)
	}
	if err := store.UpdateTodo(ctx, agent, flashID, "", "done", "", ""); err != ErrTodoNotFound {
		t.Errorf("flash-as-todo err = %v, want ErrTodoNotFound", err)
	}
}

// TestListTodosDueWithin checks the reminder-window filter: a todo due inside
// the horizon is returned, one due beyond it is not; window=0 returns both.
func TestListTodosDueWithin(t *testing.T) {
	db := setupKBVectorTestDB(t)
	store := NewKBStore(db, "sqlite")
	ctx := context.Background()
	const agent = "agt_due"

	soonID, err := store.SaveTodo(ctx, agent, "soon", "pending", "",
		time.Now().UTC().Add(24*time.Hour).Format(time.RFC3339))
	if err != nil {
		t.Fatalf("SaveTodo soon: %v", err)
	}
	if _, err := store.SaveTodo(ctx, agent, "far", "pending", "",
		time.Now().UTC().Add(72*time.Hour).Format(time.RFC3339)); err != nil {
		t.Fatalf("SaveTodo far: %v", err)
	}

	due, _ := store.ListTodos(ctx, agent, "pending", 48)
	if len(due) != 1 || due[0].ID != soonID {
		t.Errorf("dueWithin 48h = %d (%+v), want 1 [%s]", len(due), due, soonID)
	}
	all, _ := store.ListTodos(ctx, agent, "pending", 0)
	if len(all) != 2 {
		t.Errorf("no-window pending = %d, want 2", len(all))
	}
}

// TestListTodosActiveFirst checks the two-tier listing: a done todo sorts
// behind open ones even when it is the most recently touched row — the old
// updated_at DESC order floated finished items to the top of the flat list
// the mobile client and knowledgebase_list_todos read.
func TestListTodosActiveFirst(t *testing.T) {
	db := setupKBVectorTestDB(t)
	store := NewKBStore(db, "sqlite")
	ctx := context.Background()
	const agent = "agt_order"

	firstID, err := store.SaveTodo(ctx, agent, "先建的旧任务", "pending", "", "")
	if err != nil {
		t.Fatalf("SaveTodo first: %v", err)
	}
	secondID, err := store.SaveTodo(ctx, agent, "后建的新任务", "pending", "", "")
	if err != nil {
		t.Fatalf("SaveTodo second: %v", err)
	}

	// Finish the FIRST todo last: it becomes the newest row, so a pure
	// updated_at DESC would have put it on top.
	if err := store.UpdateTodo(ctx, agent, firstID, "", "done", "", ""); err != nil {
		t.Fatalf("UpdateTodo done: %v", err)
	}

	todos, err := store.ListTodos(ctx, agent, "", 0)
	if err != nil {
		t.Fatalf("ListTodos: %v", err)
	}
	if len(todos) != 2 {
		t.Fatalf("ListTodos = %d rows, want 2", len(todos))
	}
	if todos[0].ID != secondID || todos[0].Status != "pending" {
		t.Errorf("todos[0] = %s (%s), want open %s", todos[0].ID, todos[0].Status, secondID)
	}
	if todos[1].ID != firstID || todos[1].Status != "done" {
		t.Errorf("todos[1] = %s (%s), want done %s last", todos[1].ID, todos[1].Status, firstID)
	}
}

// TestListDueTodosAndMarkReminded verifies the reminders-sweep working set:
// a todo due inside the window with empty reminded_at is returned; after
// MarkTodoReminded it drops out; rescheduling via UpdateTodo resets
// reminded_at so it becomes eligible again.
func TestListDueTodosAndMarkReminded(t *testing.T) {
	db := setupKBVectorTestDB(t)
	store := NewKBStore(db, "sqlite")
	ctx := context.Background()
	const agent = "agt_due2"

	dueID, err := store.SaveTodo(ctx, agent, "due soon", "pending", "",
		time.Now().UTC().Add(12*time.Hour).Format(time.RFC3339))
	if err != nil {
		t.Fatalf("SaveTodo: %v", err)
	}
	if _, err := store.SaveTodo(ctx, agent, "far future", "pending", "",
		time.Now().UTC().Add(72*time.Hour).Format(time.RFC3339)); err != nil {
		t.Fatalf("SaveTodo far: %v", err)
	}

	due, err := store.ListDueTodos(ctx, agent, 24)
	if err != nil {
		t.Fatalf("ListDueTodos: %v", err)
	}
	if len(due) != 1 || due[0].ID != dueID {
		t.Fatalf("ListDueTodos = %+v, want 1 [%s]", due, dueID)
	}

	if err := store.MarkTodoReminded(ctx, agent, dueID); err != nil {
		t.Fatalf("MarkTodoReminded: %v", err)
	}
	if due2, _ := store.ListDueTodos(ctx, agent, 24); len(due2) != 0 {
		t.Errorf("after mark, due = %d, want 0", len(due2))
	}

	// Rescheduling into the window resets reminded_at → re-eligible.
	if err := store.UpdateTodo(ctx, agent, dueID, "", "", "",
		time.Now().UTC().Add(8*time.Hour).Format(time.RFC3339)); err != nil {
		t.Fatalf("UpdateTodo: %v", err)
	}
	due3, _ := store.ListDueTodos(ctx, agent, 24)
	if len(due3) != 1 || due3[0].ID != dueID {
		t.Errorf("after reschedule, due = %+v, want 1 [%s]", due3, dueID)
	}
}
// flash/todo sources (which skip wiki generation) are reachable by the main
// Search via their chunk vectors, not just article/wiki hits.
func TestSearchRecallsFlashTodoByVector(t *testing.T) {
	db := setupKBVectorTestDB(t)
	db.SetMaxOpenConns(1) // :memory: is per-connection; pin one conn so the async embed goroutine and the queries share the same DB
	store := NewKBStore(db, "sqlite")
	store.SetRetriever(mockEmbedder{}, nil) // vector path on; mock embeds everything as [1,0,0]
	ctx := context.Background()
	const agent = "agt_recall"

	flashID, err := store.SaveFlash(ctx, agent, "灵感 about milk and 牛奶")
	if err != nil {
		t.Fatalf("SaveFlash: %v", err)
	}
	todoID, err := store.SaveTodo(ctx, agent, "去买 milk 牛奶", "pending", "", "")
	if err != nil {
		t.Fatalf("SaveTodo: %v", err)
	}
	// SaveFlash/SaveTodo fire embed async; run it synchronously here so the
	// vectors are committed before Search (the async goroutine may not win the
	// race in-test). embedSourceEntries is idempotent with the async one.
	store.embedSourceEntries(ctx, agent, flashID)
	store.embedSourceEntries(ctx, agent, todoID)

	results, err := store.Search(ctx, agent, "milk 牛奶", 5, 0, 0.5, 0.0)
	if err != nil {
		t.Fatalf("Search: %v", err)
	}
	var sawFlash, sawTodo bool
	for _, r := range results {
		switch r.ContentType {
		case "flash":
			sawFlash = true
		case "todo":
			sawTodo = true
		}
	}
	if !sawFlash {
		t.Errorf("flash not recalled by Search: %+v", results)
	}
	if !sawTodo {
		t.Errorf("todo not recalled by Search: %+v", results)
	}
}
