// Brand asset paths copied to /public/channels/. Same set the
// dashboard's Channels page uses, so the sidebar / chats list and the
// connect dialog share one visual identity.
const ASSETS: Record<string, string> = {
  telegram: "/channels/telegram.svg",
  discord: "/channels/discord.svg",
  slack: "/channels/slack.svg",
  line: "/channels/line.png",
  feishu: "/channels/feishu.png",
  wechat: "/channels/wechat.svg",
  qq: "/channels/qq.svg",
};

// PUSH_CHANNELS is the ordered option list for IM push-channel selects —
// the single source of truth so a new channel adds its option once.
// (cards-settings-card still hardcodes its copy; converge when next
// touched.)
export const PUSH_CHANNELS = [
  { value: "wechat", label: "WeChat" },
  { value: "qq", label: "QQ" },
  { value: "telegram", label: "Telegram" },
  { value: "discord", label: "Discord" },
  { value: "slack", label: "Slack" },
  { value: "feishu", label: "Feishu" },
  { value: "line", label: "LINE" },
] as const;

// ChannelIcon renders the per-channel brand mark next to a chat title.
// Returns null for web / unknown channels — web is the default place a
// chat lives in this UI, so a generic globe glyph next to every web
// session adds noise without information. IM rows still get their
// brand mark to disambiguate.
//
// Images carry their own colors; we don't apply a text-* class. WeChat's
// source artwork is non-square (50×40) — object-contain letterboxes it
// inside the box, so it gets a small scale-up to land at visual parity
// with the square marks beside it.
export function ChannelIcon({
  channel,
  className = "size-4 shrink-0",
  wechatScale = true,
}: {
  channel?: string;
  className?: string;
  // wechatScale=false skips the 1.5× list-parity upscale — large watermark
  // usages already size the box up and don't need the extra magnification.
  wechatScale?: boolean;
}) {
  const src = channel ? ASSETS[channel] : undefined;
  if (!src) return null;
  const extra = channel === "wechat" && wechatScale ? "scale-150" : "";
  return (
    // eslint-disable-next-line @next/next/no-img-element
    <img
      src={src}
      alt={channel ?? ""}
      className={`${className} object-contain ${extra}`}
    />
  );
}

// channelLabel returns a human-readable name suitable for tooltips.
export function channelLabel(channel?: string): string {
  switch (channel) {
    case "telegram":
      return "Telegram";
    case "wechat":
      return "WeChat";
    case "line":
      return "LINE";
    case "discord":
      return "Discord";
    case "slack":
      return "Slack";
    case "feishu":
      return "Feishu";
    case "qq":
      return "QQ";
    case "heartbeat":
      return "Heartbeat";
    case "web":
    case "":
    case undefined:
      return "Web";
    default:
      return channel;
  }
}
