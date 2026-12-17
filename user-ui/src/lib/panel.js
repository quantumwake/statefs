// panel.js: how a person likes the properties panel (org/Properties.jsx):
// beside the page or floating, and how wide. It stays in this browser. A
// browser that stores nothing uses the defaults each time.
const KEY = 'statefs-home-panel'
export const MIN_WIDTH = 320
export const DEFAULT_WIDTH = 440

// A space that is smaller has no room for the page and the panel side by
// side; the panel is then a window.
export const MIN_SPACE = 900

export function readPanel() {
  let had = {}
  try { had = JSON.parse(localStorage.getItem(KEY)) || {} } catch { /* the defaults */ }
  return { floating: had.floating === true, width: had.width >= MIN_WIDTH ? Math.round(had.width) : DEFAULT_WIDTH }
}

export function writePanel(p) {
  try { localStorage.setItem(KEY, JSON.stringify(p)) } catch { /* the choice holds for this page only */ }
}

// widthOf: the width to keep after a drag to `share` of `total`: never more
// than the half that panelSizes shows.
export const widthOf = (share, total) => Math.round(Math.min(share, 1 / 2) * total)

// panelSizes: the shares of the page and the panel, for a panel of `width`
// pixels in a space of `total`. The panel keeps its width when the window
// changes, but never takes more than half of the space. A space that is not
// measured yet (0) gives a third to the panel.
export function panelSizes(width, total) {
  if (!(total > 0)) return [2 / 3, 1 / 3]
  const share = Math.min(Math.max(width, MIN_WIDTH) / total, 1 / 2)
  return [1 - share, share]
}
