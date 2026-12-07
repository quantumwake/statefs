/** @type {import('tailwindcss').Config} */
// The operator console's look is the library's (docs/STYLE-GUIDE.md in
// @quantumwake/terminal-ux-components): IBM Plex Sans for what a person
// reads, IBM Plex Mono (font-mono) for machine text only — ids, sizes,
// counts, timestamps.
//
// Colours are the library's theme variables, so the console follows the
// theme picked in the top bar (light, dark, or the device's):
//   studio-*    (--studio-*) the background ladder and text roles;
//   midnight-*  (--m-*, and --studio-* for state colours) the names the
//               Terminal* components and the older panels use.
// The fallbacks are the old midnight values, so a page with no theme set
// still draws.
//
// Each colour goes through color-mix with Tailwind's <alpha-value>, so the
// opacity forms the panels use (border-midnight-border/60,
// bg-midnight-danger/10) still work on a CSS variable.
const mix = (name, fallback) => `color-mix(in srgb, var(${name}, ${fallback}) calc(<alpha-value> * 100%), transparent)`

export default {
  content: [
    './index.html',
    './src/**/*.{js,jsx}',
    './node_modules/@quantumwake/terminal-ux-components/dist/**/*.{js,cjs}',
    './node_modules/@quantumwake/terminal-ux-dashboard-components/dist/**/*.{js,cjs}',
  ],
  theme: {
    extend: {
      fontFamily: {
        sans: ['IBM Plex Sans', 'system-ui', 'sans-serif'],
        'ibm-plex': ['IBM Plex Sans', 'system-ui', 'sans-serif'],
        mono: ['IBM Plex Mono', 'ui-monospace', 'monospace'],
      },
      colors: {
        // The studio tokens (style guide, "Colour tokens"): roles, not hex.
        studio: {
          ground: mix('--studio-ground', '#0f0e0d'),
          header: mix('--studio-header', '#141210'),
          panel: mix('--studio-panel', '#151311'),
          card: mix('--studio-card', '#1a1714'),
          selected: mix('--studio-selected', '#2b2520'),
          'row-selected': mix('--studio-row-selected', '#221f1b'),
          line: mix('--studio-line', '#2a2622'),
          rule: mix('--studio-rule', '#221f1b'),
          dashed: mix('--studio-dashed', '#3a342e'),
          track: mix('--studio-track', '#1c1a17'),
          text: mix('--studio-text', '#ece6df'),
          body: mix('--studio-text-body', '#e2dbd3'),
          muted: mix('--studio-text-muted', '#c9c0b6'),
          faint: mix('--studio-text-faint', '#a39a90'),
          quiet: mix('--studio-text-quiet', '#8a8178'),
          accent: mix('--studio-accent', '#e8743b'),
          link: mix('--studio-link', '#f0a070'),
          ink: mix('--studio-ink', '#160d07'),
          notice: mix('--studio-notice', '#f3d2b0'),
          danger: mix('--studio-danger', '#e5534b'),
          warning: mix('--studio-warning', '#e5a83b'),
          success: mix('--studio-success', '#4cc38a'),
          info: mix('--studio-info', '#6ea8d9'),
        },
        // semantic aliases used across this app, mapped to midnight tokens
        ink: mix('--m-base', '#0e0e10'),
        panel: mix('--m-surface', '#161618'),
        edge: mix('--m-border', '#333338'),
        accent: mix('--m-accent', '#8b5cf6'),
        midnight: {
          base: mix('--m-base', '#0e0e10'),
          surface: mix('--m-surface', '#161618'),
          elevated: mix('--m-elevated', '#1e1e22'),
          raised: mix('--m-raised', '#28282e'),
          input: mix('--m-input', '#1e1e22'),
          border: mix('--m-border', '#333338'),
          'border-subtle': mix('--m-border-subtle', '#404048'),
          'border-glow': mix('--m-border-glow', '#505058'),
          'text-primary': mix('--m-text-primary', '#ffffff'),
          'text-secondary': mix('--m-text-secondary', '#e8e8ec'),
          'text-body': mix('--m-text-body', '#c8c8d0'),
          'text-muted': mix('--m-text-muted', '#9898a0'),
          'text-subdued': mix('--m-text-subdued', '#707078'),
          'text-disabled': mix('--m-text-disabled', '#585860'),
          'text-hint': mix('--m-text-hint', '#484850'),
          'text-label': mix('--m-text-label', '#a0a0b0'),
          danger: mix('--studio-danger', '#ef4444'),
          'danger-bright': mix('--studio-danger', '#f87171'),
          warning: mix('--studio-warning', '#f59e0b'),
          'warning-bright': mix('--studio-warning', '#fbbf24'),
          success: mix('--studio-success', '#10b981'),
          'success-bright': mix('--studio-success', '#34d399'),
          info: mix('--studio-info', '#3b82f6'),
          'info-bright': mix('--studio-info', '#60a5fa'),
          accent: mix('--m-accent', '#8b5cf6'),
          'accent-bright': mix('--m-accent-bright', '#a78bfa'),
          'accent-glow': mix('--m-accent-glow', '#c4b5fd'),
          glow: mix('--m-accent', '#7c3aed'),
          electric: mix('--studio-info', '#06b6d4'),
        },
      },
    },
  },
  plugins: [],
}
