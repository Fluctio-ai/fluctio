"use client";

import { useEffect, useMemo, useState } from "react";
import { useRouter } from "next/navigation";
import {
  MessagesSquare,
  PencilIcon,
  PinIcon,
  PinOffIcon,
  Trash2,
  ChevronLeft,
  ChevronRight,
  HeartPulseIcon,
} from "lucide-react";
import { Button } from "@/components/ui/button";
import { Input } from "@/components/ui/input";
import { Card, CardContent } from "@/components/ui/card";
import {
  Table,
  TableBody,
  TableCell,
  TableHead,
  TableHeader,
  TableRow,
} from "@/components/ui/table";
import {
  Dialog,
  DialogContent,
  DialogDescription,
  DialogFooter,
  DialogHeader,
  DialogTitle,
} from "@/components/ui/dialog";
import {
  AlertDialog,
  AlertDialogAction,
  AlertDialogCancel,
  AlertDialogContent,
  AlertDialogDescription,
  AlertDialogFooter,
  AlertDialogHeader,
  AlertDialogTitle,
} from "@/components/ui/alert-dialog";
import { useAgentIdFromURL } from "@/hooks/use-agent-id";
import { useAgentName } from "@/hooks/use-agent-name";
import {
  getChatSessions,
  pinChatSession,
  renameChatSession,
  deleteChatSession,
} from "@/lib/api";
import { ChannelIcon, channelLabel } from "@/components/channel-icon";
import { isHeartbeatSession } from "@/components/nav-projects";
import { useLocale, useT } from "@/lib/i18n";
import { formatFullTime, formatListTime } from "@/lib/time";

type Session = {
  id: string;
  channel?: string;
  accountId?: string;
  chatId?: string;
  title?: string;
  preview: string;
  thumbnailUrl?: string;
  // keep-at-top flag — pinned rows lead the list, recency within group.
  pinned?: boolean;
  createdAt?: number;
  updatedAt?: number;
};

const PAGE_SIZE = 20;

