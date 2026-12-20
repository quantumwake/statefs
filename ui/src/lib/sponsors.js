// sponsors.js: who sponsors a seat, and which row it sits under in a list.
// SHARED by both consoles: ui/src/lib/sponsors.js is the same file, and
// ui/src/kinds/sameFiles.test.js fails when the two differ.
//
// sponsorOf: the member that sponsors a seat, for the counts, the sponsor
// filter and "on behalf of". A person has no sponsor here; a seat that names
// itself has none.
export function sponsorOf(m) {
  if (!m || m.kind === 'person' || !m.sponsor || m.sponsor === m.username) return ''
  return m.sponsor
}

// parentOf: the row a seat sits under in a tree: its sponsor, except for an
// administrator. A seat with admin rights is never hidden in a closed group: it
// is a top-level row, and its sponsor still counts it.
export const parentOf = (m) => (m?.is_admin ? '' : sponsorOf(m))
