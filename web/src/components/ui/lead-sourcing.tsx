"use client";

import { useId, useSyncExternalStore } from "react";

/*
 * Lead Sourcing – a small card illustration, in a single self-contained file.
 * An Apple TV+ tile in the middle, connected to Netflix on the left and Bilibili on the right,
 * with four empty tiles fading out around it. A colored shine runs along the connecting line.
 * The artwork is drawn on a 320 × 240 viewBox inside a 3 : 2 frame.
 */

export type LeadSourcingProps = {
  className?: string;
  /** Accessible description of the scene */
  label?: string;
};

/** Diagonal tiles: corner, x, y and the inner corner they fade out from */
const TILES = [
  ["tl", 67, 27, 117, 77],
  ["tr", 203, 27, 203, 77],
  ["bl", 67, 163, 117, 163],
  ["br", 203, 163, 203, 163],
] as const;

export function LeadSourcing({
  className,
  label = "聚合 Netflix、Apple TV+ 与 Bilibili 等多源流媒体资源",
}: LeadSourcingProps) {
  const id = useSvgId();
  const reducedMotion = useReducedMotion();

  return (
    <div className={["ui-ls", className].filter(Boolean).join(" ")} role="img" aria-label={label}>
      {/* React 19 hoists this into <head> once, no matter how many instances render */}
      <style href="ui-lead-sourcing" precedence="default">
        {`@layer properties, theme, base, aui, components, utilities;\n@layer aui {\n${css}\n}`}
      </style>
      <svg className="ui-ls-art" viewBox="0 0 320 240" aria-hidden="true">
        <defs>
          {/* Drop shadow plus a thin light-gray inner edge at the bottom of each tile */}
          <filter id={`${id}-tile`} x="-30%" y="-30%" width="160%" height="160%">
            <feGaussianBlur in="SourceAlpha" stdDeviation="4" result="dropBlur" />
            <feOffset in="dropBlur" dx="0" dy="3" result="dropOffset" />
            <feFlood className="ui-ls-drop" floodColor="#000000" floodOpacity="0.06" result="dropColor" />
            <feComposite in="dropColor" in2="dropOffset" operator="in" result="dropShadow" />
            <feOffset in="SourceAlpha" dx="0" dy="-4" result="alphaUp" />
            <feComposite in="SourceAlpha" in2="alphaUp" operator="out" result="bottomSliver" />
            <feFlood className="ui-ls-sliver" floodColor="#EAECEF" floodOpacity="1" result="innerColor" />
            <feComposite in="innerColor" in2="bottomSliver" operator="in" result="innerShadow" />
            <feMerge>
              <feMergeNode in="dropShadow" />
              <feMergeNode in="SourceGraphic" />
              <feMergeNode in="innerShadow" />
            </feMerge>
          </filter>
          <filter id={`${id}-blur`} x="-100%" y="-300%" width="300%" height="700%">
            <feGaussianBlur stdDeviation="10" />
          </filter>
          <linearGradient id={`${id}-blob`} x1="0%" y1="0%" x2="100%" y2="0%">
            <stop offset="0%" stopColor="#FFA0AB" stopOpacity="0.6" />
            <stop offset="33%" stopColor="#FFB89E" stopOpacity="0.6" />
            <stop offset="66%" stopColor="#C8A8E5" stopOpacity="0.6" />
            <stop offset="100%" stopColor="#A8B5FF" stopOpacity="0.6" />
          </linearGradient>
          <linearGradient id={`${id}-edge`} x1="0%" y1="0%" x2="100%" y2="0%">
            <stop className="ui-ls-gray" offset="0%" stopColor="#E4E7EC" />
            <stop offset="18%" stopColor="#FFB5BC" />
            <stop offset="40%" stopColor="#FFC5AB" />
            <stop offset="60%" stopColor="#D5BBEF" />
            <stop offset="82%" stopColor="#B5C0FF" />
            <stop className="ui-ls-gray" offset="100%" stopColor="#E4E7EC" />
          </linearGradient>
          {/* Gray line with a colored shine that sweeps across every 5 seconds */}
          <linearGradient id={`${id}-shine`} gradientUnits="userSpaceOnUse" x1="-195" y1="120" x2="195" y2="120">
            <stop className="ui-ls-gray" offset="0%" stopColor="#E4E7EC" />
            <stop className="ui-ls-gray" offset="43%" stopColor="#E4E7EC" />
            <stop offset="46%" stopColor="#FF6B5C" />
            <stop offset="48%" stopColor="#FFB89E" />
            <stop offset="50%" stopColor="#C8A8E5" />
            <stop offset="52%" stopColor="#A8B5FF" />
            <stop className="ui-ls-gray" offset="56%" stopColor="#E4E7EC" />
            <stop className="ui-ls-gray" offset="100%" stopColor="#E4E7EC" />
            {!reducedMotion && (
              <>
                <animate
                  attributeName="x1"
                  values="-195;125;125"
                  keyTimes="0;0.3;1"
                  dur="3.6s"
                  repeatCount="indefinite"
                />
                <animate
                  attributeName="x2"
                  values="195;515;515"
                  keyTimes="0;0.3;1"
                  dur="3.6s"
                  repeatCount="indefinite"
                />
              </>
            )}
          </linearGradient>
          {/* Empty tiles: built like the middle row, then masked so they fade out radially
              from their inner corner (towards the center) to the outer corner */}
          {TILES.map(([corner, x, y, ix, iy]) => (
            <g key={corner}>
              <radialGradient id={`${id}-fade-${corner}`} gradientUnits="userSpaceOnUse" cx={ix} cy={iy} r="78">
                <stop offset="0%" stopColor="#FFFFFF" />
                <stop offset="38%" stopColor="#FFFFFF" />
                <stop offset="100%" stopColor="#000000" />
              </radialGradient>
              <mask id={`${id}-mask-${corner}`} maskUnits="userSpaceOnUse" x={x - 16} y={y - 16} width="82" height="88">
                <rect x={x - 16} y={y - 16} width="82" height="88" fill={`url(#${id}-fade-${corner})`} />
              </mask>
            </g>
          ))}
          {/* Fades the line out at its far left and right ends */}
          <linearGradient id={`${id}-ends`} gradientUnits="userSpaceOnUse" x1="25" y1="120" x2="295" y2="120">
            <stop offset="0%" stopColor="#000000" />
            <stop offset="22%" stopColor="#FFFFFF" />
            <stop offset="78%" stopColor="#FFFFFF" />
            <stop offset="100%" stopColor="#000000" />
          </linearGradient>
          <mask id={`${id}-ends-mask`} maskUnits="userSpaceOnUse" x="20" y="115" width="280" height="10">
            <rect x="20" y="115" width="280" height="10" fill={`url(#${id}-ends)`} />
          </mask>
        </defs>

        {/* Glow sitting on the bottom edge of the middle tile */}
        <ellipse cx="160" cy="152" rx="22" ry="8" fill={`url(#${id}-blob)`} filter={`url(#${id}-blur)`} />

        {/* Connecting line */}
        <line
          x1="25"
          y1="120"
          x2="295"
          y2="120"
          stroke={`url(#${id}-shine)`}
          strokeWidth="1.5"
          mask={`url(#${id}-ends-mask)`}
        />

        {/* Left tile: Netflix */}
        <rect
          x="45"
          y="95"
          width="50"
          height="50"
          rx="10"
          className="ui-ls-tile"
          fill="#FFFFFF"
          stroke="#E4E7EC"
          strokeWidth="0.5"
          filter={`url(#${id}-tile)`}
        />
        <NetflixLogo x={58} y={108} size={24} />

        {/* Right tile: Bilibili */}
        <rect
          x="225"
          y="95"
          width="50"
          height="50"
          rx="10"
          className="ui-ls-tile"
          fill="#FFFFFF"
          stroke="#E4E7EC"
          strokeWidth="0.5"
          filter={`url(#${id}-tile)`}
        />
        <BilibiliLogo x={237} y={107} size={26} />

        {/* Four empty echo tiles on the diagonals – same 3D tile as the middle row, fading outwards */}
        {TILES.map(([corner, x, y]) => (
          <g key={corner} mask={`url(#${id}-mask-${corner})`}>
            <rect
              x={x}
              y={y}
              width="50"
              height="50"
              rx="10"
              className="ui-ls-tile"
              fill="#FFFFFF"
              stroke="#E4E7EC"
              strokeWidth="0.5"
              filter={`url(#${id}-tile)`}
            />
          </g>
        ))}

        {/* Middle tile: Apple TV+, with a colored bottom edge */}
        <rect
          x="128"
          y="88"
          width="64"
          height="64"
          rx="14"
          className="ui-ls-tile"
          fill="#FFFFFF"
          stroke="#E4E7EC"
          strokeWidth="0.5"
          filter={`url(#${id}-tile)`}
        />
        <path
          d="M128 138 A 14 14 0 0 0 142 152 L178 152 A 14 14 0 0 0 192 138"
          fill="none"
          stroke={`url(#${id}-edge)`}
          strokeWidth="0.5"
        />
        <AppleTVLogo x={141} y={101} size={38} />
      </svg>
    </div>
  );
}

