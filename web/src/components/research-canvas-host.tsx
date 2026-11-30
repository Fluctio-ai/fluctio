"use client";

// Research canvas host (specs/research-canvas/SPEC.md): the [rid] route's
// right column extracted so the standalone list page can open a canvas in
// place (master-detail, no route change) — both render this host, so the
// behaviour is identical. Owns the top bar, the 2s tree poll while any
// node is still "running", the spawn/stop/retry flows, the compose
// (organize-and-save) dialog over checked nodes, and the detail drawer as
// an absolute overlay on the main area. rid comes in as a prop; leaving
// the canvas (mobile ArrowLeft — the host itself has no delete UI)
// delegates to onDeleted(rid): the route page maps that to router.push on
// the list, the list page clears its selection.

import { useCallback, useEffect, useState } from "react";
import { Button } from "@/components/ui/button";
import { Skeleton } from "@/components/ui/skeleton";
import {
  Dialog,
  DialogContent,
  DialogDescription,
  DialogFooter,
  DialogHeader,
  DialogTitle,
} from "@/components/ui/dialog";
import { Textarea } from "@/components/ui/textarea";
import { ArrowLeft, ChevronLeftIcon, ChevronRightIcon, Loader2, NotebookPen } from "lucide-react";
import {
  composeResearch,
  createResearchNode,
  retryResearchNode,
  stopResearchNode,
  getResearchTree,
  type ResearchNodeRow,
  type ResearchSummary,
} from "@/lib/api";
import { useT } from "@/lib/i18n";
import { ChatMarkdown } from "@/components/chat-markdown";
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
  // Both page shells own a collapsible left list pane and pass the toggle
  // down so the control lives in the host top bar.
  leftCollapsed?: boolean;
  onToggleLeft?: () => void;
}) {
  const t = useT();

  const [research, setResearch] = useState<ResearchSummary | null>(null);
  const [nodes, setNodes] = useState<ResearchNodeRow[]>([]);
  const [loading, setLoading] = useState(true);
  const [selected, setSelected] = useState<ResearchNodeRow | null>(null);
  const [spawning, setSpawning] = useState(false);
  // Compose selection + dialog state. checkedIds survives node polls (the
  // 2s refresh must not clear the operator's picks) and resets with the
  // rid below.
  const [checkedIds, setCheckedIds] = useState<Set<string>>(new Set());
  const [composeOpen, setComposeOpen] = useState(false);
  const [composeInstruction, setComposeInstruction] = useState("");
  const [composeState, setComposeState] = useState<"idle" | "running" | "done" | "error">("idle");
  const [composeSummary, setComposeSummary] = useState("");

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
    setCheckedIds(new Set());
    setComposeOpen(false);
    setComposeState("idle");
    setComposeSummary("");
    setComposeInstruction("");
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

  const toggleCheck = (id: string) => {
    setCheckedIds((cur) => {
      const next = new Set(cur);
      if (next.has(id)) next.delete(id);
      else next.add(id);
      return next;
    });
  };

  // Compose: organize the checked nodes into one document along their
  // question threads; the model writes it into the KB via its own tools.
  // Synchronous and potentially minutes-long — the button stays in its
  // running state until the report lands.
  const runCompose = async () => {
    if (!agentId || !rid || composeState === "running") return;
    setComposeState("running");
    setComposeSummary("");
    try {
      const r = await composeResearch(agentId, rid, [...checkedIds], composeInstruction);
      if (r.ok) {
        setComposeSummary(r.summary || "");
        setComposeState("done");
      } else {
        setComposeSummary(r.error || "HTTP error");
        setComposeState("error");
      }
    } catch {
      setComposeSummary(t("research.composeFailed"));
      setComposeState("error");
    }
  };

  const closeCompose = () => {
    setComposeOpen(false);
    if (composeState === "done") {
      // Saved — clear the picks so a second open starts fresh.
      setCheckedIds(new Set());
      setComposeState("idle");
      setComposeInstruction("");
    }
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
        {/* Compose: organize checked nodes into the KB (visible only when
            at least one done node is checked). */}
        <Button
          variant="outline"
          size="sm"
          className="ml-auto h-7 shrink-0 px-2 text-xs gap-1.5"
          disabled={checkedIds.size === 0}
          onClick={() => {
            setComposeState("idle");
            setComposeSummary("");
            setComposeOpen(true);
          }}
        >
          <NotebookPen className="h-3.5 w-3.5" />
          {t("research.compose")}
        </Button>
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
              checkedIds={checkedIds}
              onToggleCheck={toggleCheck}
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

      {/* Compose dialog: optional instruction, then the synchronous
          organize-and-save turn; the model's report replaces the form. */}
      <Dialog open={composeOpen} onOpenChange={(v) => { if (!v) closeCompose(); }}>
        <DialogContent className="sm:max-w-lg">
          {composeState === "done" ? (
            <>
              <DialogHeader>
                <DialogTitle>{t("research.composeDone")}</DialogTitle>
                <DialogDescription>
                  {t("research.composeDoneDesc", { n: checkedIds.size })}
                </DialogDescription>
              </DialogHeader>
              <div className="max-h-72 overflow-y-auto rounded-md border bg-muted/20 p-3 text-sm research-md">
                <ChatMarkdown text={composeSummary} />
              </div>
              <DialogFooter>
                <Button variant="outline" size="sm" onClick={closeCompose}>
                  {t("common.close")}
                </Button>
              </DialogFooter>
            </>
          ) : (
            <>
              <DialogHeader>
                <DialogTitle>{t("research.composeTitle")}</DialogTitle>
                <DialogDescription>{t("research.composeDesc", { n: checkedIds.size })}</DialogDescription>
              </DialogHeader>
              <Textarea
                value={composeInstruction}
                onChange={(e) => setComposeInstruction(e.target.value)}
                placeholder={t("research.composeInstructionPh")}
                className="min-h-20 text-sm"
                disabled={composeState === "running"}
              />
              {composeState === "error" && (
                <p className="text-xs text-destructive break-words">{composeSummary}</p>
              )}
              <DialogFooter>
                <Button variant="outline" size="sm" onClick={closeCompose} disabled={composeState === "running"}>
                  {t("common.cancel")}
                </Button>
                <Button size="sm" onClick={runCompose} disabled={composeState === "running"}>
                  {composeState === "running" ? (
                    <>
                      <Loader2 className="mr-1.5 h-3.5 w-3.5 animate-spin" />
                      {t("research.composeRunning")}
                    </>
                  ) : (
                    t("research.composeRun")
                  )}
                </Button>
              </DialogFooter>
            </>
          )}
        </DialogContent>
      </Dialog>
    </div>
  );
}
