import { useMemo } from 'react'
import { useThemeChoice, findTheme, DEFAULT_THEME_ID } from '@quantumwake/terminal-ux-components'

// theme.js — the graph in the chosen console theme.
//
// The page draws with CSS variables (--studio-*), so it repaints on its own
// when the theme changes. The canvas cannot: kgraph-extended mixes colours
// (a frame's tint at 15%), which needs real values. So the canvas reads
// the RESOLVED theme from the library's ThemeProvider choice ('system'
// already resolved to Graphite or Paper) and passes its values.

export const SANS = "'IBM Plex Sans', system-ui, sans-serif"

// usePalette is the theme drawn now: its studio and midnight palettes.
export function usePalette() {
  const choice = useThemeChoice()
  return choice?.resolved || findTheme(DEFAULT_THEME_ID)
}

// canvasTheme maps the console's background ladder onto kgraph's theme:
// canvas = ground, nodes and menus = card, hover = selected.
export function canvasTheme(t) {
  const s = t.studio
  return {
    background: s.ground,
    grid: s.line,
    accent: s.accent,
    accentStrong: s.link,
    accentMuted: s.accentLine,
    nodeBackground: s.card,
    nodeText: s.text,
    surface: s.card,
    surfaceBorder: s.line,
    surfaceHover: s.selected,
    text: s.textMuted,
    textMuted: s.textFaint,
    danger: s.danger,
    fontFamily: SANS,
  }
}

// tones: the colour of each state word the model uses (statusTone, lagTone).
// State colours carry state only (style guide, "States").
export function toneColor(s, tone) {
  if (tone === 'ok') return s.success
  if (tone === 'warn' || tone === 'near') return s.warning
  if (tone === 'bad' || tone === 'far') return s.danger
  return s.textQuiet
}

// traceColors: what the hover trace paints. They are series colours, not
// state colours, so a trace never reads as "healthy" or "failing":
// blue for what the focus needs, magenta for what needs it.
export const traceColors = (s) => ({
  upstream: s.series[0],
  downstream: s.series[4],
  self: s.accent,
  neighbor: s.series[6],
})

// useCanvasLook is everything the canvas needs from the theme, memoised on
// the theme id so a poll does not rebuild it.
export function useCanvasLook() {
  const t = usePalette()
  return useMemo(() => ({
    id: t.id,
    scheme: t.scheme,
    s: t.studio,
    canvas: canvasTheme(t),
    trace: traceColors(t.studio),
    miniMap: {
      backgroundColor: t.studio.panel,
      borderColor: t.studio.line,
      maskColor: t.scheme === 'light' ? 'rgba(28, 35, 44, 0.08)' : 'rgba(0, 0, 0, 0.45)',
      nodeColor: t.studio.dashed,
    },
  }), [t])
}
