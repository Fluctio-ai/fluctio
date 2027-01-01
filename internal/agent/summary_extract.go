package agent

import (
	"context"
	"encoding/json"
	"errors"
	"fmt"
	"log/slog"
	"regexp"
	"strings"
	"sync"
	"time"

	"github.com/fluctio-ai/fluctio/internal/config"
	"github.com/fluctio-ai/fluctio/internal/embedding"
	"github.com/fluctio-ai/fluctio/internal/llmjson"
	"github.com/fluctio-ai/fluctio/internal/provider"
	"github.com/fluctio-ai/fluctio/internal/session"
	"github.com/fluctio-ai/fluctio/internal/store"
)

// seqSegment is one [start,end] seq range a topic covers. Mirrors the
// JSON shape the LLM emits so it unmarshals directly.
type seqSegment struct {
	S int `json:"s"`
	E int `json:"e"`
}

// SupersedeRef is one supersedes entry (06 选项 B, 拍板 2026-12-31): the
// LLM must state WHY it claims a replacement ({old_id, reason}), so the
// chain is auditable in logs instead of a bare id flip. The JSON may also
// arrive in the legacy bare-id shape ([17]) — both unmarshal.
type SupersedeRef struct {
	OldID  int64  `json:"old_id"`
	Reason string `json:"reason"`
}

func (r *SupersedeRef) UnmarshalJSON(b []byte) error {
	var id int64
	if err := json.Unmarshal(b, &id); err == nil {
		r.OldID = id
		return nil
	}
	type plain SupersedeRef
	var p plain
	if err := json.Unmarshal(b, &p); err != nil {
		return err
	}
	*r = SupersedeRef(p)
	return nil
}

// ExtractedFact is one scalar fact (06 选项 A, 拍板后重启): a changeable
// user-stated value with a dot-separated key. Facts ride the SAME
// extraction call as the topic — no extra model call.
type ExtractedFact struct {
	Key   string `json:"key"`   // dot-separated lowercase (refund.fee)
	Value string `json:"value"` // the current scalar value
	Scope string `json:"scope"` // optional environment tag ('' = unscoped)
}

// ExtractedTopic is one topic the LLM distilled from a conversation
// window. A window may yield several topics (interleaved conversations),
// each with its own summary and the disjoint seq ranges it actually
// covers — so a future fetch_messages retrieves only the messages
// belonging to that topic, not the whole interleaved window.
type ExtractedTopic struct {
	Topic      string          `json:"topic"`
	Summary    string          `json:"summary"`
	Keywords   []string        `json:"keywords"`
	Importance int             `json:"importance"`
	Kind       string          `json:"kind"`       // "durable" (stable fact/preference/decision) | "episodic" (one-off session event)
	Basis      string          `json:"basis"`      // 07: "user_stated" | "approved_decision" | "assistant_inferred" | "evidence"
	Supersedes []SupersedeRef  `json:"supersedes"` // {old_id, reason} pairs from candidate memories this topic replaces
	Segments   []seqSegment    `json:"segments"`
	Facts      []ExtractedFact `json:"facts"` // 06A: 0-4 changeable scalars (empty when none)
}

// ExtractedShelved is one open loop the extractor noticed in the window:
// a deferred topic, a promise, or an unanswered question. It is stored in
// shelved_candidates (NOT conversation_summaries) so it never pollutes
// recall. Seq anchors the user's line in session_messages.
type ExtractedShelved struct {
	Kind         string `json:"kind"`
	Topic        string `json:"topic"`
	Context      string `json:"context"`
	Reason       string `json:"reason"`
	Seq          int    `json:"seq"`
	ActionPrompt string `json:"action_prompt"`
}

// shelvedExtract is the Pass-3-style settlement section of a summary
// extraction: new open loops from this window plus the ids of inherited
// candidates this window actually advanced.
type shelvedExtract struct {
	New      []ExtractedShelved `json:"new"`
	Resolved []int64            `json:"resolved"`
}

// extractOutcome is the full LLM answer: topics for recall plus the
// independent shelved settlement. ShelvedInvalid marks a section that was
// present but malformed — the caller queues a shelved-only retry because
// the topic summary itself succeeded and the window will not be re-read.
type extractOutcome struct {
	Topics         []ExtractedTopic
	Shelved        shelvedExtract
	ShelvedInvalid bool
}

// extractConversationTopics calls the LLM to split a message window into
// one or more topics, each annotated with the seq ranges it covers.
// Returns nil when the model says nothing is worth saving. Errors only
// on network/parse failure. Used for the FULL extraction path (session
// never summarized before).
func extractConversationTopics(
	ctx context.Context,
	prov provider.Provider,
	model string,
	recent []store.ConversationSummary,
	open []store.ShelvedCandidate,
	shelvedOn bool,
	factKeys []string,
	messages []store.SessionMessage,
) (extractOutcome, error) {
	out, err := callExtractTopics(ctx, prov, model, messages, false, nil, recent, open, shelvedOn, factKeys)
	if err != nil {
		return extractOutcome{}, err
	}
	out.Topics = validateTopics(out.Topics, messages, nil)
	return out, nil
}

// mergeConversationTopics is the INCREMENTAL extraction path. Given the
// session's existing topic rows + only the NEW messages since the last
// summary, the LLM returns the full updated topic list — continuing
// existing topics (appending new seq segments) and adding new ones.
func mergeConversationTopics(
	ctx context.Context,
	prov provider.Provider,
	model string,
	existing []store.ConversationSummary,
	recent []store.ConversationSummary,
	open []store.ShelvedCandidate,
	shelvedOn bool,
	factKeys []string,
	messages []store.SessionMessage,
) (extractOutcome, error) {
	out, err := callExtractTopics(ctx, prov, model, messages, true, existing, recent, open, shelvedOn, factKeys)
	if err != nil {
		return extractOutcome{}, err
	}
	out.Topics = validateTopics(out.Topics, messages, existing)
	return out, nil
}

func callExtractTopics(
	ctx context.Context,
	prov provider.Provider,
	model string,
	messages []store.SessionMessage,
	incremental bool,
	existing []store.ConversationSummary,
	recent []store.ConversationSummary,
	open []store.ShelvedCandidate,
	shelvedOn bool,
	factKeys []string,
) (extractOutcome, error) {
	if len(messages) == 0 {
		return extractOutcome{}, nil
	}

	transcript := renderTranscript(messages)
	if transcript == "" {
		return extractOutcome{}, nil
	}

	var prompt string
	if incremental {
		prompt = buildIncrementalPrompt(existing, recent, renderOpenShelved(open), transcript, shelvedOn, factKeys)
	} else {
		prompt = buildFullPrompt(recent, renderOpenShelved(open), transcript, shelvedOn, factKeys)
	}

	// 8192 fits the multi-topic JSON a large window distills, including
	// Chinese summaries — a 96-message session produced 6+ topics that
	// overflowed 4096 mid-character and failed to parse.
	content, err := callJSON(ctx, prov, model, prompt, 8192)
	if err != nil {
		return extractOutcome{}, fmt.Errorf("extract topics LLM call: %w", err)
	}
	if content == "" {
		// Some models (e.g. deepseek-v4-flash) accept JSON-mode
		// response_format without error but emit an empty body — the
		// upstream call succeeds (no error) yet there is nothing to
		// parse. Treat it as "nothing extractable this batch" rather
		// than a parse error: returning nil advances last_summarized_seq
		// so the idle sweep won't keep re-trying the same window, and
		// avoids a warning storm. The summary is simply stored without
		// fresh topics for this run.
		slog.Debug("conversation summary: empty LLM body, skipping topics",
			"model", model)
		return extractOutcome{}, nil
	}
	return parseTopicsBody(content)
}

