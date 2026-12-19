// openRows.js: which rows of a list are open (a click opens a row in place; a
// second click closes it). The page owns the state, as the library row wants:
// several rows can be open, and they stay open while the page is. A link
// (/o/<org>/<section>/<id>) names one row: `linked` is the key of that row
// once the page has found it, and it opens; a later link opens another and
// keeps the first.
import { useCallback, useEffect, useState } from 'react'

export function useOpenRows(linked = '') {
  const [open, setOpen] = useState(() => new Set(linked ? [linked] : []))
  useEffect(() => { if (linked) setOpen((o) => (o.has(linked) ? o : new Set(o).add(linked))) }, [linked])
  const toggle = useCallback((key) => setOpen((o) => { const next = new Set(o); if (!next.delete(key)) next.add(key); return next }), [])
  const add = useCallback((key) => setOpen((o) => (o.has(key) ? o : new Set(o).add(key))), [])
  // move: the row `from` is now named `to` (a rename); it stays open under the new name.
  const move = useCallback((from, to) => setOpen((o) => {
    if (!o.has(from)) return o
    const next = new Set(o)
    next.delete(from)
    next.add(to)
    return next
  }), [])
  // retain: only the rows whose keys still exist stay open. A deleted row
  // is forgotten, so a later row of the same name starts closed.
  const retain = useCallback((keys) => setOpen((o) => {
    const live = new Set(keys)
    const next = new Set([...o].filter((k) => live.has(k)))
    return next.size === o.size ? o : next
  }), [])
  return { open, isOpen: (key) => open.has(key), toggle, add, move, retain }
}

// The row element is named for its key, so a link to #<id> reaches it.
export const rowId = (kind, key) => `${kind}-${String(key).replace(/[^A-Za-z0-9_-]/g, '_')}`
