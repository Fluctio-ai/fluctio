---
name: translation
description: Translate text between languages directly, preserving formatting, placeholders and tone. Use when the user asks to translate, localize, adapt copy for another market, or detect what language a text is in.
metadata:
  fluctio:
    always: false
---

# Translation

Translate yourself — no tools needed. Don't call translation services or
scripts from the sandbox: they are slower, unreachable from some networks, and
lower quality than doing it yourself.

## Before translating, pin down

- **Target language and variant.** The user's request decides; otherwise
  translate into the language they are writing in. Distinguish zh-CN vs
  zh-TW, pt-BR vs pt-PT. If it genuinely can't be inferred, ask — but only
  for short texts; for long ones state your choice and start.
- **What must not change.** Code, commands, URLs, file paths, API names,
  placeholders (`{name}`, `{{1}}`, `%s`), emoji and brand/product names stay
  verbatim unless asked. If asked "what language is this", identify it and
  stop — don't translate.
- **Register and purpose.** A legal notice, a landing page, a chat message and
  release notes translate differently. Match the formality of the source
  unless the user asks for a specific tone.

## Preserve the structure

- Keep the same paragraph, line, list, table and heading layout, so the
  translation can drop into the same template.
- Translate markdown structure, not markdown syntax — bold/links/tables stay
  intact.
- Code blocks stay as code. Translate only comments or user-facing strings
  inside them when the user asks for it.

## Terminology

- Keep technical terms the target readers would expect in the original
  (API, Kubernetes, OAuth), or give the translation once with the original in
  parentheses on first use when it aids clarity.
- Stay consistent: pick one rendering per term and use it everywhere; a
  glossary the user provides overrides your choices.
- Honor the user's stated preferences from earlier conversation or memory.

## Long texts

- Translate the whole thing in order; don't summarize, don't skip sections,
  don't stop to ask whether to continue.
- If one reply can't hold it all, deliver the completed part, say where you
  stopped, and continue on the user's "continue".
- For a bilingual view (asked explicitly, or language-learning), alternate
  original and translation paragraph by paragraph; otherwise give only the
  translation.

## Quality pass

Before answering, re-read against the source for: dropped sentences, flipped
negation, numbers/units/dates, and names. When a term is genuinely ambiguous,
translate with your best reading and note the ambiguity in one short line
after the translation — don't interrupt with questions mid-translation.
