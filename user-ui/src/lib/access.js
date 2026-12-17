// access.js: the words for who can open a namespace, and how. The window
// that gives access (org/dialogs/GrantDialog.jsx) and its lists use them, so
// they say the same thing about the same account.
//
// The rule of the directory: the owner and the administrators can read and
// write. Another account needs a grant, which is read or write. A namespace
// with no owner that no application made is open to all members.
import { personName } from './people'

export const LEVEL = { read: 'Read', write: 'Read and write' }

// openToAll: no owner and no application that made it.
export const openToAll = (n) => !!n && !n.owner_membership_id && !n.created_by_membership_id

// standing: why this account needs no grant here, or ''.
export function standing(member, meta) {
  if (member?.is_admin) return 'administrator'
  if (member?.id && meta?.owner_membership_id === member.id) return 'owner'
  return openToAll(meta) ? 'open' : ''
}

const STANDING = { administrator: 'Administrator: reads and writes', owner: 'Owner: reads and writes', open: 'Reads and writes, as all members do' }

// nowWords: what the account has in this place now. `had` is its grant.
export function nowWords(member, meta, had) {
  return STANDING[standing(member, meta)] || (had ? LEVEL[had.access] || had.access : 'No access given')
}

// byNamespace: the grants of a list, for each namespace.
export function byNamespace(grants) {
  const out = new Map()
  for (const g of grants || []) out.set(g.namespace, [...(out.get(g.namespace) || []), g])
  return out
}

// ownerWords: "Owner: Ada Lovelace". An owner that this account cannot see
// in the list of members has no name here.
export function ownerWords(n, members, myUsername) {
  if (!n.owner_membership_id) return n.created_by_membership_id ? 'Made by an application' : 'No owner'
  const owner = (members || []).find((m) => m.id === n.owner_membership_id)
  if (!owner) return ''
  return owner.username === myUsername ? 'Owner: you' : `Owner: ${personName(owner)}`
}

// sharedWords: how many accounts have a grant. `grants` undefined = the
// grants are not read, so it says nothing about them.
export function sharedWords(n, grants) {
  if (openToAll(n)) return 'All members can read and write'
  if (!grants) return ''
  const count = grants.length
  return count ? `Access given to ${count} account${count === 1 ? '' : 's'}` : 'Access given to nobody else'
}
