"use client";

// Research canvas (specs/research-canvas/SPEC.md): renders a research
// knowledge map — one node per retrieval-grounded Q&A, edges parent→child.
// Deliberately a light custom SVG+div tree (a research tree is tens of
// nodes): no vis-network/Pixi dependency, pointer-drag pan + wheel zoom.
// The detail drawer rides on ChatMarkdown so answers render exactly like
// chat bubbles.

import * as React from "react";
import { Button } from "@/components/ui/button";
import { Badge } from "@/components/ui/badge";
import { Input } from "@/components/ui/input";
import { Loader2, Minus, Plus, Send, X } from "lucide-react";
import { cn } from "@/lib/utils";
import { ChatMarkdown } from "@/components/chat-markdown";
import { useT } from "@/lib/i18n";
import type { ResearchNodeRow } from "@/lib/api";

const NODE_W = 224;
const NODE_H = 96;
const COL_GAP = 72;
const ROW_GAP = 28;

interface Positioned {
  node: ResearchNodeRow;
  x: number;
  y: number;
}

// layoutResearchTree places nodes by depth (x = column) and breadth order
// (y = row within the column), parents centered-ish above children by
// simple row stacking — deterministic and good enough at tens of nodes.
export function layoutResearchTree(nodes: ResearchNodeRow[]): Positioned[] {
  const byId = new Map(nodes.map((n) => [n.id, n]));
  const depth = new Map<string, number>();
  const depthOrder: string[][] = [];
  const roots = nodes.filter((n) => !n.parent_id || !byId.has(n.parent_id));
  const queue = roots.map((n) => n.id);
  for (const id of queue) depth.set(id, 0);
  let head = 0;
  while (head < queue.length) {
    const id = queue[head++];
    const d = depth.get(id) || 0;
    (depthOrder[d] ||= []).push(id);
    for (const n of nodes) {
      if (n.parent_id === id && !depth.has(n.id)) {
        depth.set(n.id, d + 1);
        queue.push(n.id);
      }
    }
  }
  // orphans (cycle safety): place them as their own roots at max depth+1
  const maxD = depthOrder.length;
  for (const n of nodes) {
    if (!depth.has(n.id)) {
      (depthOrder[maxD] ||= []).push(n.id);
      depth.set(n.id, maxD);
    }
  }
  const out: Positioned[] = [];
  depthOrder.forEach((ids, d) => {
    ids.forEach((id, i) => {
      const n = byId.get(id);
      if (!n) return;
      out.push({
        node: n,
        x: d * (NODE_W + COL_GAP),
        y: i * (NODE_H + ROW_GAP),
      });
    });
  });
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

export function ResearchCanvas({
  nodes,
  selectedId,
  onSelect,
}: {
  nodes: ResearchNodeRow[];
  selectedId: string | null;
  onSelect: (n: ResearchNodeRow) => void;
}) {
  const pos = React.useMemo(() => layoutResearchTree(nodes), [nodes]);
  const [offset, setOffset] = React.useState({ x: 24, y: 24 });
  const [scale, setScale] = React.useState(1);
  const dragRef = React.useRef<{ px: number; py: number; ox: number; oy: number } | null>(null);
  const containerRef = React.useRef<HTMLDivElement>(null);

  const bounds = React.useMemo(() => {
    if (pos.length === 0) return { w: 0, h: 0 };
    return {
      w: Math.max(...pos.map((p) => p.x + NODE_W)),
      h: Math.max(...pos.map((p) => p.y + NODE_H)),
    };
  }, [pos]);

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
          {pos.map((p) => {
            if (!p.node.parent_id) return null;
            const parent = pos.find((q) => q.node.id === p.node.parent_id);
            if (!parent) return null;
            const x1 = parent.x + NODE_W;
            const y1 = parent.y + NODE_H / 2;
            const x2 = p.x;
            const y2 = p.y + NODE_H / 2;
            const mx = (x1 + x2) / 2;
            return (
              <path
                key={p.node.id}
                d={`M ${x1} ${y1} C ${mx} ${y1}, ${mx} ${y2}, ${x2} ${y2}`}
                fill="none"
                stroke="currentColor"
                className="text-muted-foreground/30"
                strokeWidth={1.5}
              />
            );
          })}
        </svg>
        {pos.map((p) => {
          const n = p.node;
          const sources = parseSources(n);
          const domains = new Set(sources.map((s) => s.domain)).size;
          return (
            <button
              key={n.id}
              type="button"
              className={cn(
                "absolute text-left rounded-md border bg-card p-2.5 shadow-xs hover:border-surge-cyan/50 transition-colors cursor-pointer",
                selectedId === n.id && "border-surge-cyan ring-1 ring-surge-cyan/40",
                n.status === "failed" && "border-destructive/40",
              )}
              style={{ left: p.x, top: p.y, width: NODE_W, minHeight: NODE_H }}
              onPointerDown={(e) => e.stopPropagation()}
              onClick={() => onSelect(n)}
            >
              <div className="flex items-center gap-1.5">
                <span className={cn("h-1.5 w-1.5 rounded-full shrink-0", statusDotClass(n.status))} />
                <span className="text-xs font-medium line-clamp-2 leading-snug">{n.question}</span>
              </div>
              {n.status === "done" && sources.length > 0 && (
                <div className="mt-1.5 flex gap-1 flex-wrap">
                  <Badge variant="secondary" className="text-[10px] px-1.5 py-0">
                    {sources.length} 来源 · {domains} 域
                  </Badge>
                </div>
              )}
              {n.status === "failed" && (
                <div className="mt-1.5 text-[10px] text-destructive line-clamp-2">{n.error}</div>
              )}
            </button>
          );
        })}
      </div>
      <div className="absolute bottom-3 right-3 flex flex-col gap-1">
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
          onClick={() => setScale((s) => Math.max(0.4, s / 1.2))}
        >
          <Minus className="h-3.5 w-3.5" />
        </Button>
        <Button
          variant="outline"
          size="icon"
          className="h-7 w-7 bg-card"
          onClick={() => {
            setScale(1);
            setOffset({ x: 24, y: 24 });
          }}
        >
          <X className="h-3.5 w-3.5" />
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
                      <span
                        className={cn(
                          "h-1.5 w-1.5 rounded-full",
                          s.tier === 1 ? "bg-emerald-500" : s.tier === 2 ? "bg-amber-500" : "bg-muted-foreground/40",
                        )}
                      />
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
