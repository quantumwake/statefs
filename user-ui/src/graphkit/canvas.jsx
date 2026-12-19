import { useEffect, useRef } from 'react'
import { useKGraph } from '@quantumwake/kgraph'
import { TerminalButton, TerminalSelect } from '@quantumwake/terminal-ux-components'
import { LAYOUT_OPTIONS, TRACE_OPTIONS, organizeWith } from './layouts'
import { frame } from './frame'

// canvas.jsx — the parts of a graph view that both consoles draw the same
// way: the Organizer that runs the chosen layout, the Fit button, and the
// Layout and Trace pickers of the toolbar. See layouts.js for why the two
// consoles each have a copy (sameFiles.test.js keeps them equal).

// Organizer runs the layout from inside the canvas (useKGraph only works
// there): on the first paint without animation, then animated (`animate`
// ms, default 500) whenever `layoutKey` changes (the shape, the folds or
// the layout). `extra` is a function of the layout's name, read when the
// layout runs, so a resize alone does not re-run it. With `area` (a ref to the canvas's box)
// the view is framed again when that box changes size. `fit` tunes the
// framing (see frame). `settle` (ms, default 60) is how long the cards
// get to land before the fit; with settle 0 and no animation the fit runs
// in the next frame (the access graph's way).
export function Organizer({ layoutKey, choice, extra, onDone, area, fit, animate = 500, settle = 60 }) {
  const kg = useKGraph()
  const latest = useRef({ kg, choice, extra, fit })
  useEffect(() => { latest.current = { kg, choice, extra, fit } })
  const first = useRef(true)
  // view: the latest kgraph handle, for a frame that reads it back later.
  const view = useRef(null)
  view.current = { ...kg, latest: () => latest.current.kg }

  useEffect(() => {
    // Two frames on: the new nodes have been measured by then. The view is
    // framed once the nodes have arrived, from their measured boxes.
    let timer
    let late = () => {}
    const fitNow = () => {
      late = frame(view.current, area, latest.current.fit, first.current ? 0 : 300)
      first.current = false
      onDone?.()
    }
    let raf = requestAnimationFrame(() => {
      raf = requestAnimationFrame(() => {
        const { kg: k, choice: c, extra: x } = latest.current
        const ms = first.current ? 0 : animate
        k.organize({ ...organizeWith(c, x ? x(c) : {}), animate: ms, fitView: false })
        if (ms === 0 && settle === 0) raf = requestAnimationFrame(fitNow)
        else timer = setTimeout(fitNow, ms + settle)
      })
    })
    return () => { cancelAnimationFrame(raf); clearTimeout(timer); late() }
  }, [layoutKey, onDone]) // eslint-disable-line react-hooks/exhaustive-deps

  useEffect(() => {
    const el = area?.current
    if (!el || typeof ResizeObserver === 'undefined') return undefined
    let raf = 0
    let late = () => {}
    const refit = new ResizeObserver(() => {
      if (first.current) return
      cancelAnimationFrame(raf)
      raf = requestAnimationFrame(() => { late(); late = frame(view.current, area, latest.current.fit, 0) })
    })
    refit.observe(el)
    return () => { refit.disconnect(); cancelAnimationFrame(raf); late() }
  }, [area])
  return null
}

// FitButton frames the whole graph (see frame for `fit` and `area`).
export function FitButton({ fit, area }) {
  const kg = useKGraph()
  const latest = useRef(kg)
  latest.current = kg
  const onClick = () => frame({ ...kg, latest: () => latest.current }, area, { padding: 0.08, ...fit }, 300)
  return <TerminalButton size="small" variant="ghost" onClick={onClick}>Fit</TerminalButton>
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
