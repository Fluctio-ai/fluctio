"use client";

// Research canvas (specs/research-canvas/SPEC.md): renders a research
// knowledge map as an answer-card tree — answer cards ARE the canvas (the
// question sits in a row above each card), and not-yet-expanded follow-up
// options render as pills in the child column (click spawns a child in
// place). Deliberately a light custom SVG+div tree (a research tree is tens
// of nodes): no vis-network/Pixi dependency, pointer-drag pan + cursor-
// anchored wheel zoom over a plain muted backdrop. The wheel scrolls a
// scrollable answer area natively before zooming the canvas. Cards drag by
// their question-row handle — the whole subtree moves (edges follow) via a
// per-node offset map on top of the layout. The detail drawer rides on
// ChatMarkdown so answers render exactly like chat bubbles.

import * as React from "react";
import { Button } from "@/components/ui/button";
import { Input } from "@/components/ui/input";
import {
  Check,
  ChevronsRightIcon,
  GripVertical,
  Loader2,
  Minus,
  Plus,
  RotateCcwIcon,
  Send,
  X,
} from "lucide-react";
import { cn } from "@/lib/utils";
import { ChatMarkdown } from "@/components/chat-markdown";
import { usePaneResize } from "@/components/pane-divider";
import { useLocale, useT } from "@/lib/i18n";
import { formatListTime } from "@/lib/time";
import type { ResearchNodeRow } from "@/lib/api";

// Pinned by zhiduoshao-measured layout: cards grow left→right by depth,
// children top-align with the parent card's top edge (the question row
// lives outside the card, so card top is the alignment datum).
const CARD_W = 380;
const CARD_W_MIN = 220; // narrow-viewport clamp (phone canvas view)
const COL_GAP = 72;
const ROW_GAP = 16;
const Q_ROW_H = 28; // question row height above each card
const EDGE_DY = 27; // edge anchor: 27px below card top on both ends
const PILL_H = 44;  // unexpanded follow-up pill

type LayoutItem =
  | { kind: "card"; node: ResearchNodeRow; x: number; y: number; h: number }
  | { kind: "pill"; parentId: string; question: string; x: number; y: number }
  | { kind: "input"; parentId: string; x: number; y: number };

// pillKey is the offsets-map id for a follow-up pill (stable across
// renders; parentId alone is unique per pill column).
const pillKey = (parentId: string, question: string) => `pill:${parentId}:${question}`;

// estHeight estimates a card's laid-out height from its content — the pure
// layout pass needs a number before render. Rough char-based line estimate
// (≈34 chars/line at 14px in a 380-16*2px column, fewer on narrow cards),
// clamped 140–600. The rendered card is fixed to this height, so the answer
// area scrolls inside instead of ever overlapping the next row.
function estHeight(node: ResearchNodeRow, cardW: number): number {
  if (node.status === "running") return 56;
  const charsPerLine = Math.max(16, Math.floor((cardW - 32) / 10));
  if (node.status === "failed") {
    return 32 + Math.min(4, Math.max(1, Math.ceil(node.error.length / charsPerLine))) * 20;
  }
  const lines = Math.max(2, Math.ceil(node.answer_md.length / charsPerLine));
  return Math.min(600, Math.max(140, 32 + lines * 21 + 36));
}

// layoutTree places cards by depth (x = column) top-aligned to their
// parent's card top, with a per-column cursor preventing overlap. Pills are
// layout items too: for every done node, each options_json text that has no
// matching child yet becomes a pill in the next column, after that parent's
// real children. Orphans/cycles fall back to a trailing column (same as the
// old BFS fallback). Deterministic, pure, good enough at tens of nodes.
// buildResearchIndex groups nodes by parent_id — the shared graph
// normalization for the canvas layout and the outline. Orphans (missing
// parent) become roots; order is preserved.
export interface ResearchIndex {
  roots: ResearchNodeRow[];
  byId: Map<string, ResearchNodeRow>;
  childrenOf: Map<string, ResearchNodeRow[]>;
}

export function buildResearchIndex(nodes: ResearchNodeRow[]): ResearchIndex {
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
  return { roots, byId, childrenOf };
}

