"use client";

import { useEffect, useState, type CSSProperties } from "react";

/*
 * Logo Cluster – the affectUI mark in the middle, company logos gathered around it, in a single self-contained file.
 * When it comes into view, the middle circle appears first, then the logos bounce out of it one after another
 * to their spots around it. Once they have landed, the ring turns slowly clockwise; the logos stay upright.
 * The middle is a plain white disc that the bubbles tuck under slightly.
 * The artwork is square and scales with its container; prefers-reduced-motion shows it in place right away.
 */

export type ClusterLogo = { color: string; d: string };

export type LogoClusterProps = {
  className?: string;
  /** Accessible description of the scene */
  label?: string;
};

/** 流媒体与影音生态品牌图标（Simple Icons CC0，24×24）。"currentColor" 随明暗主题前景色自适应 */
const LOGOS: Record<string, ClusterLogo> = {
  "Netflix": { color: "#E50914", d: "M5.398 0v.006c3.028 8.556 5.37 15.175 8.348 23.596 2.344.058 4.85.398 4.854.398-2.8-7.924-5.923-16.747-8.487-24zm8.489 0v9.63L18.6 22.951c-.043-7.86-.004-15.913.002-22.95zM5.398 1.05V24c1.873-.225 2.81-.312 4.715-.398v-9.22z" },
  "Apple TV+": { color: "currentColor", d: "M20.57 17.735h-1.815l-3.34-9.203h1.633l2.02 5.987c.075.231.273.9.586 2.012l.297-.997.33-1.006 2.094-6.004H24zm-5.344-.066a5.76 5.76 0 0 1-1.55.207c-1.23 0-1.84-.693-1.84-2.087V9.646h-1.063V8.532h1.121V7.081l1.476-.602v2.062h1.707v1.113H13.38v5.805c0 .446.074.75.214.932.14.182.396.264.75.264.207 0 .495-.041.883-.115zm-7.29-5.343c.017 1.764 1.55 2.358 1.567 2.366-.017.042-.248.842-.808 1.658-.487.71-.99 1.418-1.79 1.435-.783.016-1.03-.462-1.93-.462-.89 0-1.17.445-1.913.478-.758.025-1.344-.775-1.838-1.484-.998-1.451-1.765-4.098-.734-5.88.51-.89 1.426-1.451 2.416-1.46.75-.016 1.468.512 1.93.512.461 0 1.327-.627 2.234-.536.38.016 1.452.157 2.136 1.154-.058.033-1.278.743-1.27 2.219M6.468 7.988c.404-.495.685-1.18.61-1.864-.585.025-1.294.388-1.723.883-.38.437-.71 1.138-.619 1.806.652.05 1.328-.338 1.732-.825Z" },
  "YouTube": { color: "#FF0000", d: "M23.498 6.186a3.016 3.016 0 0 0-2.122-2.136C19.505 3.545 12 3.545 12 3.545s-7.505 0-9.377.505A3.017 3.017 0 0 0 .502 6.186C0 8.07 0 12 0 12s0 3.93.502 5.814a3.016 3.016 0 0 0 2.122 2.136c1.871.505 9.376.505 9.376.505s7.505 0 9.377-.505a3.015 3.015 0 0 0 2.122-2.136C24 15.93 24 12 24 12s0-3.93-.502-5.814zM9.545 15.568V8.432L15.818 12l-6.273 3.568z" },
  "Bilibili": { color: "#FB7299", d: "M17.813 4.653h.854c1.51.054 2.769.578 3.773 1.574 1.004.995 1.524 2.249 1.56 3.76v7.36c-.036 1.51-.556 2.769-1.56 3.773s-2.262 1.524-3.773 1.56H5.333c-1.51-.036-2.769-.556-3.773-1.56S.036 18.858 0 17.347v-7.36c.036-1.511.556-2.765 1.56-3.76 1.004-.996 2.262-1.52 3.773-1.574h.774l-1.174-1.12a1.234 1.234 0 0 1-.373-.906c0-.356.124-.658.373-.907l.027-.027c.267-.249.573-.373.92-.373.347 0 .653.124.92.373L9.653 4.44c.071.071.134.142.187.213h4.267a.836.836 0 0 1 .16-.213l2.853-2.747c.267-.249.573-.373.92-.373.347 0 .662.151.929.4.267.249.391.551.391.907 0 .355-.124.657-.373.906zM5.333 7.24c-.746.018-1.373.276-1.88.773-.506.498-.769 1.13-.786 1.894v7.52c.017.764.28 1.395.786 1.893.507.498 1.134.756 1.88.773h13.334c.746-.017 1.373-.275 1.88-.773.506-.498.769-1.129.786-1.893v-7.52c-.017-.765-.28-1.396-.786-1.894-.507-.497-1.134-.755-1.88-.773zM8 11.107c.373 0 .684.124.933.373.25.249.383.569.4.96v1.173c-.017.391-.15.711-.4.96-.249.25-.56.374-.933.374s-.684-.125-.933-.374c-.25-.249-.383-.569-.4-.96V12.44c0-.373.129-.689.386-.947.258-.257.574-.386.947-.386zm8 0c.373 0 .684.124.933.373.25.249.383.569.4.96v1.173c-.017.391-.15.711-.4.96-.249.25-.56.374-.933.374s-.684-.125-.933-.374c-.25-.249-.383-.569-.4-.96V12.44c.017-.391.15-.711.4-.96.249-.249.56-.373.933-.373Z" },
  "Emby": { color: "#52B54B", d: "M11.041 0c-.007 0-1.456 1.43-3.219 3.176L4.615 6.352l.512.513.512.512-2.819 2.791L0 12.961l1.83 1.848c1.006 1.016 2.438 2.46 3.182 3.209l1.351 1.359.508-.496c.28-.273.515-.498.524-.498.008 0 1.266 1.264 2.794 2.808L12.97 24l.187-.182c.23-.225 5.007-4.95 5.717-5.656l.52-.516-.502-.513c-.276-.282-.5-.52-.496-.53.003-.009 1.264-1.26 2.802-2.783 1.538-1.522 2.8-2.776 2.803-2.785.005-.012-3.617-3.684-6.107-6.193L17.65 4.6l-.505.505c-.279.278-.517.501-.53.497-.013-.005-1.27-1.267-2.793-2.805A449.655 449.655 0 0011.041 0zM9.223 7.367c.091.038 7.951 4.608 7.957 4.627.003.013-1.781 1.056-3.965 2.32a999.898 999.898 0 01-3.996 2.307c-.019.006-.026-1.266-.026-4.629 0-3.7.007-4.634.03-4.625Z" },
  "Jellyfin": { color: "#00A4DC", d: "M12 .002C8.826.002-1.398 18.537.16 21.666c1.56 3.129 22.14 3.094 23.682 0C25.384 18.573 15.177 0 12 0zm7.76 18.949c-1.008 2.028-14.493 2.05-15.514 0C3.224 16.9 9.92 4.755 12.003 4.755c2.081 0 8.77 12.166 7.759 14.196zM12 9.198c-1.054 0-4.446 6.15-3.93 7.189.518 1.04 7.348 1.027 7.86 0 .511-1.027-2.874-7.19-3.93-7.19z" },
  "Crunchyroll": { color: "#F47521", d: "M2.933 13.467a10.55 10.55 0 1 1 21.067-.8V12c0-6.627-5.373-12-12-12S0 5.373 0 12s5.373 12 12 12h.8a10.617 10.617 0 0 1-9.867-10.533zM19.2 14a3.85 3.85 0 0 1-1.333-7.467A7.89 7.89 0 0 0 14 5.6a8.4 8.4 0 1 0 8.4 8.4 6.492 6.492 0 0 0-.133-1.6A3.415 3.415 0 0 1 19.2 14z" },
  "Plex": { color: "#EBAF00", d: "M3.987 8.409c-.96 0-1.587.28-2.12.933v-.72H0v8.88s.038.018.127.037c.138.03.821.187 1.331-.249.441-.377.542-.814.542-1.318v-1.283c.533.573 1.147.813 2 .813 1.84 0 3.253-1.493 3.253-3.48 0-2.12-1.36-3.613-3.266-3.613Zm16.748 5.595.406.591c.391.614.894.906 1.492.908.621-.012 1.064-.562 1.226-.755 0 0-.307-.27-.686-.72-.517-.614-1.214-1.755-1.24-1.803l-1.198 1.779Zm-3.205-1.955c0-2.08-1.52-3.64-3.52-3.64s-3.467 1.587-3.467 3.573a3.48 3.48 0 0 0 3.507 3.52c1.413 0 2.626-.84 3.253-2.293h-2.04l-.093.093c-.427.4-.72.533-1.227.533-.787 0-1.373-.506-1.453-1.266h4.986c.04-.214.054-.307.054-.52Zm-7.671-.219c0 .769.11 1.701.868 2.722l.056.069c-.306.526-.742.88-1.248.88-.399 0-.814-.211-1.138-.579a2.177 2.177 0 0 1-.538-1.441V6.409H9.86l-.001 5.421Zm9.283 3.46h-2.39l2.247-3.332-2.247-3.335h2.39l2.248 3.335-2.248 3.332Zm1.593-1.286Zm-17.162-.342c-.933 0-1.68-.773-1.68-1.72s.76-1.666 1.68-1.666c.92 0 1.68.733 1.68 1.68 0 .946-.733 1.706-1.68 1.706Zm18.361-1.974L24 8.622h-2.391l-.87 1.293 1.195 1.773Zm-9.404-.466c.16-.706.72-1.133 1.493-1.133.773 0 1.373.467 1.507 1.133h-3Z" },
  "HBO": { color: "currentColor", d: "M7.042 16.896H4.414v-3.754H2.708v3.754H.01L0 7.22h2.708v3.6h1.706v-3.6h2.628zm12.043.046C21.795 16.94 24 14.689 24 11.978a4.89 4.89 0 0 0-4.915-4.92c-2.707-.002-4.09 1.991-4.432 2.795.003-1.207-1.187-2.632-2.58-2.634H7.59v9.674l4.181.001c1.686 0 2.886-1.46 2.888-2.713.385.788 1.72 2.762 4.427 2.76zm-7.665-3.936c.387 0 .692.382.692.817 0 .435-.305.817-.692.817h-1.33v-1.634zm.005-3.633c.387 0 .692.382.692.817 0 .436-.305.818-.692.818h-1.33V9.373zm1.77 2.607c.305-.039.813-.387.992-.61-.063.276-.068 1.074.006 1.35-.204-.314-.688-.701-.998-.74zm3.43 0a2.462 2.462 0 1 1 4.924 0 2.462 2.462 0 0 1-4.925 0zm2.462 1.936a1.936 1.936 0 1 0 0-3.872 1.936 1.936 0 0 0 0 3.872Z" },
};

