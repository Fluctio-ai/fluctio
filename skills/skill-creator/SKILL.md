---
name: skill-creator
description: Create a new skill for this Fluctio agent or improve an existing one, saved under skills/ and callable from the next turn. Use whenever the user asks to create, build, package or update a skill, turn a workflow or a repeated procedure into a reusable skill, or says "make a skill for X".
---

# Skill Creator

Turn a workflow into a skill this agent can reuse. A skill is a folder holding a
`SKILL.md`: a description that decides *when* it loads, plus the instructions
to follow once it does.

Adapted from Anthropic's skill-creator for the Fluctio runtime. The Claude Code
and Claude.ai material (evals, benchmarks, packaging) is not part of the
workflow here.

## The short path

1. **Capture intent** — what the skill does and when it should trigger.
2. **Write** `SKILL.md`, plus `scripts/` or `references/` if it needs them.
3. **Save** every file with `write_file` under the `skills/<name>/` prefix.
4. **Hand over** — tell the user the skill name; it works from their next
   message.

Write a new skill when the user asks for one, or when a procedure is clearly
worth reusing. If a published skill probably already exists (PDF handling,
OCR, a framework's tooling), look for it first with the find-skills skill or
the `search_skills` tool instead of hand-writing it.

## 1. Capture intent

Answer these before writing anything — from the conversation when the user
says "turn this into a skill", otherwise by asking:

- What should the skill produce, and from what input?
- When should it trigger? Collect the user's own phrasings ("make a slide
  deck", "把这份数据画成图"): they become the description.
- What did *not* work? Dead ends and the user's corrections are the most
  valuable content, because they are what future turns would otherwise
  rediscover.
- Is it already covered? If a skill in your catalog does the same job,
  improve that one instead of adding a near-duplicate that competes for the
  same trigger.

## 2. Write SKILL.md

````markdown
---
name: monthly-report
description: Build a monthly metrics report from a CSV export, with charts and a written summary. Use when the user mentions monthly reports, recurring KPI summaries, or exporting analysis for a given month.
metadata:
  fluctio:
    always: false
---

# Monthly Report

1. Locate the export the user attached — uploaded files are in the workspace.
2. ...steps in imperative form, with the reason for each...
````

How Fluctio treats each part:

- **The folder name is the skill's ID.** `load_skill` and the catalog use the
  directory name; the frontmatter `name` is only a label. Use lowercase
  kebab-case built from letters, digits, `-`, `_` and `.`. A name containing
  spaces, slashes, `@` or non-ASCII characters cannot be loaded.
- **Only the first sentence of `description` reaches the catalog.** It is cut
  at the first line break, `. ` or `。` and capped at 140 characters, so that
  sentence has to carry both what the skill does and when to use it. Details
  can follow in later sentences. Avoid abbreviations with a period (`e.g.`)
  before the sentence ends — they cut it short.
- **`always: true` is paid on every turn.** It pastes the whole SKILL.md into
  the system prompt of every conversation. Leave it off unless the
  instructions must apply before the model's first tool call.
- **Gating looks at the Fluctio host, not the sandbox.** `requires.bins`,
  `requires.anyBins`, `requires.env` and `os` are checked against the
  gateway's own PATH, environment and OS. Gating on python3, node, pip, git or
  curl marks the skill unavailable on a server that lacks them, even though
  the sandbox has them.
- **Don't restate runtime rules.** Workspace paths, file delivery, `/bin/sh`
  quirks and package installation are already in your system prompt. A skill
  that hard-codes a different convention (base64 images, `/tmp` outputs, host
  paths) contradicts it and fails.
- Explain the *why* behind each step rather than stacking MUSTs, and prefer a
  short general procedure with one worked example over a list of special
  cases.
- Keep SKILL.md under about 200 lines — the whole file is loaded into context
  on each use. Long detail goes in `references/*.md` with a pointer from the
  body; steps worth reusing go in `scripts/`.

### Frontmatter reference

| Field | Effect in Fluctio |
|---|---|
| `name` | Label only — the folder name is the ID. |
| `description` | The trigger. The catalog shows its first sentence. |
| `metadata.fluctio.always` | `true` inlines the full SKILL.md on every turn. |
| `metadata.fluctio.requires.bins` | Binaries that must all exist on the gateway host PATH. |
| `metadata.fluctio.requires.anyBins` | At least one of these must exist on the gateway host PATH. |
| `metadata.fluctio.requires.env` | Variables that must be set in the gateway host environment. |
| `metadata.fluctio.os` | Allowed gateway host OS list (`linux`, `darwin`, `windows`). |
| `metadata.fluctio.on_missing` | Fallback hint shown next to the skill while it is gated. |
| `metadata.fluctio.env` | Configurable variables (`name`, `description`, `required`, `secret`) shown as inputs in the dashboard. Their values are injected into `exec` commands that run this skill's files. |
| `metadata.fluctio.primaryEnv` | Variable that receives the API key saved for the skill in the dashboard. |

While `requires` or `os` is unmet the skill stays listed but marked
"currently unavailable" with the reason. `metadata.openclaw` is accepted as a
legacy alias of `metadata.fluctio`.

### Referring to the skill's own files

In the instructions, point at the skill's other files through its sandbox
path, e.g. `python3 /skills/<skill-name>/scripts/render.py`. `{baseDir}`
expands to a path on the Fluctio host, which does not exist inside the
sandbox.

## 3. Save under skills/<name>/

Write every file with `write_file`, using the `skills/<name>/` prefix:

    write_file(path="skills/monthly-report/SKILL.md", content=...)
    write_file(path="skills/monthly-report/scripts/build_charts.py", content=...)
    write_file(path="skills/monthly-report/references/metrics.md", content=...)

The runtime routes that prefix to this agent's own skills directory. The skill
therefore belongs to this agent alone and is callable from the next turn.

Places that do not work:

- `/skills/<name>/` — a read-only mount of the skills that were installed
  when the sandbox started. Anything written there stays in the sandbox's
  temporary layer and is gone after the next rebuild.
- `~/.fluctio/skills/` — the admin-managed base layer. Chat writes there are
  refused on purpose: they would change every agent on the host.
- `edit_file` on a skill path — in sandbox mode it cannot reach skill files.
  Send the complete body through `write_file` instead.

## 4. Hand over and check

- Tell the user the skill name and when it triggers, for example: "Saved as
  `monthly-report` — ask for it in your next message."
- A skill saved this turn cannot be loaded until the next turn, and its files
  are not mounted at `/skills/<name>/` until the sandbox restarts. To try a
  script right away, save a copy in the workspace (`./build_charts.py`), run
  it with `exec`, fix it, then save the final version under
  `skills/<name>/scripts/`.
- On a later turn, `load_skill("<name>")` to confirm it loads and reads the
  way you meant. If its catalog line is unclear, tighten the first sentence of
  the description.

## Improving an existing skill

1. Read the current body with `load_skill("<name>")`. Other files of an
   installed skill can be read with `read_file("/skills/<name>/...")`;
   `SKILL.md` itself is only available through `load_skill`.
2. Write the complete new body to `skills/<name>/SKILL.md`. This agent's copy
   now replaces the installed one for this agent; other agents keep the
   installed version. The copy replaces the whole skill rather than merging
   with it, so save any scripts or references the new body relies on under
   `skills/<name>/` too.
3. When the user should review the change before it goes live, stage it
   instead: `skill_manage(action="patch", name="<name>", content=...)`. Nothing
   changes until they press Approve in the chat or run `/skill approve <name>`.
   A new skill can be staged the same way with `action="create"`.

## When the user asks for more

- **Run proper tests / evals.** Write two or three realistic prompts, run them
  over the next turns, and compare the results with and without the skill
  loaded; fix what the comparison exposes. The benchmark tooling shipped in
  this skill's `scripts/` folder targets the Claude Code CLI and a local
  browser, and does not run in the Fluctio sandbox.
- **Share it with other agents.** Skills created in chat are per-agent. To put
  one in the shared base layer, the owner uploads it on the dashboard's Skills
  page.