/** Unique ids for gradients, filters and masks, so several illustrations on one page don't clash */
const useSvgId = () => "ui-ls" + useId().replace(/[^a-zA-Z0-9_-]/g, "");

/** True when the visitor asked for reduced motion (SVG <animate> ignores CSS media queries) */
function useReducedMotion() {
  return useSyncExternalStore(
    (onChange) => {
      const media = matchMedia("(prefers-reduced-motion: reduce)");
      media.addEventListener("change", onChange);
      return () => media.removeEventListener("change", onChange);
    },
    () => matchMedia("(prefers-reduced-motion: reduce)").matches,
    () => false,
  );
}

/* ---------- Streaming Logos (Simple Icons CC0, placed in the 320 × 240 artboard) ---------- */

/** Netflix 经典红 N 丝带标识 */
const NetflixLogo = ({ x, y, size }: { x: number; y: number; size: number }) => (
  <svg x={x} y={y} width={size} height={size} viewBox="0 0 24 24" fill="none">
    <path
      fill="#B20710"
      d="M5.398 1.05V24c1.873-.225 2.81-.312 4.715-.398v-9.22zM13.887 0v9.63L18.6 22.951c-.043-7.86-.004-15.913.002-22.95z"
    />
    <path
      fill="#E50914"
      d="M5.398 0v.006c3.028 8.556 5.37 15.175 8.348 23.596 2.344.058 4.85.398 4.854.398-2.8-7.924-5.923-16.747-8.487-24z"
    />
  </svg>
);

