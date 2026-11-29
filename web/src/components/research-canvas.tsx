"use client";

// Research canvas (specs/research-canvas/SPEC.md): renders a research
// knowledge map as an answer-card tree — answer cards ARE the canvas (the
// question sits in a row above each card), and not-yet-expanded follow-up
// options render as pills in the child column (click spawns a child in
// place). Deliberately a light custom SVG+div tree (a research tree is tens
// of nodes): no vis-network/Pixi dependency, pointer-drag pan + cursor-
// anchored wheel zoom over a functional dot-grid backdrop. The detail
// drawer rides on ChatMarkdown so answers render exactly like chat bubbles.

import * as React from "react";
import { Button } from "@/components/ui/button";
import { Input } from "@/components/ui/input";
import {
  ChevronsRightIcon,
  Loader2,
  Minus,
  Plus,
  RotateCcwIcon,
  Send,
  X,
} from "lucide-react";
import { cn } from "@/lib/utils";
import { ChatMarkdown } from "@/components/chat-markdown";
import { useLocale, useT } from "@/lib/i18n";
import { formatListTime } from "@/lib/time";
import type { ResearchNodeRow } from "@/lib/api";

// Pinned by zhiduoshao-measured layout: cards grow left→right by depth,
// children top-align with the parent card's top edge (the question row
// lives outside the card, so card top is the alignment datum).
const CARD_W = 380;
const COL_GAP = 72;
const ROW_GAP = 16;
const Q_ROW_H = 28; // question row height above each card
const EDGE_DY = 27; // edge anchor: 27px below card top on both ends
const PILL_H = 44;  // unexpanded follow-up pill

type LayoutItem =
  | { kind: "card"; node: ResearchNodeRow; x: number; y: number; h: number }
  | { kind: "pill"; parentId: string; question: string; x: number; y: number };

// estHeight estimates a card's laid-out height from its content — the pure
// layout pass needs a number before render. Rough char-based line estimate
// (≈34 chars/line at 14px in a 380-16*2px column), clamped 140–600. The
// rendered card is fixed to this height, so the answer area scrolls inside
// instead of ever overlapping the next row.
function estHeight(node: ResearchNodeRow): number {
  if (node.status === "running") return 56;
  if (node.status === "failed") {
    return 32 + Math.min(4, Math.max(1, Math.ceil(node.error.length / 34))) * 20;
  }
  const lines = Math.max(2, Math.ceil(node.answer_md.length / 34));
  return Math.min(600, Math.max(140, 32 + lines * 21 + 36));
}

