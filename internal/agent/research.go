package agent

// Research canvas node turns (specs/research-canvas/SPEC.md).
//
// A research node is ONE question answered with real retrieval: same
// private-loop mechanics as runSubagentLoop (no session persistence, loop
// detection, cap-reached forced delivery), but with the grounding contract
// below and a web_search/web_fetch-only toolset. The reply is stored as the
// node's answer on the canvas and follow-up questions ride the existing
// ```options protocol — tapping one spawns a child node.

import (
	"context"
	"fmt"
	"net/url"
	"regexp"
	"strings"

	"github.com/fluctio-ai/fluctio/internal/privacy"
)

// researchNodeTools is the node turn's tool whitelist. Research answers
// must be retrieval-grounded; everything else (exec, file ops, delegate,
// ...) is noise here.
var researchNodeTools = map[string]bool{
	"web_search": true,
	"web_fetch":  true,
}

// ResearchAncestor is one earlier node on the path from the research root
// to (but excluding) the node being answered. Its conclusion enters the
// prompt as an explicitly UNVERIFIED premise — the grounding contract
// tells the model to follow contradicting evidence and flag the conflict.
type ResearchAncestor struct {
	Question   string `json:"question"`
	Conclusion string `json:"conclusion"`
}

// ResearchSource is one cited URL after the source gate ran (domain tier +
// same-domain dedup). Honest observability only: tier badges say where a
// source *class* sits, never "verified ✓".
type ResearchSource struct {
	URL         string `json:"url"`
	Domain      string `json:"domain"`
	Tier        int    `json:"tier"` // 1 official/primary, 2 reference/mainstream, 3 other
	Independent bool   `json:"independent"`
}

// ResearchNodeResult is the finished turn: cleaned answer markdown, the
// model-written short summary, the follow-up questions extracted from the
// ```options block, and the gated source list.
type ResearchNodeResult struct {
	AnswerMD string           `json:"answer_md"`
	Summary  string           `json:"summary"`
	Options  []string         `json:"options"`
	Sources  []ResearchSource `json:"sources"`
}

// researchSystemSuffix is appended to the agent's system prompt for node
// turns. This IS the v1 truthfulness mechanism (spec 层0): citation
// contract + unverified-premise handling + follow-up generation.
func researchSystemSuffix() string {
	return `

# Research node mode

You are answering ONE question as a node in a research knowledge map. Your
reply is stored as this node's answer and shown on a canvas — it is not
chat with a human.

Grounding contract (a violation propagates errors down the whole tree):
- State ONLY what retrieved sources support. Attach an inline markdown
  link citation [n](url) to every factual sentence, matching sources you
  actually used. Numeric claims (prices, dates, counts) MUST be cited.
- If retrieval finds nothing reliable, say so plainly and mark what
  remains uncertain. Never fill gaps from memory silently.
- The task lists earlier nodes' conclusions as ANCESTOR PREMISES. They
  are unverified: when your retrieval contradicts a premise, follow the
  evidence and flag the conflict explicitly (e.g. "Conflicts with an
  earlier node: ...").
- Note timeliness when it matters (as of what date the information holds).

Answer structure:
0. FIRST — before any other text — emit a short summary block. It is
   shown collapsed on the canvas while the rest of the answer is still
   being generated, so it must stand alone: 1-2 plain sentences, at most
   120 characters, no markdown, no citation markers. This is the bottom
   line a reader needs before opening the detail.

` + "```summary" + `
<summary sentence(s)>
` + "```" + `

1. The conclusion in 1-3 cited sentences.
2. Key points as 3-5 cited bullets.
3. End with a fenced block of 2-3 follow-up questions, each a DIFFERENT
   angle worth researching next (each under 40 characters), or omit the
   block when the question is fully settled:

` + "```options" + `
["<follow-up question 1>", "<follow-up question 2>"]
` + "```"
}

// buildResearchTask renders a node turn's user message: the ancestor
// premises (question + truncated conclusion each) then the node question.
const researchPremiseMaxRunes = 600

func buildResearchTask(ancestors []ResearchAncestor, question string) string {
	var sb strings.Builder
	if len(ancestors) > 0 {
		sb.WriteString("# Ancestor premises (UNVERIFIED — verify against retrieval)\n\n")
		for i, an := range ancestors {
			conc := an.Conclusion
			if r := []rune(conc); len(r) > researchPremiseMaxRunes {
				conc = string(r[:researchPremiseMaxRunes]) + "…"
			}
			fmt.Fprintf(&sb, "%d. Q: %s\n   Earlier conclusion: %s\n\n", i+1, an.Question, conc)
		}
	}
	sb.WriteString("# This node's question\n\n")
	sb.WriteString(question)
	return sb.String()
}

// researchSummaryMaxRunes caps the stored summary — the prompt asks for
// ≤120 characters; this is a runaway guard.
const researchSummaryMaxRunes = 300