// renderTranscript formats messages for an extraction prompt: one
// [seq=N role=...] line each, skipping system rows, injected origins and
// truncating long content. Shared by the summary and retry paths so both
// see the same window.
func renderTranscript(messages []store.SessionMessage) string {
	var b strings.Builder
	for _, m := range messages {
		if m.Role == "system" || m.Origin != "" {
			continue
		}
		content := m.Content
		if len(content) > 500 {
			content = content[:500] + "..."
		}
		fmt.Fprintf(&b, "[seq=%d role=%s] %s\n", m.Seq, m.Role, content)
	}
	return b.String()
}

// callJSON runs one JSON-mode extraction call with thinking disabled and
// a bounded timeout. Returns "" for an empty body (some models accept
// response_format but answer nothing). Fence stripping is left to
// llmjson.UnmarshalLLM in the parser.
func callJSON(ctx context.Context, prov provider.Provider, model, prompt string, maxTokens int) (string, error) {
	c, cancel := context.WithTimeout(provider.WithJSONMode(provider.WithNoThinking(ctx)), 150*time.Second)
	defer cancel()
	resp, err := prov.Chat(c, []provider.Message{{Role: "user", Content: prompt}}, nil, model, maxTokens, 0.3)
	if err != nil {
		return "", err
	}
	return strings.TrimSpace(resp.Content), nil
}

// parseTopicsBody decodes the LLM's topics output via the shared llmjson
// entry point — the prompt (and JSON mode) asks for
// {"topics":[...],"shelved":{...}}, but models have been observed
// dropping the wrapper (bare array) and/or emitting bare quotes inside
// summaries; llmjson.UnmarshalLLM tolerates both plus fences, so a drift
// doesn't fail the same window on every idle sweep.
//
// The shelved section is decoded separately from raw message bytes: a
// malformed shelved block degrades to no settlement instead of taking the
// topics down with it. The top-level struct keeps exactly one slice field
// (Topics) so the bare-array fallback still recognizes it.
func parseTopicsBody(content string) (extractOutcome, error) {
	var parsed struct {
		Topics  []ExtractedTopic `json:"topics"`
		Shelved any              `json:"shelved"`
	}
	if err := llmjson.UnmarshalLLM(content, &parsed); err != nil {
		return extractOutcome{}, fmt.Errorf("parse topics JSON: %w (raw=%q)", err, content)
	}
	out := extractOutcome{Topics: parsed.Topics}
	if parsed.Shelved != nil {
		m, ok := parsed.Shelved.(map[string]any)
		if !ok {
			out.ShelvedInvalid = true
			slog.Warn("conversation summary: shelved section is not an object")
		} else if b, merr := json.Marshal(m); merr != nil {
			out.ShelvedInvalid = true
		} else if uerr := json.Unmarshal(b, &out.Shelved); uerr != nil {
			out.ShelvedInvalid = true
			slog.Warn("conversation summary: shelved section unparseable", "error", uerr)
		}
	}
	return out, nil
}

// renderOpenShelved formats the inherited open candidates for the prompt:
// id + topic + since only, capped at 20 (the list the model may resolve).
func renderOpenShelved(open []store.ShelvedCandidate) string {
	type row struct {
		ID    int64  `json:"id"`
		Topic string `json:"topic"`
		Since string `json:"since"`
	}
	rows := make([]row, 0, len(open))
	for _, c := range open {
		rows = append(rows, row{ID: c.ID, Topic: c.Topic, Since: c.Since})
	}
	b, err := json.Marshal(rows)
	if err != nil {
		return "[]"
	}
	return string(b)
}

func seqRangeOf(messages []store.SessionMessage) (int, int) {
	if len(messages) == 0 {
		return 0, 0
	}
	mn, mx := messages[0].Seq, messages[0].Seq
	for _, m := range messages[1:] {
		if m.Seq < mn {
			mn = m.Seq
		}
		if m.Seq > mx {
			mx = m.Seq
		}
	}
	return mn, mx
}

func validateTopics(parsed []ExtractedTopic, messages []store.SessionMessage, existing []store.ConversationSummary) []ExtractedTopic {
	mn, mx := seqRangeOf(messages)
	existingSegSet := map[[2]int]bool{}
	for _, e := range existing {
		for _, s := range e.Segments {
			existingSegSet[[2]int{s[0], s[1]}] = true
		}
	}
	var cleaned []ExtractedTopic
	for _, t := range parsed {
		if strings.TrimSpace(t.Topic) == "" || strings.TrimSpace(t.Summary) == "" {
			continue
		}
		var valid []seqSegment
		for _, seg := range t.Segments {
			if seg.S > seg.E {
				seg.S, seg.E = seg.E, seg.S
			}
			inWindow := seg.S >= mn && seg.E <= mx
			if inWindow || existingSegSet[[2]int{seg.S, seg.E}] {
				valid = append(valid, seg)
			}
		}
		if len(valid) == 0 {
			continue
		}
		t.Segments = valid
		if t.Importance < 1 {
			t.Importance = 3
		}
		if t.Importance > 5 {
			t.Importance = 5
		}
		if t.Keywords == nil {
			t.Keywords = []string{}
		}
		// 07 (拍板 2026-12-31): 拿不准填 assistant_inferred — an omitted or
		// unrecognized basis defaults to the assistant's own inference, so
		// only explicit user assertion reaches the user_stated tier.
		t.Basis = store.NormalizeSummaryBasis(t.Basis)
		if t.Basis == "" {
			t.Basis = store.SummaryBasisAssistantInferred
		}
		// 06A facts cleanup: normalize keys, drop invalid/empty values and
		// per-topic duplicate keys, cap at 4 (the design's per-topic budget).
		seenFact := map[string]bool{}
		facts := make([]ExtractedFact, 0, len(t.Facts))
		for _, f := range t.Facts {
			f.Key = store.NormalizeFactKey(f.Key)
			f.Value = strings.TrimSpace(f.Value)
			f.Scope = strings.TrimSpace(f.Scope)
			uk := f.Key + "|" + f.Scope
			if f.Key == "" || f.Value == "" || seenFact[uk] {
				continue
			}
			seenFact[uk] = true
			facts = append(facts, f)
			if len(facts) >= 4 {
				break
			}
		}
		t.Facts = facts
		cleaned = append(cleaned, t)
	}
	return cleaned
}

// renderRecentMemories formats the agent's recent cross-session memories
// for the extraction prompt: id + topic + truncated summary, enough for
// the LLM to (a) skip re-storing what's already remembered and (b) mark a
// new topic as superseding a now-outdated memory.
func renderRecentMemories(recent []store.ConversationSummary) string {
	if len(recent) == 0 {
		return "[]"
	}
	type row struct {
		ID      int64  `json:"id"`
		Topic   string `json:"topic"`
		Summary string `json:"summary"`
	}
	rows := make([]row, 0, len(recent))
	for _, r := range recent {
		rows = append(rows, row{ID: r.ID, Topic: r.Topic, Summary: truncateStr(r.Summary, 160)})
	}
	b, err := json.Marshal(rows)
	if err != nil {
		return "[]"
	}
	return string(b)
}

