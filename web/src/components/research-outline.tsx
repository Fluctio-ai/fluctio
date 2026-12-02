"use client";

// Research outline (specs/research-canvas/SPEC.md): the vertical counterpart
// of the free canvas, used below xl. It is a focused level carousel:
//
//   [ 上一级 · parent question ]        ← fixed, collapsed, tap to go up
//              │
//   ┌────────────────────────────┐
//   │  current level cards        │      ← fixed band, swipe to move between
//   │  (active card snapped to    │        siblings; the centered card is the
//   │   the vertical center)      │        active one
//   └────────────────────────────┘
//              │
//   [ 下一级 · n 个子问题 ]             ← fixed, collapsed, tap to enter the
//                                          active card's children
//
// The current level is the children of the focused parent. Going up centers
// the node you came from among its siblings; entering a card makes its
// children the current level. Every level is full width and the active card
// is snapped to the center, so depth never narrows the cards and the
// previous/next levels stay visible without scrolling. Each level remembers
// its active card (activeByLevel), so up/down returns to what you were
// looking at.

import * as React from "react";
import { Button } from "@/components/ui/button";
import { ChevronDown, ChevronRightIcon, ChevronUp, Loader2 } from "lucide-react";
import { cn } from "@/lib/utils";
import { useLocale, useT } from "@/lib/i18n";
import { formatListTime } from "@/lib/time";
import type { ResearchNodeRow } from "@/lib/api";
import {
  buildResearchIndex,
  formatResearchCitations,
  ResearchComposeCheck,
  ResearchFollowUp,
  ResearchSources,
  sourceStats,
  statusDotClass,
  tierDotClass,
} from "@/components/research-canvas";
import { ChatMarkdown } from "@/components/chat-markdown";
import { stripMdMarkers } from "@/lib/markdown-sync";

// buildIndex wraps the shared parent/child index and appends unreachable
// components (orphan cycles) as extra roots so every node stays reachable.
function buildIndex(nodes: ResearchNodeRow[]) {
  const index = buildResearchIndex(nodes);
  const reachable = new Set<string>();
  const mark = (n: ResearchNodeRow) => {
    if (reachable.has(n.id)) return;
    reachable.add(n.id);
    for (const c of index.childrenOf.get(n.id) ?? []) mark(c);
  };
  for (const r of index.roots) mark(r);
  for (const n of nodes) {
    if (reachable.has(n.id)) continue;
    index.roots.push(n);
    mark(n);
  }
  return index;
}

// answerPreview flattens the markdown into one plain-text line for the row
// preview — the drawer renders the real thing (ChatMarkdown). Fences and
// citation links are dropped here; the shared stripMdMarkers handles inline
// emphasis, links/images and block prefixes.
function answerPreview(md: string): string {
  return md
    .replace(/```[\s\S]*?```/g, " ")
    .replace(/\[(\d+)\]\([^)]*\)/g, " ")
    .replace(/\[\d+\]/g, " ")
    .split("\n")
    .map(stripMdMarkers)
    .join(" ")
    .replace(/\s+/g, " ")
    .trim();
}

// nodeSummary is the collapsed-card text: the model-written summary when
// present, else (for finished nodes) the derived answer preview as a
// fallback for rows written before the summary column existed.
function nodeSummary(node: ResearchNodeRow): string {
  const s = node.summary?.trim();
  if (s) return s;
  return node.status === "done" ? answerPreview(node.answer_md) : "";
}

// nodePreview is the level-strip variant: failed shows the error, running
// shows its early summary (or the running label), done its summary.
function nodePreview(node: ResearchNodeRow, runningLabel: string): string {
  if (node.status === "failed") return node.error;
  if (node.status === "running") return node.summary || runningLabel;
  return nodeSummary(node);
}

const ROOT_KEY = "__root__";