/** One bubble: logo, offset from the middle and diameter – in a 320 × 320 frame */
type Slot = [logo: string, x: number, y: number, size: number];

/** Positions and sizes follow the reference: bubbles of mixed sizes close around the middle, partly tucked under it */
const SLOTS: Slot[] = [
  ["Netflix", -29, -97, 56],
  ["YouTube", 82, -67, 48],
  ["Bilibili", 96, -14, 72],
  ["Emby", 53, 86, 60],
  ["Crunchyroll", -63, 70, 42],
  ["Jellyfin", -88, 64, 24],
  ["Apple TV+", -93, -1, 72],
];

/** 中心影音播放棱镜标（24×24 viewBox） */
const PLAY_MARK = "M8 5.14v13.72a1 1 0 0 0 1.52.85l11.02-6.86a1 1 0 0 0 0-1.7L9.52 4.29A1 1 0 0 0 8 5.14Z";

/** Length in the 320 × 320 frame, scaled to the container */
const u = (n: number) => `calc(${n} * var(--ui-lc-u))`;

export function LogoCluster({
  className,
  label = "主流流媒体与私有影音生态聚合图示",
}: LogoClusterProps) {
  const [shown, setShown] = useState(false);
  const [root, setRoot] = useState<HTMLDivElement | null>(null);

  useEffect(() => {
    if (!root) return;
    if (typeof IntersectionObserver === "undefined") return setShown(true);
    // Plays the entrance once; the turning ring pauses whenever the cluster is off screen
    const io = new IntersectionObserver(([e]) => {
      root.toggleAttribute("data-paused", !e.isIntersecting);
      if (e.isIntersecting) setShown(true);
    }, { threshold: 0.35 });
    io.observe(root);
    return () => io.disconnect();
  }, [root]);

  return (
    <div ref={setRoot} className={["ui-lc", className].filter(Boolean).join(" ")} data-shown={shown || undefined} role="img" aria-label={label}>
      {/* React 19 hoists this into <head> once, no matter how many instances render */}
      <style href="ui-logo-cluster" precedence="default">
        {`@layer properties, theme, base, aui, components, utilities;\n@layer aui {\n${css}\n}`}
      </style>
      <div className="ui-lc-frame" aria-hidden="true">
        <div className="ui-lc-orbit">
        {SLOTS.map(([name, x, y, size], i) => {
          const logo = LOGOS[name];
          return (
            <span
              key={name}
              className="ui-lc-bubble"
              style={
                {
                  "--x": x,
                  "--y": y,
                  "--s": size,
                  // Out one after another, closest to the middle first
                  "--delay": `${0.18 + i * 0.045}s`,
                  color: logo.color === "currentColor" ? undefined : logo.color,
                } as CSSProperties
              }
            >
              <span className="ui-lc-face">
                <svg viewBox="0 0 24 24">
                  <path d={logo.d} fill="currentColor" />
                </svg>
              </span>
            </span>
          );
        })}
        </div>
        <span className="ui-lc-mid">
          <svg viewBox="0 0 24 24">
            <path d={PLAY_MARK} fill="currentColor" />
          </svg>
        </span>
      </div>
    </div>
  );
}