// topicJSONSchema is the shared extraction contract for full and incremental
// prompts; field changes must not drift between first extraction and rewrite.
const topicJSONSchema = `{"topic":"...","summary":"...","keywords":[...],"importance":N,"kind":"durable|episodic","basis":"user_stated","supersedes":[{"old_id":N,"reason":"..."}],"segments":[{"s":N,"e":N}],"facts":[{"key":"refund.fee","value":"23","scope":""}]}`

func buildFullPrompt(recent []store.ConversationSummary, openJSON, transcript string, shelvedOn bool, factKeys []string) string {
	shelvedBlock, shelvedSchema, emptyHint := shelvedPromptParts(shelvedOn, openJSON)
	return fmt.Sprintf(`Analyze this conversation excerpt. Each line is tagged with its seq number and role.

CRITICAL — OUTPUT LANGUAGE:
The summary and keywords MUST be in the same language as the conversation.
- Chinese conversation → Chinese summary + Chinese keywords
- English conversation → English summary + English keywords
- Mixed → use the language the user typed in
This is load-bearing: a Chinese-speaking user can only search in Chinese. A summary in the wrong language will NEVER be found by later queries.

WORTH-REMEMBERING GATE (skip before summarizing):
Emit NO topic for one-off task completions and ephemeral exchanges — generating an image on request, testing a feature/channel, asking who you are or what tools exist, installing/listing things that were immediately undone, transient status checks. A topic must be something that would change how a FUTURE conversation behaves. When in doubt, skip it — the corpus must stay small to stay useful.

Group the excerpt into TOPICS. Real conversations interleave several topics (e.g. weather small-talk wedged between health-advice threads). Each topic becomes its own recallable summary, scoped to ONLY the seq ranges where it was actually discussed — so future retrieval fetches the verbatim messages of that topic without unrelated turns.

For each topic emit:
- topic: short label (<=8 words) in the conversation's language
- summary: 1-2 sentences in the conversation's language
- keywords: 3-7 keywords in the conversation's language
- importance: 1-5 (usefulness to a FUTURE conversation; 1=trivial, 5=key fact/decision/preference)
- kind: "durable" for stable facts, preferences, decisions, user/family profile, long-term projects and setups; "episodic" for session-specific events and state that may go stale
- basis: WHO asserted the decisive content (trust labeling, shown to future recall):
    "user_stated" — the USER explicitly said / confirmed / chose it (their own words in the transcript)
    "approved_decision" — a plan or decision the user explicitly approved
    "assistant_inferred" — YOU inferred / suggested / summarized it and the user never explicitly confirmed
    "evidence" — a tool/task execution result or verifiable fact
  WHEN IN DOUBT use "assistant_inferred"; only the user's explicit statement, correction or choice upgrades to "user_stated". The assistant asking and answering itself does NOT count as user_stated.
- supersedes: array of {"old_id":N,"reason":"why this replaces it"} — entries from CANDIDATE MEMORIES below that this topic directly REPLACES (a state flipped: something installed then removed, a plan cancelled or changed, a preference overridden). Use ONLY old_id values from that list, and always fill reason. Empty array otherwise. When in doubt, empty.
- segments: list of {"s":N,"e":N} pairs. s and e are seq numbers SHOWN IN THE TRANSCRIPT that belong to this topic. A topic spanning disjoint ranges gets several pairs. Use the exact seq numbers from the transcript; do not invent numbers not present.
- facts: 0-4 entries {"key":"refund.fee","value":"23","scope":""} — ONLY changeable scalars the USER explicitly stated (numbers/amounts, dates/cadence, toggles, names, owners, preferences). key = dot-separated lowercase english; when the value maps to a key in ACTIVE FACT KEYS below, reuse that EXACT key (防止 key 漂移). scope = optional environment tag (prod/dev/…), empty when unscoped. Do NOT extract questions, hypotheses, references to history (上次/之前/原来), or your own suggestions. Empty array when nothing qualifies.

Skip greetings, small talk, chit-chat, unresolved errors — emit NO topic for them.

%s

CANDIDATE MEMORIES from other sessions (JSON; for dedup + supersedes — the most recent entries PLUS entries lexically/vector similar to this window):
%s

ACTIVE FACT KEYS (JSON array; reuse an exact key when it matches, never invent a near-duplicate):
%s

Output STRICT JSON only — no markdown fences, no commentary:
{"topics":[%s]}%s}

If nothing is worth remembering: %s

Conversation:
%s`, shelvedBlock, renderRecentMemories(recent), renderFactKeys(factKeys), topicJSONSchema, shelvedSchema, emptyHint, transcript)
}

// shelvedJSONContract is the settlement schema shared by the full,
// incremental and retry prompts — a field change edits one string.
const shelvedJSONContract = `"shelved":{"new":[{"kind":"deferred|commitment|awaiting_user","topic":"...","context":"...","reason":"...","seq":N,"action_prompt":"..."}],"resolved":[N]}`

// shelvedPromptParts returns the three prompt fragments that gate shelved
// extraction: the instruction block, the schema suffix and the empty-result
// example. Disabled agents get none of them, so their extraction prompt is
// byte-identical to the pre-feature one.
func shelvedPromptParts(enabled bool, openJSON string) (block, schema, emptyHint string) {
	if !enabled {
		return "", "", `{"topics":[]}`
	}
	return shelvedPromptBlock(openJSON), "," + shelvedJSONContract,
		`{"topics":[],"shelved":{"new":[],"resolved":[]}}`
}

// shelvedPromptBlock is the shared open-loops instruction + the inherited
// candidate list, appended to both extraction prompts. Topics and shelved
// are explicitly separate: the topic gate skips one-off/unresolved chatter,
// while shelved exists precisely to catch what is unfinished.
func shelvedPromptBlock(openJSON string) string {
	return fmt.Sprintf(`SHELVED LEDGER (separate from topics — never merge them):
A shelved item is an open loop, not knowledge: the user said they would come back to something (deferred), made a promise to do something (commitment), or you asked a question and they moved on (awaiting_user). Topics describe what was discussed; shelved tracks what is still unfinished.
- new[]: open loops created in THIS window only. 0-5 items, be strict; empty array when nothing qualifies.
  kind: "deferred" | "commitment" | "awaiting_user"
  topic: <=30 characters, in the conversation's language
  context: one sentence of the situation
  reason: why it is unfinished
  seq: the user's line's seq as shown in the transcript
  action_prompt: one imperative sentence to run if the user accepts
- resolved[]: ids from OPEN SHELVED below that this window actually advanced or completed. Mentioning is not resolving.
- An item already in OPEN SHELVED must NOT be repeated in new[].

OPEN SHELVED (JSON; ids are the only valid resolved values):
%s`, openJSON)
}