function OutlineRow({
  node,
  active,
  expanded,
  onToggle,
  onStop,
  onRetry,
  checked,
  onToggleCheck,
  childCount,
  onEnter,
  spawning,
  onSpawnNode,
}: {
  node: ResearchNodeRow;
  active: boolean;
  expanded: boolean;
  onToggle: (n: ResearchNodeRow) => void;
  onStop: (nodeId: string) => void;
  onRetry: (nodeId: string) => void;
  checked: boolean;
  onToggleCheck: (id: string) => void;
  childCount: number;
  onEnter: () => void;
  spawning: boolean;
  onSpawnNode: (nodeId: string, question: string) => void;
}) {
  const t = useT();
  const { locale } = useLocale();
  const { sources, domains, bestTier } = sourceStats(node);
  const preview = node.status === "done" && !expanded ? nodeSummary(node) : "";
  return (
    <div
      role="button"
      tabIndex={0}
      aria-expanded={node.status === "done" ? expanded : undefined}
      aria-label={node.question}
      onClick={() => onToggle(node)}
      onKeyDown={(e) => {
        // Nested stop/retry/checkbox/enter buttons own their own keys.
        if (e.target !== e.currentTarget) return;
        if (e.key === "Enter" || e.key === " ") {
          e.preventDefault();
          onToggle(node);
        }
      }}
      className={cn(
        "rounded-lg border bg-card px-3 py-2.5 shadow-xs transition-colors cursor-pointer active:bg-accent/60",
        active && !expanded && "border-surge-cyan/50 ring-1 ring-surge-cyan/25",
        node.status === "failed" && "border-destructive/40",
        expanded && "border-surge-cyan ring-2 ring-surge-cyan/50",
      )}
    >
      <div className="flex items-start gap-2">
        <span className={cn("mt-1.5 h-2 w-2 shrink-0 rounded-full", statusDotClass(node.status))} />
        <p className="min-w-0 flex-1 text-[13px] leading-snug font-medium break-words">{node.question}</p>
        <span className="shrink-0 text-2xs text-muted-foreground/60">
          {formatListTime(node.updated_at, locale)}
        </span>
      </div>
      {node.status === "running" && (
        <>
          {/* The summary streams in first; show it while the detail is
              still generating. */}
          {node.summary && (
            <p className="mt-1.5 line-clamp-3 text-xs leading-relaxed text-muted-foreground">
              {node.summary}
            </p>
          )}
          <div className="mt-2 flex items-center gap-2 text-xs text-muted-foreground">
            <Loader2 className="h-3.5 w-3.5 animate-spin" /> {t("research.nodeRunning")}
            <Button
              variant="outline"
              size="sm"
              className="ml-auto h-7 px-2 text-2xs pointer-coarse:h-9"
              onClick={(e) => {
                e.stopPropagation();
                onStop(node.id);
              }}
            >
              {t("research.stop")}
            </Button>
          </div>
        </>
      )}
      {node.status === "failed" && (
        <div className="mt-2 flex items-start gap-2 text-xs text-destructive">
          <span className="line-clamp-3 min-w-0 flex-1 break-words">{node.error}</span>
          <Button
            variant="outline"
            size="sm"
            className="h-7 shrink-0 px-2 text-2xs pointer-coarse:h-9"
            onClick={(e) => {
              e.stopPropagation();
              onRetry(node.id);
            }}
          >
            {t("research.retry")}
          </Button>
        </div>
      )}
      {node.status === "done" && (
        <>
          {expanded ? (
            // Inline detail: the card itself grows downward — full answer,
            // sources, and the follow-up form, no separate drawer. Clicks
            // inside the detail must not toggle the card closed.
            <div className="mt-2 space-y-3" onClick={(e) => e.stopPropagation()}>
              <ResearchSources node={node} />
              <div className="text-sm research-md">
                <ChatMarkdown text={formatResearchCitations(node.answer_md)} />
              </div>
              {/* Answer → suggested follow-ups → custom input: same order as
                  the desktop drawer's footer. */}
              <ResearchFollowUp
                node={node}
                onSpawn={(q) => onSpawnNode(node.id, q)}
                spawning={spawning}
              />
            </div>
          ) : (
            preview && (
              <p className="mt-1.5 line-clamp-3 text-xs leading-relaxed text-muted-foreground">{preview}</p>
            )
          )}
          <div className="mt-2 flex items-center gap-1.5">
            <ResearchComposeCheck
              checked={checked}
              label={t("research.composeCheck")}
              onToggle={() => onToggleCheck(node.id)}
            />
            {!expanded && sources.length > 0 && (
              <>
                <span className={cn("h-1.5 w-1.5 shrink-0 rounded-full", tierDotClass(bestTier))} />
                <span className="min-w-0 truncate text-2xs text-muted-foreground">
                  {t("research.sourcesCount", { n: sources.length })} ·{" "}
                  {t("research.domainsCount", { n: domains })}
                </span>
              </>
            )}
            {childCount > 0 ? (
              <button
                type="button"
                aria-label={t("research.childrenCount", { n: childCount })}
                onClick={(e) => {
                  e.stopPropagation();
                  onEnter();
                }}
                className="ml-auto flex h-7 shrink-0 cursor-pointer items-center gap-0.5 rounded-md px-1.5 text-2xs text-muted-foreground transition-colors outline-none hover:bg-accent hover:text-foreground focus-visible:border-ring focus-visible:ring-3 focus-visible:ring-ring/50 pointer-coarse:h-9"
              >
                {t("research.childrenCount", { n: childCount })}
                <ChevronRightIcon className="h-3 w-3" />
              </button>
            ) : (
              <ChevronRightIcon className="ml-auto h-3.5 w-3.5 shrink-0 text-muted-foreground/50" />
            )}
          </div>
        </>
      )}
    </div>
  );
}

