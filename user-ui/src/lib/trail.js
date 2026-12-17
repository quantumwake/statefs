// trail.js: what the properties show, and the way back. A selection on a
// page starts a new trail; a link inside the properties (a member's
// credential) adds to it, so "Back" returns to the member.
import { useCallback, useState } from 'react'

export function useTrail() {
  const [{ sel, trail }, set] = useState({ sel: null, trail: [] })
  const select = useCallback((s) => set({ sel: s, trail: [] }), [])
  const follow = useCallback((s) => set((at) => ({ sel: s, trail: [...at.trail, at.sel] })), [])
  // back also runs when the thing on the screen is gone (a revoked key).
  const back = useCallback(() => set((at) => ({ sel: at.trail.at(-1) || null, trail: at.trail.slice(0, -1) })), [])
  return { sel, last: trail.at(-1) || null, select, follow, back }
}