func buildIncrementalPrompt(existing []store.ConversationSummary, recent []store.ConversationSummary, openJSON, transcript string, shelvedOn bool, factKeys []string) string {
	shelvedBlock, shelvedSchema, _ := shelvedPromptParts(shelvedOn, openJSON)
	tail := ""
	if shelvedOn {
		tail = " with empty shelved arrays"
	}
	type seg struct {
		S int `json:"s"`
		E int `json:"e"`
	}
	type existingTopic struct {
		Topic      string   `json:"topic"`
		Summary    string   `json:"summary"`
		Keywords   []string `json:"keywords"`
		Importance int      `json:"importance"`
		Segments   []seg    `json:"segments"`
	}
	old := make([]existingTopic, 0, len(existing))
	for _, e := range existing {
		segs := make([]seg, 0, len(e.Segments))
		for _, s := range e.Segments {
			segs = append(segs, seg{S: s[0], E: s[1]})
		}
		old = append(old, existingTopic{
			Topic: e.Topic, Summary: e.Summary, Keywords: e.Keywords,
			Importance: e.Importance, Segments: segs,
		})
	}
	existingJSON, _ := json.Marshal(old)

	return fmt.Sprintf(`You are maintaining a conversation's topic index. Below are the EXISTING topics already summarized for this session, plus NEW messages that arrived since the last summary.

CRITICAL — OUTPUT LANGUAGE: summary and keywords MUST match the conversation's language (Chinese→Chinese, English→English, mixed→the user's language). A summary in the wrong language will NEVER be found by later queries.

Your job: output the FULL updated topic list.
- Topics that CONTINUE in the new messages: keep them, refresh the summary to cover both old and new content, APPEND the new seq segments to the existing segments list (do NOT drop the old ones).
- Brand-new topics in the new messages: add them with their own segments.
- Topics NOT touched by the new messages: carry them over UNCHANGED (same summary, same segments, same importance).
- Skip greetings/chit-chat/unresolved errors — emit no topic for them. Also skip one-off task completions (image generation on request, feature tests, identity questions): a topic must change how a FUTURE conversation behaves.
- kind: "durable" for stable facts/preferences/decisions/profile; "episodic" for session-specific events and state that may go stale.
- basis: who asserted the decisive content — "user_stated" (the user's own explicit words), "approved_decision" (user-approved plan), "assistant_inferred" (you inferred it, user never confirmed — WHEN IN DOUBT USE THIS), "evidence" (tool/task result or verifiable fact).
- supersedes: if a new topic directly REPLACES one of the CANDIDATE MEMORIES below (state flipped: installed then removed, plan changed), emit {"old_id":N,"reason":"why"} — only old_id values from that list, always with a reason; empty otherwise.
- facts: 0-4 entries {"key","value","scope"} for changeable scalars the USER explicitly stated in the NEW messages; reuse an EXACT key from ACTIVE FACT KEYS when it matches. No questions/hypotheses/history references; empty array otherwise.

EXISTING TOPICS (JSON; segments are [seq_start, seq_end] pairs already covered):
%s

CANDIDATE MEMORIES from other sessions (JSON; for supersedes — the most recent entries PLUS entries lexically/vector similar to this window):
%s

ACTIVE FACT KEYS (JSON array; reuse an exact key when it matches, never invent a near-duplicate):
%s

%s

NEW MESSAGES (each tagged with seq and role; use the exact seq numbers shown):
%s

Rules:
- Every segment from EXISTING topics that you carry over MUST reappear unchanged in the output.
- New segments must use seq numbers FROM THE NEW MESSAGES transcript only.
- Do not invent seq numbers not present in either source.

Output STRICT JSON only — no markdown fences:
{"topics":[%s]}%s}

If the new messages add nothing worth remembering, return the existing topics unchanged%s.`,
		string(existingJSON), renderRecentMemories(recent), renderFactKeys(factKeys), shelvedBlock, transcript, topicJSONSchema, shelvedSchema, tail)
}

// summarizeIdleSessions scans this agent's sessions that have been
// quiet for at least idleAfter and have at least minMessages messages,
// and runs persistConversationSummary on each (incremental when the
// session was summarized before). It's the background safety net for
// conversations the user ended by walking away.
//
// Best-effort: per-session errors are logged and the sweep moves on.
func (a *Agent) summarizeIdleSessions(ctx context.Context, idleAfter time.Duration, minMessages int) {
	db, ok := a.dataStore.(*store.DBStore)
	if !ok || a.provider == nil {
		return
	}
	cutoff := time.Now().Add(-idleAfter)
	sessions, err := db.ListIdleSessions(ctx, a.agentID, cutoff, minMessages)
	if err != nil {
		slog.Warn("idle summary: list sessions failed",
			"agent", a.agentID, "error", err)
		return
	}
	for _, s := range sessions {
		if ctx.Err() != nil {
			return
		}
		if !s.UpdatedAt.Before(cutoff) {
			continue
		}
		slog.Info("idle summary: summarizing quiet session",
			"agent", a.agentID, "session", s.SessionKey,
			"messages", s.MessageCount, "idle_for", time.Since(s.UpdatedAt).Round(time.Minute))
		persistConversationSummary(ctx, db, a.bgProvider(), a.summaryModelFor(), a.embedder,
			a.ownerUserID, a.agentID, s.SessionKey)
	}
}

func (a *Agent) summaryModelFor() string {
	if a.summaryModel != "" {
		return a.summaryModel
	}
	return a.model
}