// PrevStrip is the collapsed level above: it carries a one-line answer
// summary, and tapping it goes up one level (centering the node we came
// from among its siblings).
function PrevStrip({ node, onClick }: { node: ResearchNodeRow | null; onClick: () => void }) {
  const t = useT();
  if (!node) {
    return (
      <div className="flex h-9 items-center gap-2 rounded-md border border-dashed bg-card/40 px-3 text-2xs text-muted-foreground">
        <ChevronUp className="h-3.5 w-3.5 shrink-0" />
        {t("research.topLevel")}
      </div>
    );
  }
  const preview = nodePreview(node, t("research.nodeRunning"));
  return (
    <button
      type="button"
      aria-label={t("research.prevLevel")}
      onClick={onClick}
      className="flex w-full cursor-pointer items-start gap-2 rounded-md border bg-card/70 px-3 py-2 text-left shadow-xs transition-colors hover:bg-card"
    >
      <ChevronUp className="mt-0.5 h-3.5 w-3.5 shrink-0 text-muted-foreground" />
      <span className="min-w-0 flex-1">
        <span className="flex items-baseline gap-1.5">
          <span className="shrink-0 text-2xs text-muted-foreground">{t("research.prevLevel")}</span>
          <span className="min-w-0 truncate text-[13px] font-medium">{node.question}</span>
        </span>
        {preview && (
          <span className="mt-0.5 block truncate text-2xs text-muted-foreground">{preview}</span>
        )}
      </span>
    </button>
  );
}

// NextStrip is the collapsed level below the active card: tapping it enters
// that card and shows its children as the current level.
function NextStrip({
  childCount,
  firstChild,
  onClick,
}: {
  childCount: number;
  firstChild: ResearchNodeRow | null;
  onClick: () => void;
}) {
  const t = useT();
  if (childCount === 0 || !firstChild) {
    return (
      <div className="flex h-9 items-center gap-2 rounded-md border border-dashed bg-card/40 px-3 text-2xs text-muted-foreground">
        <ChevronDown className="h-3.5 w-3.5 shrink-0" />
        <span className="shrink-0">{t("research.nextLevel")}</span>
        <span className="truncate">{t("research.noNextLevel")}</span>
      </div>
    );
  }
  const preview = nodePreview(firstChild, t("research.nodeRunning"));
  return (
    <button
      type="button"
      aria-label={t("research.nextLevel")}
      onClick={onClick}
      className="flex w-full cursor-pointer items-start gap-2 rounded-md border bg-card/70 px-3 py-2 text-left shadow-xs transition-colors hover:bg-card"
    >
      <ChevronDown className="mt-0.5 h-3.5 w-3.5 shrink-0 text-muted-foreground" />
      <span className="min-w-0 flex-1">
        <span className="flex items-baseline gap-1.5">
          <span className="shrink-0 text-2xs text-muted-foreground">{t("research.nextLevel")}</span>
          <span className="min-w-0 truncate text-[13px] font-medium">{firstChild.question}</span>
          <span className="ml-auto shrink-0 text-2xs text-muted-foreground">
            {t("research.childrenCount", { n: childCount })}
          </span>
        </span>
        {preview && (
          <span className="mt-0.5 block truncate text-2xs text-muted-foreground">{preview}</span>
        )}
      </span>
    </button>
  );
}

