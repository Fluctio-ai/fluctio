// /agents/<aid>/research/<rid> — research knowledge-map canvas (see
// specs/research-canvas/SPEC.md). The UI is the client component next to
// this file; this shell only exists so Next has a dynamic route to match.
//
// generateStaticParams: under output:'export' Next emits one .html per
// param tuple. We ship a single placeholder ("_") and rely on the Go
// SPA fallback to serve it for any concrete research id at runtime —
// the client page reads the real rid from usePathname().
import ResearchCanvasPage from "./canvas-page";

export async function generateStaticParams() {
  return [{ rid: "_" }];
}

export default function ResearchCanvasRoute() {
  return <ResearchCanvasPage />;
}