export default function AgentChatsPage() {
  const tt = useT();
  const { locale } = useLocale();
  const router = useRouter();
  const agentId = useAgentIdFromURL();
  const agentName = useAgentName(agentId);

  const [sessions, setSessions] = useState<Session[]>([]);
  const [error, setError] = useState("");
  const [page, setPage] = useState(1);
  // Two lists in one page: user-facing chats vs background cron chats
  // (the internal "heartbeat" channel). Initial tab from the URL
  // (?tab=background — the sidebar's "More…" link lands here). Read via
  // window.location.search instead of useSearchParams so the static
  // export doesn't demand a Suspense boundary.
  const [tab, setTab] = useState<"chats" | "background">(() => {
    if (typeof window === "undefined") return "chats";
    return new URLSearchParams(window.location.search).get("tab") === "background"
      ? "background"
      : "chats";
  });
  const [editTarget, setEditTarget] = useState<Session | null>(null);
  const [deleteTarget, setDeleteTarget] = useState<Session | null>(null);

  async function refresh() {
    if (!agentId) return;
    setError("");
    try {
      const list = await getChatSessions(agentId);
      setSessions(list);
    } catch (e) {
      setError(e instanceof Error ? e.message : tt("agentChats.loadFailed"));
    }
  }
  useEffect(() => {
    refresh();
    // eslint-disable-next-line react-hooks/exhaustive-deps
  }, [agentId]);

  // Server already orders pinned-first (sessions.pinned), but the local
  // sort keeps the page deterministic — pinned rows lead, recency within
  // each group.
  const sorted = useMemo(
    () =>
      [...sessions].sort(
        (a, b) =>
          (b.pinned ? 1 : 0) - (a.pinned ? 1 : 0) ||
          (b.updatedAt ?? 0) - (a.updatedAt ?? 0),
      ),
    [sessions],
  );

  // Split the sorted list by the active tab so background cron chats
  // (heartbeat channel) don't crowd out user conversations. Filter AFTER
  // the sort — the pinned-first order applies within each tab.
  const visible = useMemo(
    () =>
      sorted.filter((s) =>
        tab === "background" ? isHeartbeatSession(s) : !isHeartbeatSession(s),
      ),
    [sorted, tab],
  );

  const totalPages = Math.max(1, Math.ceil(visible.length / PAGE_SIZE));
  // Clamp the page when sessions shrink below the previous count (e.g.
  // after deleting the last row on the current page, or when the
  // background tab holds fewer rows than the chats tab).
  const safePage = Math.min(page, totalPages);
  const pageStart = (safePage - 1) * PAGE_SIZE;
  const pageRows = visible.slice(pageStart, pageStart + PAGE_SIZE);

  function broadcastChange() {
    if (typeof window !== "undefined") {
      window.dispatchEvent(
        new CustomEvent("fluctio:sessions-changed", {
          detail: { agentId },
        }),
      );
    }
  }

  return (
    <div className="p-6 space-y-6 max-w-5xl mx-auto">
      <div className="flex items-center justify-between">
        <div>
          <div className="flex items-center gap-2">
            <MessagesSquare className="size-5 text-muted-foreground" />
            <h2 className="text-2xl font-semibold tracking-tight">{tt("agentChats.title")}</h2>
          </div>
          <p className="text-sm text-muted-foreground mt-1">
            {tt("agentChats.subtitle", { name: agentName || tt("agentChats.thisAgent") })}
          </p>
        </div>
        <div className="flex items-center gap-0.5 rounded-md border border-border p-0.5">
          <Button
            variant="ghost"
            size="sm"
            className={tab === "chats" ? "bg-secondary text-secondary-foreground" : "text-muted-foreground"}
            onClick={() => {
              setTab("chats");
              setPage(1);
            }}
          >
            {tt("nav.chats")}
          </Button>
          <Button
            variant="ghost"
            size="sm"
            className={tab === "background" ? "bg-secondary text-secondary-foreground" : "text-muted-foreground"}
            onClick={() => {
              setTab("background");
              setPage(1);
            }}
          >
            {tt("nav.group.backgroundTasks")}
          </Button>
        </div>
      </div>

      {error && (
        <Card className="border-destructive/40 bg-destructive/5">
          <CardContent className="pt-6">
            <p className="text-sm text-destructive">{error}</p>
          </CardContent>
        </Card>
      )}

      {visible.length === 0 ? (
        <div className="rounded-lg border border-border bg-card">
          <div className="flex flex-col items-center justify-center py-16">
            <div className="flex h-14 w-14 items-center justify-center rounded-2xl bg-primary/10 mb-4">
              {tab === "background" ? (
                <HeartPulseIcon className="h-7 w-7 text-primary" />
              ) : (
                <MessagesSquare className="h-7 w-7 text-primary" />
              )}
            </div>
            <p className="text-sm text-muted-foreground mb-1">
              {tab === "background" ? tt("agentChats.noBackground") : tt("agentChats.noChats")}
            </p>
            <p className="text-xs text-muted-foreground/60 mb-4">
              {tab === "background" ? tt("agentChats.noBackgroundDesc") : tt("agentChats.noChatsDesc")}
            </p>
            {tab === "chats" && (
              <Button
                variant="outline"
                size="sm"
                onClick={() => router.push(`/agents/${agentId}/chat/`)}
              >
                {tt("agentChats.startChat")}
              </Button>
            )}
          </div>
        </div>
      ) : (
        <>
          <div className="rounded-lg border border-border bg-card overflow-hidden">
            <Table className="table-fixed w-full">
              <TableHeader>
                <TableRow>
                  <TableHead>{tt("agentChats.colTitle")}</TableHead>
                  <TableHead className="hidden md:table-cell w-[120px]">{tt("agentChats.colChannel")}</TableHead>
                  <TableHead className="hidden sm:table-cell w-[160px]">{tt("agentChats.colCreated")}</TableHead>
                  <TableHead className="w-[100px] text-right">{tt("agentChats.colActions")}</TableHead>
                </TableRow>
              </TableHeader>
              <TableBody>
                {pageRows.map((s) => (
                  <TableRow
                    key={s.id}
                    className="cursor-pointer"
                    onClick={() =>
                      router.push(
                        `/agents/${agentId}/chat/${encodeURIComponent(
                          s.id,
                        )}/`,
                      )
                    }
                  >
                    <TableCell className="font-medium">
                      <div className="flex items-center gap-2 min-w-0">
                        {s.thumbnailUrl ? (
                          // eslint-disable-next-line @next/next/no-img-element
                          <img
                            src={s.thumbnailUrl}
                            alt=""
                            className="h-6 w-6 shrink-0 rounded object-cover"
                          />
                        ) : (
                          <ChannelIcon channel={s.channel} className="size-4 shrink-0 text-muted-foreground" />
                        )}
                        <span
                          className="truncate"
                          title={s.title || s.preview || s.id}
                        >
                          {s.title || s.preview || s.id}
                        </span>
                      </div>
                    </TableCell>
                    <TableCell className="hidden md:table-cell text-xs text-muted-foreground whitespace-nowrap">
                      <div className="flex items-center gap-1.5">
                        <ChannelIcon channel={s.channel} className="size-3.5 text-muted-foreground" />
                        <span>{channelLabel(s.channel)}</span>
                      </div>
                    </TableCell>
                    <TableCell className="hidden sm:table-cell text-xs tabular-nums text-muted-foreground whitespace-nowrap">
                      <span title={formatFullTime(s.createdAt, locale)}>{formatListTime(s.createdAt, locale) || "—"}</span>
                    </TableCell>
                    <TableCell className="text-right" onClick={(e) => e.stopPropagation()}>
                      <div className="flex justify-end gap-1">
                        <Button
                          size="icon"
                          variant="ghost"
                          onClick={() => {
                            pinChatSession(agentId, s.id, !s.pinned)
                              .then(() =>
                                setSessions((list) =>
                                  list.map((x) =>
                                    x.id === s.id ? { ...x, pinned: !s.pinned } : x,
                                  ),
                                ),
                              )
                              .catch((err) =>
                                window.alert(
                                  `Failed to pin chat: ${err instanceof Error ? err.message : String(err)}`,
                                ),
                              );
                          }}
                          title={s.pinned ? tt("common.unpin") : tt("common.pin")}
                        >
                          {s.pinned ? (
                            <PinOffIcon className="size-4" />
                          ) : (
                            <PinIcon className="size-4 text-muted-foreground" />
                          )}
                        </Button>
                        <Button
                          size="icon"
                          variant="ghost"
                          onClick={() => setEditTarget(s)}
                          title={tt("common.edit")}
                        >
                          <PencilIcon className="size-4" />
                        </Button>
                        <Button
                          size="icon"
                          variant="ghost"
                          className="text-destructive hover:text-destructive"
                          onClick={() => setDeleteTarget(s)}
                          title={tt("common.delete")}
                        >
                          <Trash2 className="size-4" />
                        </Button>
                      </div>
                    </TableCell>
                  </TableRow>
                ))}
              </TableBody>
            </Table>
          </div>

          {totalPages > 1 && (
            <div className="flex items-center justify-between text-sm">
              <span className="text-muted-foreground">
                               {tt("agentChats.range", { start: pageStart + 1, end: Math.min(pageStart + PAGE_SIZE, visible.length), total: visible.length })}
              </span>
              <div className="flex items-center gap-1">
                <Button
                  variant="outline"
                  size="icon"
                  onClick={() => setPage((p) => Math.max(1, p - 1))}
                  disabled={safePage <= 1}
                >
                  <ChevronLeft className="size-4" />
                </Button>
                <span className="px-3 text-muted-foreground">
                  {tt("agentChats.pageOf", { current: safePage, total: totalPages })}
                </span>
                <Button
                  variant="outline"
                  size="icon"
                  onClick={() => setPage((p) => Math.min(totalPages, p + 1))}
                  disabled={safePage >= totalPages}
                >
                  <ChevronRight className="size-4" />
                </Button>
              </div>
            </div>
          )}
        </>
      )}

      <EditTitleDialog
        target={editTarget}
        agentId={agentId}
        onClose={() => setEditTarget(null)}
        onSaved={() => {
          refresh();
          broadcastChange();
        }}
      />

      <AlertDialog
        open={!!deleteTarget}
        onOpenChange={(v) => !v && setDeleteTarget(null)}
      >
        <AlertDialogContent>
          <AlertDialogHeader>
            <AlertDialogTitle>{tt("agentChats.deleteChat")}</AlertDialogTitle>
            <AlertDialogDescription>
              {tt("chatActions.deleteConfirm", { title: deleteTarget?.title || deleteTarget?.preview || deleteTarget?.id || "" })}
            </AlertDialogDescription>
          </AlertDialogHeader>
          <AlertDialogFooter>
            <AlertDialogCancel>{tt("common.cancel")}</AlertDialogCancel>
            <AlertDialogAction
              onClick={async () => {
                if (!deleteTarget || !agentId) return;
                await deleteChatSession(agentId, deleteTarget.id);
                setDeleteTarget(null);
                refresh();
                broadcastChange();
              }}
              className="bg-destructive text-destructive-foreground hover:bg-destructive/90"
            >
              {tt("common.delete")}
            </AlertDialogAction>
          </AlertDialogFooter>
        </AlertDialogContent>
      </AlertDialog>
    </div>
  );
}

