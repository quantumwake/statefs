// frame.js — fitting a graph in view with a floor on the zoom. A pure
// function over a kgraph handle (useKGraph), so it is tested without a
// canvas. See layouts.js for why the two consoles each have a copy. This
// belongs in kgraph (fitView with minZoom and an anchor); move it there in
// the next library release.

// frame fits the graph in view. `fit` is FitViewOptions (padding,
// maxZoom) and graphkit's own:
//
//   minZoom   never frame smaller than this: a large graph stays readable
//             and the person pans to the rest, rather than a picture of
//             tiny cards.
//   anchor    the node the view holds when the whole graph does not fit at
//             minZoom: the anchor and its `near` nearest nodes (default
//             8) are framed instead, so the view shows where to start and
//             what is round it, never an empty part of the canvas.
//   skip      nodes never counted as near (open frames, say).
//
// `area` is the canvas's box (a ref). kgraph's fitView has no minimum, so
// the zoom is read back once a fit has landed. Returns a cancel function.
export function frame(kg, area, fit = {}, duration = 0) {
  const { minZoom, anchor, near = 8, skip, ...opts } = fit
  const view = () => (kg.latest ? kg.latest() : kg)
  const timers = []
  const later = (fn, ms) => timers.push(setTimeout(fn, ms))
  const cancel = () => timers.forEach(clearTimeout)
  kg.fitView({ padding: 0.06, ...opts, duration })
  if (!minZoom) return cancel
  later(() => {
    const k = view()
    if (k.getViewport().zoom >= minZoom) return
    const box = area?.current?.getBoundingClientRect()
    const r = anchor && k.getNodeRect(anchor)
    if (!r) return box && k.setViewport(zoomed(k.getViewport(), box, minZoom))
    const mid = (q) => ({ x: q.x + q.width / 2, y: q.y + q.height / 2 })
    const c = mid(r)
    const nearest = k.getNodes()
      .filter((n) => n.id !== anchor && !n.hidden && !skip?.(n))
      .map((n) => ({ id: n.id, rect: k.getNodeRect(n.id) }))
      .filter((n) => n.rect)
      .sort((a, b) => Math.hypot(mid(a.rect).x - c.x, mid(a.rect).y - c.y) - Math.hypot(mid(b.rect).x - c.x, mid(b.rect).y - c.y))
      .slice(0, near)
    view().fitView({ padding: 0.06, ...opts, nodes: [anchor, ...nearest.map((n) => n.id)], duration: 0 })
    later(() => {
      const v = view().getViewport()
      if (v.zoom >= minZoom || !box) return
      // Still too small: at minZoom, hold the anchor and its nearest node
      // (half way between them) when both fit on the screen, else the
      // anchor alone.
      const first = nearest[0] && mid(nearest[0].rect)
      const fits = first && Math.abs(first.x - c.x) * minZoom < box.width * 0.8 && Math.abs(first.y - c.y) * minZoom < box.height * 0.8
      const p = fits ? { x: (c.x + first.x) / 2, y: (c.y + first.y) / 2 } : c
      view().setViewport({ x: box.width / 2 - p.x * minZoom, y: box.height / 2 - p.y * minZoom, zoom: minZoom })
    }, 40)
  }, duration + 40)
  return cancel
}

// zoomed: the viewport at `zoom`, about the middle of the box.
function zoomed(v, box, zoom) {
  const cx = (box.width / 2 - v.x) / v.zoom
  const cy = (box.height / 2 - v.y) / v.zoom
  return { x: box.width / 2 - cx * zoom, y: box.height / 2 - cy * zoom, zoom }
}
