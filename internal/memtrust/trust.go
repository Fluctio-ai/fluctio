// Package memtrust holds the shared trust/time display helpers for memory
// recall surfaces (07/08/09, 拍板 2026-12-31). One definition serves all
// three renderings — the [MEM] auto-injection (kb hook), the memory_search
// tool result, and the system prompt's tool discipline — so the wording
// cannot drift between surfaces. Leaf package: imports nothing but stdlib,
// so kb, agent/tools and agent can all depend on it without cycles.
package memtrust

import (
	"fmt"
	"strings"
	"time"
)

// FactLine renders one 06A current-value [FACT] line shared by the [MEM]
// block (kb hook) and the memory_search formatters.
func FactLine(key, value, basis, scope string, updatedAt time.Time) string {
	scopePart := ""
	if scope != "" {
		scopePart = " scope=" + scope
	}
	return fmt.Sprintf("[FACT] %s = %s (%s%s, 更新于 %s)",
		key, value, BasisLabel(basis), scopePart, updatedAt.Format("2006-01-02"))
}

// UnconfirmedMemoryDirective is the trust rule shared by the [MEM] header,
// the memory_search tool header and the system prompt's tool discipline
// (07 提示词策略, 拍板 2026-12-31): one sentence, three surfaces.
const UnconfirmedMemoryDirective = "Entries labeled 助手推断/未确认 (assistant-inferred, unconfirmed) must NOT be cited as user preferences, decisions or authorization; confirm with the user when needed."

// BasisLabel renders a summary's trust label for display. Legacy rows
// (empty basis) are user_stated (拍板 07-3).
func BasisLabel(basis string) string {
	switch strings.ToLower(strings.TrimSpace(basis)) {
	case "approved_decision":
		return "用户批准"
	case "assistant_inferred":
		return "助手推断（未确认）"
	case "evidence":
		return "执行/验证证据"
	default: // user_stated / legacy ''
		return "用户确认"
	}
}

// IsAssistantInferred reports whether a summary carries only the
// assistant's own inference (07-2: 彻底不注入自动 [MEM]).
func IsAssistantInferred(basis string) bool {
	return strings.EqualFold(strings.TrimSpace(basis), "assistant_inferred")
}

// BasisTimeLabel renders the per-item trust+time suffix the [MEM] block
// and memory_search both show (08 拍板: (kind｜basis｜更新于 …)).
func BasisTimeLabel(kind, basis string, updatedAt time.Time) string {
	parts := make([]string, 0, 3)
	if k := strings.ToLower(strings.TrimSpace(kind)); k == "durable" || k == "episodic" {
		parts = append(parts, k)
	}
	parts = append(parts, BasisLabel(basis))
	if !updatedAt.IsZero() {
		parts = append(parts, "更新于 "+updatedAt.Format("2006-01-02"))
	}
	return "(" + strings.Join(parts, "｜") + ")"
}
