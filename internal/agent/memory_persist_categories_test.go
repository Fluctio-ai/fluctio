package agent

import (
	"context"
	"testing"
	"time"

	"github.com/fluctio-ai/fluctio/internal/config"
	"github.com/fluctio-ai/fluctio/internal/provider"
)

// TestAutoPersistPromptCategoriesAndOwnership pins the extract prompt's
// five memory_facts kinds and the one-item-one-file rule.
func TestAutoPersistPromptCategoriesAndOwnership(t *testing.T) {
	mem := NewMemory(t.TempDir())
	prov := &persistStubProvider{resp: emptyExtraction}
	AutoPersistMemory(context.Background(), mem, prov, "stub", []provider.Message{
		{Role: "user", Content: "hi"},
	})
	prompt := prov.bodies[0]
	for _, want := range []string{
		"memory_facts — what has been going on with the user, in exactly five kinds",
		"goal progress",
		"joint decisions",
		"open\n   questions or unresolved threads",
		"factual corrections",
		"notable personal events",
		"user_notes — who the user is: identity, profile, and preferences",
		"Each item belongs to ONE file only",
		"Never propose the same item\nfor both arrays",
	} {
		mustContain(t, prompt, want)
	}
	// The old free-form brief is what let "learnings" of every kind in.
	mustNotContain(t, prompt, "Key facts, decisions, or learnings")
}

// TestAgentIntroStatesMemoryOwnership: agent mode carries the USER.md /
// MEMORY.md boundary and keeps the model's own entries out of the machine
// sections; the chatbot intro has its own WHERE-to-write table and is
// untouched.
func TestAgentIntroStatesMemoryOwnership(t *testing.T) {
	store := newFakeMemoryStore()
	cb := newChatbotBuilder(store)
	chatterMem := cb.memory.WithUserID(chatterUID)

	cb.SetPromptMode(config.PromptModeAgent)
	agentPrompt := cb.BuildSystemPromptAs(chatterUID, chatterMem, time.Now())
	mustContain(t, agentPrompt, "never store the same fact in both files")
	mustContain(t, agentPrompt, "never under a ## Auto-persisted: section")
	mustNotContain(t, agentPrompt, "MEMORY.md = long-term facts worth remembering across turns.")
	// The self-update module used to send preferences to MEMORY.md too.
	mustNotContain(t, agentPrompt, "MEMORY.md: Update when you learn important facts, user preferences")
	mustContain(t, agentPrompt, "User preferences and profile details belong in USER.md, not here.")

	cb.SetPromptMode(config.PromptModeChatbot)
	chatbotPrompt := cb.BuildSystemPromptAs(chatterUID, chatterMem, time.Now())
	mustNotContain(t, chatbotPrompt, "never store the same fact in both files")
	mustNotContain(t, chatbotPrompt, "never under a ## Auto-persisted: section")
}