// researchSummaryBlockRe matches the leading ```summary block. The summary
// is emitted first so the streaming hook can persist and show it before
// the rest of the answer finishes.
var researchSummaryBlockRe = regexp.MustCompile("(?s)```summary\\s*\\n?(.*?)\\n?```")

// splitResearchSummary extracts the model-written summary block and returns
// the remaining answer body (the block is removed wherever it appeared).
// The regex only matches a CLOSED block, so the streaming hook can call it
// on partial text and gets "" until the closing fence has arrived.
func splitResearchSummary(out string) (summary, body string) {
	loc := researchSummaryBlockRe.FindStringSubmatchIndex(out)
	if loc == nil {
		return "", out
	}
	summary = TruncateRunes(strings.TrimSpace(out[loc[2]:loc[3]]), researchSummaryMaxRunes)
	body = strings.TrimSpace(out[:loc[0]] + out[loc[1]:])
	return summary, body
}

// RunResearchNodeTurn executes one research node: retrieval-grounded loop
// under the grounding contract, then reply-options extraction and the
// source gate. Iterations fall back to the agent's default cap.
//
// onSummary (optional) is called as soon as the model's leading ```summary
// block closes, while the answer is still streaming — the handler persists
// it so the canvas can show the summary before the detail lands.
func (a *Agent) RunResearchNodeTurn(ctx context.Context, ancestors []ResearchAncestor, question string, onSummary func(string)) (*ResearchNodeResult, error) {
	task := buildResearchTask(ancestors, question)
	opts := subagentLoopOpts{
		systemSuffix: researchSystemSuffix,
		allowedTools: researchNodeTools,
	}
	if onSummary != nil {
		// Same parser as the final split; the latch keeps the stream from
		// re-delivering an unchanged summary on every chunk.
		last := ""
		opts.onText = func(text string) {
			summary, _ := splitResearchSummary(text)
			if summary == "" {
				return
			}
			summary = privacy.Restore(summary)
			if summary == last {
				return
			}
			last = summary
			onSummary(summary)
		}
	}
	out, err := a.runSubagentLoop(ctx, task, 0, opts)
	if err != nil {
		return nil, err
	}
	summary, body := splitResearchSummary(out)
	answer, options := ExtractReplyOptions(body)
	return &ResearchNodeResult{
		AnswerMD: answer,
		Summary:  summary,
		Options:  options,
		Sources:  AnnotateResearchSources(answer),
	}, nil
}

// --- compose: organize selected canvas nodes into the KB ---

// researchComposeTools whitelists the compose turn's tools: the KB write
// paths (note/flash/todo saves) plus note discovery. No deletes, no web
// retrieval — the material is already in the task.
var researchComposeTools = map[string]bool{
	"knowledgebase_list_notes": true,
	"knowledgebase_read_note":  true,
	"knowledgebase_save_note":  true,
	"knowledgebase_save_flash": true,
	"knowledgebase_save_todo":  true,
}

// ResearchComposeNode is one selected canvas node handed to the compose
// turn: its question, the question chain from the root (the 脉络), and its
// grounded answer.
type ResearchComposeNode struct {
	Question     string   `json:"question"`
	QuestionPath []string `json:"question_path"`
	AnswerMD     string   `json:"answer_md"`
}

func researchComposeSystemSuffix() string {
	return `

# Research compose mode

You are organizing selected nodes from a research knowledge map into one
coherent document. This is not chat — act with the tools, then reply with a
short report.

Contract:
- The material is already retrieval-grounded. Do NOT add facts from memory.
  Carry the inline [n](url) citations from the answers verbatim onto the
  sentences they support; bare [n] markers without a URL stay as-is.
- Organize along the question thread (提问脉络): each node carries the
  chain of questions that led to it — the document's structure follows that
  thread, merging overlapping points. It is an article, not a node-by-node
  dump.
- Then WRITE the result into the knowledge base with the tools: default is
  knowledgebase_save_note (one new note; title = the root question unless
  the instruction says otherwise). Use a flash (knowledgebase_save_flash)
  only when the composed takeaway is very short, or a todo
  (knowledgebase_save_todo) only when the instruction asks for one. When
  the instruction names an existing note, read it first
  (knowledgebase_read_note) and append/merge exactly as instructed.
- Finish with a SHORT report: what you saved (title + where: note id /
  flash / todo) and the document outline (5 lines max). No preamble.
`
}

// researchComposeAnswerMaxRunes caps one node's answer in the task — the
// compose turn reads several answers at once; a single runaway node must
// not crowd out the rest.
const researchComposeAnswerMaxRunes = 6000

