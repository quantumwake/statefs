// trash.js: the deleted namespaces of an organization. The directory keeps a
// deleted namespace for some days; until then it can be restored, with its data
// and its grants (cluster/pkg/api/trash.go). An administrator sees all of them, any
// other seat the ones that it owns or that an agent it sponsors owns: the
// directory decides, home filters nothing.
import { nsLabel } from '../ui/bits'
import { holds } from './caps'
import { session } from '../api'
import { orgPath } from './router'

// The view of the deleted namespaces, on the Namespaces page.
export const DELETED = 'deleted'
export const deletedPath = () => `${orgPath(session.tenant(), 'namespaces')}?view=${DELETED}`

const count = (n, one) => `${n.toLocaleString()} ${one}${n === 1 ? '' : 's'}`

// trashOf reads a useResource('trash') answer:
//   on     true, or false when this directory deletes at once (its 503 says
//          so; a proxy's 503 in a restart does not), or when it is too old to
//          know ?deleted=true: it then answers its ordinary list, with no
//          retention_days. undefined while nothing is known.
//   rows   the deleted namespaces, the first to be removed first
//   days   how many days a namespace that is deleted now is kept
const NO_TRASH = 'namespace trash not enabled' // cluster/pkg/api/trash.go, trashEnabled
export function trashOf({ data, error }) {
  if (error) return { on: error.status === 503 && error.message === NO_TRASH ? false : undefined, rows: [], days: 0 }
  if (!data) return { on: undefined, rows: [], days: 0 }
  const days = Number(data.retention_days) || 0
  return days ? { on: true, rows: (data.namespaces || []).filter((n) => n.deleted_at), days } : { on: false, rows: [], days: 0 }
}

// due: its last day is over, or its removal has started. It cannot come back.
export const due = (n) => !!n.purge_started || !(n.days_left > 0)

export const leftWords = (n) => {
  if (due(n)) return 'Being removed'
  return n.days_left === 1 ? 'Last day' : `${count(n.days_left, 'day')} left`
}

// mayRestore: the same rule as delete, as far as this sign-in can tell. The
// list holds only what the seat owns, sponsors or administers.
export function mayRestore(claims, isAdmin, n) {
  if (isAdmin && holds(claims, 'manage')) return true
  return holds(claims, 'own') && (!isAdmin || n.owner_membership_id === claims.membership)
}

// deleteWords: what Delete does, for the window that asks.
export function deleteWords(ns, res) {
  const { on, days } = trashOf(res)
  const ask = `Delete ${nsLabel(ns)}?`
  if (on) return `${ask} It can be restored for ${count(days, 'day')}, on the page Deleted namespaces. While it is deleted, nobody can write to it, and only its owner and the administrators see it. After that, every copy of its data is removed for good.`
  if (on === false) return `${ask} Every member's copy of its data is removed. This cannot be undone.`
  if (res.error) return `${ask} Home could not read if it can be restored later, so do not count on it.`
  return `${ask} Home reads for how long it can be restored…`
}

// backWords: what a restore gave back. A namespace that was cordoned before it was
// deleted is cordoned again.
export const backWords = (out, name) => (out?.cordoned
  ? `${name} is back, with its data and with the access that everyone had. It was cordoned before it was deleted, so nobody can write to it until it is uncordoned.`
  : `${name} is back, with its data and with the access that everyone had.`)

// refusedWords: why a restore did not happen, or that nobody knows if it did (no
// answer came, from the connection or from a proxy).
export function refusedWords(e, name) {
  if (e?.code === 'org_changed') return `${name}: ${e.message}`
  if ([0, 502, 504].includes(e?.status ?? 0)) return `No answer came for ${name}. If it is not in the list below, it is back.`
  if (e?.status === 410) return `${name} cannot be restored: its last day is over, and its data is being removed.`
  if (e?.status === 404) return `${name} is not here any more: it was restored or removed.`
  if (e?.status === 403) return `${name} was not restored: your sign-in may not do it.`
  return `${name} was not restored: ${e.message}`
}