// persistConversationSummary loads a session's messages from the store
// (each carrying its true DB seq), runs full or incremental extraction,
// and writes the topic rows. Triggered by /compact, new-session, and
// the idle-session sweep.
//
// Incremental: when last_summarized_seq > 0, only messages with seq >
// that value are fed to the LLM, alongside the existing topic list for
// merge. Old messages are never re-fed. On success the session's rows
// are replaced with the merged set and last_summarized_seq is advanced.
// Best-effort: logs errors but never propagates them — summary failures
// must not crash the main conversation flow.
func persistConversationSummary(
	ctx context.Context,
	db *store.DBStore,
	prov provider.Provider,
	model string,
	emb embedding.Embedder,
	userID, agentID, sessionKey string,
) {
	if db == nil || prov == nil {
		return
	}
	allMsgs, err := db.ListSessionMessages(ctx, agentID, sessionKey)
	if err != nil {
		slog.Warn("conversation summary: load messages failed",
			"agent", agentID, "session", sessionKey, "error", err)
		return
	}
	// Drop LLM-hidden rows (regex-hook turns with FeedToLLM=false) so the
	// summarizer never sees exchanges the LLM itself never saw. ListSessionMessages
	// is shared with the web history UI (which must show them), so the filter
	// lives here at the LLM-side caller, not in the query.
	visible := allMsgs[:0]
	for i := range allMsgs {
		if allMsgs[i].LLMVisible {
			visible = append(visible, allMsgs[i])
		}
	}
	allMsgs = visible
	if len(allMsgs) < 2 {
		return
	}
	// Shelved extraction is opt-in: agents that never enabled the diary
	// ledger get the pre-feature prompt (no section, no schema, no writes).
	shelvedOn := false
	if fc, ok := config.AgentFileConfigLoader(agentID, ""); ok && fc.Diary != nil {
		shelvedOn = fc.Diary.ShelvedEnabled
	}
	maxSeq := allMsgs[len(allMsgs)-1].Seq

	lastSeq := 0
	if rec, rerr := db.GetSession(ctx, agentID, sessionKey); rerr == nil && rec != nil {
		lastSeq = rec.LastSummarizedSeq
	}

	// fedMsgs is the window both the extractor and the candidate probe
	// below see: everything after the last summarized seq, or the whole
	// session on the first extraction. Nothing new → return before any
	// candidate lookup (the lazy-refresh no-op path runs no probe).
	fedMsgs := allMsgs
	incremental := lastSeq > 0
	if incremental {
		if fedMsgs = messagesAfterSeq(allMsgs, lastSeq); len(fedMsgs) == 0 {
			slog.Debug("conversation summary: no new messages since last summary",
				"agent", agentID, "session", sessionKey, "last_seq", lastSeq)
			return
		}
	}

	var (
		outcome    extractOutcome
		extractErr error
		existing   []store.ConversationSummary
	)
	// Candidate cross-session memories: shown to the LLM for dedup + the
	// supersedes chain. 06 选项 B (拍板 2026-12-31): the candidate pool is
	// the 15 most recent rows PLUS rows lexically/vector similar to this
	// window — the "changed a rule from an old conversation" case is not
	// always among the newest, and a missing candidate leaves both the old
	// and the new summary active. Best-effort — extraction proceeds with a
	// smaller pool when a lookup fails. Capped at 25 overall (prompt tax).
	var candidates []store.ConversationSummary
	candidateIDs := make(map[int64]store.ConversationSummary, 25)
	addCandidates := func(rows []store.ConversationSummary) {
		for _, r := range rows {
			if len(candidates) >= 25 {
				return
			}
			if _, seen := candidateIDs[r.ID]; seen || r.SupersededBy != 0 || r.SessionKey == sessionKey {
				continue
			}
			candidateIDs[r.ID] = r
			candidates = append(candidates, r)
		}
	}
	if recent, rerr := db.ListRecentSummariesForSupersede(ctx, agentID, sessionKey, 15); rerr != nil {
		slog.Debug("conversation summary: recent memories lookup failed",
			"agent", agentID, "error", rerr)
	} else {
		addCandidates(recent)
	}
	// The similarity probe: the window's own transcript (per-message
	// clipped) — the same text a future memory_search query would carry.
	simQuery := renderTranscript(fedMsgs)
	if q := strings.TrimSpace(simQuery); q != "" {
		similar, serr := db.SearchConversationSummariesFTS(ctx, agentID, q, 10)
		if serr != nil {
			slog.Debug("conversation summary: similar-candidate FTS lookup failed",
				"agent", agentID, "error", serr)
		} else {
			addCandidates(similar)
		}
		if emb != nil && emb.Available() {
			vecs, verr := emb.Embed(ctx, []string{transcriptTail(fedMsgs, candidateProbeBudgetBytes)})
			if verr != nil {
				// Previously swallowed: a too-long embedding input silently
				// dropped the vector lane of the candidate pool.
				slog.Debug("conversation summary: similar-candidate embedding failed",
					"agent", agentID, "error", verr)
			} else if len(vecs) == 1 {
				if ids, ierr := db.SearchConversationSummariesVector(ctx, vecs[0], 10); ierr == nil {
					if active, aerr := db.GetActiveSummariesWithHeads(ctx, agentID, ids); aerr == nil {
						addCandidates(active)
					}
				}
			}
		}
	}
	// Open shelved candidates across every session: handed to the extractor
	// so this window can settle one that was picked back up. Skipped
	// entirely for agents that did not opt in.
	var open []store.ShelvedCandidate
	if shelvedOn {
		var oerr error
		open, oerr = db.ListOpenShelvedCandidates(ctx, agentID, 20)
		if oerr != nil {
			slog.Debug("conversation summary: open shelved lookup failed",
				"agent", agentID, "error", oerr)
			open = nil
		}
	}
	// 06A: the active fact key list feeds the extractor (防 key 漂移) —
	// capped at 30 keys so the prompt tax stays bounded.
	var factKeys []string
	if keys, ferr := db.ListActiveFactKeys(ctx, agentID, 30); ferr == nil {
		factKeys = keys
	}
	if !incremental {
		outcome, extractErr = extractConversationTopics(ctx, prov, model, candidates, open, shelvedOn, factKeys, allMsgs)
	} else {
		var lerr error
		existing, lerr = db.ListConversationSummariesBySession(ctx, agentID, sessionKey)
		if lerr != nil {
			slog.Warn("conversation summary: list existing failed, falling back to full",
				"agent", agentID, "session", sessionKey, "error", lerr)
			fedMsgs = allMsgs
			outcome, extractErr = extractConversationTopics(ctx, prov, model, candidates, open, shelvedOn, factKeys, allMsgs)
		} else {
			outcome, extractErr = mergeConversationTopics(ctx, prov, model, existing, candidates, open, shelvedOn, factKeys, fedMsgs)
		}
	}
	if extractErr != nil {
		slog.Warn("conversation summary extract failed",
			"agent", agentID, "session", sessionKey, "error", extractErr)
		return
	}

	// 03b 审计 #1: 增量合并时扩展被改写主题的 segments。The KET case: a
	// summary's real conclusion landed in the newest messages, but the
	// topic's pointer still covered only the old range — fetch_messages
	// returned noise and the model moved on. A rewritten (continuing)
	// topic is rewritten BECAUSE of the new window, so its pointer must
	// reach the fed range: union the LLM's segments with [fedStart..
	// fedEnd]. Over-coverage is the accepted trade (fetch_messages now
	// filters tool noise); a missing conclusion was the observed failure.
	if incremental && len(existing) > 0 && len(fedMsgs) > 0 {
		fedStart, fedEnd := seqRangeOf(fedMsgs)
		for i := range outcome.Topics {
			t := &outcome.Topics[i]
			for _, e := range existing {
				if e.Topic != t.Topic || e.Summary == t.Summary {
					continue
				}
				t.Segments = mergeSeqSegments(append(t.Segments, seqSegment{S: fedStart, E: fedEnd}))
				break
			}
		}
	}

	// Shelved settlement is independent of the topic gate: write it even
	// when the window produced no topics (the "nothing worth remembering"
	// early return below must not drop a fresh open loop).
	if shelvedOn {
		applyShelvedExtract(ctx, db, agentID, sessionKey, fedMsgs, open, outcome.Shelved, model)
	}
	if shelvedOn && outcome.ShelvedInvalid && len(fedMsgs) > 0 {
		seqStart, seqEnd := seqRangeOf(fedMsgs)
		if qerr := db.EnqueueShelvedExtractRetry(ctx, agentID, sessionKey, seqStart, seqEnd, "malformed shelved section"); qerr != nil {
			slog.Warn("shelved retry: enqueue failed",
				"agent", agentID, "session", sessionKey, "error", qerr)
		} else {
			slog.Warn("shelved retry: queued window",
				"agent", agentID, "session", sessionKey, "seq_start", seqStart, "seq_end", seqEnd)
		}
	}
	// Queued retries are drained by the gateway sweep (drainShelvedRetries),
	// not here — a session that never summarizes again must still recover.

	topics := outcome.Topics
	if len(topics) == 0 {
		// Nothing worth saving, but advance last_summarized_seq anyway so
		// the idle sweep stops re-scanning this session every tick — the
		// LLM already decided everything up to maxSeq is forgettable.
		if serr := db.SetSessionLastSummarizedSeq(ctx, agentID, sessionKey, maxSeq); serr != nil {
			slog.Warn("conversation summary: advance last_summarized_seq (empty) failed",
				"agent", agentID, "session", sessionKey, "error", serr)
		}
		slog.Debug("conversation summary: nothing to save",
			"agent", agentID, "session", sessionKey, "incremental", incremental)
		return
	}

	if incremental {
		if derr := db.DeleteConversationSummariesBySession(ctx, agentID, sessionKey); derr != nil {
			slog.Warn("conversation summary: delete old failed, aborting incremental",
				"agent", agentID, "session", sessionKey, "error", derr)
			return
		}
	}

	embModel := ""
	if emb != nil && emb.Available() {
		embModel = emb.Model()
	}

	saved := 0
	for _, t := range topics {
		minSeq, tMaxSeq := t.Segments[0].S, t.Segments[0].E
		segs := make([][2]int, 0, len(t.Segments))
		for _, seg := range t.Segments {
			if seg.S < minSeq {
				minSeq = seg.S
			}
			if seg.E > tMaxSeq {
				tMaxSeq = seg.E
			}
			segs = append(segs, [2]int{seg.S, seg.E})
		}
		id, err := db.InsertConversationSummary(ctx, store.ConversationSummary{
			UserID:         userID,
			AgentID:        agentID,
			SessionKey:     sessionKey,
			Topic:          t.Topic,
			Summary:        t.Summary,
			Keywords:       t.Keywords,
			Segments:       segs,
			SeqStart:       minSeq,
			SeqEnd:         tMaxSeq,
			EmbeddingModel: embModel,
			Importance:     t.Importance,
			Kind:           t.Kind,
			Basis:          t.Basis,
		})
		if err != nil {
			slog.Warn("conversation summary persist failed",
				"agent", agentID, "session", sessionKey, "topic", t.Topic, "error", err)
			continue
		}
		saved++

		// 06A: persist the topic's facts. Each fact inherits the topic's
		// basis (07) and points back to the summary row for provenance;
		// upsert applies the 防误覆盖 rules (same key+scope same value →
		// refresh; new value → supersede; scope-isolated).
		for _, f := range t.Facts {
			factID, ferr := db.UpsertFact(ctx, store.Fact{
				AgentID: agentID, Key: f.Key, Scope: f.Scope,
				Value: f.Value, Basis: t.Basis, SummaryID: id,
			})
			if ferr != nil {
				if errors.Is(ferr, store.ErrFactAuthorityDenied) {
					slog.Warn("conversation summary: fact supersede refused by authority gate",
						"agent", agentID, "key", f.Key, "new_basis", t.Basis, "value", f.Value)
				} else {
					slog.Warn("conversation summary: fact upsert failed",
						"agent", agentID, "key", f.Key, "error", ferr)
				}
				continue
			}
			if factID > 0 {
				slog.Info("conversation summary: fact saved",
					"agent", agentID, "key", f.Key, "scope", f.Scope,
					"value", f.Value, "basis", t.Basis)
			}
		}

		// Supersedes chain (06 选项 B + 07-4, 拍板 2026-12-31): flag each
		// replaced memory (validated against the ids actually shown to the
		// LLM). The authority gate is SERVER-side, not LLM discretion: a
		// new topic may only replace a candidate whose basis authority it
		// meets or exceeds (user_stated is never overwritten by
		// assistant_inferred). Best-effort per id; the reason travels to
		// the log so the chain stays auditable.
		for _, ref := range t.Supersedes {
			oldID := ref.OldID
			if oldID <= 0 {
				continue
			}
			old, ok := candidateIDs[oldID]
			if !ok {
				continue
			}
			if store.SummaryBasisAuthority(t.Basis) < store.SummaryBasisAuthority(old.Basis) {
				slog.Warn("conversation summary: supersede refused by authority gate",
					"agent", agentID, "old", oldID, "old_basis", store.EffectiveSummaryBasis(old),
					"new_basis", t.Basis, "topic", t.Topic, "reason", ref.Reason)
				continue
			}
			// 05 (拍板 2026-12-31, 完整版): flip the pointer AND snapshot the
			// event — reason 可查询、时间线在 14 天物理删除后仍然完整。
			flipped, serr := db.MarkSummarySupersededWithEvent(ctx, store.SupersedeEvent{
				AgentID: agentID, OldID: oldID, NewID: id, Reason: ref.Reason,
			})
			if serr != nil {
				slog.Warn("conversation summary: supersede failed",
					"agent", agentID, "old", oldID, "new", id, "error", serr)
			} else if !flipped {
				slog.Debug("conversation summary: supersede skipped, already replaced",
					"agent", agentID, "old", oldID)
			} else {
				slog.Info("conversation summary: memory superseded",
					"agent", agentID, "old", oldID, "new", id, "topic", t.Topic,
					"reason", ref.Reason, "old_basis", store.EffectiveSummaryBasis(old), "new_basis", t.Basis)
			}
		}

		if emb != nil && emb.Available() && id > 0 {
			text := t.Summary
			if len(t.Keywords) > 0 {
				text += " " + strings.Join(t.Keywords, " ")
			}
			vecs, embErr := emb.Embed(ctx, []string{text})
			if embErr != nil {
				slog.Warn("conversation summary embedding failed",
					"agent", agentID, "session", sessionKey, "topic", t.Topic, "error", embErr)
				continue
			}
			if len(vecs) == 1 {
				if err := db.InsertConversationSummaryVector(ctx, id, vecs[0]); err != nil {
					slog.Warn("conversation summary vector insert failed",
						"agent", agentID, "session", sessionKey, "topic", t.Topic, "error", err)
				}
			}
		}
	}

	if serr := db.SetSessionLastSummarizedSeq(ctx, agentID, sessionKey, maxSeq); serr != nil {
		slog.Warn("conversation summary: advance last_summarized_seq failed",
			"agent", agentID, "session", sessionKey, "error", serr)
	}

	slog.Info("conversation summary saved",
		"agent", agentID, "session", sessionKey,
		"max_seq", maxSeq, "topics", saved, "incremental", incremental)
}