function EditTitleDialog({
  target,
  agentId,
  onClose,
  onSaved,
}: {
  target: Session | null;
  agentId: string;
  onClose: () => void;
  onSaved: () => void;
}) {
  const tt = useT();
  const [draft, setDraft] = useState("");
  const [saving, setSaving] = useState(false);

  useEffect(() => {
    setDraft(target?.title ?? target?.preview ?? "");
  }, [target]);

  if (!target) return null;

  const save = async () => {
    const next = draft.trim();
    if (!next || next === target.title) {
      onClose();
      return;
    }
    setSaving(true);
    try {
      await renameChatSession(agentId, target.id, next);
      onSaved();
    } finally {
      setSaving(false);
      onClose();
    }
  };

  return (
    <Dialog open={!!target} onOpenChange={(v) => !v && onClose()}>
      <DialogContent className="sm:max-w-md">
        <DialogHeader>
          <DialogTitle>{tt("agentChats.editChatTitle")}</DialogTitle>
          <DialogDescription>
            {tt("agentChats.editChatTitleDesc")}
          </DialogDescription>
        </DialogHeader>
        <Input
          autoFocus
          value={draft}
          onChange={(e) => setDraft(e.target.value)}
          onKeyDown={(e) => {
            // Skip Enter while a CJK IME composition is active — otherwise
            // selecting a candidate would submit the dialog prematurely.
            if (e.nativeEvent.isComposing || e.keyCode === 229) return;
            if (e.key === "Enter") {
              e.preventDefault();
              save();
            }
          }}
          placeholder={tt("agentChats.chatTitlePlaceholder")}
        />
        <DialogFooter>
          <Button variant="outline" onClick={onClose} disabled={saving}>
            {tt("common.cancel")}
          </Button>
          <Button onClick={save} disabled={saving || !draft.trim()}>
            {saving ? tt("common.saving") : tt("common.save")}
          </Button>
        </DialogFooter>
      </DialogContent>
    </Dialog>
  );
}
