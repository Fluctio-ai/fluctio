"use client";

// Research canvas page (route shell in page.tsx): xl+ master-detail shared
// with the list page; below xl the host takes the full width (see page.tsx
// for the breakpoint rationale). All behaviour lives in
// ResearchCanvasHost; this shell only parses the real rid from the reactive
// pathname (ChatScreen dialect — useParams() only sees the build-time "_"
// placeholder on a cold load of the SPA-fallback-served page; "_" means
// "no research").

import { useState } from "react";
import { usePathname, useRouter } from "next/navigation";
import { useAgentIdFromURL } from "@/hooks/use-agent-id";
import { ResearchListPane } from "@/components/research-list";
import { ResearchCanvasHost } from "@/components/research-canvas-host";
import { CollapsiblePane } from "@/components/pane-divider";

export default function ResearchCanvasPage() {
  const agentId = useAgentIdFromURL();
  const router = useRouter();
  const pathname = usePathname();
  const ridRaw = pathname.match(/^\/agents\/[^/]+\/research\/([^/]+)/)?.[1] ?? "";
  const rid = ridRaw && ridRaw !== "_" ? ridRaw : "";
  const [listCollapsed, setListCollapsed] = useState(false);

  return (
    <div className="relative flex h-[calc(100dvh-3rem)] overflow-hidden">
      <CollapsiblePane
        collapsed={listCollapsed}
        initial={280}
        min={220}
        max={480}
        className="border-r bg-muted/30 flex-col w-full xl:w-[var(--pane-lw)] xl:shrink-0 overflow-y-auto p-2 hidden xl:flex"
      >
        <ResearchListPane
          agentId={agentId}
          activeId={rid || null}
          onDeleted={() => router.push(`/agents/${agentId}/research/`)}
        />
      </CollapsiblePane>
      <ResearchCanvasHost
        agentId={agentId}
        rid={rid}
        onDeleted={() => router.push(`/agents/${agentId}/research/`)}
        leftCollapsed={listCollapsed}
        onToggleLeft={() => setListCollapsed((v) => !v)}
      />
    </div>
  );
}
