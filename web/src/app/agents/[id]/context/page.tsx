"use client";

import { useCallback, useEffect, useRef, useState } from "react";
import { Badge } from "@/components/ui/badge";
import { Skeleton } from "@/components/ui/skeleton";
import { Input } from "@/components/ui/input";
import { Switch } from "@/components/ui/switch";
import {
  Select,
  SelectContent,
  SelectItem,
  SelectTrigger,
  SelectValue,
} from "@/components/ui/select";
import { Brain, Languages, Link2, MessageSquare, MessagesSquare, Puzzle, Archive, SlidersHorizontal } from "lucide-react";
import { getAgent, getAgentMemory, setAgentMemory, updateAgent, getCompactionPreview, listAgentChannels, type CompactionPreview, type AgentUpdatePayload } from "@/lib/api";
import { PageHeader, SettingsCard, CardHead, Field, DecimalInput, SaveStatus } from "@/components/settings-ui";
import { useAutoSave } from "@/hooks/use-auto-save";
import { useAgentIdFromURL } from "@/hooks/use-agent-id";
import { useAgentName } from "@/hooks/use-agent-name";
import { useT } from "@/lib/i18n";

// Per-agent Context page — one knob (mode), one extension point (plugins).
//
// "Context" rather than "Tools" because the page is really about how
// the LLM's context window gets assembled: which framework sections
// participate in the system prompt AND which built-in tools come
// along. Prompt Mode picks both in one go. There's no per-agent
// allowlist anymore — what each mode includes is documented inline
// next to the dropdown; for the live tool list at runtime, look at
// the agent's chat session (tool calls in the transcript) or the
// /api/agents/{id}/tools/registered endpoint.

type PromptModeValue = "" | "agent" | "chatbot" | "customize";

const MODE_LABEL_KEY: Record<string, string> = {
  agent: "context.modeAgent",
  chatbot: "context.modeChatbot",
  customize: "context.modeCustomize",
};

type GuidanceValue = "autonomous" | "guided";

const GUIDANCE_LABEL_KEY: Record<GuidanceValue, string> = {
  guided: "context.guidanceGuided",
  autonomous: "context.guidanceAutonomous",
};

