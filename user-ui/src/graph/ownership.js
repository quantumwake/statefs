// ownership.js — the ONE vocabulary for what a seat holds on namespaces,
// shared by the canvas (the member → namespaces edge label) and the
// inspector (the member's summary line), so the two always agree:
//
//   owns 12 · granted 3 (2 read · 1 write)
//
// Rights hang off the SEAT (PERMISSIONS.md §0): namespaces it created
// (`owned_counts`) and namespaces other members shared with it
// (`granted_counts`, by access). Both come with /api/v1/tenant/graph.

// grantedTotal: how many namespaces a seat is granted, any access.
export const grantedTotal = (counts) => (counts?.read || 0) + (counts?.write || 0)

// ownershipWords: the summary for one seat. `owns` is the owned count,
// `counts` the seat's {read, write}. "owns 0" is said out loud only when
// the seat holds nothing at all, so a bare seat still reads.
export function ownershipWords(owns, counts) {
  const n = grantedTotal(counts)
  const parts = []
  if (owns || !n) parts.push(`owns ${owns || 0}`)
  if (n) {
    const by = ['read', 'write'].filter((a) => counts[a]).map((a) => `${counts[a]} ${a}`)
    parts.push(`granted ${n} (${by.join(' · ')})`)
  }

  return parts.join(' · ')
}

// holdsAnything: whether the seat touches namespaces at all — the canvas
// draws the edge only then.
export const holdsAnything = (owns, counts) => !!owns || grantedTotal(counts) > 0
