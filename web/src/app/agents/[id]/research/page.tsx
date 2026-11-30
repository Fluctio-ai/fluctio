"use client";

// Research list page (specs/research-canvas/SPEC.md): standalone full-page
// render of the shared ResearchListPane (form + card list). The canvas page
// embeds the same pane as its left column (workflows master-detail
// dialect) — this page remains for direct hits on /research and as the
// ArrowLeft / delete-redirect target.

import { ResearchListPane } from "@/components/research-list";
import { useAgentIdFromURL } from "@/hooks/use-agent-id";
import { useT } from "@/lib/i18n";
import { usePageHeader } from "@/components/sidebar";

export default function ResearchListPage() {
  const agentId = useAgentIdFromURL();
  const t = useT();

  usePageHeader(
    <h1 className="text-sm font-semibold">{t("nav.research")}</h1>,
    [t("nav.research")],
  );

  return (
    <div className="h-full overflow-y-auto p-3 space-y-3">
      <ResearchListPane agentId={agentId} activeId={null} onDeleted={() => {}} />
    </div>
  );
}