export default function AgentContextPage() {
  const agentId = useAgentIdFromURL();
  const agentName = useAgentName(agentId);
  const t = useT();

  // "" = no override saved; runtime falls back to "agent".
  const [promptMode, setPromptMode] = useState<PromptModeValue>("");
  // guidance: "guided" (default, firm rules) vs "autonomous" (soft).
  // Backend "" is normalized to "guided" on load.
  const [guidance, setGuidance] = useState<GuidanceValue>("guided");
  // Per-agent multi-bubble toggle. Applies to every IM channel the
  // agent is bound to. False is the default; null on the wire is
  // treated as false here.
  const [splitReplies, setSplitReplies] = useState(false);
  const [splitRepliesSaving, setSplitRepliesSaving] = useState(false);
  // Per-agent auto-persist toggle. Off by default; null on the wire is
  // treated as false here. When on, every N turns the runtime fires an
  // LLM-driven distill pass that appends to USER.md / MEMORY.md.
  const [autoPersist, setAutoPersist] = useState(false);
  const [autoPersistSaving, setAutoPersistSaving] = useState(false);
  // Auto-title lives in memory.autoTitle (system-level), unlike the
  // agent-level toggles above. On = LLM summarises opening turns into
  // sessions.title.
  const [autoTitleEnabled, setAutoTitleEnabled] = useState(false);
  const [autoTitleModel, setAutoTitleModel] = useState("");
  const [autoTitleSaving, setAutoTitleSaving] = useState(false);
  const [sharedIdentity, setSharedIdentity] = useState(false);
  const [sharedIdentitySaving, setSharedIdentitySaving] = useState(false);
  // Default IM reply channel for proactive pushes when shared identity is
  // on. "" = no override saved → backend falls back to wechat. Options are
  // the agent's enabled channel types.
  const [sharedDefaultChannel, setSharedDefaultChannel] = useState("");
  const [sharedDefaultSaving, setSharedDefaultSaving] = useState(false);
  const [channelOptions, setChannelOptions] = useState<string[]>([]);
  // Per-agent default UI language for slash-command replies on IM
  // channels (web forwards its i18n locale per-request, IM can't).
  // "" = no override saved → runtime default (Chinese).
  const [language, setLanguage] = useState("");
  const [languageSaving, setLanguageSaving] = useState(false);
  // Compaction mode selector: "" = balanced (default), "conservative" /
  // "balanced" / "aggressive" = preset margins, "manual" = operator-set
  // fixed threshold. The radio value "manual" is a UI-only sentinel —
  // what actually gets saved is compactionMode="" + compactionThreshold>0.
  const [compactionPreview, setCompactionPreview] = useState<CompactionPreview | null>(null);
  const [compactionRadio, setCompactionRadio] = useState<string>("");
  const [compactionManual, setCompactionManual] = useState<string>("");
  const [compactionSaving, setCompactionSaving] = useState(false);
  // Generation + loop budgets. String state for the number inputs;
  // converted on save. "" = inherit agents.defaults → system default.
  const [maxTokens, setMaxTokens] = useState("");
  const [temperature, setTemperature] = useState("");
  const [maxToolIterations, setMaxIter] = useState("");
  // Last-good snapshot of the three budgets — the rollback target when an
  // auto-save fails (refetching the whole page would flash the skeleton
  // mid-edit).
  const genGoodRef = useRef({ mt: "", tp: "", it: "" });
  const [loading, setLoading] = useState(true);
  const [saving, setSaving] = useState(false);
  const [saved, setSaved] = useState(false);

  const fetchAll = useCallback(async () => {
    if (!agentId) return;
    setLoading(true);
    try {
      const agentRec = await getAgent(agentId).catch(() => null);
      const pm = agentRec?.promptMode || "";
      if (pm === "agent" || pm === "chatbot" || pm === "customize") {
        setPromptMode(pm);
      } else {
        setPromptMode("");
      }
      setGuidance(agentRec?.guidance === "autonomous" ? "autonomous" : "guided");
      setSplitReplies(agentRec?.splitReplies === true);
      setAutoPersist(agentRec?.autoPersist === true);
      setSharedIdentity(agentRec?.sharedIdentity === true);
      setSharedDefaultChannel(agentRec?.sharedDefaultChannel || "");
      // Bound+enabled channel types feed the default-channel dropdown.
      const chs = await listAgentChannels(agentId).catch(() => []);
      const seen = new Set<string>();
      for (const c of chs) {
        if (c.enabled && c.type) seen.add(c.type);
      }
      setChannelOptions([...seen].sort());
      const mem = await getAgentMemory(agentId).catch(() => null);
      const at = mem?.memory?.autoTitle;
      setAutoTitleEnabled(at?.enabled === true);
      setAutoTitleModel(at?.model || "");
      const lang = (agentRec?.config?.language as string) || "";
      setLanguage(lang === "en" || lang === "zh-CN" ? lang : "");
      const mt = agentRec?.maxTokens ? String(agentRec.maxTokens) : "";
      const tp = agentRec?.temperature ? String(agentRec.temperature) : "";
      const it = agentRec?.maxToolIterations ? String(agentRec.maxToolIterations) : "";
      setMaxTokens(mt);
      setTemperature(tp);
      setMaxIter(it);
      genGoodRef.current = { mt, tp, it };
      // Load compaction preview + derive the radio selection from the
      // saved state. If manualThreshold > 0, the "manual" radio is
      // selected and the input is pre-filled. Otherwise the saved mode
      // (or "" for balanced default) is selected.
      const cp = await getCompactionPreview(agentId).catch(() => null);
      setCompactionPreview(cp);
      if (cp) {
        if (cp.manualThreshold && cp.manualThreshold > 0) {
          setCompactionRadio("manual");
          setCompactionManual(String(cp.manualThreshold));
        } else {
          setCompactionRadio(cp.compactionMode || "balanced");
        }
      }
    } finally {
      setLoading(false);
    }
  }, [agentId]);

  useEffect(() => {
    fetchAll();
  }, [fetchAll]);

  const flashSaved = () => {
    setSaved(true);
    setTimeout(() => setSaved(false), 2000);
  };

  // Save the three generation/loop budgets together. Empty or non-positive
  // inputs clear the override (fall back to agents.defaults → system
  // default: auto model max output / 0.7 / 20). Throws on failure so the
  // auto-save hook can surface its error state and roll the fields back.
  const saveGeneration = async () => {
    const patch: AgentUpdatePayload = {};
    const mt = parseInt(maxTokens, 10);
    patch.maxTokens = Number.isFinite(mt) && mt > 0 ? mt : 0;
    const tp = parseFloat(temperature);
    patch.temperature = Number.isFinite(tp) && tp > 0 ? tp : 0;
    const it = parseInt(maxToolIterations, 10);
    patch.maxToolIterations = Number.isFinite(it) && it > 0 ? it : 0;
    const res = await updateAgent(agentId, patch);
    if (res?.error) throw new Error(res.error);
  };

  // Auto-save for the generation card — the only explicit-save holdout on
  // this page. Every other control here persists on change; now the three
  // budgets debounce-save on edit too, with the status surfacing in the
  // page header next to the toggles' flash.
  const {
    failed: genFailed,
    saved: genSaved,
    wrap: wrapGen,
  } = useAutoSave({
    loaded: !loading,
    save: saveGeneration,
    reload: () => {
      const g = genGoodRef.current;
      setMaxTokens(g.mt);
      setTemperature(g.tp);
      setMaxIter(g.it);
    },
    onSaved: () => {
      genGoodRef.current = { mt: maxTokens, tp: temperature, it: maxToolIterations };
    },
  });

  // Save memory.autoTitle (enabled + model). afterRounds / maxTries /
  // maxChars keep their defaults — only enabled + model are operator-
  // facing. Reads the current memory first so we don't clobber sibling
  // keys (wikiAutoGen, autoPersist, ...).
  const saveAutoTitle = async (patch: { enabled?: boolean; model?: string }) => {
    if (!agentId) return;
    const next = {
      enabled: patch.enabled ?? autoTitleEnabled,
      afterRounds: 3,
      model: patch.model ?? autoTitleModel,
    };
    setAutoTitleSaving(true);
    try {
      const cur = await getAgentMemory(agentId).catch(() => null);
      const base = cur?.memory || {};
      await setAgentMemory(agentId, { ...base, autoTitle: next });
      if (patch.enabled !== undefined) setAutoTitleEnabled(patch.enabled);
      if (patch.model !== undefined) setAutoTitleModel(patch.model);
      flashSaved();
    } finally {
      setAutoTitleSaving(false);
    }
  };

  const handlePromptModeChange = async (next: PromptModeValue) => {
    const prev = promptMode;
    setPromptMode(next);
    setSaving(true);
    try {
      await updateAgent(agentId, { promptMode: next });
      flashSaved();
    } catch {
      setPromptMode(prev);
    } finally {
      setSaving(false);
    }
  };

  const handleGuidanceChange = async (next: GuidanceValue) => {
    const prev = guidance;
    setGuidance(next);
    setSaving(true);
    try {
      await updateAgent(agentId, { guidance: next });
      flashSaved();
    } catch {
      setGuidance(prev);
    } finally {
      setSaving(false);
    }
  };

  // Optimistic toggle for splitReplies. No "inherit" state anymore —
  // system-level fallback was removed; false is the absolute default
  // when nothing is saved.
  const handleSplitRepliesChange = async (next: boolean) => {
    const prev = splitReplies;
    setSplitReplies(next);
    setSplitRepliesSaving(true);
    try {
      await updateAgent(agentId, { splitReplies: next });
      flashSaved();
    } catch {
      setSplitReplies(prev);
    } finally {
      setSplitRepliesSaving(false);
    }
  };

  // Optimistic toggle for autoPersist. Same shape as splitReplies; on
  // failure roll back. The runtime falls back to the system-scope
  // row (off unless one exists) when no per-agent override is saved.
  const handleAutoPersistChange = async (next: boolean) => {
    const prev = autoPersist;
    setAutoPersist(next);
    setAutoPersistSaving(true);
    try {
      await updateAgent(agentId, { autoPersist: next });
      flashSaved();
    } catch {
      setAutoPersist(prev);
    } finally {
      setAutoPersistSaving(false);
    }
  };

  const handleSharedIdentityChange = async (next: boolean) => {
    const prev = sharedIdentity;
    setSharedIdentity(next);
    setSharedIdentitySaving(true);
    try {
      await updateAgent(agentId, { sharedIdentity: next });
      flashSaved();
    } catch {
      setSharedIdentity(prev);
    } finally {
      setSharedIdentitySaving(false);
    }
  };

  // Default reply channel for proactive pushes. "default" is a UI-only
  // sentinel for "" (no override → backend wechat fallback) so the Select
  // always shows a concrete value. Same optimistic/rollback shape as the
  // toggles above.
  const handleSharedDefaultChannelChange = async (next: string | null) => {
    const value = !next || next === "__default__" ? "" : next;
    const prev = sharedDefaultChannel;
    setSharedDefaultChannel(value);
    setSharedDefaultSaving(true);
    try {
      await updateAgent(agentId, { sharedDefaultChannel: value });
      flashSaved();
    } catch {
      setSharedDefaultChannel(prev);
    } finally {
      setSharedDefaultSaving(false);
    }
  };

  // Reply language: "en" / "zh-CN". Drives slash-command reply language
  // on IM channels (web carries its own locale). Optimistic, rolls back
  // on failure — same shape as the toggles above.
  const handleLanguageChange = async (next: string) => {
    const prev = language;
    setLanguage(next);
    setLanguageSaving(true);
    try {
      await updateAgent(agentId, { language: next });
      flashSaved();
    } catch {
      setLanguage(prev);
    } finally {
      setLanguageSaving(false);
    }
  };

  // formatK renders a token count in a human-friendly way using the
  // "K" suffix, which is locale-neutral and readable in both EN/CJK.
  const formatK = (n: number): string => {
    if (n >= 1000) return `${Math.round(n / 1000)}K`;
    return String(n);
  };

  // handleCompactionRadioChange saves the mode immediately when a preset
  // is picked. "manual" is a UI-only sentinel that just expands the
  // input — no save happens until the user types a threshold.
  const handleCompactionRadioChange = async (next: string) => {
    if (next === compactionRadio) return;
    const prev = compactionRadio;
    setCompactionRadio(next);
    // "manual" doesn't save — just expands the input.
    if (next === "manual") return;
    setCompactionSaving(true);
    try {
      const mode = next === "balanced" ? "" : next;
      await updateAgent(agentId, { compactionMode: mode as "" | "conservative" | "balanced" | "aggressive", compactionThreshold: 0 });
      setCompactionManual("");
      flashSaved();
    } catch {
      setCompactionRadio(prev);
    } finally {
      setCompactionSaving(false);
    }
  };

  // handleCompactionManualSave fires on input blur — writes the fixed
  // threshold and clears the mode override. An empty input (NaN) is
  // treated as "no change" and skips the save entirely so we don't
  // clobber an already-saved mode with a 0 threshold.
  const handleCompactionManualSave = async () => {
    const parsed = parseInt(compactionManual, 10);
    if (isNaN(parsed)) return; // empty input — skip save
    const threshold = parsed < 0 ? 0 : parsed;
    setCompactionSaving(true);
    try {
      await updateAgent(agentId, { compactionMode: "", compactionThreshold: threshold });
      flashSaved();
    } catch {
      // Roll back is implicit — the radio stays where the user put it.
    } finally {
      setCompactionSaving(false);
    }
  };

  if (loading) {
    return (
      <div className="p-6 space-y-6 max-w-5xl mx-auto">
        <Skeleton className="h-10 w-48" />
        <Skeleton className="h-48 w-full" />
      </div>
    );
  }

  return (
    <div className="p-6 space-y-6 max-w-5xl mx-auto">
      <PageHeader
        title={t("context.title")}
        desc={t("context.subtitle", { name: agentName || t("context.thisAgent") })}
        actions={
          genFailed || saved || genSaved ? (
            <SaveStatus
              failed={genFailed}
              saved={saved || genSaved}
              failedLabel={t("common.saveFailed")}
              savedLabel={t("common.saved")}
            />
          ) : undefined
        }
      />

      {/* Prompt Mode */}
      <SettingsCard>
        <CardHead
          icon={MessageSquare}
          title={t("context.promptMode")}
          badge={
            promptMode === "" || promptMode === "agent" ? (
              <Badge variant="outline" className="text-2xs">
                {t("context.default")}
              </Badge>
            ) : (
              <Badge className="bg-primary/10 text-primary hover:bg-primary/10 text-2xs">
                {t(MODE_LABEL_KEY[promptMode])}
              </Badge>
            )
          }
        />
        <div className="mt-4">
          <Select
            value={promptMode || "agent"}
            onValueChange={(v: string | null) => {
              if (v === "agent" || v === "chatbot" || v === "customize") {
                handlePromptModeChange(v);
              }
            }}
            disabled={saving}
          >
            <SelectTrigger className="max-w-[240px]">
              {/* Explicit children override SelectValue's auto-extraction
                  from the active SelectItem — shadcn sometimes falls back
                  to rendering the raw `value` string. */}
              <SelectValue>{t(MODE_LABEL_KEY[promptMode || "agent"])}</SelectValue>
            </SelectTrigger>
            <SelectContent>
              <SelectItem value="agent">{t("context.modeAgent")}</SelectItem>
              <SelectItem value="chatbot">{t("context.modeChatbot")}</SelectItem>
              <SelectItem value="customize">{t("context.modeCustomize")}</SelectItem>
            </SelectContent>
          </Select>
        </div>
        <div className="mt-3 text-xs text-muted-foreground space-y-1.5">
          <div>
            <strong>{t("context.modeAgent")}</strong> — {t("context.agentDesc")}
          </div>
          <div>
            <strong>{t("context.modeChatbot")}</strong> — {t("context.chatbotDescP1")}{" "}
            <code className="text-2xs">image_gen</code>,{" "}
            <code className="text-2xs">tts</code>,{" "}
            <code className="text-2xs">write_file</code>,{" "}
            <code className="text-2xs">edit_file</code>{" "}
            {t("context.chatbotDescP2")}{" "}
            <code className="text-2xs">memory_search</code>{" "}
            {t("context.chatbotDescP3")}
          </div>
          <div>
            <strong>{t("context.modeCustomize")}</strong> — {t("context.customizeDesc")}
          </div>
        </div>
        <div className="mt-4 flex items-start gap-2 border-t border-border pt-3 text-xs text-muted-foreground">
          <Puzzle className="h-3.5 w-3.5 mt-0.5 shrink-0" />
          <span>
            {t("context.pluginToolsNote")}{" "}
            <code className="text-2xs">
              ~/.fluctio/plugins/fluctio-plugin-demo
            </code>{" "}
            {t("context.pluginToolsExample")}
          </span>
        </div>
      </SettingsCard>

      {/* Guidance: autonomous vs guided operational-constraint strength */}
      <SettingsCard>
        <CardHead
          icon={Brain}
          title={t("context.guidance")}
          badge={
            guidance === "guided" ? (
              <Badge variant="outline" className="text-2xs">
                {t("context.default")}
              </Badge>
            ) : (
              <Badge className="bg-primary/10 text-primary hover:bg-primary/10 text-2xs">
                {t("context.guidanceAutonomous")}
              </Badge>
            )
          }
          desc={t("context.guidanceDesc")}
        />
        <div className="mt-4">
          <Select
            value={guidance}
            onValueChange={(v: string | null) => {
              if (v === "autonomous" || v === "guided") {
                handleGuidanceChange(v);
              }
            }}
            disabled={saving}
          >
            <SelectTrigger className="max-w-[240px]">
              <SelectValue>{t(GUIDANCE_LABEL_KEY[guidance])}</SelectValue>
            </SelectTrigger>
            <SelectContent>
              <SelectItem value="guided">{t("context.guidanceGuided")}</SelectItem>
              <SelectItem value="autonomous">{t("context.guidanceAutonomous")}</SelectItem>
            </SelectContent>
          </Select>
        </div>
      </SettingsCard>

      {/* Generation + loop budgets — per-agent overrides for maxTokens,
          temperature, and the ReAct tool-iteration cap. Empty = inherit
          the system default (auto model max output / 0.7 / 20); the agent
          falls back to agents.defaults → system when an override is cleared. */}
      <SettingsCard>
        <CardHead
          icon={SlidersHorizontal}
          title={t("context.generation")}
          desc={t("context.generationDesc")}
        />
        <div className="mt-4 grid gap-4 sm:grid-cols-3">
          <Field label={t("context.maxTokens")} hint={t("context.maxTokensHint")}>
            <DecimalInput
              value={maxTokens}
              onChange={wrapGen(setMaxTokens)}
              placeholder="auto"
            />
          </Field>
          <Field label={t("context.temperature")} hint={t("context.temperatureHint")}>
            <DecimalInput
              value={temperature}
              onChange={wrapGen(setTemperature)}
              placeholder="0.7"
            />
          </Field>
          <Field label={t("context.maxIter")} hint={t("context.maxIterHint")}>
            <DecimalInput
              value={maxToolIterations}
              onChange={wrapGen(setMaxIter)}
              placeholder="20"
            />
          </Field>
        </div>
      </SettingsCard>

      {/* Reply language — IM channels can't forward the web client's
          i18n locale, so this per-agent default picks the language for
          slash-command replies (/usage /status /help …) there. */}
      <SettingsCard>
        <CardHead
          icon={Languages}
          title={t("context.replyLanguage")}
          desc={t("context.replyLanguageDesc")}
        />
        <div className="mt-4">
          <Select
            value={language || "zh-CN"}
            onValueChange={(v: string | null) => {
              if (v === "zh-CN" || v === "en") {
                handleLanguageChange(v);
              }
            }}
            disabled={languageSaving}
          >
            <SelectTrigger className="max-w-[240px]">
              <SelectValue>
                {language === "en" ? t("context.langEn") : t("context.langZh")}
              </SelectValue>
            </SelectTrigger>
            <SelectContent>
              <SelectItem value="zh-CN">{t("context.langZh")}</SelectItem>
              <SelectItem value="en">{t("context.langEn")}</SelectItem>
            </SelectContent>
          </Select>
        </div>
      </SettingsCard>

      {/* Multi-bubble replies — applies to every IM channel. Lives here
          rather than in the Channels tab because it's a property of how
          the LLM communicates, not of the channel binding. */}
      <SettingsCard>
        <CardHead
          icon={MessagesSquare}
          title={t("context.multiBubble")}
          desc={t("context.splitRepliesDesc")}
          control={
            <Switch
              checked={splitReplies}
              onCheckedChange={handleSplitRepliesChange}
              disabled={splitRepliesSaving}
              aria-label={t("context.multiBubble")}
            />
          }
        />
      </SettingsCard>

      {/* Auto-remember chatter — lives here because it's about how the
          agent retains context across turns / sessions, parallel to how
          Multi-bubble is about how it emits replies. */}
      <SettingsCard>
        <CardHead
          icon={Brain}
          title={t("context.autoPersist")}
          desc={
            <>
              {t("context.autoPersistDescP1")}{" "}
              <code className="text-2xs">write_file</code> /{" "}
              <code className="text-2xs">edit_file</code>{" "}
              {t("context.autoPersistDescP2")}
            </>
          }
          control={
            <Switch
              checked={autoPersist}
              onCheckedChange={handleAutoPersistChange}
              disabled={autoPersistSaving}
              aria-label={t("context.autoPersist")}
            />
          }
        />
      </SettingsCard>

      {/* Auto-title: LLM summarises opening turns into sessions.title */}
      <SettingsCard>
        <CardHead
          icon={MessageSquare}
          title={t("context.autoTitle")}
          desc={t("context.autoTitleDesc")}
          control={
            <Switch
              checked={autoTitleEnabled}
              onCheckedChange={(v) => saveAutoTitle({ enabled: v })}
              disabled={autoTitleSaving}
              aria-label={t("context.autoTitle")}
            />
          }
        />
        {autoTitleEnabled && (
          <div className="mt-4 border-t border-border pt-4">
            <Field
              label={t("context.autoTitleModel")}
              htmlFor="auto-title-model"
              hint={t("context.autoTitleModelHint")}
            >
              <Input
                id="auto-title-model"
                placeholder={t("context.autoTitleModelPlaceholder")}
                value={autoTitleModel}
                onChange={(e) => setAutoTitleModel(e.target.value)}
                onBlur={() => saveAutoTitle({ model: autoTitleModel })}
                disabled={autoTitleSaving}
              />
            </Field>
          </div>
        )}
      </SettingsCard>

      {/* Shared identity across channels */}
      <SettingsCard>
        <CardHead
          icon={Link2}
          title={t("context.sharedIdentity")}
          desc={t("context.sharedIdentityDesc")}
          control={
            <Switch
              checked={sharedIdentity}
              onCheckedChange={handleSharedIdentityChange}
              disabled={sharedIdentitySaving}
              aria-label={t("context.sharedIdentity")}
            />
          }
        />
        {sharedIdentity && (
          <div className="mt-4 border-t border-border pt-4">
            <Field
              label={t("context.sharedDefaultChannel")}
              htmlFor="shared-default-channel"
              hint={t("context.sharedDefaultChannelHint")}
            >
              <Select
                value={sharedDefaultChannel || "__default__"}
                onValueChange={handleSharedDefaultChannelChange}
                disabled={sharedDefaultSaving}
              >
                <SelectTrigger id="shared-default-channel" className="w-full sm:w-64">
                  <SelectValue>
                    {sharedDefaultChannel
                      ? channelOptions.includes(sharedDefaultChannel)
                        ? t(`channels.${sharedDefaultChannel}`)
                        : sharedDefaultChannel
                      : t("context.sharedDefaultChannelAuto")}
                  </SelectValue>
                </SelectTrigger>
                <SelectContent>
                  <SelectItem value="__default__">{t("context.sharedDefaultChannelAuto")}</SelectItem>
                  {channelOptions.map((c) => (
                    <SelectItem key={c} value={c}>
                      {t(`channels.${c}`)}
                    </SelectItem>
                  ))}
                </SelectContent>
              </Select>
            </Field>
          </div>
        )}
      </SettingsCard>

      {/* Compaction threshold mode selector — three presets + custom.
          Each preset shows the estimated trigger threshold derived from
          the agent model's context window. When the model is off-table
          (contextWindow=0), thresholds are floored at 1000 and we show
          an "unknown window" hint instead of misleading large numbers. */}
      <SettingsCard>
        <CardHead
          icon={Archive}
          title={t("context.compaction")}
          desc={t("context.compactionDesc")}
        />
        {compactionPreview?.contextWindow === 0 ? (
          <p className="mt-4 text-xs italic text-muted-foreground">
            {t("context.compactionUnknownWindow")}
          </p>
        ) : (
          <div className="mt-4 space-y-2">
            {([
              { value: "conservative", label: t("context.compactionConservative"), desc: t("context.compactionConservativeDesc") },
              { value: "balanced", label: t("context.compactionBalanced"), desc: t("context.compactionBalancedDesc") },
              { value: "aggressive", label: t("context.compactionAggressive"), desc: t("context.compactionAggressiveDesc") },
            ] as const).map((opt) => (
              <label
                key={opt.value}
                className={`flex items-start gap-3 p-3 rounded-md border cursor-pointer transition-colors ${
                  compactionRadio === opt.value
                    ? "border-primary bg-primary/5"
                    : "border-border hover:bg-muted/50"
                }`}
              >
                <input
                  type="radio"
                  name="compaction-mode"
                  value={opt.value}
                  checked={compactionRadio === opt.value}
                  onChange={() => handleCompactionRadioChange(opt.value)}
                  disabled={compactionSaving}
                  className="mt-0.5"
                />
                <div className="flex-1 min-w-0">
                  <div className="flex items-center gap-2">
                    <span className="text-sm font-medium">{opt.label}</span>
                    {opt.value === "balanced" && (compactionRadio === "" || compactionRadio === "balanced") && (
                      <Badge variant="outline" className="text-2xs">
                        {t("context.compactionDefault")}
                      </Badge>
                    )}
                    {compactionPreview && (
                      <span className="text-xs text-muted-foreground">
                        {t("context.compactionEstimate", { tokens: formatK(compactionPreview.modes[opt.value]) })}
                      </span>
                    )}
                  </div>
                  <p className="text-xs text-muted-foreground mt-0.5">{opt.desc}</p>
                </div>
              </label>
            ))}
            {/* Manual threshold — UI-only "manual" sentinel radio.
                Selecting it expands the input; the actual save fires on
                blur with compactionThreshold>0 + compactionMode="". */}
            <label
              className={`flex items-start gap-3 p-3 rounded-md border cursor-pointer transition-colors ${
                compactionRadio === "manual"
                  ? "border-primary bg-primary/5"
                  : "border-border hover:bg-muted/50"
              }`}
            >
              <input
                type="radio"
                name="compaction-mode"
                value="manual"
                checked={compactionRadio === "manual"}
                onChange={() => handleCompactionRadioChange("manual")}
                disabled={compactionSaving}
                className="mt-0.5"
              />
              <div className="flex-1 min-w-0">
                <div className="flex items-center gap-2">
                  <span className="text-sm font-medium">{t("context.compactionManual")}</span>
                  {compactionPreview?.manualThreshold && compactionPreview.manualThreshold > 0 && (
                    <span className="text-xs text-muted-foreground">
                      {t("context.compactionEstimate", { tokens: formatK(compactionPreview.manualThreshold) })}
                    </span>
                  )}
                </div>
                <p className="text-xs text-muted-foreground mt-0.5">{t("context.compactionManualDesc")}</p>
                {compactionRadio === "manual" && (
                  <div className="mt-2 space-y-1">
                    <DecimalInput
                      placeholder={t("context.compactionManualPlaceholder")}
                      value={compactionManual}
                      onChange={setCompactionManual}
                      onBlur={handleCompactionManualSave}
                      disabled={compactionSaving}
                      className="max-w-[200px]"
                    />
                    <p className="text-xs text-muted-foreground">{t("context.compactionManualHint")}</p>
                  </div>
                )}
              </div>
            </label>
          </div>
        )}
      </SettingsCard>
    </div>
  );
}