// buildResearchComposeTask renders the compose turn's user message: the
// selected nodes in question-thread order with their chains and answers,
// plus the caller's instruction.
func buildResearchComposeTask(rootQuestion string, nodes []ResearchComposeNode, instruction string) string {
	var sb strings.Builder
	fmt.Fprintf(&sb, "# Root question\n\n%s\n\n# Selected nodes (in question-thread order)\n", rootQuestion)
	for i, n := range nodes {
		fmt.Fprintf(&sb, "\n## Node %d: %s\n", i+1, n.Question)
		if len(n.QuestionPath) > 1 {
			fmt.Fprintf(&sb, "Question path: %s\n", strings.Join(n.QuestionPath, " → "))
		}
		ans := TruncateRunes(n.AnswerMD, researchComposeAnswerMaxRunes)
		fmt.Fprintf(&sb, "\n%s\n", ans)
	}
	if strings.TrimSpace(instruction) != "" {
		fmt.Fprintf(&sb, "\n# Instruction from the user\n\n%s\n", strings.TrimSpace(instruction))
	}
	return sb.String()
}

// RunResearchComposeTurn organizes the selected nodes into one document
// along the question thread and lets the model write it into the KB via
// the note/flash/todo tools. Returns the model's final report text.
func (a *Agent) RunResearchComposeTurn(ctx context.Context, rootQuestion string, nodes []ResearchComposeNode, instruction string) (string, error) {
	task := buildResearchComposeTask(rootQuestion, nodes, instruction)
	return a.runSubagentLoop(ctx, task, 0, subagentLoopOpts{
		systemSuffix: researchComposeSystemSuffix,
		allowedTools: researchComposeTools,
	})
}

// mdLinkCiteRe extracts cited URLs from markdown links in an answer.
var mdLinkCiteRe = regexp.MustCompile(`\[[^\]]*\]\((https?://[^)\s]+)\)`)

// researchSourceTiers maps known domains to credibility tiers. Deliberately
// small: suffix rules catch official domains wholesale; the explicit list
// covers major reference/primary sources. Everything else is tier 3 —
// unknown-but-not-condemned. UI copy must stay honest ("多源证实 / 单一来源"),
// never "verified".
var researchTierDomains = map[string]int{
	"wikipedia.org": 2, "arxiv.org": 2, "doi.org": 2, "nature.com": 2,
	"science.org": 2, "sciencedirect.com": 2, "springer.com": 2, "ieee.org": 2,
	"acm.org": 2, "jstor.org": 2, "reuters.com": 2, "apnews.com": 2,
	"bbc.com": 2, "bbc.co.uk": 2, "nytimes.com": 2, "washingtonpost.com": 2,
	"theguardian.com": 2, "xinhuanet.com": 2, "people.com.cn": 2,
	"ietf.org": 2, "rfc-editor.org": 2, "w3.org": 2, "iso.org": 2,
	"github.com": 3, "zhihu.com": 3, "medium.com": 3, "reddit.com": 3,
}

// researchOfficialSuffixes tiers official/academic domain suffixes
// wholesale (governments, academia, international bodies).
var researchOfficialSuffixes = map[string]int{
	".gov": 1, ".gov.cn": 1, ".edu": 1, ".edu.cn": 1, ".int": 1, ".mil": 1,
}

// lookupResearchTier resolves a domain's tier: exact table hit, then
// subdomain ("."-prefixed suffix so notwikipedia.org never matches), then
// official suffixes, else tier 3.
func lookupResearchTier(domain string) int {
	if t, ok := researchTierDomains[domain]; ok {
		return t
	}
	for d, t := range researchTierDomains {
		if strings.HasSuffix(domain, "."+d) {
			return t
		}
	}
	for suffix, t := range researchOfficialSuffixes {
		// bare registrable domain ("gov.cn") or any subdomain of it
		if domain == suffix[1:] || strings.HasSuffix(domain, suffix) {
			return t
		}
	}
	return 3
}

// AnnotateResearchSources runs the v1 source gate over an answer: collect
// cited URLs in order, tier each domain, mark first-seen domains as
// independent (syndication/reposts of the same domain count once).
func AnnotateResearchSources(answerMD string) []ResearchSource {
	matches := mdLinkCiteRe.FindAllStringSubmatch(answerMD, -1)
	if len(matches) == 0 {
		return nil
	}
	seenDomain := make(map[string]bool)
	var out []ResearchSource
	for _, m := range matches {
		raw := m[1]
		u, err := url.Parse(raw)
		if err != nil || u.Host == "" {
			continue
		}
		domain := strings.ToLower(u.Host)
		domain = strings.TrimPrefix(domain, "www.")
		if seenDomain[domain] {
			continue
		}
		seenDomain[domain] = true
		out = append(out, ResearchSource{
			URL:         raw,
			Domain:      domain,
			Tier:        lookupResearchTier(domain),
			Independent: true,
		})
		if len(out) >= 20 {
			break
		}
	}
	return out
}
