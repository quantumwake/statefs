// openRows.js: which rows of a list are open (a click opens a row in place; a
// second click closes it). The page owns the state, as the library row wants:
// several rows can be open, and they stay open while the page is. A link of the
// console (#/<section>/<item>, shell/sections.js) names one row: `linked` is
// the key of that row, and it opens; a later link opens another and keeps the
// first.
import { useCallback, useEffect, useState } from 'react'

export function useOpenRows(linked = '') {
  const [open, setOpen] = useState(() => new Set(linked ? [linked] : []))
  useEffect(() => { if (linked) setOpen((o) => (o.has(linked) ? o : new Set(o).add(linked))) }, [linked])
  const toggle = useCallback((key) => setOpen((o) => { const next = new Set(o); if (!next.delete(key)) next.add(key); return next }), [])
  const add = useCallback((key) => setOpen((o) => (o.has(key) ? o : new Set(o).add(key))), [])
  return { open, isOpen: (key) => open.has(key), toggle, add }
}

// The row element is named for its key, so the page can scroll to it.
export const rowId = (kind, key) => `${kind}-${String(key).replace(/[^A-Za-z0-9_-]/g, '_')}`

// useReveal scrolls a linked row into view once the page has drawn it.
// `ready` is true when the row can be there (the list has loaded).
export function useReveal(kind, linked, ready = true) {
  useEffect(() => {
    if (!linked || !ready) return
    document.getElementById(rowId(kind, linked))?.scrollIntoView?.({ block: 'nearest' })
  }, [kind, linked, ready])
}
