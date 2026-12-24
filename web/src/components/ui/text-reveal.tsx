"use client";

import { useEffect, useRef, useState, type CSSProperties } from "react";

/*
 * Text Reveal – a text effect, in a single self-contained file.
 * When the text scrolls into view it arrives piece by piece – word by word or letter by letter –
 * each piece fading in out of a soft blur while it rises a little, one after another.
 * Screen readers get the whole sentence at once; the moving pieces are hidden from them.
 * Font, size and color come from the parent.
 */

export type TextRevealProps = {
  /** The text to reveal */
  text: string;
  /** Reveal word by word or letter by letter */
  by?: "word" | "char";
  /** Time between two pieces, in ms */
  stagger?: number;
  /** Wait before the first piece, in ms */
  delay?: number;
  /** Time each piece takes to arrive, in ms */
  duration?: number;
  /** Element to render */
  as?: "p" | "h1" | "h2" | "h3" | "span";
  /** Reveal only the first time; otherwise it plays again each time it enters the view */
  once?: boolean;
  className?: string;
};

/** Letters as people see them – a family emoji or a Thai syllable with its marks stays one piece */
const segmenter = typeof Intl !== "undefined" && "Segmenter" in Intl ? new Intl.Segmenter(undefined, { granularity: "grapheme" }) : null;
const graphemes = (s: string) => (segmenter ? Array.from(segmenter.segment(s), (x) => x.segment) : Array.from(s));

export function TextReveal({ text, by = "word", stagger = 16, delay = 0, duration = 260, as: Tag = "p", once = true, className }: TextRevealProps) {
  const ref = useRef<HTMLElement>(null);
  const [shown, setShown] = useState(true);

  useEffect(() => {
    if (once) return;
    const el = ref.current;
    if (!el || typeof IntersectionObserver === "undefined") return;
    const io = new IntersectionObserver(
      (entries) => {
        for (const e of entries) {
          setShown(e.isIntersecting);
        }
      },
      { threshold: 0 },
    );
    io.observe(el);
    return () => io.disconnect();
  }, [once]);

  // Keep per-unit motion crisp & bounded: cap stagger and total delay so long titles never drag or stutter on first load
  const effectiveDuration = Math.min(Math.max(duration, 160), 320);
  const effectiveStagger = Math.min(Math.max(stagger, 0), 14);

  // Words and the whitespace between them; whitespace stays plain text so lines wrap normally
  let i = 0;
  const parts = text.split(/(\s+)/).map((part, k) => {
    if (part === "") return null;
    if (/^\s+$/.test(part)) return part;
    if (by === "word") {
      const idx = i++;
      return (
        <span key={k} className="ui-trv__p" style={{ "--ui-trv-d": `${delay + Math.min(idx * effectiveStagger, 96)}ms` } as CSSProperties}>
          {part}
        </span>
      );
    }
    // For character mode, keep crisp composite-only entrance with capped cumulative delay
    return (
      <span key={k} className="ui-trv__w">
        {graphemes(part).map((ch, c) => {
          const idx = i++;
          return (
            <span key={c} className="ui-trv__p" style={{ "--ui-trv-d": `${delay + Math.min(idx * effectiveStagger, 110)}ms` } as CSSProperties}>
              {ch}
            </span>
          );
        })}
      </span>
    );
  });

  return (
    <Tag
      ref={ref as never}
      className={["ui-trv", className].filter(Boolean).join(" ")}
      data-shown={shown ? "" : undefined}
      style={
        {
          "--ui-trv-duration": `${effectiveDuration}ms`,
        } as CSSProperties
      }
    >
      {/* React 19 hoists this into <head> once, no matter how many instances render */}
      <style href="ui-text-reveal" precedence="default">
        {`@layer properties, theme, base, aui, components, utilities;\n@layer aui {\n${css}\n}`}
      </style>
      <span className="ui-trv__sr">{text}</span>
      <span aria-hidden="true">{parts}</span>
    </Tag>
  );
}

const css = /* css */ `
.ui-trv {
  --ui-trv-rise: 4px;
  --ui-trv-ease: var(--aui-ease, cubic-bezier(0.22, 1, 0.36, 1));
}
.ui-trv__sr {
  position: absolute;
  width: 1px;
  height: 1px;
  margin: -1px;
  padding: 0;
  overflow: hidden;
  clip: rect(0 0 0 0);
  white-space: nowrap;
  border: 0;
}
.ui-trv__w {
  display: inline-block;
  max-width: 100%;
  white-space: nowrap;
}
/* A word longer than the line breaks inside instead of running past it */
.ui-trv__p, .ui-trv__w { overflow-wrap: anywhere; }
.ui-trv__w:has(> .ui-trv__p) { white-space: normal; }
.ui-trv__p {
  display: inline-block;
}
.ui-trv[data-shown] .ui-trv__p {
  animation: ui-trv-in var(--ui-trv-duration) var(--ui-trv-ease) var(--ui-trv-d, 0ms) backwards;
}
@keyframes ui-trv-in {
  from {
    opacity: 0;
    transform: translate3d(0, var(--ui-trv-rise), 0);
  }
  to {
    opacity: 1;
    transform: translate3d(0, 0, 0);
  }
}

/* Reduced motion: the text is simply there */
@media (prefers-reduced-motion: reduce) {
  .ui-trv .ui-trv__p,
  .ui-trv[data-shown] .ui-trv__p {
    opacity: 1;
    transform: none;
    animation: none;
  }
}
`;
