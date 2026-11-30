"use client";

// Research canvas host (specs/research-canvas/SPEC.md): the [rid] route's
// right column extracted so the standalone list page can open a canvas in
// place (master-detail, no route change) — both render this host, so the
// behaviour is identical. Owns the top bar, the 2s tree poll while any
// node is still "running", the spawn/stop/retry flows, and the detail
// drawer as an absolute overlay on the main area. rid comes in as a prop;
// leaving the canvas (mobile ArrowLeft — the host itself has no delete
// UI) delegates to onDeleted(rid): the route page maps that to router.push
// on the list, the list page clears its selection.

import { useCallback, useEffect, useState } from "react";
import { Button } from "@/components/ui/button";
import { Skeleton } from "@/components/ui/skeleton";
import { ArrowLeft, ChevronLeftIcon, ChevronRightIcon } from "lucide-react";
import {
  createResearchNode,
  retryResearchNode,
  stopResearchNode,
  getResearchTree,
  type ResearchNodeRow,
  type ResearchSummary,
} from "@/lib/api";
import { useT } from "@/lib/i18n";
import { ResearchCanvas, ResearchNodeDrawer } from "@/components/research-canvas";

export function ResearchCanvasHost({
  agentId,
  rid,
  onDeleted,
  leftCollapsed,
  onToggleLeft,
}: {
  agentId: string;
  rid: string;
  onDeleted: (id: string) => void;
  // Route page only: it owns a collapsible left list pane and passes the
  // toggle down so the control lives in the top bar. The list page embeds
  // the host without a pane and omits these — no button rendered.
  leftCollapsed?: boolean;
  onToggleLeft?: () => void;
}) {
  const t = useT();

  const [research, setResearch] = useState<ResearchSummary | null>(null);
  const [nodes, setNodes] = useState<ResearchNodeRow[]>([]);
  const [loading, setLoading] = useState(true);
  const [selected, setSelected] = useState<ResearchNodeRow | null>(null);
  const [spawning, setSpawning] = useState(false);

  const load = useCallback(async () => {
    if (!agentId || !rid) {
      setLoading(false);
      return;
    }
    const d = await getResearchTree(agentId, rid);
    if (!d) {
      // 404 / deleted — fall through to the notFound empty state.
      setResearch(null);
      setNodes([]);
      setSelected(null);
      setLoading(false);
      return;
    }
    setResearch(d.research);
    setNodes(d.nodes);
    // Keep the drawer's node object fresh so a running node flips to its
    // answer in place when the poll lands.
    setSelected((cur) => (cur ? d.nodes.find((n) => n.id === cur.id) ?? null : null));
    setLoading(false);
  }, [agentId, rid]);

  useEffect(() => {
    // Reset on rid change (same component instance, different id — the
    // list page swaps the selection in place) — stale nodes from the
    // previous research would otherwise flash before the new tree lands.
    setLoading(true);
    setResearch(null);
    setNodes([]);
    setSelected(null);
    load();
  }, [load]);

  // Poll every 2s while any node is running; the interval is torn down on
  // unmount and as soon as no node is running anymore.
  const anyRunning = nodes.some((n) => n.status === "running");
  useEffect(() => {
    if (!anyRunning) return;
    const iv = setInterval(load, 2000);
    return () => clearInterval(iv);
  }, [anyRunning, load]);

  const onSpawn = async (question: string) => {
    if (!agentId || !rid || !selected || spawning) return;
    setSpawning(true);
    try {
      await createResearchNode(agentId, rid, selected.id, question);
      await load();
    } finally {
      setSpawning(false);
    }
  };

  // Pill click on the canvas: same spawn flow, but the parent comes from
  // the pill (an option of that card not yet expanded into a real node).
  const onSpawnPill = (parentId: string, question: string) => {
    if (!agentId || !rid || spawning) return;
    setSpawning(true);
    createResearchNode(agentId, rid, parentId, question)
      .then(() => load())
      .finally(() => setSpawning(false));
  };

  // Stop an in-flight turn: the backend cancels the context and the poll
  // flips the row to failed ("已手动停止") on its own.
  const onStopNode = (nodeId: string) => {
    if (!agentId || !rid) return;
    stopResearchNode(agentId, rid, nodeId).then(() => load());
  };

  // Re-run a failed node in place: the row resets to running and the same
  // turn (fresh ancestor chain) fires again.
  const onRetryNode = (nodeId: string) => {
    if (!agentId || !rid) return;
    retryResearchNode(agentId, rid, nodeId).then(() => load());
  };

  return (
    // h-full also fills the list page's plain (non-flex) wrapper; in the
    // route page's flex row flex-1 alone already stretches.
    <div className="relative h-full flex-1 min-w-0 flex flex-col">
      <div className="flex items-center gap-2 border-b px-2 py-2 shrink-0">
        {/* Left-pane collapse toggle (md+ only — below md the pane is
            hidden anyway): first in the row, chevron flips with state. */}
        {onToggleLeft && (
          <Button
            variant="ghost"
            size="icon"
            className="h-7 w-7 shrink-0 hidden md:inline-flex"
            onClick={onToggleLeft}
          >
            {leftCollapsed ? (
              <ChevronRightIcon className="h-4 w-4" />
            ) : (
              <ChevronLeftIcon className="h-4 w-4" />
            )}
          </Button>
        )}
        {/* Below md the list pane is hidden — this backs out of the canvas
            (route page: navigate to the list; list page: clear selection,
            which brings the full-width list back). */}
        <Button
          variant="ghost"
          size="icon"
          className="h-7 w-7 shrink-0 md:hidden"
          onClick={() => onDeleted(rid)}
        >
          <ArrowLeft className="h-4 w-4" />
        </Button>
        <span className="text-xs text-muted-foreground shrink-0">{t("research.rootQuestion")}</span>
        <span className="text-sm font-medium line-clamp-1 min-w-0">{research?.title ?? ""}</span>
      </div>
      {/* Below the unified top bar the canvas and the detail panel sit
          side by side (knowledge-graph style): the drawer is an in-flow
          column on ≥sm, an overlay on smaller screens. */}
      <div className="flex flex-1 min-h-0 overflow-hidden">
        <div className="relative flex-1 min-h-0 min-w-0">
          {loading ? (
            <div className="h-full flex items-center justify-center">
              <Skeleton className="h-24 w-56 rounded-md" />
            </div>
          ) : nodes.length === 0 ? (
            // Covers both "research missing" (load failed) and an empty
            // tree — the latter shouldn't happen (creating a research
            // always seeds a root node).
            <div className="h-full flex items-center justify-center text-sm text-muted-foreground">
              {t("research.notFound")}
            </div>
          ) : (
            <ResearchCanvas
              nodes={nodes}
              selectedId={selected?.id ?? null}
              onSelect={setSelected}
              onDeselect={() => setSelected(null)}
              onSpawnPill={onSpawnPill}
              onStop={onStopNode}
              onRetry={onRetryNode}
              spawning={spawning}
            />
          )}
        </div>
        <ResearchNodeDrawer
          node={selected}
          onClose={() => setSelected(null)}
          onSpawn={onSpawn}
          onStop={onStopNode}
          onRetry={onRetryNode}
          spawning={spawning}
        />
      </div>
    </div>
  );
}
