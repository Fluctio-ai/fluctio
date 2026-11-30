"use client";

// PaneDivider + usePaneResize — the shared left-pane resize control for
// the master-detail views (articles, cards, diary, research). The hook
// drives a CSS variable on the pane element it is handed: during the drag
// it writes the variable directly (no per-move re-render of the whole
// view), and drag end commits the final width into state so the next
// render agrees with the DOM. Pointer listeners attach to the document so
// the drag keeps tracking when the cursor leaves the thin handle, and
// detach on pointerup AND pointercancel (a cancelled drag — tab switch,
// alt-tab — must not leave the body cursor/selection locked).

import { useCallback, useRef, useState, type CSSProperties, type ReactNode } from "react";
import type { PointerEvent as ReactPointerEvent, RefObject } from "react";
import { cn } from "@/lib/utils";

export function usePaneResize(
  paneRef: RefObject<HTMLElement | null>,
  initial: number,
  min: number,
  max: number,
  // varName: the CSS variable the drag drives (panes consume it via
  // w-[var(--pane-lw)]); anchor "right" inverts the delta for right-docked
  // panels resized from their left edge (dragging left grows them).
  opts?: { varName?: string; anchor?: "left" | "right" },
) {
  const varName = opts?.varName ?? "--pane-lw";
  const anchor = opts?.anchor ?? "left";
  const [width, setWidth] = useState(initial);
  const startDrag = useCallback(
    (e: ReactPointerEvent) => {
      e.preventDefault();
      const el = paneRef.current;
      const startX = e.clientX;
      // Measure the live width instead of trusting state: the pane may
      // have been resized by a window change since the last commit.
      const startWidth = el ? el.getBoundingClientRect().width : width;
      const clamp = (w: number) => Math.min(max, Math.max(min, w));
      let last = clamp(startWidth);
      const move = (ev: PointerEvent) => {
        const delta = anchor === "left" ? ev.clientX - startX : startX - ev.clientX;
        last = clamp(startWidth + delta);
        el?.style.setProperty(varName, `${last}px`);
      };
      const finish = () => {
        document.removeEventListener("pointermove", move);
        document.removeEventListener("pointerup", finish);
        document.removeEventListener("pointercancel", finish);
        document.body.style.cursor = "";
        document.body.style.userSelect = "";
        setWidth(last);
      };
      document.addEventListener("pointermove", move);
      document.addEventListener("pointerup", finish);
      document.addEventListener("pointercancel", finish);
      document.body.style.cursor = "col-resize";
      document.body.style.userSelect = "none";
    },
    [paneRef, width, min, max, varName, anchor],
  );
  return { width, startDrag };
}

// PaneDivider is the thin drag handle between the list pane and the detail
// pane; desktop only — mobile uses the stacked master-detail.
export function PaneDivider({
  onPointerDown,
  className,
}: {
  onPointerDown: (e: ReactPointerEvent) => void;
  className?: string;
}) {
  return (
    <div
      onPointerDown={onPointerDown}
      className={cn("hidden md:block w-1 shrink-0 cursor-col-resize hover:bg-primary/40 transition-colors", className)}
    />
  );
}

// CollapsiblePane is the pane shell the research master-detail pages share:
// a left pane whose width the PaneDivider drags (usePaneResize above), and
// which disappears entirely when collapsed (the host top bar's chevron
// owns the collapse toggle). Owns the ref/hook/var plumbing so the page
// shells stay free of lockstep magic numbers.
export function CollapsiblePane({
  collapsed,
  initial,
  min,
  max,
  className,
  children,
}: {
  collapsed: boolean;
  initial: number;
  min: number;
  max: number;
  className?: string;
  children: ReactNode;
}) {
  const paneRef = useRef<HTMLDivElement>(null);
  const { width, startDrag } = usePaneResize(paneRef, initial, min, max);
  if (collapsed) return null;
  return (
    <>
      <div
        ref={paneRef}
        style={{ "--pane-lw": `${width}px` } as CSSProperties}
        className={className}
      >
        {children}
      </div>
      <PaneDivider onPointerDown={startDrag} />
    </>
  );
}
