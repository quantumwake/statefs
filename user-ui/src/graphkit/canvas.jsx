import { useEffect, useRef } from 'react'
import { useKGraph } from '@quantumwake/kgraph'
import { TerminalButton, TerminalSelect } from '@quantumwake/terminal-ux-components'
import { LAYOUT_OPTIONS, TRACE_OPTIONS, organizeWith } from './layouts'

// canvas.jsx — the parts of a graph view that both consoles draw the same
// way: the Organizer that runs the chosen layout, the Fit button, and the
// Layout and Trace pickers of the toolbar. See layouts.js for why the two
// consoles each have a copy (sameFiles.test.js keeps them equal).

// frame fits the graph in view. `fit` is FitViewOptions (padding,
// maxZoom) and two of graphkit's own:
//
//   minZoom   never frame smaller than this: a large graph stays readable
//             and the person pans to the rest, rather than a picture of
//             tiny cards. The view then shows `anchor` (a node id), at the
//             left edge's middle (anchorAt 'left', for a left-to-right
//             layout) or in the centre.
//
// `area` is the canvas's box (a ref). kgraph's fitView has no minimum, so
// the zoom is read back once the fit has landed and raised when needed.
export function frame(kg, area, fit = {}, duration = 0) {
  const { minZoom, anchor, anchorAt, ...opts } = fit
  kg.fitView({ padding: 0.06, ...opts, duration })
  if (!minZoom) return undefined
  return setTimeout(() => {
    const k = kg.latest ? kg.latest() : kg
    const box = area?.current?.getBoundingClientRect()
    const v = k.getViewport()
    if (!box || v.zoom >= minZoom) return
    const r = anchor && k.getNodeRect(anchor)
    const cx = r ? r.x + r.width / 2 : (box.width / 2 - v.x) / v.zoom
    const cy = r ? r.y + r.height / 2 : (box.height / 2 - v.y) / v.zoom
    const sx = anchorAt === 'left' && r ? 24 + (r.width / 2) * minZoom : box.width / 2
    k.setViewport({ x: sx - cx * minZoom, y: box.height / 2 - cy * minZoom, zoom: minZoom })
  }, duration + 40)
}

// Organizer runs the layout from inside the canvas (useKGraph only works
// there): on the first paint without animation, then animated (`animate`
// ms, default 500) whenever `layoutKey` changes (the shape, the folds or
// the layout). `extra` is a function of the layout's name, read when the
// layout runs, so a resize alone does not re-run it. With `area` (a ref to the canvas's box)
// the view is framed again when that box changes size. `fit` tunes the
// framing (see frame).
export function Organizer({ layoutKey, choice, extra, onDone, area, fit, animate = 500 }) {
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
    let late
    let raf = requestAnimationFrame(() => {
      raf = requestAnimationFrame(() => {
        const { kg: k, choice: c, extra: x } = latest.current
        const ms = first.current ? 0 : animate
        k.organize({ ...organizeWith(c, x ? x(c) : {}), animate: ms, fitView: false })
        timer = setTimeout(() => {
          late = frame(view.current, area, latest.current.fit, first.current ? 0 : 300)
          first.current = false
          onDone?.()
        }, ms + 60)
      })
    })
    return () => { cancelAnimationFrame(raf); clearTimeout(timer); clearTimeout(late) }
  }, [layoutKey, onDone]) // eslint-disable-line react-hooks/exhaustive-deps

  useEffect(() => {
    const el = area?.current
    if (!el || typeof ResizeObserver === 'undefined') return undefined
    let raf = 0
    let late
    const refit = new ResizeObserver(() => {
      if (first.current) return
      cancelAnimationFrame(raf)
      raf = requestAnimationFrame(() => { clearTimeout(late); late = frame(view.current, area, latest.current.fit, 0) })
    })
    refit.observe(el)
    return () => { refit.disconnect(); cancelAnimationFrame(raf); clearTimeout(late) }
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
