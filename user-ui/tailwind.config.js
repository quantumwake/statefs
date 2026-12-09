/** @type {import('tailwindcss').Config} */
// The console's look (docs/STYLE-GUIDE.md in
// @quantumwake/terminal-ux-components, "Typography: host setup"): IBM Plex
// Sans for everything a person reads, IBM Plex Mono (font-mono) only for
// machine text — ids, usernames, sizes, code. The Terminal* components take
// their family from `font-ibm-plex` and the body, so both name Sans here.
// Colours are the library's theme variables: midnight-* (--m-*) for the
// Terminal* components, studio-* (--studio-*) for this app's own text and
// surfaces, so everything follows the chosen theme.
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
          ground: 'var(--studio-ground, #0f0e0d)',
          header: 'var(--studio-header, #141210)',
          panel: 'var(--studio-panel, #151311)',
          card: 'var(--studio-card, #1a1714)',
          selected: 'var(--studio-selected, #2b2520)',
          line: 'var(--studio-line, #2a2622)',
          rule: 'var(--studio-rule, #221f1b)',
          dashed: 'var(--studio-dashed, #3a342e)',
          track: 'var(--studio-track, #1c1a17)',
          terminal: 'var(--studio-terminal, #0a0908)',
          text: 'var(--studio-text, #ece6df)',
          muted: 'var(--studio-text-muted, #c9c0b6)',
          faint: 'var(--studio-text-faint, #a39a90)',
          quiet: 'var(--studio-text-quiet, #8a8178)',
          accent: 'var(--studio-accent, #e8743b)',
          link: 'var(--studio-link, #f0a070)',
          notice: 'var(--studio-notice, #f3d2b0)',
          danger: 'var(--studio-danger, #e5534b)',
          success: 'var(--studio-success, #4cc38a)',
        },
        // semantic aliases used across this app, mapped to midnight tokens
        ink: 'var(--m-base, #0e0e10)',
        panel: 'var(--m-surface, #161618)',
        edge: 'var(--m-border, #333338)',
        accent: 'var(--m-accent, #8b5cf6)',
        // The midnight palette is the library's theme variables (--m-*,
        // and --studio-* for the state colours), so the Terminal*
        // components and this app's own classes follow the chosen theme
        // (docs/STYLE-GUIDE.md in @quantumwake/terminal-ux-components,
        // "Tailwind hosts"). The fallbacks are the old midnight values.
        midnight: {
          base: 'var(--m-base, #0e0e10)',
          surface: 'var(--m-surface, #161618)',
          elevated: 'var(--m-elevated, #1e1e22)',
          raised: 'var(--m-raised, #28282e)',
          input: 'var(--m-input, #1e1e22)',
          border: 'var(--m-border, #333338)',
          'border-subtle': 'var(--m-border-subtle, #404048)',
          'border-glow': 'var(--m-border-glow, #505058)',
          'text-primary': 'var(--m-text-primary, #ffffff)',
          'text-secondary': 'var(--m-text-secondary, #e8e8ec)',
          'text-body': 'var(--m-text-body, #c8c8d0)',
          'text-muted': 'var(--m-text-muted, #9898a0)',
          'text-subdued': 'var(--m-text-subdued, #707078)',
          'text-disabled': 'var(--m-text-disabled, #585860)',
          'text-hint': 'var(--m-text-hint, #484850)',
          'text-label': 'var(--m-text-label, #a0a0b0)',
          danger: 'var(--studio-danger, #ef4444)',
          'danger-bright': 'var(--studio-danger, #f87171)',
          warning: 'var(--studio-warning, #f59e0b)',
          'warning-bright': 'var(--studio-warning, #fbbf24)',
          success: 'var(--studio-success, #10b981)',
          'success-bright': 'var(--studio-success, #34d399)',
          info: 'var(--studio-info, #3b82f6)',
          'info-bright': 'var(--studio-info, #60a5fa)',
          accent: 'var(--m-accent, #8b5cf6)',
          'accent-bright': 'var(--m-accent-bright, #a78bfa)',
          'accent-glow': 'var(--m-accent-glow, #c4b5fd)',
          glow: 'var(--m-accent, #7c3aed)',
          electric: 'var(--studio-info, #06b6d4)',
        },
      },
    },
  },
  plugins: [],
}
