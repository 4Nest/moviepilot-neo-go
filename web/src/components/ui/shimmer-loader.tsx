"use client";

import type { CSSProperties, ReactNode } from "react";

/*
 * Shimmer Loader – loading states with a soft light sweep, in a single self-contained file.
 * Skeleton draws placeholder blocks; the highlight is pinned to the viewport (background-attachment: fixed),
 * so every skeleton on the page shares one sweep that travels across them together. ShimmerText runs a
 * highlight band through the letters of a label, like an AI "Thinking…" state. The styles are injected below.
 */

export type SkeletonProps = {
  /** Width – a number is px, a string any CSS length; defaults to 100% */
  width?: number | string;
  /** Height – a number is px, a string any CSS length; defaults to 12px */
  height?: number | string;
  /** Corner radius; defaults to 6px */
  radius?: number | string;
  /** Round shape, e.g. for avatars – uses width for both sides */
  circle?: boolean;
  className?: string;
  style?: CSSProperties;
};

export type ShimmerTextProps = {
  children: ReactNode;
  /** Seconds for one pass of the highlight */
  duration?: number;
  className?: string;
};

const len = (v: number | string | undefined) => (typeof v === "number" ? `${v}px` : v);

const Style = () => (
  <style href="ui-shimmer-loader" precedence="default">
    {`@layer properties, theme, base, aui, components, utilities;\n@layer aui {\n${css}\n}`}
  </style>
);

export function Skeleton({ width, height, radius, circle, className, style }: SkeletonProps) {
  const w = len(width);
  return (
    <>
      <Style />
      <span
        className={["ui-shm", className].filter(Boolean).join(" ")}
        aria-hidden="true"
        style={{
          flexShrink: circle || typeof width === "number" ? 0 : undefined,
          width: w,
          height: circle ? (w ?? len(height)) : len(height),
          borderRadius: circle ? "50%" : len(radius),
          ...style,
        }}
      />
    </>
  );
}

export function ShimmerText({ children, duration = 2, className }: ShimmerTextProps) {
  return (
    <>
      <Style />
      <span
        className={["ui-shm-text", className].filter(Boolean).join(" ")}
        style={{ "--ui-shm-text-dur": `${duration}s` } as CSSProperties}
      >
        {children}
      </span>
    </>
  );
}

/* ---------- Styles ---------- */

const css = /* css */ `
.ui-shm,
.ui-shm-text {
  --ui-shm-base: var(--tile-bg, #ececec);
  --ui-shm-glow: rgba(255, 255, 255, 0.55);
  --ui-shm-text: #a3a3a3;
  --ui-shm-text-glow: #ffffff;
  --ui-shm-dur: 1.8s;
}

/* Skeleton: pure GPU-composited transform sweep (zero background-attachment:fixed / main-thread repaint) */
.ui-shm {
  position: relative;
  display: block;
  overflow: hidden;
  contain: paint;
  /* Fixed sizes keep their size in a row; a % width shrinks to the room that's left */
  flex: 0 1 auto;
  min-width: 0;
  width: 100%;
  height: 12px;
  max-width: 100%;
  border-radius: 6px;
  background-color: var(--ui-shm-base);
}
.ui-shm::after {
  content: "";
  position: absolute;
  inset: 0;
  background-image: linear-gradient(
    100deg,
    transparent 15%,
    var(--ui-shm-glow) 50%,
    transparent 85%
  );
  transform: translate3d(-100%, 0, 0);
  animation: ui-shm-sweep var(--ui-shm-dur) cubic-bezier(0.4, 0, 0.2, 1) infinite;
  pointer-events: none;
}
@keyframes ui-shm-sweep {
  from { transform: translate3d(-100%, 0, 0); }
  to { transform: translate3d(100%, 0, 0); }
}

/* Text: a highlight band runs through the letters */
.ui-shm-text {
  display: inline-block;
  color: var(--ui-shm-text);
  background-image: linear-gradient(
    90deg,
    var(--ui-shm-text) 0%,
    var(--ui-shm-text) 40%,
    var(--ui-shm-text-glow) 50%,
    var(--ui-shm-text) 60%,
    var(--ui-shm-text) 100%
  );
  background-size: 300% 100%;
  background-position: 100% 0;
  -webkit-background-clip: text;
  background-clip: text;
  -webkit-text-fill-color: transparent;
  animation: ui-shm-text var(--ui-shm-text-dur, 2s) linear infinite;
}
@keyframes ui-shm-text {
  from { background-position: 100% 0; }
  to { background-position: 0% 0; }
}

@media (prefers-reduced-motion: reduce) {
  .ui-shm::after { animation: none; display: none; }
  .ui-shm-text { animation: none; background-image: none; -webkit-text-fill-color: currentColor; }
}

/* Dark mode: follows a .dark class or data-theme="dark" on any ancestor, e.g. <html> */
:where(.dark, [data-theme="dark"]) .ui-shm,
:where(.dark, [data-theme="dark"]) .ui-shm-text {
  --ui-shm-base: var(--tile-bg, #1c1f26);
  --ui-shm-glow: rgba(255, 255, 255, 0.065);
  --ui-shm-text: #6e6e73;
  --ui-shm-text-glow: #f5f5f5;
}
`;
