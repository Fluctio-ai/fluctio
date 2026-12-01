"use client";

import {
  Suspense,
  useMemo,
  use,
  type ComponentProps,
  type MouseEvent as ReactMouseEvent,
  type WheelEvent as ReactWheelEvent,
} from "react";
import { Streamdown, defaultUrlTransform, type Components, type UrlTransform } from "streamdown";

// Link protocols a chat bubble may render as clickable/embeddable.
// Everything else (javascript:, vbscript:, file:, app:, chrome:, …) is
// dropped at the url transform — see the whitelist check in urlTransform.
const ALLOWED_URL_PROTOCOLS = new Set(["http:", "https:", "mailto:"]);
import { createCodePlugin } from "@streamdown/code";
import { cjk } from "@streamdown/cjk";
import remarkBreaks from "remark-breaks";
import { fileUrl, type KnowledgeSource } from "@/lib/api";
import { ExternalAnchor } from "@/components/markdown-link";

// Streamdown 2.x splits rendering features into opt-in plugins. Without these,
// fenced code lands as an unstyled <pre> (no highlight), ```mermaid stays as
// text, $math$ doesn't resolve, and long CJK runs break awkwardly. Shiki theme
// stays on github-light / github-dark; the surrounding `dark:` context picks
// the side. Ported from fleet's MarkdownText.
const code = createCodePlugin({ themes: ["github-light", "github-dark"] });

// remark-breaks turns a single newline into <br>, which chat messages rely on
// (IM-style line breaks). It MUST run AFTER remarkGfm: run it before and it
// rewrites the newlines between table rows into <br>, so remarkGfm never sees a
// table and every table silently degrades to plain text. Streamdown runs the
// top-level `remarkPlugins` prop BEFORE gfm, so we inject it into the cjk
// plugin's `remarkPluginsAfter` slot, which runs post-gfm. (Verified end-to-end:
// via the prop → no <table>; via remarkPluginsAfter → <table> + <br> both render.)
const cjkWithBreaks = { ...cjk, remarkPluginsAfter: [...cjk.remarkPluginsAfter, remarkBreaks] };

