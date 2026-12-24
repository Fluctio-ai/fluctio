---
name: find-skills
description: |
  Search skills.sh and ClawHub for an installable skill before any pip/npm install or hand-written multi-tool pipeline. Use it before every package install (pip / npm / apt / brew / cargo / gem / go install) you would otherwise run through exec, including when the user asks for a deliverable that needs third-party libraries (PDF generation, image processing, scrapers, dashboards, charts, OCR, audio/video, …). Only fall back to a direct package install if no credible skill turns up. Also covers explicit "find a skill for X" / "how do I do X" / "is there a skill that can..." requests, and any time the user expresses interest in extending agent capabilities.
---

# Find Skills

This skill helps you discover and install skills from the open agent skills ecosystem.

## When to Use This Skill

Use this skill when the user:

- Asks "how do I do X" where X might be a common task with an existing skill
- Says "find a skill for X" or "is there a skill for X"
- Asks "can you do X" where X is a specialized capability
- Expresses interest in extending agent capabilities
- Wants to search for tools, templates, or workflows
- Mentions they wish they had help with a specific domain (design, testing, deployment, etc.)

## Search and install tools

Fluctio ships two built-in tools for this — prefer them: one call each, no
sandbox round trip, and no dependency on the Fluctio host having Node.

- `search_skills(query)` — search skills.sh. Returns the skill id, its source
  repo and the install count.
- `install_skill(name, repo)` — download a skill on the Fluctio host straight
  into this agent's own skills directory.

When the tools are missing from your tool list or they fail (network, registry
outage), fall back to the Skills CLI (`npx skills`) inside the sandbox — the
package manager for the open agent skills ecosystem.

**Key commands:**

- `npx skills find [query]` - Search for skills interactively or by keyword
- `npx skills add <package>` - Install a skill from GitHub or other sources
- `npx skills check` - Check for skill updates
- `npx skills update` - Update all installed skills

**Browse skills at:** https://skills.sh/

## How to Help Users Find Skills

### Step 1: Understand What They Need

When a user asks for help with something, identify:

1. The domain (e.g., React, testing, design, deployment)
2. The specific task (e.g., writing tests, creating animations, reviewing PRs)
3. Whether this is a common enough task that a skill likely exists

### Step 2: Search with the search_skills Tool

    search_skills(query="pdf resume")

One call, results from skills.sh, each line like
`- pptx (from anthropics/skills, 93800 installs)` — the skill id, the source
repo and the install count. Multi-word queries work as-is.

### Step 3: Search with the Skills CLI (Fallback)

If `search_skills` is not available or fails, run the find command in the sandbox. The CLI emits ANSI colour codes and a banner that obscure the actual results — strip them with `sed` so the output is parseable:

```bash
npx skills find <query> 2>&1 | sed -E 's/\x1b\[[0-9;]*[a-zA-Z]//g'
```

You'll get clean lines like:

```
owner/repo@skill-name 1234 installs
└ https://skills.sh/owner/repo/skill-name
```

Multi-word queries are accepted as positional args (e.g. `npx skills find pdf resume`). Don't pipe through `head -N` — full output is small (5-10 results) and truncating risks dropping the best match. If you need to limit results, prefer narrowing the query.

For example:

- User asks "how do I make my React app faster?" → `npx skills find react performance | sed -E 's/\x1b\[[0-9;]*[a-zA-Z]//g'`
- User asks "create a PDF resume" → `npx skills find pdf resume | sed -E 's/\x1b\[[0-9;]*[a-zA-Z]//g'`
- User asks "make a slide deck" → `npx skills find pptx | sed -E 's/\x1b\[[0-9;]*[a-zA-Z]//g'`

### Step 4: Pick a Skill to Install

**Default bias**: an installable skill is almost always better than reimplementing the workflow with raw `pip install <lib>` + your own glue code. The skill author already wrote the SKILL.md prompt, the error handling, and the LLM-friendly arg shape — you'd be reinventing all of that from scratch in the chat. So the bar for "good enough to install" is low; the bar for "skip and reinvent" is high.

Pick the top result that is:

- **On-topic** for what the user actually asked (judge by the skill id and
  what the registry says it does; reject obvious mismatches like a "pptx"
  skill when the user asked for "pdf").
