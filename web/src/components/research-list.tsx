"use client";

// Research list pane (specs/research-canvas/SPEC.md): the new-research
// composer plus this agent's researches as cards (title / root question /
// node count / updated time / delete), with the two-tap delete confirm.
// Shared by the standalone list page and the canvas page's left pane
// (workflows master-detail dialect): activeId highlights the open research;
// onDeleted fires when the deleted card is that active research so the host
// can navigate away from the now-missing canvas.

import { useCallback, useEffect, useRef, useState } from "react";
import { useRouter } from "next/navigation";
import { Button } from "@/components/ui/button";
import { Badge } from "@/components/ui/badge";
import { Input } from "@/components/ui/input";
import { Skeleton } from "@/components/ui/skeleton";
import { Loader2, Plus, Trash2 } from "lucide-react";
import { cn } from "@/lib/utils";
import {
  createResearch,
  deleteResearch,
  listResearches,
  type ResearchSummary,
} from "@/lib/api";
import { useLocale, useT } from "@/lib/i18n";
import { formatListTime } from "@/lib/time";

export function ResearchListPane({
  agentId,
  activeId,
  onDeleted,
  onOpen,
  onCreated,
}: {
  agentId: string;
  activeId: string | null;
  onDeleted: (id: string) => void;
  // In-place open (master-detail list page): when provided, card clicks /
  // create success hand the rid to the host instead of router.push — the
  // [rid] route's left pane omits them and keeps the route navigation.
  onOpen?: (id: string) => void;
  onCreated?: (id: string) => void;
}) {
  const t = useT();
  const { locale } = useLocale();
  const router = useRouter();
  const [researches, setResearches] = useState<ResearchSummary[]>([]);
  const [loading, setLoading] = useState(true);
  const [loadFailed, setLoadFailed] = useState(false);
  const [question, setQuestion] = useState("");
  const [creating, setCreating] = useState(false);
  // confirmDelete holds the research id awaiting confirmation — the first
  // tap arms it (auto-reset after 1.5s), the second tap within that window
  // actually deletes.
  const [confirmDelete, setConfirmDelete] = useState<string | null>(null);
  const confirmTimerRef = useRef<ReturnType<typeof setTimeout> | null>(null);

  const load = useCallback(async () => {
    if (!agentId) return;
    setLoading(true);
    try {
      setResearches(await listResearches(agentId));
      setLoadFailed(false);
    } catch {
      // listResearches only rejects on network-level failures (apiFetch
      // resolves 4xx/5xx without throwing) — say so instead of freezing.
      setLoadFailed(true);
    } finally {
      setLoading(false);
    }
  }, [agentId]);

  useEffect(() => {
    load();
  }, [load]);

  // Clear a pending confirm timer on unmount so it can't fire into an
  // unmounted component.
  useEffect(() => {
    return () => {
      if (confirmTimerRef.current) clearTimeout(confirmTimerRef.current);
    };
  }, []);

  const onCreate = async () => {
    const q = question.trim();
    if (!q || creating || !agentId) return;
    setCreating(true);
    try {
      const res = await createResearch(agentId, q);
      // Navigate by the research id (the canvas route is keyed by it), not
      // the root node id the payload also carries.
      const rid = res.research?.id;
      if (res.ok && rid) {
        setQuestion("");
        if (onCreated) onCreated(rid);
        else router.push(`/agents/${agentId}/research/${rid}`);
      }
    } finally {
      setCreating(false);
    }
  };

  const onDelete = async (id: string) => {
    await deleteResearch(agentId, id);
    setConfirmDelete(null);
    load();
    // The deleted card was the open research — the host's canvas is gone.
    if (id === activeId) onDeleted(id);
  };

  const onDeleteTap = (id: string) => {
    if (confirmDelete !== id) {
      setConfirmDelete(id);
      if (confirmTimerRef.current) clearTimeout(confirmTimerRef.current);
      confirmTimerRef.current = setTimeout(() => setConfirmDelete(null), 1500);
      return;
    }
    if (confirmTimerRef.current) clearTimeout(confirmTimerRef.current);
    onDelete(id);
  };

  return (
    <>
      <form
        className="flex gap-2"
        onSubmit={(e) => {
          e.preventDefault();
          onCreate();
        }}
      >
        <Input
          value={question}
          onChange={(e) => setQuestion(e.target.value)}
          placeholder={t("research.newPlaceholder")}
        />
        <Button type="submit" className="shrink-0" disabled={creating || !question.trim()}>
          {creating ? <Loader2 className="h-4 w-4 animate-spin" /> : <Plus className="h-4 w-4" />}
          {t("research.create")}
        </Button>
      </form>
      {loading ? (
        <div className="space-y-2">
          <Skeleton className="h-16 w-full rounded-md" />
          <Skeleton className="h-16 w-full rounded-md" />
          <Skeleton className="h-16 w-full rounded-md" />
        </div>
      ) : loadFailed ? (
        <p className="text-sm text-destructive">{t("research.listError")}</p>
      ) : researches.length === 0 ? (
        <p className="text-sm text-muted-foreground">{t("research.empty")}</p>
      ) : (
        <div className="space-y-2">
          {researches.map((r) => (
            <div
              key={r.id}
              onClick={() => (onOpen ? onOpen(r.id) : router.push(`/agents/${agentId}/research/${r.id}`))}
              className={cn(
                "rounded-md border bg-card p-3 cursor-pointer hover:border-surge-cyan/50 transition-colors",
                activeId === r.id && "bg-accent",
              )}
            >
              <div className="flex items-start gap-2">
                <div className="flex-1 min-w-0">
                  <div className="text-sm font-medium line-clamp-1">{r.title}</div>
                  <div className="mt-0.5 text-xs text-muted-foreground line-clamp-1">{r.question}</div>
                </div>
                <Badge variant="secondary" className="shrink-0">
                  {t("research.nodesCount", { n: r.node_count })}
                </Badge>
              </div>
              <div className="mt-2 flex items-center justify-between">
                <span className="text-xs text-muted-foreground">{formatListTime(r.updated_at, locale)}</span>
                <Button
                  variant="ghost"
                  size="icon"
                  className={cn(
                    "h-7 w-7 text-muted-foreground hover:text-destructive",
                    confirmDelete === r.id && "text-destructive",
                  )}
                  onClick={(e) => {
                    e.stopPropagation();
                    onDeleteTap(r.id);
                  }}
                >
                  <Trash2 className="h-3.5 w-3.5" />
                </Button>
              </div>
            </div>
          ))}
        </div>
      )}
    </>
  );
}