// applyShelvedExtract persists one window's shelved settlement: upsert the
// new open loops (anchored to a real user line from this window) and
// resolve inherited ids the window advanced. Best-effort — settlement
// failures never sink the topic summary.
func applyShelvedExtract(ctx context.Context, db *store.DBStore, agentID, sessionKey string,
	fedMsgs []store.SessionMessage, open []store.ShelvedCandidate, parsed shelvedExtract, model string) {
	upserts, resolveIDs := assembleShelvedExtract(agentID, sessionKey, fedMsgs, open, parsed, time.Now(), model)
	if err := db.UpsertShelvedCandidates(ctx, upserts); err != nil {
		slog.Warn("shelved candidate upsert failed",
			"agent", agentID, "session", sessionKey, "count", len(upserts), "error", err)
	}
	if len(resolveIDs) > 0 {
		n, err := db.MarkShelvedCandidatesResolved(ctx, agentID, resolveIDs, "summary")
		if err != nil {
			slog.Warn("shelved candidate resolve failed",
				"agent", agentID, "ids", resolveIDs, "error", err)
		} else if n > 0 {
			slog.Info("shelved candidates resolved", "agent", agentID, "count", n)
		}
	}
}

// assembleShelvedExtract validates the LLM's settlement against the
// window it actually saw — pure so the rules stay unit-testable.
//   - kind must be one of the three open-loop kinds
//   - topic must be non-empty; seq must anchor a user line in fedMsgs
//     (an assistant line is not something the user said they'd return to)
//   - at most 5 new items per window, one per (seq, kind)
//   - resolved ids must exist in the inherited open set
func assembleShelvedExtract(agentID, sessionKey string, fedMsgs []store.SessionMessage,
	open []store.ShelvedCandidate, parsed shelvedExtract, now time.Time, model string) ([]store.ShelvedCandidate, []int64) {
	if len(parsed.New) == 0 && len(parsed.Resolved) == 0 {
		return nil, nil
	}
	openIDs := make(map[int64]bool, len(open))
	for _, c := range open {
		openIDs[c.ID] = true
	}
	userSeqs := make(map[int]bool, len(fedMsgs))
	for _, m := range fedMsgs {
		if m.Role == "user" {
			userSeqs[m.Seq] = true
		}
	}
	date := now.Format("2006-01-02")
	extractor := model + "@v1"
	seen := map[string]bool{}
	var out []store.ShelvedCandidate
	for _, n := range parsed.New {
		if len(out) >= 5 {
			break
		}
		kind := strings.TrimSpace(n.Kind)
		switch kind {
		case "deferred", "commitment", "awaiting_user":
		default:
			continue
		}
		topic := strings.TrimSpace(n.Topic)
		if topic == "" || !userSeqs[n.Seq] {
			continue
		}
		key := fmt.Sprintf("%d|%s", n.Seq, kind)
		if seen[key] {
			continue
		}
		seen[key] = true
		out = append(out, store.ShelvedCandidate{
			AgentID:      agentID,
			Kind:         kind,
			Topic:        TruncateRunes(topic, 200),
			Context:      TruncateRunes(strings.TrimSpace(n.Context), 500),
			Reason:       TruncateRunes(strings.TrimSpace(n.Reason), 500),
			SessionKey:   sessionKey,
			Seq:          n.Seq,
			Since:        date,
			LastSeenAt:   now,
			Source:       "summary",
			Extractor:    extractor,
			ActionPrompt: TruncateRunes(strings.TrimSpace(n.ActionPrompt), 500),
		})
	}
	var resolve []int64
	seenID := map[int64]bool{}
	for _, id := range parsed.Resolved {
		if id <= 0 || !openIDs[id] || seenID[id] {
			continue
		}
		seenID[id] = true
		resolve = append(resolve, id)
	}
	return out, resolve
}