- **Not obviously abandoned** (the URL resolves; the SKILL.md isn't a stub).
- **Not near-zero installs** (a brand-new skill with 0-5 installs and an unknown author is the only case worth declining — pick the next result down).

Install counts in the high tens / low hundreds are FINE. skills.sh is a young ecosystem; "100+ installs" already means real users have used it. Don't insist on 1K+ — that filters out 95% of the catalogue and leaves you reinventing wheels for no reason.

Official sources (`vercel-labs`, `anthropics`, `microsoft`, `github`) are nice signal when they appear, but plenty of useful community skills come from individual authors. Don't auto-reject based on author obscurity alone.

### Step 5: Tell the User What You're Installing, Then Install It

Surface the chosen skill in one short line so the user sees what just got pulled in, then install it via Step 6 in the SAME response — don't ask for permission first. The user asked for the deliverable, not for an interview about which skill to pick.

Example phrasings (both popular and niche):

```
Pulling in `anthropics/skills@pptx` (93.8K installs) to handle this — it's
purpose-built for PowerPoint generation. Installing now…
```

```
Going with `marswangyang/roger@resume-latex-pdf-generator` (20 installs) —
it's the closest match for "PDF resume" on skills.sh. Installing now…
```

The 20-install case is FINE — it's a niche request, the skill is on-topic, that's all that matters. Don't preemptively apologise for low install counts; they're load-bearing only if the skill is also obviously abandoned or off-topic.

### Step 6: Install AND Use the Skill

Prefer the `install_skill` tool — Fluctio downloads the skill on the host
straight into this agent's own skills directory:

    install_skill(name="pptx", repo="anthropics/skills")

`name` is the skill id from the search result and `repo` pins its source repo
(drop `repo` to let Fluctio resolve the name through the registries). The tool
result confirms where it landed and warns if the durable mirror failed.

If the tool is missing or fails, install from inside the sandbox instead:

```bash
npx skills add <owner/repo@skill> -g -y
```

`-g` = global install location, `-y` = skip prompts. In Fluctio's Docker
sandbox that location (`~/.agents/skills/`) is bound to this agent's own
skills directory on the host, so the install persists across sandbox rebuilds
and is picked up on the next chat turn.

### Step 7 (CRITICAL): Read the skill, then USE it — don't reimplement

After install, call `load_skill("<skill-id>")` — it works in the same turn —
to get the skill's instructions, then run its scripts as documented there.

The freshly installed folder is not mounted at `/skills/<skill-id>/` yet (that
mount list is fixed when the sandbox starts). Until the next sandbox restart,
its files are where they were installed, `~/.agents/skills/<skill-id>/`:

1. `ls ~/.agents/skills/<skill-id>/` — see what's there.
2. `load_skill("<skill-id>")` — the entry points and arg shapes.
3. Run the skill's scripts from `~/.agents/skills/<skill-id>/` as documented.

If the loaded instructions reference the skill's directory through a Fluctio
host path (a `{baseDir}` expansion — a path under the Fluctio data dir), that
path does not exist inside the sandbox: replace that prefix with
`/skills/<skill-id>/` (after a sandbox restart) or
`~/.agents/skills/<skill-id>/` (in this session).

DO NOT, after installing a skill, fall back to writing your own script that imports the same underlying library (e.g. installing `pptx` skill then running `npm install -g pptxgenjs && node my-own-script.js`). The whole point of installing a skill is to use the skill author's pre-built workflow — reimplementing means you wasted the install round-trip AND lose the skill's prompt engineering / error handling.

If the skill doesn't fit your task after reading its docs, uninstall it (`npx skills remove …`) and try a different one or fall through to ad-hoc code with full justification to the user. Don't silently ignore the skill you just installed.

### Anti-pattern: `npm install -g <library>` for arbitrary deps

If you need a bare npm/pip library (NOT a skill), do NOT use `-g`. Global installs in the sandbox pollute the global namespace AND vanish on container eviction. Instead, work inside `/workspace/`:

```bash
cd /workspace && npm init -y && npm install <pkg>
# OR for python — quick one-off install (Debian's Python refuses a bare
# `pip install`; the flag is the container-safe escape hatch):
pip install --break-system-packages <pkg>
# OR a per-project venv inside the workspace:
cd /workspace && python -m venv .venv && .venv/bin/pip install <pkg>
```

`-g` is reserved for `npx skills add` (which is special — see Step 6).

## Common Skill Categories

When searching, consider these common categories:

| Category        | Example Queries                          |
| --------------- | ---------------------------------------- |
| Web Development | react, nextjs, typescript, css, tailwind |
| Testing         | testing, jest, playwright, e2e           |
| DevOps          | deploy, docker, kubernetes, ci-cd        |
| Documentation   | docs, readme, changelog, api-docs        |
| Code Quality    | review, lint, refactor, best-practices   |
| Design          | ui, ux, design-system, accessibility     |
| Productivity    | workflow, automation, git                |

## Tips for Effective Searches

1. **Use specific keywords**: "react testing" is better than just "testing"
2. **Try alternative terms**: If "deploy" doesn't work, try "deployment" or "ci-cd"
3. **Check popular sources**: Many skills come from `vercel-labs/agent-skills` or `ComposioHQ/awesome-claude-skills`

## When No Skills Are Found

If no relevant skills exist:

1. Acknowledge that no existing skill was found
2. Offer to help with the task directly using your general capabilities
3. Suggest the user could create their own skill with `npx skills init`

Example:

```
I searched for skills related to "xyz" but didn't find any matches.
I can still help you with this task directly! Would you like me to proceed?

If this is something the user does often, offer to turn it into a skill with
the skill-creator skill instead of telling them to scaffold one by hand.
```