// Math and Mermaid are deferred behind content detection: their libs are
// ~700 KB of eager payload on the chat route (the app's landing page), yet
// most messages carry neither math nor a ```mermaid fence. The plugin defaults
// to singleDollarTextMath:false, so lone $…$ (currency, prices) must NOT
// trigger a load. Only $$…$$, \(…\), and \[…\] count — note remark-math
// parses only `$`; the `\(`/`\[` aliases are rewritten to dollars by
// aliasDollarMath in document context, so in chat bubbles they trigger the
// load but stay literal.
//
// Loading is via React `use()` + a module-level cached promise: this
// Streamdown version does not re-parse blocks when plugins change after
// mount, so a message that needs math suspends the Streamdown subtree
// until the plugin resolves — the FIRST parse already includes it. The
// module-level activation flags are sticky for the session, so once any
// message used math every later instance includes it from its first
// render and never suspends again (the import promise stays resolved).
const MATH_RE = /\$\$[\s\S]+?\$\$|\\\([\s\S]+?\\\)|\\\[[\s\S]+?\\\]/;
// Single-$ inline math, for the document-dialect callers (singleDollarMath).
// Both delimiters must hug a non-space char — the tight-pair rule that
// remarkTightInlineMath enforces at the AST level (see there for why a mere
// regex here can't be enough). "price $5 and $10" never matches; a rare false
// positive ("$5-$10") only loads the math chunk once.
const INLINE_MATH_RE = /\$[^\s$](?:[^$]*[^\s$])?\$/;
const MERMAID_RE = /```mermaid\b/i;
// `\(`/`\[` alias grammar — the same two branches MATH_RE tests for (keep the
// copies in sync) — with captures so aliasDollarMath can rewrite each form.
const ALIAS_RE = /\\\(([\s\S]+?)\\\)|\\\[([\s\S]+?)\\\]/g;

// Minimal mdast shape for the AST fixup below — avoids importing unist types
// (transitive dep, not hoisted for direct import).
type MdNode = { type?: string; value?: string; children?: MdNode[] };
let mathModule: Promise<typeof import("@streamdown/math")> | null = null;
let mermaidModule: Promise<typeof import("@streamdown/mermaid")> | null = null;
// Sticky "the chunk is worth loading" flags: set once any rendered text
// matched, never unset — every later mount includes the plugin from its first
// render and never suspends again. They gate LOADING only; which math variant
// an instance renders with is the per-instance singleDollarMath prop.
let mathActive = false;
let inlineMathActive = false;
let mermaidActive = false;
// Inline variant ($…$ on) — superset of the default ($$ blocks render either
// way). Built lazily on first use (building eagerly would defeat the deferred
// import) and cached: a fresh plugin object per render would defeat
// Streamdown's memo.
let inlineMathPlugin: StreamdownPlugins["math"] | null = null;

function getInlineMathPlugin(mod: typeof import("@streamdown/math")) {
  return (inlineMathPlugin ??= (() => {
    const base = mod.createMathPlugin({ singleDollarTextMath: true });
    return { ...base, remarkPlugin: { plugins: [base.remarkPlugin, remarkTightInlineMath] } };
  })());
}

// remark-math (v6) rejects a `$…$` pair only when BOTH edges are whitespace,
// so prose like "price $5 and $10" gets eaten as math (content "5 and " —
// only its trailing edge is a space). This guard applies the tighter GitHub
// rule — either edge disqualifies — demoting such inlineMath nodes back to
// plain text at the AST level. It composes into the inline variant's remark
// chain; the default (chat) variant needs no guard because single-$ math
// never activates there.
function remarkTightInlineMath() {
  // unified calls the OUTER function as an attacher (arg = options); the
  // returned closure is the transformer that receives the tree.
  return (tree: MdNode) => {
    const walk = (node: MdNode) => {
      if (!node.children) return;
      for (let i = 0; i < node.children.length; i++) {
        const c = node.children[i];
        if (c.type === "inlineMath" && typeof c.value === "string" && /^\s|\s$/.test(c.value)) {
          node.children[i] = { type: "text", value: `$${c.value}$` };
        } else walk(c);
      }
    };
    walk(tree);
  };
}

// remark-math only speaks `$`. Rewrite the LaTeX `\(`/`\[` aliases (common
// in docs exported from LaTeX-ish tools) in prose only — fence-delimited
// code lines keep their literal backslashes. (Inline code spans and indented
// code blocks are NOT protected — acceptable for a rare pattern in prose
// docs. An AST-level rewrite can't do this job: CommonMark eats the `\` of
// `\(` as a backslash escape before any remark plugin sees the text.)
function aliasDollarMath(src: string): string {
  if (!src.includes("\\(") && !src.includes("\\[")) return src;
  const lines = src.split("\n");
  const out: string[] = [];
  let buf: string[] = [];
  let inFence = false;
  const flush = () => {
    if (!buf.length) return;
    out.push(buf.join("\n").replace(ALIAS_RE, (_m, inline: string, block: string) =>
      inline !== undefined ? `$${inline}$` : `$$${block}$$`,
    ));
    buf = [];
  };
  for (const line of lines) {
    if (/^\s{0,3}(```|~~~)/.test(line)) {
      flush();
      inFence = !inFence;
      out.push(line);
      continue;
    }
    (inFence ? out : buf).push(line);
  }
  flush();
  return out.join("\n");
}

type StreamdownPlugins = NonNullable<ComponentProps<typeof Streamdown>["plugins"]>;

// knowledgeSourceLabel renders the tooltip for a [K#] citation badge: the
// origin ("Wiki"/"知识库"), the wiki page type when applicable (来源/概念/实体/总览),
// and the source title. The chunk index is omitted — it's a retrieval
// artifact, not meaningful to users.
export function knowledgeSourceLabel(source: KnowledgeSource): string {
  const parts: string[] = [source.kind === "wiki" ? "Wiki" : "知识库"];
  if (source.kind === "wiki" && source.pageType) {
    const typeMap: Record<string, string> = {
      source: "来源",
      concept: "概念",
      entity: "实体",
      query: "总览",
    };
    if (typeMap[source.pageType]) parts.push(typeMap[source.pageType]);
  }
  parts.push(source.file);
  return parts.join(" · ");
}

// Prose typography tuned for chat density (heading sizes, tight spacing),
// mirroring the former CHAT_PROSE_CLASS. The bulky overrides that flatten
// Streamdown's card chrome live in globals.css under the `.chat-md` class.
const PROSE_CLASS =
  "chat-md text-[13.5px] leading-normal prose prose-sm max-w-none dark:prose-invert min-w-0 wrap-anywhere " +
  "prose-p:my-1.5 " +
  // Tighter, shallower lists: smaller indent (pl-5 ≈ 20px vs prose's ~26px),
  // less gap between the marker and text, and snug item spacing.
  "prose-ul:my-1.5 prose-ol:my-1.5 prose-ul:pl-4 prose-ol:pl-4 " +
  "prose-li:my-0.5 prose-li:pl-0 prose-li:marker:text-muted-foreground/60 " +
  "prose-headings:font-semibold prose-headings:mt-2.5 prose-headings:mb-1 " +
  "prose-h1:text-[15px] prose-h2:text-[14px] prose-h3:text-[13.5px] prose-h4:text-[13.5px] prose-h5:text-[13.5px] prose-h6:text-[13.5px] " +
  "prose-blockquote:border-l-primary/60 prose-blockquote:bg-muted/20 prose-blockquote:px-3 prose-blockquote:not-italic " +
  "prose-a:text-primary prose-a:underline-offset-2 hover:prose-a:opacity-80 " +
  "prose-table:my-2 prose-table:text-[13px] prose-th:bg-muted/40 prose-th:font-medium prose-th:border-border prose-td:border-border " +
  "prose-th:py-1 prose-th:px-2 prose-td:py-1 prose-td:px-2 prose-td:leading-snug " +
  "prose-hr:my-3";

/**
 * ChatMarkdown is the single markdown rendering primitive for chat bubbles and
 * file previews. It wraps Streamdown (a streaming-aware superset of
 * react-markdown) so chat content gains Shiki code highlighting, KaTeX math,
 * Mermaid diagrams, and CJK-aware line breaking.
 *
 * Pass `agentId` (+ `sessionId`) for agent chat bubbles so the sandbox
 * `/workspace/<name>` paths the model emits resolve to the authenticated file
 * API; omit them for file previews / the standalone chat page where there's no
 * workspace to map.
 */
export function ChatMarkdown({
  text,
  agentId,
  sessionId,
  workspaceRoot,
  baseDir,
  bareCode = false,
  singleDollarMath = false,
  knowledgeSources,
  onKnowledgeCitationClick,
}: {
  text: string;
  agentId?: string;
  sessionId?: string;
  // Agent-relative directory (with trailing slash) the sandbox mounts at
  // /workspace for THIS chat: "sessions/<sid>/" for a loose chat,
  // "projects/<pid>/" for a project chat (the container mounts the
  // project ROOT and cwds into the per-chat subdir — see
  // localfs.go scopeDir). The model's `/workspace/<rel>` links and
  // images resolve against it. Falls back to the legacy loose-chat
  // guess sessions/<sid>/ when omitted.
  workspaceRoot?: string;
  // Workspace directory (relative to the agent root, e.g.
  // "sessions/<sid>" or "sessions/<sid>/sub") that relative URLs in the
  // markdown should resolve against. Used by the file previewer where an
  // .md references sibling images/links by bare relative path — without
  // this the browser resolves them against the page URL and they 404.
  // Omitted in chat-bubble context (model emits /workspace/... paths).
  baseDir?: string;
  // File-viewer mode: hide the floating copy pill on code blocks (the .chat-md
  // strip already removes the card) so a source file reads as plain code.
  bareCode?: boolean;
  // Document context (workspace .md preview, notes): also render single-$
  // inline math (`$x^2$`), the convention in files written for GitHub /
  // Obsidian. Chat bubbles omit it — currency like "$5 and $10" would get
  // mangled into KaTeX there.
  singleDollarMath?: boolean;
  // [K#] citation sources attached to the assistant message; the renderer
  // turns [K1]/[K2]… markers in the text into clickable badges.
  knowledgeSources?: KnowledgeSource[];
  onKnowledgeCitationClick?: (source: KnowledgeSource) => void;
}) {
  // Build the URL transform once per agent/session. A stable identity keeps
  // Streamdown (a memo component) from re-rendering on every streamed keystroke,
  // which a fresh inline function each render would defeat.
  const urlTransform = useMemo<UrlTransform>(() => {
    return (url, key, node) => {
      // Inline base64 images pass through (the default transform strips data:).
      if (key === "src" && url.startsWith("data:image/")) return url;
      // Remap sandbox `/workspace/<name>` (image src + link href) to the
      // authenticated file API. The docker bind-mount is scoped to the
      // chat's workspace — sessions/<sid>/ for loose chats, the project
      // ROOT projects/<pid>/ for project chats (the container mounts the
      // whole project and cwds into its per-chat subdir) — so prepend
      // that directory or the file API resolves against the agent root
      // and 404s.
      if (agentId && (key === "src" || key === "href") && url.startsWith("/workspace/")) {
        const rel = url.slice("/workspace/".length);
        const base = workspaceRoot || (sessionId ? `sessions/${sessionId}/` : "");
        return fileUrl(agentId, base + rel);
      }
      // Link protocol whitelist — the last transform before render.
      // streamdown 2.5's harden ships allowedProtocols:["*"] (four
      // dangerous schemes blocked, everything else clickable), and its
      // defaultUrlTransform is an identity function, so an LLM- or
      // tool-emitted "app:…" / "vbscript:"-style link survives to the DOM
      // without this check. Root-relative and scheme-less URLs pass (they
      // resolve against the app origin); data: images were allowed above.
      if (key === "href" || key === "src") {
        // Capture INCLUDES the trailing colon — ALLOWED_URL_PROTOCOLS holds
        // "https:"-style entries, and a colon-less capture would reject
        // every absolute URL (remote images, external links).
        const scheme = /^([a-z][a-z0-9+.-]*:)/i.exec(url)?.[1]?.toLowerCase();
        if (scheme && !ALLOWED_URL_PROTOCOLS.has(scheme)) return null;
      }
      // NOTE: bare relative URLs (e.g. "cover.png") CANNOT be handled here.
      // Streamdown runs rehype-harden BEFORE urlTransform, and harden's
      // parseUrl returns null for a scheme-less, non-root path (no origin
      // to resolve against), so the image is already replaced by the
      // "[Image blocked]" indicator before this transform runs. Such URLs
      // are pre-resolved in processedText below instead.
      return defaultUrlTransform(url, key, node);
    };
  }, [agentId, sessionId, workspaceRoot]);

  // Pre-resolve bare relative image/link URLs in the markdown SOURCE so
  // they become root-absolute /api/... paths before Streamdown parses and
  // harden scrubs them. harden accepts root-relative URLs (its dummy-base
  // parse path yields http: → wildcard), but blocks bare relative ones
  // ("cover.png" → parseUrl null → "[Image blocked]"). Only in file-preview
  // context (baseDir supplied).
  const processedText = useMemo(() => {
    if (!agentId || baseDir === undefined) return text;
    return text.replace(/(!?\[[^\]]*\]\()([^)\s]+)(\))/g, (m, prefix, url, suffix) => {
      if (
        /^[a-z][a-z0-9+.-]*:/i.test(url) ||
        url.startsWith("/") ||
        url.startsWith("#") ||
        url.startsWith("data:")
      ) {
        return m;
      }
      let rel = url;
      if (rel.startsWith("./")) rel = rel.slice(2);
      const fullPath = baseDir ? `${baseDir}/${rel}` : rel;
      return prefix + fileUrl(agentId, fullPath) + suffix;
    });
  }, [text, agentId, baseDir]);

  const knowledgeByID = useMemo(() => {
    const map = new Map<string, KnowledgeSource>();
    for (const s of knowledgeSources ?? []) {
      if (s.id) map.set(s.id, s);
    }
    return map;
  }, [knowledgeSources]);

  // Turn [K1]/[K2]… markers into markdown links so the custom `a` renderer
  // below can surface them as clickable citation badges. Unknown ids stay as
  // literal text so a stale [K#] (e.g. from an older turn) degrades cleanly.
  const renderedText = useMemo(() => {
    if (knowledgeByID.size === 0) return processedText;
    return processedText.replace(/\[(K\d+)\]/g, (match, id: string) => {
      if (!knowledgeByID.has(id)) return match;
      return `[${id}](#knowledge-${id})`;
    });
  }, [processedText, knowledgeByID]);

  // Document context also understands the LaTeX `\(`/`\[` aliases: remark-math
  // only parses `$`, so rewrite them before the regexes/Streamdown see the text.
  const mathText = useMemo(
    () => (singleDollarMath ? aliasDollarMath(renderedText) : renderedText),
    [renderedText, singleDollarMath],
  );

  // components depends on knowledgeSources (badge rendering), so build it per
  // render instead of as a module constant. The `a` renderer intercepts
  // #knowledge- links → citation badge; everything else defers to
  // ExternalAnchor (cross-origin target="_blank").
  const components = useMemo<Components>(() => ({
    a: ({ node: _node, ...props }: ComponentProps<"a"> & { node?: unknown }) => {
      void _node;
      const href = typeof props.href === "string" ? props.href : "";
      if (href.startsWith("#knowledge-")) {
        const id = href.slice("#knowledge-".length);
        const source = knowledgeByID.get(id);
        return (
          <button
            type="button"
            className="rounded-md bg-primary/10 px-1 font-medium text-primary hover:bg-primary/15"
            title={source ? knowledgeSourceLabel(source) : id}
            onClick={(e) => {
              e.preventDefault();
              if (source) onKnowledgeCitationClick?.(source);
            }}
          >
            {props.children}
          </button>
        );
      }
      return <ExternalAnchor {...props} />;
    },
  }), [knowledgeByID, onKnowledgeCitationClick]);

  // Deferred math/mermaid plugins (see MATH_RE above). `use()` may be
  // called conditionally (React 19); each branch only ever runs after the
  // first content match, and the sticky module flags keep every later
  // instance on the activated path — they gate chunk LOADING, while the
  // variant comes from this instance's singleDollarMath prop. A chat bubble
  // therefore never loads or renders with the single-$ variant, even after
  // a workspace preview activated it session-wide.
  if (!mathActive && MATH_RE.test(mathText)) mathActive = true;
  if (singleDollarMath && !inlineMathActive && INLINE_MATH_RE.test(mathText)) inlineMathActive = true;
  if (!mermaidActive && MERMAID_RE.test(mathText)) mermaidActive = true;
  const wantMath = singleDollarMath ? mathActive || inlineMathActive : mathActive;
  const mathMod = wantMath ? use((mathModule ??= import("@streamdown/math"))) : undefined;
  const mermaidMod = mermaidActive ? use((mermaidModule ??= import("@streamdown/mermaid"))) : undefined;
  const plugins = useMemo(() => {
    const p: StreamdownPlugins = { code, cjk: cjkWithBreaks };
    // Inline variant is a superset of the default, so document context uses
    // it for $$ blocks too.
    if (mathMod) p.math = singleDollarMath ? getInlineMathPlugin(mathMod) : mathMod.math;
    if (mermaidMod) p.mermaid = mermaidMod.mermaid;
    return p;
  }, [mathMod, mermaidMod, singleDollarMath]);

  // Click anywhere on a mermaid diagram → fullscreen. Streamdown renders a
  // hidden fullscreen toggle inside the block; we delegate the click to it.
  function onMermaidClick(e: ReactMouseEvent<HTMLDivElement>) {    const target = e.target as HTMLElement;
    if (target.closest("button, a")) return;
    target
      .closest<HTMLElement>("[data-streamdown=mermaid-block]")
      ?.querySelector<HTMLButtonElement>('button[title*="ull" i], button[aria-label*="ull" i]')
      ?.click();
  }

  // mermaid.js attaches a {passive:false} wheel listener that preventDefaults
  // and would swallow chat scrolling. Catch the wheel in CAPTURE phase and
  // stopPropagation so mermaid's handler never sees it.
  function onWheelCapture(e: ReactWheelEvent<HTMLDivElement>) {
    if ((e.target as HTMLElement).closest("[data-streamdown=mermaid-block]")) {
      e.stopPropagation();
    }
  }

  return (
    <div className={bareCode ? PROSE_CLASS + " chat-md-bare" : PROSE_CLASS} onClick={onMermaidClick} onWheelCapture={onWheelCapture}>
      {/* Suspense absorbs the one-time plugin chunk load for math/mermaid
          content: the bubble chrome stays on screen, the body follows once
          the module resolves (cached for the session afterwards). */}
      <Suspense fallback={null}>
        <Streamdown
          parseIncompleteMarkdown
          plugins={plugins}
          urlTransform={urlTransform}
          components={components}
          controls={{
            table: true,
            code: true,
            // Minimal inline mermaid: no pan/zoom (intercepts wheel, blocks chat
            // scroll), no copy/download clutter. Keep fullscreen — clicking the
            // block triggers it (onMermaidClick); the modal re-enables pan/zoom.
            mermaid: { panZoom: false, copy: false, download: false, fullscreen: true },
          }}
        >
          {mathText}
        </Streamdown>
      </Suspense>
    </div>
  );
}