// shelvedRetryMaxAttempts caps retries per queued window. After that the
// row is dropped rather than retried forever (a model that keeps emitting
// a malformed section will not fix itself).
const shelvedRetryMaxAttempts = 3

// retryShelvedExtractions re-runs shelved-only extraction for windows
// queued after a malformed section. It is independent of the normal pass:
// the queue row exists because that window's last_summarized_seq already
// advanced, so the normal incremental path will never see it again.
// Best-effort — a failed retry stays queued for the next summary.
func retryShelvedExtractions(ctx context.Context, db *store.DBStore, prov provider.Provider,
	model, agentID, sessionKey string, allMsgs []store.SessionMessage,
	open []store.ShelvedCandidate) {
	retries, err := db.ListShelvedExtractRetries(ctx, agentID, sessionKey, 3)
	if err != nil {
		slog.Warn("shelved retry: list failed",
			"agent", agentID, "session", sessionKey, "error", err)
		return
	}
	openJSON := renderOpenShelved(open)
	for _, r := range retries {
		if r.Attempts >= shelvedRetryMaxAttempts {
			slog.Warn("shelved retry: giving up",
				"agent", agentID, "session", sessionKey,
				"seq_start", r.SeqStart, "seq_end", r.SeqEnd, "attempts", r.Attempts)
			if derr := db.DeleteShelvedExtractRetry(ctx, r.ID); derr != nil {
				slog.Warn("shelved retry: drop failed", "id", r.ID, "error", derr)
			}
			continue
		}
		msgs := messagesBetweenSeq(allMsgs, r.SeqStart, r.SeqEnd)
		if len(msgs) == 0 {
			// The window is gone (messages deleted or rewound).
			if derr := db.DeleteShelvedExtractRetry(ctx, r.ID); derr != nil {
				slog.Warn("shelved retry: drop stale failed", "id", r.ID, "error", derr)
			}
			continue
		}
		parsed, xerr := extractShelvedOnly(ctx, prov, model, msgs, openJSON)
		if xerr != nil {
			slog.Warn("shelved retry failed",
				"agent", agentID, "session", sessionKey,
				"seq_start", r.SeqStart, "seq_end", r.SeqEnd,
				"attempt", r.Attempts+1, "error", xerr)
			if berr := db.BumpShelvedExtractRetry(ctx, r.ID, xerr.Error()); berr != nil {
				slog.Warn("shelved retry: bump failed", "id", r.ID, "error", berr)
			}
			continue
		}
		applyShelvedExtract(ctx, db, agentID, sessionKey, msgs, open, parsed, model)
		if derr := db.DeleteShelvedExtractRetry(ctx, r.ID); derr != nil {
			slog.Warn("shelved retry: delete failed", "id", r.ID, "error", derr)
			continue
		}
		slog.Info("shelved retry recovered",
			"agent", agentID, "session", sessionKey,
			"seq_start", r.SeqStart, "seq_end", r.SeqEnd,
			"new", len(parsed.New), "resolved", len(parsed.Resolved))
	}
}

// drainShelvedRetries runs queued shelved-only retries for this agent,
// grouped by session. The gateway sweep calls it so a session that never
// summarizes again cannot strand its queue.
func (a *Agent) drainShelvedRetries(ctx context.Context) {
	db, ok := a.dataStore.(*store.DBStore)
	if !ok {
		return
	}
	retries, err := db.ListShelvedExtractRetriesByAgent(ctx, a.agentID, 20)
	if err != nil {
		slog.Warn("shelved retry: list failed", "agent", a.agentID, "error", err)
		return
	}
	if len(retries) == 0 {
		return
	}
	// Config is read only when there is work: the loader re-scans the
	// agents table, and the queue is empty on the common sweep.
	if fc, ok := config.AgentFileConfigLoader(a.agentID, ""); !ok || fc.Diary == nil || !fc.Diary.ShelvedEnabled {
		return
	}
	open, oerr := db.ListOpenShelvedCandidates(ctx, a.agentID, 20)
	if oerr != nil {
		open = nil
	}
	seen := map[string]bool{}
	for _, r := range retries {
		if ctx.Err() != nil {
			return
		}
		if seen[r.SessionKey] {
			continue
		}
		seen[r.SessionKey] = true
		msgs, merr := db.ListSessionMessages(ctx, a.agentID, r.SessionKey)
		if merr != nil {
			slog.Warn("shelved retry: load messages failed",
				"agent", a.agentID, "session", r.SessionKey, "error", merr)
			continue
		}
		visible := msgs[:0]
		for i := range msgs {
			if msgs[i].LLMVisible {
				visible = append(visible, msgs[i])
			}
		}
		retryShelvedExtractions(ctx, db, a.bgProvider(), a.summaryModelFor(),
			a.agentID, r.SessionKey, visible, open)
	}
}

// extractShelvedOnly is the retry's reduced call: no topic aggregation,
// just the settlement section over one queued window. A malformed
// section comes back as an error so the caller can bump the retry count.
func extractShelvedOnly(ctx context.Context, prov provider.Provider, model string,
	msgs []store.SessionMessage, openJSON string) (shelvedExtract, error) {
	transcript := renderTranscript(msgs)
	if transcript == "" {
		return shelvedExtract{}, nil
	}
	prompt := fmt.Sprintf(`Only do shelved settlement for the conversation below — no topics.

%s

Conversation:
%s

Output STRICT JSON only — no markdown fences:
{%s}`,
		shelvedPromptBlock(openJSON), transcript, shelvedJSONContract)

	body, err := callJSON(ctx, prov, model, prompt, 1024)
	if err != nil {
		return shelvedExtract{}, err
	}
	if body == "" {
		return shelvedExtract{}, fmt.Errorf("empty retry response")
	}
	out, perr := parseTopicsBody(body)
	if perr != nil {
		return shelvedExtract{}, perr
	}
	if out.ShelvedInvalid {
		return shelvedExtract{}, fmt.Errorf("malformed shelved section on retry")
	}
	return out.Shelved, nil
}