export function layoutTree(nodes: ResearchNodeRow[], cardW: number = CARD_W): LayoutItem[] {
  const { roots, childrenOf } = buildResearchIndex(nodes);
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
  const colX = (d: number) => d * (cardW + COL_GAP);

  const placeCard = (n: ResearchNodeRow, parentTop: number) => {
    if (placed.has(n.id)) return;
    placed.add(n.id);
    const d = depth.get(n.id) ?? fallbackD;
    const h = estHeight(n, cardW);
    // Top-align with the parent card; the column cursor only pushes down.
    const y = Math.max(colCursor[d] ?? 0, parentTop);
    // The question row renders ABOVE the card rect (y-Q_ROW_H..y) — the
    // cursor must reserve it, or the next card's question row intrudes
    // Q_ROW_H-ROW_GAP (12px) into this card's bottom edge on every reflow
    // (visible as overlapping text whenever a card grows).
    colCursor[d] = y + Q_ROW_H + h + ROW_GAP;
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
    // stacked in the next column after this parent's real children — then
    // a permanent custom-question input slot (zhiduoshao's ask-slot: the
    // placeholder never shifts layout when it appears/disappears).
    if (n.status === "done") {
      const childQuestions = new Set(kids.map((c) => c.question));
      for (const o of parseOptions(n)) {
        if (!o || childQuestions.has(o)) continue;
        const y = Math.max(colCursor[d + 1] ?? 0, myTop);
        // Uniform Q_ROW_H reservation: the item AFTER a pill may be a card
        // whose question row hangs above its rect.
        colCursor[d + 1] = y + Q_ROW_H + PILL_H + ROW_GAP;
        out.push({ kind: "pill", parentId: n.id, question: o, x: colX(d + 1), y });
      }
      const iy = Math.max(colCursor[d + 1] ?? 0, myTop);
      colCursor[d + 1] = iy + Q_ROW_H + PILL_H + ROW_GAP;
      out.push({ kind: "input", parentId: n.id, x: colX(d + 1), y: iy });
    }
  }
  return out;
}

export interface SourceInfo {
  url: string;
  domain: string;
  tier: number;
  independent: boolean;
}

export function parseSources(node: ResearchNodeRow): SourceInfo[] {
  if (!node.sources_json) return [];
  try {
    const v = JSON.parse(node.sources_json);
    return Array.isArray(v) ? (v as SourceInfo[]) : [];
  } catch {
    return [];
  }
}

export function parseOptions(node: ResearchNodeRow): string[] {
  if (!node.options_json) return [];
  try {
    const v = JSON.parse(node.options_json);
    return Array.isArray(v) ? (v as string[]) : [];
  } catch {
    return [];
  }
}

// sourceStats is the shared derivation behind the card source counter and
// its tier dot (canvas card + outline row).
export function sourceStats(node: ResearchNodeRow): {
  sources: SourceInfo[];
  domains: number;
  bestTier: number;
} {
  const sources = parseSources(node);
  return {
    sources,
    domains: new Set(sources.map((s) => s.domain)).size,
    bestTier: sources.length > 0 ? Math.min(...sources.map((s) => s.tier)) : 0,
  };
}

// formatResearchCitations collapses citations to PLAIN "[n]" text: the
// upgraded [n](url) links never survived the markdown pipeline as
// clickable (Streamdown harden strips them), and the product decision is
// eyeball-only matching against the numbered source badges at the top of
// the drawer — no links, no click linkage. Linked variants fold back to
// the bare marker; bare markers pass through untouched.
export function formatResearchCitations(md: string): string {
  return md.replace(/\[(\d+)\]\([^)]*\)/g, "[$1]");
}

// statusDot colors: running=pulsing accent, done=neutral, failed=destructive.
export function statusDotClass(status: string): string {
  switch (status) {
    case "running":
      return "bg-surge-cyan animate-pulse";
    case "failed":
      return "bg-destructive";
    default:
      return "bg-muted-foreground/40";
  }
}

// Source tier dot: 1=official/independent (success), 2=secondary (warning),
// else neutral. Semantic tokens keep the meaning mapped to the system's
// signal palette and AA-legible in both themes.
export function tierDotClass(tier: number): string {
  return tier === 1 ? "bg-success" : tier === 2 ? "bg-warning" : "bg-muted-foreground/40";
}

// ResearchComposeCheck — the compose-selection checkbox shared by the canvas
// card and the outline row. The visible box stays 16px; the after:-inset-2
// pseudo gives it a 32px tap target without growing the row.
export function ResearchComposeCheck({
  checked,
  onToggle,
  label,
}: {
  checked: boolean;
  onToggle: () => void;
  label: string;
}) {
  return (
    <button
      type="button"
      role="checkbox"
      aria-checked={checked}
      aria-label={label}
      onPointerDown={(e) => e.stopPropagation()}
      onClick={(e) => {
        e.stopPropagation();
        onToggle();
      }}
      className={cn(
        "relative mr-0.5 flex h-4 w-4 shrink-0 items-center justify-center rounded border transition-colors outline-none cursor-pointer after:absolute after:-inset-2 focus-visible:border-ring focus-visible:ring-3 focus-visible:ring-ring/50",
        checked
          ? "border-surge-cyan bg-surge-cyan text-primary-foreground shadow-xs"
          : "border-muted-foreground/50 bg-background/60 hover:border-surge-cyan hover:bg-surge-cyan/10",
      )}
    >
      <Check className="size-3" />
    </button>
  );
}

