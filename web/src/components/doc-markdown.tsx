import { memo, type ReactNode } from "react";
import ReactMarkdown, { type Components } from "react-markdown";
import remarkGfm from "remark-gfm";
import remarkBreaks from "remark-breaks";
import { cn } from "@/lib/utils";
import { ExternalAnchor } from "@/components/markdown-link";

// KB reading surfaces (articles / notes / flash / wiki) share one heading
// ladder: h1 22px → h6 13px, all weight 600, h1 capped at ~1.6× the 14px
// body — hierarchy reads through weight, not size screams (DESIGN.md §3).
// Kept separate from chat-markdown's PROSE_CLASS on purpose: chat is the
// compact 13.5px column, this is the document-density column.
export const DOC_PROSE_CLASS =
  "prose prose-sm dark:prose-invert max-w-none " +
  "prose-headings:font-semibold prose-headings:mt-4 prose-headings:mb-1.5 " +
  "prose-h1:text-[1.375rem] prose-h2:text-lg prose-h3:text-base " +
  "prose-h4:text-[0.9375rem] prose-h5:text-sm prose-h6:text-[0.8125rem]";

// Hoisted so ReactMarkdown's plugin list keeps a stable identity across
// renders (memoized callers below then skip re-parsing unchanged text).
const MD_PLUGINS = [remarkGfm, remarkBreaks];

// Plain document render — markdown in, styled prose out. Callers can pass
// react-markdown components overrides (the article view demotes 来源
// headings); heavier customization (the wiki's wiki-link anchors) still
// renders its own ReactMarkdown on DOC_PROSE_CLASS.
// muted retints body/headings to muted-foreground (secondary content like
// source excerpts) — the named variant keeps the typography plugin's
// CSS-var mechanism out of call sites.
export const DocMarkdown = memo(function DocMarkdown({
  text,
  className,
  components,
  muted,
}: {
  text: string;
  className?: string;
  components?: Components;
  muted?: boolean;
}) {
  return (
    <div
      className={cn(
        DOC_PROSE_CLASS,
        muted && "[--tw-prose-body:var(--color-muted-foreground)] [--tw-prose-headings:var(--color-muted-foreground)]",
        className,
      )}
    >
      <ReactMarkdown remarkPlugins={MD_PLUGINS} components={components}>
        {text}
      </ReactMarkdown>
    </div>
  );
});

// Compact list rows and chips parse inline markdown only: block wrappers
// flatten, headings become small bold spans, images collapse to alt text,
// and links don't bubble into the row's click handler.
const flatten = ({ children }: { children?: ReactNode }) => <>{children}</>;
const inlineHeading = ({ children }: { children?: ReactNode }) => (
  <span className="font-semibold">{children}</span>
);
const INLINE_MD_COMPONENTS: Components = {
  p: flatten,
  h1: inlineHeading,
  h2: inlineHeading,
  h3: inlineHeading,
  h4: inlineHeading,
  h5: inlineHeading,
  h6: inlineHeading,
  ul: flatten,
  ol: flatten,
  li: flatten,
  blockquote: flatten,
  pre: flatten,
  img: ({ alt }) => <>{alt ?? ""}</>,
  input: () => null,
  a: ({ children, href }) => (
    <ExternalAnchor href={href} onClick={(e) => e.stopPropagation()}>
      {children}
    </ExternalAnchor>
  ),
};

export const InlineMarkdown = memo(function InlineMarkdown({
  text,
  className,
}: {
  text: string;
  className?: string;
}) {
  return (
    <span className={cn("break-words [&_a]:underline [&_code]:rounded-sm [&_code]:bg-current/10 [&_code]:px-0.5", className)}>
      <ReactMarkdown remarkPlugins={MD_PLUGINS} components={INLINE_MD_COMPONENTS}>
        {text}
      </ReactMarkdown>
    </span>
  );
});
