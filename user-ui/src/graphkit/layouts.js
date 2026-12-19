// layouts.js — the views a graph canvas can switch between, and the
// viewer's stored choice. Pure functions, no React.
//
// graphkit is shared by the two consoles: ui/src/graphkit (the operator
// console's topology) and user-ui/src/graphkit (home's identity graph).
// Each console is its own package and its own image, so each has a copy;
// sameFiles.test.js fails when the copies differ: change both.
// This belongs in @quantumwake/kgraph-extended (it has the layouts but no
// table of them, no picker and no stored choice); move it there in the
// next library release and delete both copies.
import { treeLayout, radialLayout, concentricLayout, forceLayout, circleLayout, gridLayout } from '@quantumwake/kgraph-extended'

// LAYOUTS: what the Layout picker offers, in its order. `layered` is
// kgraph's own (compound-aware) layout, so it needs no function.
export const LAYOUTS = {
  layered: { label: 'Layered', options: { direction: 'TB' } },
  tree: { label: 'Tree', options: { layout: treeLayout, direction: 'TB' } },
  radial: { label: 'Radial', options: { layout: radialLayout } },
  concentric: { label: 'Concentric', options: { layout: concentricLayout } },
  force: { label: 'Force', options: { layout: forceLayout } },
  circle: { label: 'Circle', options: { layout: circleLayout } },
  grid: { label: 'Grid', options: { layout: gridLayout } },
}
export const LAYOUT_OPTIONS = Object.entries(LAYOUTS).map(([value, l]) => ({ value, label: l.label }))

// TRACE_OPTIONS: what the hover trace lights (focusGraph `mode`).
export const TRACE_OPTIONS = [
  { value: 'lineage', label: 'Both ways' },
  { value: 'downstream', label: 'What depends on it' },
  { value: 'upstream', label: 'What it depends on' },
]
const TRACES = new Set(TRACE_OPTIONS.map((t) => t.value))

// organizeWith is the kgraph `organize` options for a layout. `extra` is
// the console's own (group frame sizes, a direction, the grid's shape and
// order). `extra.root` is the radial layout's centre and is given to the
// radial layout only: in a nested graph the other layouts lay out each
// frame on its own, where that root is not present.
export function organizeWith(choice, extra = {}) {
  const { root, ...rest } = extra
  const layout = LAYOUTS[choice] || LAYOUTS.layered
  const centre = choice === 'radial' && root ? { root } : {}
  return { ...layout.options, nodeGap: 28, layerGap: 72, cellGap: 24, ...rest, ...centre }
}

// Edge ends follow the layout. A layout with a direction (layered, tree)
// joins the sides that face along it: bottom → top for TB, right → left
// for LR, so a line leaves a card where the next layer is. The other
// layouts place nodes all round, so a line joins the two sides that face
// each other (kgraph `floating`) and is drawn straight.
//
// `fixed` with a handle id that the node does not register puts the end
// at that side's midpoint (kgraph's handle-id rule: -1 top, -2 left,
// -3 right, -4 bottom). A node that registers the handle keeps its own
// place for it.
const DIRECTED = new Set(['layered', 'tree'])
const SIDES = {
  TB: { sourceHandle: 'source-4', targetHandle: 'target-1' },
  LR: { sourceHandle: 'source-3', targetHandle: 'target-2' },
}

// edgeEnds is how an edge attaches in a layout: `direction` is the one the
// console gives that layout (TB when it gives none).
export function edgeEnds(choice, direction = 'TB') {
  if (!DIRECTED.has(choice)) return { anchor: 'floating', path: 'straight' }
  return { anchor: 'fixed', path: 'bezier', ...(SIDES[direction] || SIDES.TB) }
}

// alignEdges gives every edge the ends of the layout in use.
export function alignEdges(edges, choice, direction) {
  const ends = edgeEnds(choice, direction)
  return edges.map((e) => ({ ...e, ...ends }))
}

// pickLayout is the stored layout when it still exists, else the fallback.
export const pickLayout = (stored, fallback) => (LAYOUTS[stored] ? stored : fallback)

// pickTrace is the stored trace mode when it still exists, else 'lineage'.
export const pickTrace = (stored) => (TRACES.has(stored) ? stored : 'lineage')

// Per-viewer conveniences (the layout, the trace mode, a layer switch) are
// kept in the browser's storage. Storage may be closed (a private window,
// a test without a DOM); the canvas works the same without it. `store` is
// for tests; the console uses localStorage.
const storage = (store) => {
  if (store) return store
  try { return globalThis.localStorage || null } catch { return null }
}

export function loadPrefs(key, store) {
  try {
    const v = JSON.parse(storage(store)?.getItem(key) || '{}')
    return v && typeof v === 'object' ? v : {}
  } catch {
    return {}
  }
}

// savePrefs merges `patch` into what is stored under `key`.
export function savePrefs(key, patch, store) {
  try {
    storage(store)?.setItem(key, JSON.stringify({ ...loadPrefs(key, store), ...patch }))
  } catch {
    // storage closed or full: the choice lasts for this page only
  }
}