// layoutTree places cards by depth (x = column) top-aligned to their
// parent's card top, with a per-column cursor preventing overlap. Pills are
// layout items too: for every done node, each options_json text that has no
// matching child yet becomes a pill in the next column, after that parent's
// real children. Orphans/cycles fall back to a trailing column (same as the
// old BFS fallback). Deterministic, pure, good enough at tens of nodes.
export function layoutTree(nodes: ResearchNodeRow[]): LayoutItem[] {
  const byId = new Map(nodes.map((n) => [n.id, n]));
  const childrenOf = new Map<string, ResearchNodeRow[]>();
  const roots: ResearchNodeRow[] = [];
  for (const n of nodes) {
    if (n.parent_id && byId.has(n.parent_id)) {
      const list = childrenOf.get(n.parent_id);
      if (list) list.push(n);
      else childrenOf.set(n.parent_id, [n]);
    } else {
      roots.push(n);
    }
  }
  // Depth via BFS from the roots.
  const depth = new Map<string, number>();
  const bfsOrder: ResearchNodeRow[] = [];
  const queue = [...roots];
  for (const r of roots) depth.set(r.id, 0);
  let head = 0;
  while (head < queue.length) {
    const n = queue[head++];
    bfsOrder.push(n);
    for (const c of childrenOf.get(n.id) ?? []) {
      if (!depth.has(c.id)) {
        depth.set(c.id, (depth.get(n.id) ?? 0) + 1);
        queue.push(c);
      }
    }
  }
  // Cycle safety: anything unreached becomes its own head in a trailing column.
  const fallbackD =
    bfsOrder.reduce((m, n) => Math.max(m, depth.get(n.id) ?? 0), 0) + 1;
  for (const n of nodes) {
    if (!depth.has(n.id)) {
      depth.set(n.id, fallbackD);
      bfsOrder.push(n);
    }
  }

  const colCursor: number[] = [];
  const topOf = new Map<string, number>();
  const placed = new Set<string>();
  const out: LayoutItem[] = [];
  const colX = (d: number) => d * (CARD_W + COL_GAP);

  const placeCard = (n: ResearchNodeRow, parentTop: number) => {
    if (placed.has(n.id)) return;
    placed.add(n.id);
    const d = depth.get(n.id) ?? fallbackD;
    const h = estHeight(n);
    // Top-align with the parent card; the column cursor only pushes down.
    const y = Math.max(colCursor[d] ?? 0, parentTop);
    colCursor[d] = y + h + ROW_GAP;
    topOf.set(n.id, y);
    out.push({ kind: "card", node: n, x: colX(d), y, h });
  };

  for (const n of bfsOrder) {
    if (!placed.has(n.id)) placeCard(n, 0); // root / fallback column head
    const d = depth.get(n.id) ?? fallbackD;
    const myTop = topOf.get(n.id) ?? 0;
    const kids = childrenOf.get(n.id) ?? [];
    for (const c of kids) placeCard(c, myTop);
    // Pills: unexpanded follow-ups (options with no matching child yet),
    // stacked in the next column after this parent's real children.
    if (n.status === "done") {
      const childQuestions = new Set(kids.map((c) => c.question));
      for (const o of parseOptions(n)) {
        if (!o || childQuestions.has(o)) continue;
        const y = Math.max(colCursor[d + 1] ?? 0, myTop);
        colCursor[d + 1] = y + PILL_H + ROW_GAP;
        out.push({ kind: "pill", parentId: n.id, question: o, x: colX(d + 1), y });
      }
    }
  }
  return out;
}

interface SourceInfo {
  url: string;
  domain: string;
  tier: number;
  independent: boolean;
}

function parseSources(node: ResearchNodeRow): SourceInfo[] {
  if (!node.sources_json) return [];
  try {
    return JSON.parse(node.sources_json) as SourceInfo[];
  } catch {
    return [];
  }
}

function parseOptions(node: ResearchNodeRow): string[] {
  if (!node.options_json) return [];
  try {
    const v = JSON.parse(node.options_json);
    return Array.isArray(v) ? (v as string[]) : [];
  } catch {
    return [];
  }
}

// statusDot colors: running=pulsing accent, done=neutral, failed=destructive.
function statusDotClass(status: string): string {
  switch (status) {
    case "running":
      return "bg-surge-cyan animate-pulse";
    case "failed":
      return "bg-destructive";
    default:
      return "bg-muted-foreground/40";
  }
}

// Source tier dot: 1=official/independent (emerald), 2=secondary (amber),
// else neutral. Shared by the card meta row and the drawer source badges.
function tierDotClass(tier: number): string {
  return tier === 1 ? "bg-emerald-500" : tier === 2 ? "bg-amber-500" : "bg-muted-foreground/40";
}

