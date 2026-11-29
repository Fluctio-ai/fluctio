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
// follow-up questions extracted from the ```options block, and the gated
// source list.
type ResearchNodeResult struct {
	AnswerMD string           `json:"answer_md"`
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

// RunResearchNodeTurn executes one research node: retrieval-grounded loop
// under the grounding contract, then reply-options extraction and the
// source gate. Iterations fall back to the agent's default cap.
func (a *Agent) RunResearchNodeTurn(ctx context.Context, ancestors []ResearchAncestor, question string) (*ResearchNodeResult, error) {
	task := buildResearchTask(ancestors, question)
	out, err := a.runSubagentLoop(ctx, task, 0, subagentLoopOpts{
		systemSuffix: researchSystemSuffix,
		allowedTools: researchNodeTools,
	})
	if err != nil {
		return nil, err
	}
	answer, options := ExtractReplyOptions(out)
	return &ResearchNodeResult{
		AnswerMD: answer,
		Options:  options,
		Sources:  AnnotateResearchSources(answer),
	}, nil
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