export function ResearchOutline({
  nodes,
  onStop,
  onRetry,
  checkedIds,
  onToggleCheck,
  spawning,
  onSpawnNode,
  spawnParent,
}: {
  nodes: ResearchNodeRow[];
  onStop: (nodeId: string) => void;
  onRetry: (nodeId: string) => void;
  checkedIds: Set<string>;
  onToggleCheck: (id: string) => void;
  spawning: boolean;
  onSpawnNode: (nodeId: string, question: string) => void;
  // The parent a follow-up was just spawned under (a fresh object per
  // spawn); when it is a card in the current level, enter it so the new
  // node shows.
  spawnParent?: { id: string } | null;
}) {
  const t = useT();
  const index = React.useMemo(() => buildIndex(nodes), [nodes]);
  // Focus path = the parent chain above the current level. Start on the
  // root's children when there is a single root (the root is the parent
  // strip); multiple roots start at the root level.
  const [path, setPath] = React.useState<string[]>(() =>
    index.roots.length === 1 ? [index.roots[0].id] : [],
  );
  const parentNode = path.length > 0 ? (index.byId.get(path[path.length - 1]) ?? null) : null;
  const levelKey = parentNode?.id ?? ROOT_KEY;
  const level = React.useMemo(
    () => (parentNode ? (index.childrenOf.get(parentNode.id) ?? []) : index.roots),
    [index, parentNode],
  );
  // Initial active: first card of the level.
  const [activeId, setActiveId] = React.useState<string | null>(() => {
    const kids = index.roots.length === 1 ? index.childrenOf.get(index.roots[0].id) : null;
    return kids && kids.length > 0 ? kids[0].id : (index.roots[0]?.id ?? null);
  });
  // The card whose detail is expanded inline (one at a time). A level change
  // always resets it — the expanded card belongs to the level being left.
  const [expandedId, setExpandedId] = React.useState<string | null>(null);
  React.useEffect(() => {
    setExpandedId(null);
  }, [levelKey]);
  // Active card remembered per level, so up/down returns to what you were
  // looking at.
  const activeByLevel = React.useRef<Map<string, string>>(new Map());
  const middleRef = React.useRef<HTMLDivElement>(null);
  // Ignore IntersectionObserver updates while a level-change scroll is in
  // flight, then let user scrolling drive the active card again.
  const scrollPending = React.useRef(true);

  // Keep the active id valid for this level; fall back to the remembered
  // card or the first one.
  React.useEffect(() => {
    if (level.length === 0) {
      if (activeId !== null) setActiveId(null);
      return;
    }
    if (activeId && level.some((n) => n.id === activeId)) {
      activeByLevel.current.set(levelKey, activeId);
      return;
    }
    const stored = activeByLevel.current.get(levelKey);
    const next = stored && level.some((n) => n.id === stored) ? stored : level[0].id;
    setActiveId(next);
  }, [level, levelKey, activeId]);

  // On a level change, center the remembered/initial active card.
  React.useEffect(() => {
    scrollPending.current = true;
  }, [levelKey]);
  React.useEffect(() => {
    if (!scrollPending.current || !activeId) return;
    const root = middleRef.current;
    if (!root) return;
    const el = root.querySelector<HTMLElement>(`[data-node-id="${activeId}"]`);
    if (!el) return;
    scrollPending.current = false;
    el.scrollIntoView({ block: "start" });
  }, [activeId, level, levelKey]);

  // Track which card sits at the top of the viewport while the user swipes
  // (the level is top-aligned, so the top card is the active one).
  const levelIdsKey = level.map((n) => n.id).join("|");
  React.useEffect(() => {
    const root = middleRef.current;
    if (!root) return;
    let raf = 0;
    const update = () => {
      if (scrollPending.current) return;
      const top = root.getBoundingClientRect().top;
      let bestId: string | null = null;
      let bestDist = Infinity;
      for (const el of Array.from(root.querySelectorAll<HTMLElement>("[data-node-id]"))) {
        const dist = Math.abs(el.getBoundingClientRect().top - top);
        if (dist < bestDist) {
          bestDist = dist;
          bestId = el.dataset.nodeId ?? null;
        }
      }
      if (bestId) setActiveId(bestId);
    };
    const onScroll = () => {
      cancelAnimationFrame(raf);
      raf = requestAnimationFrame(update);
    };
    root.addEventListener("scroll", onScroll, { passive: true });
    update();
    return () => {
      root.removeEventListener("scroll", onScroll);
      cancelAnimationFrame(raf);
    };
  }, [levelIdsKey]);

  const openNode = React.useCallback(
    (node: ResearchNodeRow) => {
      activeByLevel.current.set(levelKey, node.id);
      const kids = index.childrenOf.get(node.id) ?? [];
      const stored = activeByLevel.current.get(node.id);
      setActiveId(stored && kids.some((k) => k.id === stored) ? stored : (kids[0]?.id ?? null));
      setPath((cur) => (cur[cur.length - 1] === node.id ? cur : [...cur, node.id]));
    },
    [index, levelKey],
  );
  const enter = openNode;
  // A follow-up spawned under a card in this level: enter that card so the
  // new node becomes visible. (Spawning under the parent itself already
  // lands in this level and needs no move.)
  const lastSpawn = React.useRef<{ id: string } | null>(null);
  React.useEffect(() => {
    if (!spawnParent || spawnParent === lastSpawn.current) return;
    lastSpawn.current = spawnParent;
    const spawned = level.find((n) => n.id === spawnParent.id);
    if (spawned) openNode(spawned);
  }, [spawnParent, level, openNode]);

  const goUp = () => {
    if (path.length === 0) return;
    const cameFrom = path[path.length - 1];
    setPath((cur) => cur.slice(0, -1));
    setActiveId(cameFrom);
  };
  // Clicking a card toggles its inline detail; the card becomes the active
  // one (the bottom strip follows it) but stays at its current scroll
  // position — the card grows downward instead of jumping to the top.
  // Done nodes only — running/failed cards just become active.
  const toggleExpand = (node: ResearchNodeRow) => {
    setActiveId(node.id);
    if (node.status !== "done") return;
    setExpandedId((cur) => (cur === node.id ? null : node.id));
  };
  const active = level.find((n) => n.id === activeId) ?? null;
  const activeKids = active ? (index.childrenOf.get(active.id) ?? []) : [];

  return (
    <div className="flex h-full flex-col bg-muted/20">
      {/* Fixed level above: tap to go up one level. */}
      <div className="shrink-0 bg-background px-3 pt-2">
        <PrevStrip node={parentNode} onClick={goUp} />
        <div aria-hidden className="ml-4 h-4 w-px bg-muted-foreground/40" />
      </div>

      {/* Current level: sibling carousel, active card snapped to center. */}
      <div className="relative min-h-0 flex-1">
        <div
          ref={middleRef}
          data-outline-scroll
          className="relative z-10 h-full overflow-y-auto overscroll-contain snap-y snap-mandatory"
        >
          {level.length === 0 ? (
            <div className="flex h-full flex-col items-center justify-center gap-2 px-6 text-center">
              <p className="text-xs text-muted-foreground">
                {parentNode ? t("research.noChildren") : t("research.empty")}
              </p>
            </div>
          ) : (
            <div className="flex flex-col px-3">
              {level.map((n) => (
                <div key={n.id} data-node-id={n.id} className="snap-start py-1.5">
                  <OutlineRow
                    node={n}
                    active={activeId === n.id}
                    expanded={expandedId === n.id}
                    onToggle={toggleExpand}
                    onStop={onStop}
                    onRetry={onRetry}
                    checked={checkedIds.has(n.id)}
                    onToggleCheck={onToggleCheck}
                    childCount={index.childrenOf.get(n.id)?.length ?? 0}
                    onEnter={() => enter(n)}
                    spawning={spawning}
                    onSpawnNode={onSpawnNode}
                  />
                </div>
              ))}
              {/* Room below the last card so it can snap to the top. */}
              <div aria-hidden className="h-[70dvh] shrink-0" />
            </div>
          )}
        </div>
        {/* Spine: a continuous link behind the level, so the line runs
            through the centering gaps and between sibling cards instead of
            breaking at the fixed strips. Cards slide over it. */}
        {level.length > 0 && (
          <div
            aria-hidden
            className="pointer-events-none absolute inset-y-0 left-[28px] z-0 w-px bg-muted-foreground/40"
          />
        )}
      </div>

      {/* Fixed level below (children of the active card). */}
      <div className="shrink-0 bg-background px-3 pb-[max(0.5rem,env(safe-area-inset-bottom))]">
        <div aria-hidden className="ml-4 h-4 w-px bg-muted-foreground/40" />
        <NextStrip
          childCount={activeKids.length}
          firstChild={activeKids[0] ?? null}
          onClick={() => {
            if (active) enter(active);
          }}
        />
      </div>
    </div>
  );
}