export function ResearchCanvas({
  nodes,
  selectedId,
  onSelect,
  onSpawnPill,
  spawning,
}: {
  nodes: ResearchNodeRow[];
  selectedId: string | null;
  onSelect: (n: ResearchNodeRow) => void;
  onSpawnPill: (parentId: string, question: string) => void;
  spawning: boolean;
}) {
  const t = useT();
  const { locale } = useLocale();
  const items = React.useMemo(() => layoutTree(nodes), [nodes]);
  const [offset, setOffset] = React.useState({ x: 24, y: 56 });
  const [scale, setScale] = React.useState(1);
  const dragRef = React.useRef<{ px: number; py: number; ox: number; oy: number } | null>(null);
  const containerRef = React.useRef<HTMLDivElement>(null);

  const bounds = React.useMemo(() => {
    let w = 0;
    let h = 0;
    for (const p of items) {
      w = Math.max(w, p.x + CARD_W);
      h = Math.max(h, p.kind === "pill" ? p.y + PILL_H : p.y + p.h);
    }
    return { w, h };
  }, [items]);

  // Current-path highlighting: the selected node's ancestor chain stays at
  // full opacity (plus all pills, which are always invitations); everything
  // else dims to 60%. null selection = everything full.
  const activeIds = React.useMemo(() => {
    if (!selectedId) return null;
    const byId = new Map(nodes.map((n) => [n.id, n]));
    const set = new Set<string>();
    let cur = byId.get(selectedId);
    while (cur) {
      set.add(cur.id);
      cur = cur.parent_id ? byId.get(cur.parent_id) : undefined;
    }
    return set;
  }, [nodes, selectedId]);

  const cardPosById = React.useMemo(() => {
    const m = new Map<string, { x: number; y: number }>();
    for (const p of items) if (p.kind === "card") m.set(p.node.id, { x: p.x, y: p.y });
    return m;
  }, [items]);

  const onPointerDown = (e: React.PointerEvent) => {
    (e.target as HTMLElement).setPointerCapture?.(e.pointerId);
    dragRef.current = { px: e.clientX, py: e.clientY, ox: offset.x, oy: offset.y };
  };
  const onPointerMove = (e: React.PointerEvent) => {
    const d = dragRef.current;
    if (!d) return;
    setOffset({ x: d.ox + (e.clientX - d.px), y: d.oy + (e.clientY - d.py) });
  };
  const onPointerUp = () => {
    dragRef.current = null;
  };
  // Cursor-anchored zoom: offset' = cursor - (cursor - offset) * (s'/s).
  const onWheel = (e: React.WheelEvent) => {
    e.preventDefault();
    const rect = containerRef.current?.getBoundingClientRect();
    if (!rect) return;
    const s2 = Math.min(1.6, Math.max(0.4, scale * (e.deltaY < 0 ? 1.12 : 1 / 1.12)));
    const cx = e.clientX - rect.left;
    const cy = e.clientY - rect.top;
    setOffset({
      x: cx - ((cx - offset.x) * s2) / scale,
      y: cy - ((cy - offset.y) * s2) / scale,
    });
    setScale(s2);
  };

  return (
    <div
      ref={containerRef}
      className="relative h-full w-full overflow-hidden select-none touch-none cursor-grab active:cursor-grabbing"
      style={{
        // Functional dot grid (spatial reference while panning, not
        // decoration): 22px content-space spacing glued to the transform —
        // spacing scales with zoom, position tracks the pan offset.
        backgroundImage:
          "radial-gradient(circle, color-mix(in oklab, var(--muted-foreground) 15%, transparent) 1px, transparent 1px)",
        backgroundSize: `${22 * scale}px ${22 * scale}px`,
        backgroundPosition: `${offset.x}px ${offset.y}px`,
      }}
      onPointerDown={onPointerDown}
      onPointerMove={onPointerMove}
      onPointerUp={onPointerUp}
      onWheel={onWheel}
    >
      <div
        className="absolute origin-top-left"
        style={{
          transform: `translate(${offset.x}px, ${offset.y}px) scale(${scale})`,
          width: bounds.w,
          height: bounds.h,
        }}
      >
        <svg className="absolute inset-0 pointer-events-none" width={bounds.w} height={bounds.h}>
          {items.map((p, i) => {
            const parentId = p.kind === "card" ? p.node.parent_id : p.parentId;
            const parent = parentId ? cardPosById.get(parentId) : undefined;
            if (!parent) return null;
            const x1 = parent.x + CARD_W;
            const y1 = parent.y + EDGE_DY;
            const x2 = p.x;
            const y2 = p.kind === "pill" ? p.y + PILL_H / 2 : p.y + EDGE_DY;
            const off = Math.max(28, (x2 - x1) / 2);
            const dimmed = activeIds != null && p.kind === "card" && !activeIds.has(p.node.id);
            return (
              <path
                key={p.kind === "card" ? p.node.id : `pill-${p.parentId}-${i}`}
                d={`M ${x1} ${y1} C ${x1 + off} ${y1}, ${x2 - off} ${y2}, ${x2} ${y2}`}
                fill="none"
                stroke="currentColor"
                className={cn(dimmed ? "text-muted-foreground/15" : "text-muted-foreground/30")}
                strokeWidth={1.5}
              />
            );
          })}
        </svg>
        {items.map((p, i) => {
          if (p.kind === "pill") {
            return (
              <button
                key={`pill-${p.parentId}-${i}`}
                type="button"
                disabled={spawning}
                onPointerDown={(e) => e.stopPropagation()}
                onClick={() => onSpawnPill(p.parentId, p.question)}
                className="absolute flex items-center gap-2 rounded-lg border bg-card/70 px-3 text-left shadow-xs transition-colors cursor-pointer hover:border-surge-cyan/60 disabled:cursor-default disabled:opacity-60"
                style={{ left: p.x, top: p.y, width: CARD_W, height: PILL_H }}
              >
                <span className="min-w-0 flex-1 truncate text-[13px] text-muted-foreground">
                  {p.question}
                </span>
                <ChevronsRightIcon className="h-3.5 w-3.5 shrink-0 text-muted-foreground/60" />
              </button>
            );
          }
          const n = p.node;
          const sources = parseSources(n);
          const domains = new Set(sources.map((s) => s.domain)).size;
          const bestTier = sources.length > 0 ? Math.min(...sources.map((s) => s.tier)) : 0;
          const dimmed = activeIds != null && !activeIds.has(n.id);
          return (
            <div
              key={n.id}
              className={cn("absolute", dimmed && "opacity-60")}
              style={{ left: p.x, top: p.y - Q_ROW_H, width: CARD_W }}
            >
              {/* Question row above the card — the card top is the layout datum */}
              <div className="flex h-7 items-center gap-2">
                <span className="min-w-0 flex-1 truncate text-[13px] text-muted-foreground">
                  {n.question}
                </span>
                <span className="shrink-0 text-2xs text-muted-foreground/60">
                  {formatListTime(n.updated_at, locale)}
                </span>
              </div>
              <div
                className={cn(
                  "flex flex-col rounded-lg border bg-card p-4 shadow-xs transition-[box-shadow,border-color] hover:shadow-sm",
                  selectedId === n.id && "border-surge-cyan ring-1 ring-surge-cyan/40",
                  n.status === "failed" && "border-destructive/40",
                )}
                style={{ height: p.h }}
                onPointerDown={(e) => e.stopPropagation()}
              >
                {n.status === "running" && (
                  <div className="flex items-center gap-2 text-sm text-muted-foreground">
                    <Loader2 className="h-4 w-4 animate-spin" /> {t("research.nodeRunning")}
                  </div>
                )}
                {n.status === "failed" && (
                  <div className="text-sm text-destructive line-clamp-4 break-words">{n.error}</div>
                )}
                {n.status === "done" && (
                  <>
                    <div className="min-h-0 flex-1 overflow-y-auto text-sm">
                      <ChatMarkdown text={n.answer_md} />
                    </div>
                    <div className="mt-3 flex shrink-0 items-center gap-1.5">
                      <span className={cn("h-1.5 w-1.5 shrink-0 rounded-full", tierDotClass(bestTier))} />
                      <span className="min-w-0 truncate text-2xs text-muted-foreground">
                        {t("research.sourcesCount", { n: sources.length })} · {domains} 域
                      </span>
                      <Button
                        variant="ghost"
                        size="sm"
                        className="ml-auto h-6 shrink-0 px-2 text-2xs text-muted-foreground hover:text-foreground"
                        onClick={() => onSelect(n)}
                      >
                        {t("research.detail")}
                      </Button>
                    </div>
                  </>
                )}
              </div>
            </div>
          );
        })}
      </div>
      <div className="absolute bottom-3 right-3 flex items-center gap-1">
        <Button
          variant="outline"
          size="icon"
          className="h-7 w-7 bg-card"
          onClick={() => setScale((s) => Math.max(0.4, s / 1.2))}
        >
          <Minus className="h-3.5 w-3.5" />
        </Button>
        <span className="w-10 text-center text-xs tabular-nums text-muted-foreground" aria-live="polite">
          {Math.round(scale * 100)}%
        </span>
        <Button
          variant="outline"
          size="icon"
          className="h-7 w-7 bg-card"
          onClick={() => setScale((s) => Math.min(1.6, s * 1.2))}
        >
          <Plus className="h-3.5 w-3.5" />
        </Button>
        <Button
          variant="outline"
          size="icon"
          className="h-7 w-7 bg-card"
          onClick={() => {
            setScale(1);
            setOffset({ x: 24, y: 56 });
          }}
        >
          <RotateCcwIcon className="h-3.5 w-3.5" />
        </Button>
      </div>
    </div>
  );
}

