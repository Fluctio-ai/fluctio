"use client";

import { useEffect, useState } from "react";
import { Download, FileText, Gauge, Loader2, Trash2 } from "lucide-react";
import { Button } from "@/components/ui/button";
import { Input } from "@/components/ui/input";
import {
  apiFetch,
  deleteDiagReport,
  diagReportDownloadUrl,
  fetchDiagCacheMetrics,
  generateDiagReport,
  type DiagCacheMetrics,
  type DiagReportEntry,
} from "@/lib/api";
import { useT } from "@/lib/i18n";
import { PageHeader, SettingsCard, CardHead, Field, NumberField, SettingsError } from "@/components/settings-ui";

// DiagReportPage is the manual error-report generator: it pulls recent failed
// LLM calls from llm_call_diag, has the default agent's LLM compose a
// structured Markdown report, and lists/downloads past reports. Backend lives
// at POST/GET /api/diag/reports (setup/handlers_diag.go).
export default function DiagReportPage() {
  const t = useT();
  const [days, setDays] = useState(3);
  const [agentId, setAgentId] = useState("");
  const [busy, setBusy] = useState(false);
  const [error, setError] = useState<string | null>(null);
  const [done, setDone] = useState(false);
  const [reports, setReports] = useState<DiagReportEntry[]>([]);
  const [listError, setListError] = useState<string | null>(null);
  const [deleting, setDeleting] = useState<string | null>(null);

  // C6 panel (拍板 2026-12-31): prompt-cache health over the same
  // days/agentId filter the report generator uses. Reloads when either
  // filter changes; failures surface inline without touching the report
  // list state.
  const [cacheMetrics, setCacheMetrics] = useState<DiagCacheMetrics | null>(null);
  const [cacheError, setCacheError] = useState<string | null>(null);
  const [cacheLoading, setCacheLoading] = useState(false);
  useEffect(() => {
    let alive = true;
    const controller = new AbortController();
    const timer = window.setTimeout(() => {
      setCacheLoading(true);
      setCacheError(null);
      fetchDiagCacheMetrics({ days, agentId, signal: controller.signal })
        .then((m) => {
          if (alive) setCacheMetrics(m);
        })
        .catch((e) => {
          if (alive) setCacheError(e instanceof Error ? e.message : String(e));
        })
        .finally(() => {
          if (alive) setCacheLoading(false);
        });
    }, 250);
    return () => {
      alive = false;
      controller.abort();
      window.clearTimeout(timer);
    };
  }, [days, agentId]);

  const refresh = () => {
    // Direct apiFetch (not listDiagReports) so a failure stays
    // distinguishable: the wrapper collapses HTTP errors (now a 403 for
    // non-admins) to [], which used to WIPE the current list and render a
    // fake "no reports" empty state — even after a successful
    // generate/delete whose follow-up refresh failed.
    apiFetch("/api/diag/reports")
      .then(async (res) => {
        const body = await res.json().catch(() => null);
        if (!res.ok) {
          setListError((body as { error?: string } | null)?.error || `HTTP ${res.status}`);
          return; // keep the list that's already on screen
        }
        setListError(null);
        setReports(Array.isArray(body?.reports) ? body.reports : []);
      })
      .catch((e) => setListError(e instanceof Error ? e.message : String(e)));
  };
  useEffect(refresh, []);

  const generate = async () => {
    setBusy(true);
    setError(null);
    setDone(false);
    try {
      const opts: { days: number; agentId?: string } = { days };
      if (agentId.trim()) opts.agentId = agentId.trim();
      await generateDiagReport(opts);
      setDone(true);
      refresh();
    } catch (e) {
      setError(e instanceof Error ? e.message : String(e));
    } finally {
      setBusy(false);
    }
  };

  const remove = async (name: string) => {
    if (!window.confirm(t("diag.confirmDelete"))) return;
    setDeleting(name);
    setError(null);
    try {
      await deleteDiagReport(name);
      refresh();
    } catch (e) {
      setError(e instanceof Error ? e.message : String(e));
    } finally {
      setDeleting(null);
    }
  };

  return (
    <div className="space-y-6">
      <PageHeader title={t("diag.title")} desc={t("diag.desc")} />

      <SettingsCard>
        <CardHead icon={Gauge} title={t("diag.cache.title")} />
        <p className="mt-2 text-sm text-muted-foreground">{t("diag.cache.desc")}</p>
        {cacheError && (
          <p className="mt-3 text-sm text-destructive" role="alert">
            {cacheError}
          </p>
        )}
        {cacheLoading ? (
          <Loader2 className="mt-3 h-4 w-4 animate-spin" />
        ) : cacheMetrics && cacheMetrics.calls > 0 ? (
          <div className="mt-4 grid gap-4 sm:grid-cols-3">
            <div>
              <p className="text-2xl font-semibold">
                {(cacheMetrics.cacheHitRatio * 100).toFixed(1)}%
              </p>
              <p className="text-xs text-muted-foreground">{t("diag.cache.ratio")}</p>
            </div>
            <div>
              <p className="text-2xl font-semibold">
                {Math.round(cacheMetrics.avgCacheCreation).toLocaleString()}
              </p>
              <p className="text-xs text-muted-foreground">{t("diag.cache.creation")}</p>
            </div>
            <div>
              <p className="text-2xl font-semibold">{cacheMetrics.calls}</p>
              <p className="text-xs text-muted-foreground">{t("diag.cache.calls")}</p>
            </div>
          </div>
        ) : (
          !cacheError && <p className="mt-3 text-sm text-muted-foreground">{t("diag.cache.empty")}</p>
        )}
      </SettingsCard>

      <SettingsCard className="space-y-4">
        <div className="grid gap-4 sm:grid-cols-[10rem_1fr_auto] sm:items-end">
          <Field label={t("diag.days")}>
            <NumberField value={days} onChange={setDays} min={1} max={30} disabled={busy} />
          </Field>
          <Field label={t("diag.agentFilter")}>
            <Input
              type="text"
              placeholder={t("diag.agentFilterPlaceholder")}
              value={agentId}
              onChange={(e) => setAgentId(e.target.value)}
              disabled={busy}
            />
          </Field>
          <Button onClick={generate} disabled={busy}>
            {busy ? (
              <Loader2 className="h-4 w-4 animate-spin" />
            ) : (
              <FileText className="h-4 w-4" />
            )}
            {busy ? t("diag.generating") : t("diag.generate")}
          </Button>
        </div>
        {error && <SettingsError>{error}</SettingsError>}
        {done && !error && (
          <p className="text-sm text-muted-foreground">{t("diag.generated")}</p>
        )}
        <p className="text-xs text-muted-foreground">{t("diag.note")}</p>
      </SettingsCard>

      <SettingsCard>
        <CardHead icon={FileText} title={t("diag.history")} />
        {listError && (
          <p className="mt-4 text-sm text-destructive" role="alert">
            Failed to load reports: {listError}
            <Button variant="ghost" size="sm" className="ml-2 h-6 text-xs" onClick={refresh}>
              Retry
            </Button>
          </p>
        )}
        {!listError && reports.length === 0 ? (
          <p className="mt-4 text-sm text-muted-foreground">{t("diag.empty")}</p>
        ) : (
          <ul className="mt-4 divide-y divide-border">
            {reports.map((r) => (
              <li
                key={r.name}
                className="flex items-center justify-between gap-3 py-2.5"
              >
                <div className="min-w-0">
                  <p className="text-sm font-mono truncate">{r.name}</p>
                  <p className="text-xs text-muted-foreground">
                    {new Date(r.time).toLocaleString()} ·{" "}
                    {Math.max(1, Math.round(r.size / 1024))} KB
                  </p>
                </div>
                <div className="flex items-center gap-2">
                  <Button
                    variant="outline"
                    onClick={() =>
                      window.open(
                        diagReportDownloadUrl(r.name),
                        "_blank",
                        "noopener,noreferrer",
                      )
                    }
                  >
                    <Download className="h-4 w-4" />
                    {t("diag.download")}
                  </Button>
                  <Button
                    variant="ghost"
                    onClick={() => remove(r.name)}
                    disabled={deleting === r.name}
                    className="text-muted-foreground hover:text-destructive"
                  >
                    {deleting === r.name ? (
                      <Loader2 className="h-4 w-4 animate-spin" />
                    ) : (
                      <Trash2 className="h-4 w-4" />
                    )}
                    {t("diag.delete")}
                  </Button>
                </div>
              </li>
            ))}
          </ul>
        )}
      </SettingsCard>
    </div>
  );
}