func messagesBetweenSeq(messages []store.SessionMessage, start, end int) []store.SessionMessage {
	var out []store.SessionMessage
	for _, m := range messages {
		if m.Seq >= start && m.Seq <= end {
			out = append(out, m)
		}
	}
	return out
}

func messagesAfterSeq(messages []store.SessionMessage, lastSeq int) []store.SessionMessage {
	var out []store.SessionMessage
	for _, m := range messages {
		if m.Seq > lastSeq {
			out = append(out, m)
		}
	}
	return out
}

// renderFactKeys renders the active key list for the extraction prompt as
// a compact JSON array. Empty list → an explicit "(none yet)" so the model
// doesn't guess the shape.
func renderFactKeys(keys []string) string {
	if len(keys) == 0 {
		return "(none yet — invent well-scoped dot-separated keys)"
	}
	b, _ := json.Marshal(keys)
	return string(b)
}

// mergeSeqSegments sorts and merges overlapping/adjacent [start,end]
// seq pairs so a topic's pointer stays clean after extensions.
func mergeSeqSegments(segs []seqSegment) []seqSegment {
	ranges := make([][2]int, len(segs))
	for i, s := range segs {
		ranges[i] = [2]int{s.S, s.E}
	}
	ranges = store.MergeSeqRanges(ranges)
	out := make([]seqSegment, len(ranges))
	for i, r := range ranges {
		out[i] = seqSegment{S: r[0], E: r[1]}
	}
	return out
}

// candidateProbeBudgetBytes bounds the text the 06B candidate-similarity
// probe embeds: embedders reject input past their token limit, and the
// rejection used to be swallowed, silently dropping the vector lane of the
// supersede candidate pool for long windows. ~2KB carries ample topical
// vocabulary while fitting every embedding model in common use.
const candidateProbeBudgetBytes = 2048

// transcriptTail renders the text the vector probe embeds: the window's
// most recent messages (they carry the current state a supersede candidate
// must match), within budget bytes. A window that fits rides through whole.
func transcriptTail(messages []store.SessionMessage, budget int) string {
	var lines []string
	size := 0
	for i := len(messages) - 1; i >= 0; i-- {
		line := renderTranscript(messages[i : i+1])
		if line == "" {
			continue
		}
		if size+len(line) > budget && len(lines) > 0 {
			break
		}
		lines = append(lines, line)
		size += len(line)
	}
	var b strings.Builder
	for i := len(lines) - 1; i >= 0; i-- {
		b.WriteString(lines[i])
	}
	return b.String()
}

// summaryExtractionInFlight guards per-session extraction concurrency
// (10 防抖, 拍板 2026-12-31): 同一会话不并发抽取 — triggers pile up
// (revision event + lazy refresh + compaction), but only one extraction
// may run at a time; later triggers are dropped (the next one will see
// the advanced last_summarized_seq anyway).
var summaryExtractionInFlight sync.Map // key agentID+"/"+sessionKey → struct{}

// summaryLazyRefreshIdle is the 拍板 10 window (2026-12-31): a session
// quiet for this long with unsummarized messages gets a queued incremental
// refresh so memory_search / [MEM] never recall against a stale index for
// longer than one idle window.
const summaryLazyRefreshIdle = 15 * time.Minute

// revisionPattern matches explicit revision semantics in a user message
// (10 事件触发, 拍板 2026-12-31): 改成/换成/取消/不再/现在用/作废/…
// plus the common English shapes. A match after a completed turn queues a
// background incremental summary — the old summary stays active until
// then, but the window shrinks from "hours (idle sweep)" to "this turn".
// Heuristic by design: a spurious match costs one debounced extraction.
var revisionPattern = regexp.MustCompile(
	`改成|改为|换成|换掉|变更[为成]|更新为|重置为|不再|不用了|取消|作废|废弃|现在用|现在改|以后用|以后都|以后改` +
		`|(?:switch|change[d]?|update[d]?) to|no longer|instead of|from now on|cancel(?:l?ed)?`)

// scheduleSummaryExtraction queues one background persistConversationSummary
// (non-blocking, 拍板 10: 排队不阻塞) with the per-session in-flight guard.
func (a *Agent) scheduleSummaryExtraction(db *store.DBStore, sessionKey, trigger string) {
	owner := a.ownerUserID
	agentID := a.agentID
	prov := a.bgProvider()
	model := a.summaryModelFor()
	emb := a.embedder

	flightKey := agentID + "/" + sessionKey
	if _, busy := summaryExtractionInFlight.LoadOrStore(flightKey, struct{}{}); busy {
		slog.Debug("summary extraction: already in flight, dropping trigger",
			"agent", agentID, "session", sessionKey, "trigger", trigger)
		return
	}

	go func() {
		defer summaryExtractionInFlight.Delete(flightKey)
		ctx, cancel := context.WithTimeout(context.Background(), 3*time.Minute)
		defer cancel()
		slog.Debug("summary extraction: background goroutine started",
			"agent", agentID, "session", sessionKey, "trigger", trigger)
		persistConversationSummary(ctx, db, prov, model, emb,
			owner, agentID, sessionKey)
	}()
}

// maybeExtractSummary fires a background persistConversationSummary for
// the session. Called by /compact (after compaction), /new (before
// minting a fresh session), auto-compaction, the 10 event trigger
// (revision semantics) and the 10 lazy refresh. Best-effort: logs +
// returns on any error.
//
// `trigger` is a label for log context ("compaction", "new_session").
func (a *Agent) maybeExtractSummary(sess *session.Session, trigger string) {
	if a.dataStore == nil {
		return
	}
	db, ok := a.dataStore.(*store.DBStore)
	if !ok {
		slog.Debug("summary extraction: store is not DBStore, skipping",
			"agent", a.agentID, "trigger", trigger)
		return
	}
	a.scheduleSummaryExtraction(db, sess.SessionKey(), trigger)
}

// maybeLazyRefreshSummary is the 10 懒刷新 hook (拍板 2026-12-31): a
// session quiet longer than the 15min window with summarized history
// behind it gets a QUEUED (non-blocking) incremental refresh at turn
// start — recall this turn may still see the pre-refresh index (不增加当前
// 检索延迟), the next turn sees the refreshed one. persistConversationSummary
// returns before any LLM call when nothing new accumulated, so a
// wake-without-new-messages turn pays one cheap DB read. Both turn entry
// points (HandleMessage / HandleMessageStream) call this.
//
// The check reads two scalars via SessionSummaryState — GetSession would
// load and JSON-parse the entire message history on EVERY turn for the
// same check.
// summaryRefreshDue reports whether a previously summarized session has
// crossed the lazy-refresh idle window. Kept separate from the DB lookup so
// the boundary behavior is directly testable.
func summaryRefreshDue(lastSeq int, updatedAt, now time.Time) bool {
	return lastSeq > 0 && now.Sub(updatedAt) > summaryLazyRefreshIdle
}

func (a *Agent) maybeLazyRefreshSummary(ctx context.Context, sess *session.Session) {
	db, ok := a.dataStore.(*store.DBStore)
	if !ok {
		return
	}
	lastSeq, updatedAt, err := db.SessionSummaryState(ctx, a.agentID, sess.SessionKey())
	if err != nil || !summaryRefreshDue(lastSeq, updatedAt, time.Now()) {
		return
	}
	slog.Info("summary extraction: lazy refresh queued",
		"agent", a.agentID, "session", sess.SessionKey(),
		"idle_for", time.Since(updatedAt).Round(time.Minute))
	a.scheduleSummaryExtraction(db, sess.SessionKey(), "lazy_refresh")
}
