"use client";

// Research list page (specs/research-canvas/SPEC.md): master-detail at xl+
// — the shared ResearchListPane on the left, the canvas host (top bar /
// polling / spawn / stop / retry / drawer) on the right opened in place:
// picking a card sets local `selected` state, no route change. Below xl the
// list and the host take turns filling the width (a 280px list + a 380px
// card canvas do not fit a tablet together): picking a card shows the host
// full-width, the host's ArrowLeft clears the selection and brings the list
// back. Deep links still land on the [rid] route, which renders the same
// host. The pane collapses via the host top bar's chevron and its width is
// drag-resizable (pane-divider dialect, same as the article/cards views).

import { useState } from "react";
import { ResearchListPane } from "@/components/research-list";
import { ResearchCanvasHost } from "@/components/research-canvas-host";
import { CollapsiblePane } from "@/components/pane-divider";
import { useAgentIdFromURL } from "@/hooks/use-agent-id";
import { useT } from "@/lib/i18n";
import { usePageHeader } from "@/components/sidebar";
import { cn } from "@/lib/utils";

export default function ResearchListPage() {
  const agentId = useAgentIdFromURL();
  const t = useT();
  const [selected, setSelected] = useState<string | null>(null);
  const [listCollapsed, setListCollapsed] = useState(false);

  usePageHeader(
    <h1 className="text-sm font-semibold">{t("nav.research")}</h1>,
    [t("nav.research")],
  );

  return (
    <div className="flex h-[calc(100dvh-3rem)] overflow-hidden">
      <CollapsiblePane
        // The collapse toggle only exists in the host top bar, so the list
        // can only be collapsed while a research is open; with nothing
        // selected it must stay visible (also below xl).
        collapsed={selected ? listCollapsed : false}
        initial={280}
        min={220}
        max={480}
        className={cn(
          "border-r bg-muted/30 flex-col w-full xl:w-[var(--pane-lw)] xl:shrink-0 overflow-y-auto p-2",
          selected ? "hidden xl:flex" : "flex",
        )}
      >
        <ResearchListPane
          agentId={agentId}
          activeId={selected}
          onOpen={setSelected}
          onCreated={setSelected}
          onDeleted={(id) => setSelected((cur) => (cur === id ? null : cur))}
        />
      </CollapsiblePane>
      <div className="relative flex-1 min-w-0">
        {selected ? (
          <ResearchCanvasHost
            agentId={agentId}
            rid={selected}
            onDeleted={() => setSelected(null)}
            leftCollapsed={listCollapsed}
            onToggleLeft={() => setListCollapsed((v) => !v)}
          />
        ) : (
          <div className="hidden xl:flex h-full items-center justify-center text-sm text-muted-foreground">
            {t("research.selectHint")}
          </div>
        )}
      </div>
    </div>
  );
}
