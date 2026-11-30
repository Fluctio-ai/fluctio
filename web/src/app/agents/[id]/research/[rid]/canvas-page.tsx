"use client";

// Research canvas page client UI (route shell in page.tsx): top bar with
// back navigation, the full-area ResearchCanvas, and the detail drawer as
// an absolute overlay on the main area. Polls the tree every 2s while any
// node is still "running"; spawning a follow-up creates a child node
// (async server-side) and the poll flips it to its answer in place.

import { useCallback, useEffect, useState, type CSSProperties } from "react";
import { usePathname, useRouter } from "next/navigation";
import { Button } from "@/components/ui/button";
import { Skeleton } from "@/components/ui/skeleton";
import { ArrowLeft } from "lucide-react";
import {
  createResearchNode,
  retryResearchNode,
  stopResearchNode,
  getResearchTree,
  type ResearchNodeRow,
  type ResearchSummary,
} from "@/lib/api";
import { useAgentIdFromURL } from "@/hooks/use-agent-id";
import { useT } from "@/lib/i18n";
import { ResearchListPane } from "@/components/research-list";
import { ResearchCanvas, ResearchNodeDrawer } from "@/components/research-canvas";

export default function ResearchCanvasPage() {
  const agentId = useAgentIdFromURL();
  const t = useT();
  const router = useRouter();
  const pathname = usePathname();
  // Real rid from the reactive pathname (ChatScreen dialect) — useParams()
  // only sees the build-time "_" placeholder on a cold load of the
  // SPA-fallback-served page. "_" means "no research".
  const ridRaw = pathname.match(/^\/agents\/[^/]+\/research\/([^/]+)/)?.[1] ?? "";
  const rid = ridRaw && ridRaw !== "_" ? ridRaw : "";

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
    // Reset on rid change (same route template, different id keeps the
    // component instance) — stale nodes from the previous research would
    // otherwise flash before the new tree lands.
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
    // Master-detail (workflows dialect): research list on the left, canvas
    // on the right. Below md the list hides and the canvas fills the width
    // — the top bar's ArrowLeft covers back-navigation there.
    <div className="flex h-full">
      <div
        style={{ "--pane-lw": "280px" } as CSSProperties}
        className="border-r bg-muted/30 flex-col w-full md:w-[var(--pane-lw)] md:shrink-0 overflow-y-auto p-2 space-y-1 hidden md:flex"
      >
        <ResearchListPane
          agentId={agentId}
          activeId={rid || null}
          onDeleted={() => router.push(`/agents/${agentId}/research/`)}
        />
      </div>
      <div className="relative flex-1 min-w-0 flex flex-col">
        <div className="flex items-center gap-2 border-b px-2 py-2 shrink-0">
          <Button
            variant="ghost"
            size="icon"
            className="h-7 w-7 shrink-0 md:hidden"
            onClick={() => router.push(`/agents/${agentId}/research/`)}
          >
            <ArrowLeft className="h-4 w-4" />
          </Button>
          <span className="text-xs text-muted-foreground shrink-0">{t("research.rootQuestion")}</span>
          <span className="text-sm font-medium line-clamp-1 min-w-0">{research?.title ?? ""}</span>
        </div>
        <div className="flex-1 min-h-0">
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
              onSpawnPill={onSpawnPill}
              onStop={onStopNode}
              onRetry={onRetryNode}
              spawning={spawning}
            />
          )}
        </div>
        {/* Drawer is an absolute overlay on the main area (right slide-in);
            renders null while nothing is selected, so the canvas fills the
            whole main area otherwise. */}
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
