"use client";

// Research list page (specs/research-canvas/SPEC.md): master-detail — the
// shared ResearchListPane on the left, the canvas host (top bar / polling
// / spawn / stop / retry / drawer) on the right opened in place: picking
// a card sets local `selected` state, no route change. Deep links still
// land on the [rid] route, which renders the same host. Below md the left
// pane hides while a research is open — the host's ArrowLeft clears the
// selection and brings the full-width list back; with nothing selected
// the list itself fills the width.

import { useState, type CSSProperties } from "react";
import { ResearchListPane } from "@/components/research-list";
import { ResearchCanvasHost } from "@/components/research-canvas-host";
import { useAgentIdFromURL } from "@/hooks/use-agent-id";
import { useT } from "@/lib/i18n";
import { usePageHeader } from "@/components/sidebar";
import { cn } from "@/lib/utils";

export default function ResearchListPage() {
  const agentId = useAgentIdFromURL();
  const t = useT();
  const [selected, setSelected] = useState<string | null>(null);

  usePageHeader(
    <h1 className="text-sm font-semibold">{t("nav.research")}</h1>,
    [t("nav.research")],
  );

  return (
    <div className="flex h-[calc(100dvh-3rem)] overflow-hidden">
      <div
        style={{ "--pane-lw": "280px" } as CSSProperties}
        className={cn(
          "border-r bg-muted/30 flex-col w-full md:w-[var(--pane-lw)] md:shrink-0 overflow-y-auto p-2",
          selected ? "hidden md:flex" : "flex",
        )}
      >
        <ResearchListPane
          agentId={agentId}
          activeId={selected}
          onOpen={setSelected}
          onCreated={setSelected}
          onDeleted={(id) => setSelected((cur) => (cur === id ? null : cur))}
        />
      </div>
      <div className="relative flex-1 min-w-0">
        {selected ? (
          <ResearchCanvasHost
            agentId={agentId}
            rid={selected}
            onDeleted={() => setSelected(null)}
          />
        ) : (
          <div className="hidden md:flex h-full items-center justify-center text-sm text-muted-foreground">
            {t("research.selectHint")}
          </div>
        )}
      </div>
    </div>
  );
}