/* ---------- Styles ---------- */

const css = /* css */ `
.ui-lc {
  --ui-lc-bubble: #ffffff;
  --ui-lc-mid: #ffffff;
  --ui-lc-ring: rgba(0, 0, 0, 0.06);
  --ui-lc-shadow: 0 1px 2px rgba(0, 0, 0, 0.05), 0 8px 20px -8px rgba(0, 0, 0, 0.12);
  --ui-lc-shadow-hover: 0 2px 4px rgba(0, 0, 0, 0.06), 0 14px 28px -10px rgba(0, 0, 0, 0.18);
  --ui-lc-ink: #171717;
  --ui-lc-ease-out: var(--aui-ease, cubic-bezier(0.22, 1, 0.36, 1));
  --ui-lc-spin: 48s;
  container-type: inline-size;
  width: 100%;
  max-width: 420px;
  aspect-ratio: 1;
}
.ui-lc-frame {
  --ui-lc-u: calc(100cqw / 320);
  position: relative;
  width: 100%;
  height: 100%;
}

/* The middle: a white disc that appears first */
.ui-lc-mid {
  position: absolute;
  left: 50%;
  top: 50%;
  z-index: 1;
  display: grid;
  place-items: center;
  width: ${u(132)};
  height: ${u(132)};
  translate: -50% -50%;
  border-radius: 50%;
  background: var(--ui-lc-mid);
  box-shadow: 0 0 0 1px var(--ui-lc-ring), var(--ui-lc-shadow);
  color: var(--ui-lc-ink);
  opacity: 0;
  scale: 0.6;
}
.ui-lc-mid svg { width: 34%; height: auto; }
.ui-lc[data-shown] .ui-lc-mid { animation: ui-lc-mid 420ms var(--ui-lc-ease-out) both; }

/* Bubbles start hidden behind the middle and bounce out to their spot */
.ui-lc-bubble {
  position: absolute;
  left: 50%;
  top: 50%;
  width: calc(${u(1)} * var(--s));
  height: calc(${u(1)} * var(--s));
  margin: calc(${u(-0.5)} * var(--s)) 0 0 calc(${u(-0.5)} * var(--s));
  opacity: 0;
  translate: 0 0;
  scale: 0.3;
}
.ui-lc[data-shown] .ui-lc-bubble { animation: ui-lc-out 520ms var(--ui-lc-ease-out) var(--delay) both; }
/* After the last bubble has landed, the whole ring turns slowly clockwise */
.ui-lc-orbit { position: absolute; inset: 0; }
.ui-lc[data-shown] .ui-lc-orbit { animation: ui-lc-spin var(--ui-lc-spin) linear 0.8s infinite; }
.ui-lc-face {
  display: grid;
  place-items: center;
  width: 100%;
  height: 100%;
  border-radius: 50%;
  background: var(--ui-lc-bubble);
  box-shadow: 0 0 0 1px var(--ui-lc-ring), var(--ui-lc-shadow);
  color: inherit;
}
/* Each logo turns back at the same pace, so it stays upright while the ring turns */
.ui-lc[data-shown] .ui-lc-face { animation: ui-lc-spin var(--ui-lc-spin) linear 0.8s infinite reverse; }
.ui-lc-face svg { width: 50%; height: 50%; }
/* Hover: the bubble grows a little and lifts with a softer, wider shadow */
.ui-lc-face {
  transition: scale 260ms var(--ui-lc-ease-out), box-shadow 260ms ease;
}
@media (hover: hover) {
  .ui-lc-face:hover {
    scale: 1.12;
    box-shadow: 0 0 0 1px var(--ui-lc-ring), var(--ui-lc-shadow-hover);
  }
}
.ui-lc[data-paused] .ui-lc-orbit, .ui-lc[data-paused] .ui-lc-face { animation-play-state: paused; }
.ui-lc-bubble:not([style*="color"]) { color: var(--ui-lc-ink); }

@keyframes ui-lc-mid {
  to { opacity: 1; scale: 1; }
}
@keyframes ui-lc-out {
  0% { opacity: 0; translate: 0 0; scale: 0.3; }
  25% { opacity: 1; }
  100% { opacity: 1; translate: calc(${u(1)} * var(--x)) calc(${u(1)} * var(--y)); scale: 1; }
}
@keyframes ui-lc-spin {
  to { rotate: 360deg; }
}

:where(.dark, [data-theme="dark"]) .ui-lc {
  --ui-lc-bubble: #232326;
  --ui-lc-mid: #2a2a2e;
  --ui-lc-ring: rgba(255, 255, 255, 0.08);
  --ui-lc-shadow: 0 1px 2px rgba(0, 0, 0, 0.4), 0 8px 20px -8px rgba(0, 0, 0, 0.6);
  --ui-lc-shadow-hover: 0 2px 4px rgba(0, 0, 0, 0.45), 0 14px 28px -10px rgba(0, 0, 0, 0.7);
  --ui-lc-ink: #ededed;
}

@media (prefers-reduced-motion: reduce) {
  .ui-lc .ui-lc-mid, .ui-lc .ui-lc-bubble, .ui-lc .ui-lc-face, .ui-lc .ui-lc-orbit { animation: none !important; opacity: 1; scale: 1; }
  .ui-lc .ui-lc-face { transition: none; }
  .ui-lc .ui-lc-bubble { translate: calc(${u(1)} * var(--x)) calc(${u(1)} * var(--y)); }
}
`;