/* ---------- Styles ---------- */

const css = /* css */ `
.ui-ls {
  position: relative;
  width: 100%;
  aspect-ratio: 3 / 2;
  overflow: hidden;
}
.ui-ls-art {
  position: absolute;
  inset: 0;
  display: block;
  width: 100%;
  height: 100%;
}

/* Dark mode: follows a .dark class or data-theme="dark" on any ancestor, e.g. <html> */
:where(.dark, [data-theme="dark"]) .ui-ls-tile { fill: #232326; stroke: rgba(255, 255, 255, 0.08); }
:where(.dark, [data-theme="dark"]) .ui-ls-drop { flood-opacity: 0.4; }
:where(.dark, [data-theme="dark"]) .ui-ls-sliver { flood-color: #1a1a1c; }
:where(.dark, [data-theme="dark"]) .ui-ls-gray { stop-color: #3a3a3f; }
:where(.dark, [data-theme="dark"]) .ui-ls-mark { fill: #f5f5f7; }
`;

/** Apple TV+ 单色标识（随明暗主题自动切换高对比前景色） */
const AppleTVLogo = ({ x, y, size }: { x: number; y: number; size: number }) => (
  <svg x={x} y={y} width={size} height={size} viewBox="0 0 24 24" overflow="visible">
    <path
      className="ui-ls-mark"
      fill="#171717"
      d="M20.57 17.735h-1.815l-3.34-9.203h1.633l2.02 5.987c.075.231.273.9.586 2.012l.297-.997.33-1.006 2.094-6.004H24zm-5.344-.066a5.76 5.76 0 0 1-1.55.207c-1.23 0-1.84-.693-1.84-2.087V9.646h-1.063V8.532h1.121V7.081l1.476-.602v2.062h1.707v1.113H13.38v5.805c0 .446.074.75.214.932.14.182.396.264.75.264.207 0 .495-.041.883-.115zm-7.29-5.343c.017 1.764 1.55 2.358 1.567 2.366-.017.042-.248.842-.808 1.658-.487.71-.99 1.418-1.79 1.435-.783.016-1.03-.462-1.93-.462-.89 0-1.17.445-1.913.478-.758.025-1.344-.775-1.838-1.484-.998-1.451-1.765-4.098-.734-5.88.51-.89 1.426-1.451 2.416-1.46.75-.016 1.468.512 1.93.512.461 0 1.327-.627 2.234-.536.38.016 1.452.157 2.136 1.154-.058.033-1.278.743-1.27 2.219M6.468 7.988c.404-.495.685-1.18.61-1.864-.585.025-1.294.388-1.723.883-.38.437-.71 1.138-.619 1.806.652.05 1.328-.338 1.732-.825Z"
    />
  </svg>
);

