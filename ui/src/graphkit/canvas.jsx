import { useEffect, useRef } from 'react'
import { useKGraph } from '@quantumwake/kgraph'
import { TerminalButton, TerminalSelect } from '@quantumwake/terminal-ux-components'
import { LAYOUT_OPTIONS, TRACE_OPTIONS, organizeWith } from './layouts'

// canvas.jsx — the parts of a graph view that both consoles draw the same
// way: the Organizer that runs the chosen layout, the Fit button, and the
// Layout and Trace pickers of the toolbar. See layouts.js for why the two
// consoles each have a copy (sameFiles.test.js keeps them equal).

// Organizer runs the layout from inside the canvas (useKGraph only works
// there): on the first paint without animation, then animated whenever
// `layoutKey` changes (the shape, the folds or the layout). `extra` is a
// function, read when the layout runs, so a resize alone does not re-run
// it. With `area` (a ref to the canvas's box) the view is framed again when
// that box changes size. `fit` tunes the framing.
export function Organizer({ layoutKey, choice, extra, onDone, area, fit }) {
  const kg = useKGraph()
  const latest = useRef({ kg, choice, extra, fit })
  useEffect(() => { latest.current = { kg, choice, extra, fit } })
  const first = useRef(true)

  useEffect(() => {
    // Two frames on: the new nodes have been measured by then. The view is
    // framed once the nodes have arrived, from their measured boxes.
    let timer
    let raf = requestAnimationFrame(() => {
      raf = requestAnimationFrame(() => {
        const { kg: k, choice: c, extra: x } = latest.current
        const animate = first.current ? 0 : 500
        k.organize({ ...organizeWith(c, x ? x() : {}), animate, fitView: false })
        timer = setTimeout(() => {
          const l = latest.current
          l.kg.fitView({ padding: 0.06, ...l.fit, duration: first.current ? 0 : 300 })
          first.current = false
          onDone?.()
        }, animate + 60)
      })
    })
    return () => { cancelAnimationFrame(raf); clearTimeout(timer) }
  }, [layoutKey, onDone])

  useEffect(() => {
    const el = area?.current
    if (!el || typeof ResizeObserver === 'undefined') return undefined
    let raf = 0
    const refit = new ResizeObserver(() => {
      if (first.current) return
      cancelAnimationFrame(raf)
      raf = requestAnimationFrame(() => latest.current.kg.fitView({ padding: 0.06, ...latest.current.fit, duration: 0 }))
    })
    refit.observe(el)
    return () => { refit.disconnect(); cancelAnimationFrame(raf) }
  }, [area])
  return null
}

// FitButton frames the whole graph.
export function FitButton({ fit }) {
  const { fitView } = useKGraph()
  return <TerminalButton size="small" variant="ghost" onClick={() => fitView({ padding: 0.08, ...fit, duration: 300 })}>Fit</TerminalButton>
}

// Picker: a toolbar label and its select.
function Picker({ label, value, onChange, options }) {
  return (
    <label className="flex items-center gap-2 text-xs text-studio-faint">
      <span className="font-semibold uppercase tracking-[0.06em] text-studio-quiet">{label}</span>
      <TerminalSelect size="small" value={value} onChange={onChange} options={options} />
    </label>
  )
}

export const LayoutPicker = ({ value, onChange }) => <Picker label="Layout" value={value} onChange={onChange} options={LAYOUT_OPTIONS} />
export const TracePicker = ({ value, onChange }) => <Picker label="Trace" value={value} onChange={onChange} options={TRACE_OPTIONS} />