// ResearchSources — the numbered source-gate badges shared by the drawer and
// the outline's inline detail. Numbers line up with the [n] markers in the
// answer (both follow sources order); eyeball matching only, no links.
export function ResearchSources({ node }: { node: ResearchNodeRow }) {
  const t = useT();
  const sources = parseSources(node);
  if (sources.length === 0) return null;
  return (
    <div className="space-y-1.5">
      <div className="text-xs text-muted-foreground">{t("research.sourcesCount", { n: sources.length })}</div>
      <div className="flex flex-wrap gap-1.5">
        {sources.map((s, i) => (
          <span
            key={i}
            className="inline-flex items-center gap-1 rounded-md border px-1.5 py-0.5 text-[11px]"
          >
            <span className={cn("h-1.5 w-1.5 rounded-full", tierDotClass(s.tier))} />
            <span className="font-medium tabular-nums">{i + 1}.</span>
            {s.domain}
          </span>
        ))}
      </div>
    </div>
  );
}

// ResearchFollowUp — the model's suggested follow-up chips + the custom
// question form, shared by the drawer footer and the outline's inline detail.
export function ResearchFollowUp({
  node,
  onSpawn,
  spawning,
}: {
  node: ResearchNodeRow;
  onSpawn: (question: string) => void;
  spawning: boolean;
}) {
  const t = useT();
  const [followUp, setFollowUp] = React.useState("");
  const options = parseOptions(node);
  const submit = (q: string) => {
    const v = q.trim();
    if (!v || spawning) return;
    onSpawn(v);
    setFollowUp("");
  };
  return (
    <div className="space-y-2">
      {options.length > 0 && (
        <div className="flex flex-wrap gap-1.5">
          {options.map((o, i) => (
            <Button
              key={i}
              variant="outline"
              size="sm"
              className="h-7 text-xs pointer-coarse:h-9"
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
        <Button
          type="submit"
          size="icon"
          className="h-8 w-8 shrink-0"
          aria-label={t("chat.sendMessage")}
          disabled={spawning || !followUp.trim()}
        >
          <Send className="h-3.5 w-3.5" />
        </Button>
      </form>
    </div>
  );
}

export function ResearchCanvas({
  nodes,
  selectedId,
  onSelect,
  onDeselect,
  onSpawnPill,
  onStop,
  onRetry,
  spawning,
  checkedIds,
  onToggleCheck,
}: {
  nodes: ResearchNodeRow[];
  selectedId: string | null;
  onSelect: (n: ResearchNodeRow) => void;
  onDeselect: () => void;
  onSpawnPill: (parentId: string, question: string) => void;
  onStop: (nodeId: string) => void;
  onRetry: (nodeId: string) => void;
  spawning: boolean;
  // Compose selection: which done nodes are checked for the organize-
  // and-save turn (state lives in the host — the button is in the top bar).
  checkedIds: Set<string>;
  onToggleCheck: (id: string) => void;
}) {
  const t = useT();
  const { locale } = useLocale();
  // The card column shrinks to fit narrow (phone) canvases; 380 stays the
  // desktop width, and the layout re-runs when the container resizes.
  const [cardW, setCardW] = React.useState(CARD_W);
  const items = React.useMemo(() => layoutTree(nodes, cardW), [nodes, cardW]);
  const [offset, setOffset] = React.useState({ x: 24, y: 56 });
  const [scale, setScale] = React.useState(1);
  // User-dragged position offsets on top of the layout, per node id —
  // dragging moves ONLY the grabbed node (knowledge-graph semantics);
  // edges stretch, children stay put.
  const [nodeOffsets, setNodeOffsets] = React.useState<Map<string, { dx: number; dy: number }>>(new Map());
  // Per-parent draft text for the custom follow-up input slots.
  const [drafts, setDrafts] = React.useState<Record<string, string>>({});
  const [draggingId, setDraggingId] = React.useState<string | null>(null);
  const dragRef = React.useRef<{ px: number; py: number; ox: number; oy: number; moved: boolean } | null>(null);
  const itemDragRef = React.useRef<{
    id: string;
    px: number;
    py: number;
    base: Map<string, { dx: number; dy: number }>;
    moved: boolean;
  } | null>(null);
  const containerRef = React.useRef<HTMLDivElement>(null);
  // Two-finger pinch: every down pointer is tracked in the capture phase so
  // a second finger landing on a card still joins the gesture. pinchRef
  // stores the pinch-start anchor in canvas space; suppressTapRef keeps the
  // click that follows a pinch from selecting/deselecting anything.
  const pointersRef = React.useRef<Map<number, { x: number; y: number }>>(new Map());
  const pinchRef = React.useRef<{
    d0: number;
    s0: number;
    px: number;
    py: number;
    left: number;
    top: number;
  } | null>(null);
  const suppressTapRef = React.useRef(false);
  // Mirror pan/zoom state for the native pinch listeners so they can bind
  // once instead of being rebound on every pointermove.
  const scaleRef = React.useRef(scale);
  const offsetRef = React.useRef(offset);
  React.useEffect(() => {
    scaleRef.current = scale;
    offsetRef.current = offset;
  }, [scale, offset]);

  React.useEffect(() => {
    const el = containerRef.current;
    if (!el) return;
    const measure = () => setCardW(Math.max(CARD_W_MIN, Math.min(CARD_W, el.clientWidth - 32)));
    measure();
    const ro = new ResizeObserver(measure);
    ro.observe(el);
    return () => ro.disconnect();
  }, []);

  const bounds = React.useMemo(() => {
    let w = 0;
    let h = 0;
    for (const p of items) {
      w = Math.max(w, p.x + cardW);
      h = Math.max(h, p.kind === "card" ? p.y + p.h : p.y + PILL_H);
    }
    return { w, h };
  }, [items, cardW]);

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
    // A pinch already owns the gesture (and a second finger must not start
    // a pan on top of it).
    if (pinchRef.current) return;
    (e.target as HTMLElement).setPointerCapture?.(e.pointerId);
    dragRef.current = { px: e.clientX, py: e.clientY, ox: offset.x, oy: offset.y, moved: false };
  };
  // Item drag (cards and pills alike): within the 4px threshold it stays
  // a click (card → toggle select, blank → deselect), past it ONLY the
  // grabbed item follows the pointer — knowledge-graph semantics, edges
  // just stretch. Pills never spawn from their body; only the arrow does.
  const startItemDrag = (e: React.PointerEvent, id: string) => {
    e.stopPropagation(); // keep the canvas pan off the item
    (e.target as HTMLElement).setPointerCapture?.(e.pointerId);
    itemDragRef.current = {
      id,
      px: e.clientX,
      py: e.clientY,
      base: nodeOffsets,
      moved: false,
    };
  };
  const onPointerMove = (e: React.PointerEvent) => {
    const tracked = pointersRef.current.get(e.pointerId);
    if (tracked) {
      tracked.x = e.clientX;
      tracked.y = e.clientY;
    }
    const pinch = pinchRef.current;
    if (pinch) {
      const pts = [...pointersRef.current.values()];
      if (pts.length >= 2 && pinch.d0 > 0) {
        const d = Math.hypot(pts[0].x - pts[1].x, pts[0].y - pts[1].y);
        const cx = (pts[0].x + pts[1].x) / 2;
        const cy = (pts[0].y + pts[1].y) / 2;
        const s2 = Math.min(1.6, Math.max(0.4, (pinch.s0 * d) / pinch.d0));
        setOffset({ x: cx - pinch.left - pinch.px * s2, y: cy - pinch.top - pinch.py * s2 });
        setScale(s2);
      }
      return;
    }
    const cd = itemDragRef.current;
    if (cd) {
      const dx = e.clientX - cd.px;
      const dy = e.clientY - cd.py;
      if (!cd.moved) {
        if (Math.abs(dx) < 4 && Math.abs(dy) < 4) return;
        cd.moved = true;
        setDraggingId(cd.id);
      }
      const next = new Map(cd.base);
      const prev = next.get(cd.id) ?? { dx: 0, dy: 0 };
      next.set(cd.id, { dx: prev.dx + dx, dy: prev.dy + dy });
      setNodeOffsets(next);
      return;
    }
    const d = dragRef.current;
    if (!d) return;
    if (!d.moved) {
      const dx = e.clientX - d.px;
      const dy = e.clientY - d.py;
      if (Math.abs(dx) >= 4 || Math.abs(dy) >= 4) d.moved = true;
    }
    setOffset({ x: d.ox + (e.clientX - d.px), y: d.oy + (e.clientY - d.py) });
  };
  const onPointerUp = () => {
    // The tail of a pinch (both fingers lifting) must not read as a click.
    if (suppressTapRef.current) {
      dragRef.current = null;
      itemDragRef.current = null;
      return;
    }
    const cd = itemDragRef.current;
    if (cd) {
      itemDragRef.current = null;
      setDraggingId(null);
      // Pill bodies never spawn on click — only the arrow does (a drag
      // mis-click must not fire an expensive LLM turn). A card click
      // toggles selection: clicking the selected card again (or blank
      // space) closes the drawer.
      if (!cd.moved && !cd.id.startsWith("pill:")) {
        if (selectedId === cd.id) {
          onDeselect();
          return;
        }
        const n = nodes.find((x) => x.id === cd.id);
        if (n) onSelect(n);
      }
      return;
    }
    // Blank-space click (a pan gesture that never moved): deselect.
    if (dragRef.current && !dragRef.current.moved) onDeselect();
    dragRef.current = null;
  };
  // Cursor-anchored zoom on a native non-passive wheel listener: React's
  // onWheel is passive so preventDefault is unreliable there. When the
  // cursor sits on a scrollable answer area (data-card-scroll), the wheel
  // scrolls it natively instead of zooming. Rebinds on pan/zoom changes.
  React.useEffect(() => {
    const el = containerRef.current;
    if (!el) return;
    const onWheel = (e: WheelEvent) => {
      const scroller = (e.target as HTMLElement).closest("[data-card-scroll]");
      if (scroller && scroller.scrollHeight > scroller.clientHeight) return;
      e.preventDefault();
      const rect = el.getBoundingClientRect();
      const s2 = Math.min(1.6, Math.max(0.4, scale * (e.deltaY < 0 ? 1.12 : 1 / 1.12)));
      const cx = e.clientX - rect.left;
      const cy = e.clientY - rect.top;
      setOffset({
        x: cx - ((cx - offset.x) * s2) / scale,
        y: cy - ((cy - offset.y) * s2) / scale,
      });
      setScale(s2);
    };
    el.addEventListener("wheel", onWheel, { passive: false });
    return () => el.removeEventListener("wheel", onWheel);
  }, [scale, offset]);

  // Pinch lifecycle in the capture phase: pointerdown on a card stops
  // propagation (item drag/select), so only a capture listener can see a
  // second finger land there. Bound once — the live scale/offset come from
  // refs — and the in-flight pinch keeps its start values in pinchRef.
  React.useEffect(() => {
    const el = containerRef.current;
    if (!el) return;
    const onDown = (e: PointerEvent) => {
      if (pointersRef.current.size === 0) suppressTapRef.current = false;
      pointersRef.current.set(e.pointerId, { x: e.clientX, y: e.clientY });
      if (pointersRef.current.size !== 2) return;
      const [a, b] = [...pointersRef.current.values()];
      const d0 = Math.hypot(a.x - b.x, a.y - b.y);
      const rect = el.getBoundingClientRect();
      const s0 = scaleRef.current;
      const o0 = offsetRef.current;
      const cx = (a.x + b.x) / 2 - rect.left;
      const cy = (a.y + b.y) / 2 - rect.top;
      pinchRef.current = {
        d0,
        s0,
        px: (cx - o0.x) / s0,
        py: (cy - o0.y) / s0,
        left: rect.left,
        top: rect.top,
      };
      dragRef.current = null;
      itemDragRef.current = null;
      setDraggingId(null);
    };
    const onUp = (e: PointerEvent) => {
      pointersRef.current.delete(e.pointerId);
      if (pinchRef.current && pointersRef.current.size < 2) {
        pinchRef.current = null;
        suppressTapRef.current = true;
      }
    };
    el.addEventListener("pointerdown", onDown, { capture: true });
    el.addEventListener("pointerup", onUp, { capture: true });
    el.addEventListener("pointercancel", onUp, { capture: true });
    return () => {
      el.removeEventListener("pointerdown", onDown, { capture: true });
      el.removeEventListener("pointerup", onUp, { capture: true });
      el.removeEventListener("pointercancel", onUp, { capture: true });
    };
  }, []);

  return (
    <div
      ref={containerRef}
      className="relative h-full w-full overflow-hidden select-none touch-none cursor-grab active:cursor-grabbing bg-muted/30"
      onPointerDown={onPointerDown}
      onPointerMove={onPointerMove}
      onPointerUp={onPointerUp}
    >
      <div
        className="absolute origin-top-left"
        style={{
          transform: `translate(${offset.x}px, ${offset.y}px) scale(${scale})`,
          width: bounds.w,
          height: bounds.h,
        }}
      >
        {/* overflow-visible: the SVG must not clip at its own box when a
            dragged node leaves the layout bounds — the only clip is the
            outer viewport, exactly like an infinite canvas. */}
        <svg
          className="pointer-events-none absolute inset-0 overflow-visible"
          width={bounds.w}
          height={bounds.h}
        >
          {items.map((p, i) => {
            const parentId = p.kind === "card" ? p.node.parent_id : p.parentId;
            const parent = parentId ? cardPosById.get(parentId) : undefined;
            if (!parent) return null;
            // Edges follow dragged nodes: each endpoint applies its node's
            // user offset (pills don't drag, so their end stays put).
            const parentOff = parentId ? nodeOffsets.get(parentId) : undefined;
            const childOff =
              p.kind === "card"
                ? nodeOffsets.get(p.node.id)
                : p.kind === "pill"
                  ? nodeOffsets.get(pillKey(p.parentId, p.question))
                  : nodeOffsets.get(`input:${p.parentId}`);
            const x1 = parent.x + cardW + (parentOff?.dx ?? 0);
            const y1 = parent.y + EDGE_DY + (parentOff?.dy ?? 0);
            const x2 = p.x + (childOff?.dx ?? 0);
            const y2 = (p.kind === "pill" ? p.y + PILL_H / 2 : p.y + EDGE_DY) + (childOff?.dy ?? 0);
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
            const key = pillKey(p.parentId, p.question);
            const off = nodeOffsets.get(key);
            return (
              // Body: drag/select only — spawning lives in the arrow button,
              // so a drag mis-click never fires an expensive LLM turn.
              <div
                key={`pill-${p.parentId}-${i}`}
                role="button"
                tabIndex={0}
                onPointerDown={(e) => startItemDrag(e, key)}
                className={cn(
                  "absolute flex items-center gap-2 rounded-lg border bg-card/70 px-3 text-left shadow-xs transition-colors cursor-grab active:cursor-grabbing hover:border-surge-cyan/60",
                  draggingId === key && "z-10 shadow-md",
                )}
                style={{
                  left: p.x + (off?.dx ?? 0),
                  top: p.y + (off?.dy ?? 0),
                  width: cardW,
                  height: PILL_H,
                }}
              >
                <span className="min-w-0 flex-1 truncate text-[13px] text-muted-foreground">
                  {p.question}
                </span>
                <button
                  type="button"
                  aria-label={t("research.spawn")}
                  disabled={spawning}
                  onPointerDown={(e) => e.stopPropagation()}
                  onClick={() => onSpawnPill(p.parentId, p.question)}
                  className="flex h-7 w-7 shrink-0 items-center justify-center rounded-md text-muted-foreground/60 transition-colors outline-none hover:bg-surge-cyan/10 hover:text-surge-cyan focus-visible:border-ring focus-visible:ring-3 focus-visible:ring-ring/50 disabled:cursor-default disabled:opacity-50 cursor-pointer pointer-coarse:h-9 pointer-coarse:w-9"
                >
                  <ChevronsRightIcon className="h-4 w-4" />
                </button>
              </div>
            );
          }
          if (p.kind === "input") {
            // Permanent custom-question slot under a done card's pills,
            // dressed like a pill (rounded-lg border bg-card/70): Enter or
            // the send button spawns a child node with the typed text.
            const off = nodeOffsets.get(`input:${p.parentId}`);
            const draft = drafts[p.parentId] ?? "";
            return (
              <div
                key={`input-${p.parentId}-${i}`}
                className={cn(
                  "absolute flex items-center gap-2 rounded-lg border bg-card/70 px-3 cursor-grab active:cursor-grabbing",
                  draggingId === `input:${p.parentId}` && "z-10 shadow-md",
                )}
                style={{
                  left: p.x + (off?.dx ?? 0),
                  top: p.y + (off?.dy ?? 0),
                  width: cardW,
                  height: PILL_H,
                }}
                onPointerDown={(e) => startItemDrag(e, `input:${p.parentId}`)}
              >
                <Input
                  value={draft}
                  onChange={(e) => setDrafts((cur) => ({ ...cur, [p.parentId]: e.target.value }))}
                  placeholder={t("research.followUpPlaceholder")}
                  onPointerDown={(e) => e.stopPropagation()}
                  className="h-8 border-0 bg-transparent px-0 text-[13px] shadow-none focus-visible:ring-0"
                  onKeyDown={(e) => {
                    if (e.key !== "Enter") return;
                    const v = draft.trim();
                    if (!v || spawning) return;
                    onSpawnPill(p.parentId, v);
                    setDrafts((cur) => ({ ...cur, [p.parentId]: "" }));
                  }}
                />
                <button
                  type="button"
                  aria-label={t("chat.sendMessage")}
                  className={cn(
                    // Cyan when there's input — the idle gray plane reads as
                    // inert, which it is (disabled until text lands).
                    "flex h-7 w-7 shrink-0 items-center justify-center rounded-md transition-colors outline-none hover:bg-surge-cyan/10 hover:text-surge-cyan focus-visible:border-ring focus-visible:ring-3 focus-visible:ring-ring/50 disabled:opacity-50 cursor-pointer pointer-coarse:h-9 pointer-coarse:w-9",
                    draft ? "text-surge-cyan" : "text-muted-foreground/60",
                  )}
                  disabled={!draft}
                  onPointerDown={(e) => e.stopPropagation()}
                  onClick={() => {
                    const v = draft.trim();
                    if (!v || spawning) return;
                    onSpawnPill(p.parentId, v);
                    setDrafts((cur) => ({ ...cur, [p.parentId]: "" }));
                  }}
                >
                  <Send className="h-3.5 w-3.5" />
                </button>
              </div>
            );
          }
          const n = p.node;
          const { sources, domains, bestTier } = sourceStats(n);
          const dimmed = activeIds != null && !activeIds.has(n.id);
          return (
            <div
              key={n.id}
              className={cn("absolute", dimmed && "opacity-60", draggingId === n.id && "z-10")}
              style={{
                left: p.x + (nodeOffsets.get(n.id)?.dx ?? 0),
                top: p.y - Q_ROW_H + (nodeOffsets.get(n.id)?.dy ?? 0),
                width: cardW,
              }}
            >
              {/* Question row: drag handle — click (no 4px excursion)
                  selects the node. */}
              <div
                className="flex h-7 items-center gap-2 cursor-grab active:cursor-grabbing"
                onPointerDown={(e) => startItemDrag(e, n.id)}
              >
                <span className="min-w-0 flex-1 truncate text-[13px] text-muted-foreground">
                  {n.question}
                </span>
                <span className="shrink-0 text-2xs text-muted-foreground/60">
                  {formatListTime(n.updated_at, locale)}
                </span>
                <GripVertical className="size-3 shrink-0 text-muted-foreground/50" />
              </div>
              <div
                className={cn(
                  "flex flex-col rounded-lg border bg-card p-4 shadow-xs transition-[box-shadow,border-color] hover:shadow-sm",
                  draggingId === n.id && "shadow-md",
                  // Strong selection affordance: the drawer shows THIS node.
                  selectedId === n.id && "border-surge-cyan ring-2 ring-surge-cyan/50 shadow-md",
                  n.status === "failed" && "border-destructive/40",
                )}
                style={{ height: p.h }}
                onPointerDown={(e) => e.stopPropagation()}
                onClick={() => onSelect(n)}
              >
                {n.status === "running" && (
                  <div className="flex items-center gap-2 text-sm text-muted-foreground">
                    <Loader2 className="h-4 w-4 animate-spin" /> {t("research.nodeRunning")}
                    <Button
                      variant="outline"
                      size="sm"
                      className="ml-auto h-6 shrink-0 px-2 text-2xs"
                      onClick={() => onStop(n.id)}
                    >
                      {t("research.stop")}
                    </Button>
                  </div>
                )}
                {n.status === "failed" && (
                  <div className="flex items-start gap-2 text-sm text-destructive">
                    <span className="line-clamp-4 break-words min-w-0">{n.error}</span>
                    <Button
                      variant="outline"
                      size="sm"
                      className="ml-auto h-6 shrink-0 px-2 text-2xs"
                      onClick={() => onRetry(n.id)}
                    >
                      {t("research.retry")}
                    </Button>
                  </div>
                )}
                {n.status === "done" && (
                  <>
                    <div data-card-scroll className="research-md min-h-0 flex-1 overflow-y-auto text-sm">
                      <ChatMarkdown text={formatResearchCitations(n.answer_md)} />
                    </div>
                    <div className="mt-3 flex shrink-0 items-center gap-1.5">
                      {/* Compose checkbox: mark this node for the organize-
                          and-save turn (shared with the outline rows). */}
                      <ResearchComposeCheck
                        checked={checkedIds.has(n.id)}
                        label={t("research.composeCheck")}
                        onToggle={() => onToggleCheck(n.id)}
                      />
                      {/* 0 sources (degraded/no-citation answer) shows just the
                          detail button — a "0 cited sources" counter reads as noise. */}
                      {sources.length > 0 && (
                        <>
                          <span className={cn("h-1.5 w-1.5 shrink-0 rounded-full", tierDotClass(bestTier))} />
                          <span className="min-w-0 truncate text-2xs text-muted-foreground">
                            {t("research.sourcesCount", { n: sources.length })} ·{" "}
                            {t("research.domainsCount", { n: domains })}
                          </span>
                        </>
                      )}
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
      <div className="absolute right-3 bottom-[max(0.75rem,env(safe-area-inset-bottom))] flex items-center gap-1">
        <Button
          variant="outline"
          size="icon"
          className="h-7 w-7 bg-card pointer-coarse:h-9 pointer-coarse:w-9"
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
          className="h-7 w-7 bg-card pointer-coarse:h-9 pointer-coarse:w-9"
          onClick={() => setScale((s) => Math.min(1.6, s * 1.2))}
        >
          <Plus className="h-3.5 w-3.5" />
        </Button>
        <Button
          variant="outline"
          size="icon"
          className="h-7 w-7 bg-card pointer-coarse:h-9 pointer-coarse:w-9"
          onClick={() => {
            setScale(1);
            setOffset({ x: 24, y: 56 });
            setNodeOffsets(new Map());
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
  onStop,
  onRetry,
  spawning,
}: {
  node: ResearchNodeRow | null;
  onClose: () => void;
  onSpawn: (question: string) => void;
  onStop: (nodeId: string) => void;
  onRetry: (nodeId: string) => void;
  spawning: boolean;
}) {
  const t = useT();
  const drawerRef = React.useRef<HTMLDivElement>(null);
  // Left-edge resize handle (xl+): usePaneResize writes --drawer-w on the
  // panel element during the drag (no per-move re-render of the answer
  // doc); the var only feeds the xl: width rule, so the below-xl
  // full-width overlay is untouched. anchor "right": dragging the left
  // edge outward grows the panel.
  const { startDrag: startDrawerResize } = usePaneResize(drawerRef, 420, 320, 720, {
    varName: "--drawer-w",
    anchor: "right",
  });
  if (!node) return null;
  return (
    // ≥xl: an in-flow panel column under the unified top bar (the
    // knowledge-graph detail-panel look); below xl: a full-width overlay
    // over the canvas column — at 768–1279 a docked 420px panel would
    // leave the canvas too narrow to use.
    <div
      ref={drawerRef}
      className="absolute inset-y-0 right-0 z-20 w-full xl:relative xl:z-auto xl:w-[var(--drawer-w,420px)] xl:shrink-0 border-l bg-card flex flex-col overflow-hidden min-h-0 shadow-lg xl:shadow-none"
    >
      {/* Left-edge resize handle (xl+): drag widens/narrows the docked panel. */}
      <div
        onPointerDown={startDrawerResize}
        className="absolute inset-y-0 left-0 z-10 hidden w-1 cursor-col-resize hover:bg-primary/40 xl:block"
      />
      <div className="flex items-start justify-between gap-2 border-b p-3">
        <div className="flex items-start gap-2 min-w-0">
          <span className={cn("h-2 w-2 rounded-full shrink-0 mt-1.5", statusDotClass(node.status))} />
          <h3 className="text-sm font-medium leading-snug break-words">{node.question}</h3>
        </div>
        <Button
          variant="ghost"
          size="icon"
          className="h-7 w-7 shrink-0 pointer-coarse:h-9 pointer-coarse:w-9"
          aria-label={t("common.close")}
          onClick={onClose}
        >
          <X className="h-4 w-4" />
        </Button>
      </div>
      <div className="flex-1 overflow-y-auto overscroll-contain p-3 space-y-4">
        {node.status === "running" && (
          <div className="flex items-center gap-2 text-sm text-muted-foreground">
            <Loader2 className="h-4 w-4 animate-spin" /> {t("research.nodeRunning")}
            <Button
              variant="outline"
              size="sm"
              className="ml-auto h-6 shrink-0 px-2 text-2xs"
              onClick={() => onStop(node.id)}
            >
              {t("research.stop")}
            </Button>
          </div>
        )}
        {node.status === "failed" && (
          <div className="space-y-2">
            <div className="text-sm text-destructive whitespace-pre-wrap break-words">{node.error}</div>
            <Button variant="outline" size="sm" className="h-7 text-xs" onClick={() => onRetry(node.id)}>
              {t("research.retry")}
            </Button>
          </div>
        )}
        {node.status === "done" && (
          <>
            <ResearchSources node={node} />
            <div className="text-sm research-md">
              <ChatMarkdown text={formatResearchCitations(node.answer_md)} />
            </div>
          </>
        )}
      </div>
      {node.status === "done" && (
        <div className="border-t p-3 pb-[max(0.75rem,env(safe-area-inset-bottom))]">
          <ResearchFollowUp key={node.id} node={node} onSpawn={onSpawn} spawning={spawning} />
        </div>
      )}
    </div>
  );
}
