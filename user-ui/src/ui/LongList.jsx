// LongList: the rows of a list inside an open row or a window. A short list is
// drawn as it is. A long one gets a search field and a limit of its height, so
// that 250 rows never push the rest of the panel away.
import { useState } from 'react'
import { TerminalInput } from '@quantumwake/terminal-ux-components'
import { muted } from './bits'

// LONG: with more rows than this, a list is long.
export const LONG = 8

// `wrap` puts the rows in their own list element, when each is a card of its own:
// the search field then lines up with the cards.
export function LongList({ rows, textOf, label, wrap, children }) {
  const [q, setQ] = useState('')
  const draw = (list) => (wrap ? wrap(list.map(children)) : list.map(children))
  if (rows.length <= LONG) return draw(rows)
  const want = q.trim().toLowerCase()
  const shown = want ? rows.filter((r) => textOf(r).toLowerCase().includes(want)) : rows
  return (
    <>
      <div className={`flex items-center gap-3 ${wrap ? '' : 'px-4 py-3'}`}>
        <label className="w-64 max-w-full"><span className="sr-only">Search: {label}</span><TerminalInput size="small" value={q} onChange={(e) => setQ(e.target.value)} placeholder="Search by name" /></label>
        {want && <span role="status" className="text-xs text-studio-faint">{shown.length.toLocaleString()} of {rows.length.toLocaleString()}</span>}
      </div>
      {/* Focusable, so the keyboard can scroll it (a scroll box with rows that hold no button). */}
      <div tabIndex={0} role="group" aria-label={label} className={`max-h-96 overflow-y-auto ${wrap ? '' : 'border-t border-studio-rule'}`}>
        {shown.length ? draw(shown) : <p className={`m-0 px-4 py-3 ${muted}`}>Nothing matches.</p>}
      </div>
    </>
  )
}
