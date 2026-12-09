import tailwind from '../../tailwind.config.js'

// canvasTheme: the kgraph canvas in the console's own palette. The
// tokens come from tailwind.config.js (the one source of the midnight
// palette), so the canvas, its menu and its minimap sit on the same
// background ladder as the rest of the console:
//
//   canvas = base · minimap = surface · context menu = elevated
//
// kgraph's defaults are its own dark violet; without these the minimap
// and the menu would be a near-miss of the console's greys.
const c = tailwind.theme.extend.colors.midnight

export const canvasTheme = {
  background: c.base,
  grid: c.border,
  accent: c.accent,
  accentStrong: c['accent-bright'],
  accentMuted: c.glow,
  nodeBackground: c.surface,
  nodeText: c['text-primary'],
  surface: c.elevated,
  surfaceBorder: c.border,
  surfaceHover: c.raised,
  text: c['text-secondary'],
  textMuted: c['text-subdued'],
  danger: c['danger-bright'],
  fontFamily: tailwind.theme.extend.fontFamily.mono.join(', '),
}

// miniMapTheme: the overview one step up the ladder from the canvas.
export const miniMapTheme = (nodeColor) => ({
  backgroundColor: c.surface,
  borderColor: c.border,
  maskColor: 'color-mix(in srgb, var(--m-base, #0e0e10) 55%, transparent)',
  nodeColor: nodeColor || c['border-glow'],
})

export const dotColor = c['border-subtle']