/** Bilibili 经典小电视标识 */
const BilibiliLogo = ({ x, y, size }: { x: number; y: number; size: number }) => (
  <svg x={x} y={y} width={size} height={size} viewBox="0 0 24 24" overflow="visible">
    <path
      fill="#FB7299"
      d="M17.813 4.653h.854c1.51.054 2.769.578 3.773 1.574 1.004.995 1.524 2.249 1.56 3.76v7.36c-.036 1.51-.556 2.769-1.56 3.773s-2.262 1.524-3.773 1.56H5.333c-1.51-.036-2.769-.556-3.773-1.56S.036 18.858 0 17.347v-7.36c.036-1.511.556-2.765 1.56-3.76 1.004-.996 2.262-1.52 3.773-1.574h.774l-1.174-1.12a1.234 1.234 0 0 1-.373-.906c0-.356.124-.658.373-.907l.027-.027c.267-.249.573-.373.92-.373.347 0 .653.124.92.373L9.653 4.44c.071.071.134.142.187.213h4.267a.836.836 0 0 1 .16-.213l2.853-2.747c.267-.249.573-.373.92-.373.347 0 .662.151.929.4.267.249.391.551.391.907 0 .355-.124.657-.373.906zM5.333 7.24c-.746.018-1.373.276-1.88.773-.506.498-.769 1.13-.786 1.894v7.52c.017.764.28 1.395.786 1.893.507.498 1.134.756 1.88.773h13.334c.746-.017 1.373-.275 1.88-.773.506-.498.769-1.129.786-1.893v-7.52c-.017-.765-.28-1.396-.786-1.894-.507-.497-1.134-.755-1.88-.773zM8 11.107c.373 0 .684.124.933.373.25.249.383.569.4.96v1.173c-.017.391-.15.711-.4.96-.249.25-.56.374-.933.374s-.684-.125-.933-.374c-.25-.249-.383-.569-.4-.96V12.44c0-.373.129-.689.386-.947.258-.257.574-.386.947-.386zm8 0c.373 0 .684.124.933.373.25.249.383.569.4.96v1.173c-.017.391-.15.711-.4.96-.249.25-.56.374-.933.374s-.684-.125-.933-.374c-.25-.249-.383-.569-.4-.96V12.44c.017-.391.15-.711.4-.96.249-.249.56-.373.933-.373Z"
    />
  </svg>
);
