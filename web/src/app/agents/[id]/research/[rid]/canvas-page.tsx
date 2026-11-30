"use client";

// Research canvas page (route shell in page.tsx): master-detail layout —
// the shared ResearchListPane on the left, the canvas host (top bar /
// polling / spawn / stop / retry / drawer) on the right. Below md the
// list hides and the host's ArrowLeft covers back-navigation. All canvas
// behaviour lives in ResearchCanvasHost; this shell only parses the real
// rid from the reactive pathname (ChatScreen dialect — useParams() only
// sees the build-time "_" placeholder on a cold load of the
// SPA-fallback-served page; "_" means "no research").

import type { CSSProperties } from "react";
import { usePathname, useRouter } from "next/navigation";
import { useAgentIdFromURL } from "@/hooks/use-agent-id";
import { ResearchListPane } from "@/components/research-list";
import { ResearchCanvasHost } from "@/components/research-canvas-host";

export default function ResearchCanvasPage() {
  const agentId = useAgentIdFromURL();
  const router = useRouter();
  const pathname = usePathname();
  const ridRaw = pathname.match(/^\/agents\/[^/]+\/research\/([^/]+)/)?.[1] ?? "";
  const rid = ridRaw && ridRaw !== "_" ? ridRaw : "";

  return (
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
      <ResearchCanvasHost
        agentId={agentId}
        rid={rid}
        onDeleted={() => router.push(`/agents/${agentId}/research/`)}
      />
    </div>
  );
}