// ResearchNodeDrawer is the right-side detail panel: the full answer,
// source-gate badges, and follow-up actions (tap a suggested question or
// type one) that spawn a child node.
export function ResearchNodeDrawer({
  node,
  onClose,
  onSpawn,
  spawning,
}: {
  node: ResearchNodeRow | null;
  onClose: () => void;
  onSpawn: (question: string) => void;
  spawning: boolean;
}) {
  const t = useT();
  const [followUp, setFollowUp] = React.useState("");
  React.useEffect(() => {
    setFollowUp("");
  }, [node?.id]);
  if (!node) return null;
  const sources = parseSources(node);
  const options = node.status === "done" ? parseOptions(node) : [];
  const submit = (q: string) => {
    const v = q.trim();
    if (!v || spawning) return;
    onSpawn(v);
    setFollowUp("");
  };
  return (
    <div className="absolute inset-y-0 right-0 z-20 w-full sm:w-[420px] border-l bg-card shadow-lg flex flex-col">
      <div className="flex items-start justify-between gap-2 border-b p-3">
        <div className="flex items-start gap-2 min-w-0">
          <span className={cn("h-2 w-2 rounded-full shrink-0 mt-1.5", statusDotClass(node.status))} />
          <h3 className="text-sm font-medium leading-snug break-words">{node.question}</h3>
        </div>
        <Button variant="ghost" size="icon" className="h-7 w-7 shrink-0" onClick={onClose}>
          <X className="h-4 w-4" />
        </Button>
      </div>
      <div className="flex-1 overflow-y-auto p-3 space-y-4">
        {node.status === "running" && (
          <div className="flex items-center gap-2 text-sm text-muted-foreground">
            <Loader2 className="h-4 w-4 animate-spin" /> {t("research.nodeRunning")}
          </div>
        )}
        {node.status === "failed" && (
          <div className="text-sm text-destructive whitespace-pre-wrap break-words">{node.error}</div>
        )}
        {node.status === "done" && (
          <>
            {sources.length > 0 && (
              <div className="space-y-1.5">
                <div className="text-xs text-muted-foreground">
                  {t("research.sourcesCount", { n: sources.length })}
                </div>
                <div className="flex flex-wrap gap-1.5">
                  {sources.map((s, i) => (
                    <a
                      key={i}
                      href={s.url}
                      target="_blank"
                      rel="noopener noreferrer"
                      className="inline-flex items-center gap-1 rounded-md border px-1.5 py-0.5 text-[11px] hover:border-surge-cyan/50"
                    >
                      <span className={cn("h-1.5 w-1.5 rounded-full", tierDotClass(s.tier))} />
                      {s.domain}
                    </a>
                  ))}
                </div>
              </div>
            )}
            <div className="text-sm">
              <ChatMarkdown text={node.answer_md} />
            </div>
          </>
        )}
      </div>
      {node.status === "done" && (
        <div className="border-t p-3 space-y-2">
          {options.length > 0 && (
            <div className="flex flex-wrap gap-1.5">
              {options.map((o, i) => (
                <Button
                  key={i}
                  variant="outline"
                  size="sm"
                  className="h-7 text-xs"
                  disabled={spawning}
                  onClick={() => submit(o)}
                >
                  {o}
                </Button>
              ))}
            </div>
          )}
          <form
            className="flex gap-2"
            onSubmit={(e) => {
              e.preventDefault();
              submit(followUp);
            }}
          >
            <Input
              value={followUp}
              onChange={(e) => setFollowUp(e.target.value)}
              placeholder={t("research.followUpPlaceholder")}
              className="h-8 text-sm"
            />
            <Button type="submit" size="icon" className="h-8 w-8 shrink-0" disabled={spawning || !followUp.trim()}>
              <Send className="h-3.5 w-3.5" />
            </Button>
          </form>
        </div>
      )}
    </div>
  );
}
