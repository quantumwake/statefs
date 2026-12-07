import { useCallback, useMemo, useState } from 'react'

// canvasMenu: the glue between kgraph's built-in canvas features and a
// console whose nodes and edges are DOMAIN RECORDS, not drawings.
//
// kgraph's context menu ships generic items (focus, fit, zoom, organize,
// path type, anchors, pivots, delete). The view items are kept; "Delete
// node" / "Delete edge" are dropped, because removing a member, a
// credential or a grant is a mutation, and mutations go through the
// console's dialogs, never a canvas gesture.

const isDelete = (i) => i.danger && /^Delete /.test(i.label || '')

// tidy drops leading, trailing and doubled separators, and a section label
// left with nothing under it.
export function tidy(items) {
  const out = []
  for (const i of items) {
    if (i.type === 'separator' && (!out.length || out[out.length - 1].type === 'separator')) continue
    out.push(i)
  }
  while (out.length && out[out.length - 1].type === 'separator') out.pop()
  return out.filter((i, n) => i.type !== 'label' || (out[n + 1] && out[n + 1].type !== 'separator' && out[n + 1].type !== 'label'))
}

// viewOnly: the built-in items without the ones that delete.
export const viewOnly = (items) => tidy(items.filter((i) => !isDelete(i)))

// only: the built-in items with these labels, in their order.
export const only = (items, labels) => items.filter((i) => labels.includes(i.label))

// copyText copies to the clipboard and says so through the console's own
// feedback channel.
export function copyText(text, what, say) {
  if (!text) return
  const done = navigator.clipboard?.writeText(text)
  if (!done) return say?.(`${what}: clipboard unavailable`)
  done.then(() => say?.(`${what} copied`), () => say?.(`${what}: copy failed`))
}

// useEdgeOverrides keeps the viewer's per-edge choices from the canvas's
// edge menu (path type, anchors, pivots) over edges the console REBUILDS
// from data on every refresh. Session-local: a view preference, never
// shared state. A path the viewer picks wins over obstacle routing.
export function useEdgeOverrides() {
  const [patches, setPatches] = useState({})
  const onEdgesChange = useCallback((changes) => {
    const updates = changes.filter((c) => c.type === 'update')
    if (!updates.length) return

    setPatches((prev) => {
      const next = { ...prev }
      for (const c of updates) next[c.id] = { ...next[c.id], ...c.patch }
      return next
    })
  }, [])
  const apply = useCallback((edges) => {
    if (!Object.keys(patches).length) return edges

    return edges.map((e) => {
      const p = patches[e.id]
      if (!p) return e
      return { ...e, ...p, data: p.path && e.data ? { ...e.data, route: undefined } : e.data }
    })
  }, [patches])
  const reset = useCallback(() => setPatches({}), [])
  return useMemo(() => ({ onEdgesChange, apply, reset, dirty: Object.keys(patches).length > 0 }), [onEdgesChange, apply, reset, patches])
}
