// grantList.js: the list on the Grants page, without the screen: the filters
// (and how they live in the address), the sort, the order that holds after an
// action, and the words of "last used". Pure; the tests read it directly.
//
// A row of the list is one effective grant (effectiveGrants): its `access`,
// its `source` ("direct" or the teams), and `teams` / `replaces` (the names).
import { isDirect } from './allowedKinds'
import { sourceWords } from './teamGrants'

// ── filters ─────────────────────────────────────────────────────────────

// The address holds the filters as query parameters:
//   source=direct | team | team:<name>     where the grant comes from
//   access=read | write | none
//   member=<username>   namespace=<id>   q=<free text>
// An empty filter is left out. A value that means nothing is dropped.
export const ACCESS = ['read', 'write', 'none']
const ACCESS_TEXT = { read: 'read', write: 'write', none: 'none no access' }
export const NO_FILTERS = { source: '', access: '', member: '', namespace: '', q: '' }
const SOURCE = /^(direct|team|team:.+)$/

export function filtersFrom(search) {
  return {
    source: SOURCE.test(search.source || '') ? search.source : '',
    access: ACCESS.includes(search.access) ? search.access : '',
    member: search.member || '',
    namespace: search.namespace || '',
    q: search.q || '',
  }
}

export const anyFilter = (f) => Object.values(f).some(Boolean)

// teamsNamed: the teams that a row names in its source line: the ones that
// give it, or the ones that a direct grant replaces or overrides.
export const teamsNamed = (x) => (isDirect(x) ? x.replaces : x.teams) || []

// The team chip "team:<name>" matches every row that names the team in its
// source line, so a direct grant over the team is found with it. The chip
// "team" matches the rows that teams give; "direct" the rows with a direct grant
// (a none and a grant over a team grant too).
function matchesSource(x, source) {
  if (!source) return true
  if (source === 'direct') return isDirect(x)
  if (source === 'team') return !isDirect(x)
  return teamsNamed(x).includes(source.slice(5))
}

// matches: does a row pass the filters? `label` gives the words of a row, for
// the free text: { member, namespace }.
export function matches(x, f, label) {
  const on = (k) => f[k]
  if (on('source') && !matchesSource(x, f.source)) return false
  if (on('access') && x.access !== f.access) return false
  if (on('member') && x.username !== f.member) return false
  if (on('namespace') && x.namespace !== f.namespace) return false
  if (!on('q')) return true
  // The access words count too: "no access" finds every none, "write" every write.
  const text = [x.username, label.member, x.namespace, label.namespace, sourceWords(x), ACCESS_TEXT[x.access] || ''].join('\n').toLowerCase()
  return f.q.toLowerCase().split(/\s+/).filter(Boolean).every((w) => text.includes(w))
}

// ── sort ────────────────────────────────────────────────────────────────

// The columns that sort. "used" is the last-used column, which shows only when
// the directory sends the field.
export const SORTS = ['member', 'namespace', 'access', 'source', 'used']
const RANK = { none: 0, read: 1, write: 2 }
const time = (x) => (x.last_used_at ? Date.parse(x.last_used_at) : -Infinity)

export function sortFrom(search, withUsed = true) {
  const key = SORTS.includes(search.sort) && (withUsed || search.sort !== 'used') ? search.sort : 'member'
  return { key, direction: search.dir === 'desc' ? 'desc' : 'asc' }
}

const text = (a, b) => (a < b ? -1 : a > b ? 1 : 0)

// byColumn: the order of two rows by one column. `label` gives the words.
function byColumn(key, a, b, label) {
  if (key === 'member') return text(label(a).member.toLowerCase(), label(b).member.toLowerCase())
  if (key === 'namespace') return text(label(a).namespace.toLowerCase(), label(b).namespace.toLowerCase())
  if (key === 'access') return (RANK[a.access] ?? -1) - (RANK[b.access] ?? -1)
  if (key === 'source') return text(sourceWords(a).toLowerCase(), sourceWords(b).toLowerCase())
  const [x, y] = [time(a), time(b)]
  return x === y ? 0 : x < y ? -1 : 1
}

// sortRows: a new list in the order of `sort`. The order is stable: rows that
// tie on the column come in the order member, namespace, source, then the row
// key (always up). Two seats with the same shown name tie on the words, so the
// key decides: the same data always gives the same order.
export function sortRows(rows, sort, label) {
  const sign = sort.direction === 'desc' ? -1 : 1
  return [...rows].sort((a, b) => sign * byColumn(sort.key, a, b, label) || ['member', 'namespace', 'source'].reduce((d, k) => d || byColumn(k, a, b, label), 0) || text(rowKeyOf(a), rowKeyOf(b)))
}

// ── the order that holds ────────────────────────────────────────────────

const rowKeyOf = (x) => x.membership_id + ':' + x.namespace
const sameRow = (a, b) => JSON.stringify({ ...a, last_used_at: 0 }) === JSON.stringify({ ...b, last_used_at: 0 })

// holdOrder: what an action must not do is move a row. Each call gets the
// state of the last call (`prev`, null at the start), the data (`all`, every
// row, as the directory answered), the rows in their fresh order (`fresh`:
// filtered and sorted) and `sig`, which names the filters and the sort.
//
//  - Until the data changes, the order is the fresh one.
//  - When the data changes after rows were shown, the order is held: each row
//    keeps its place; a row that the new data no longer has stays, marked
//    "removed", with the row it had; a row that is new comes at the end,
//    marked "new" (the page scrolls to it); a row that is not the same any
//    more is marked "changed".
//  - A change of the filters or of the sort (an explicit choice) ends the
//    hold, as a reload does (a new page starts with no state).
//  - `hidden` lists the rows that a later answer added but the filters hide,
//    so the page can say that they are there.
//  - `gen` counts the choices of filters and sort: it changes when the hold
//    ends, so what the page said about one hold (a result line) never shows
//    in the next.
//
// The answer is the next state: { sig, all, keys, last, marks, held, gen }. A
// row of the list is { key, x, mark } for each key (see heldRows).
export function holdOrder(prev, all, fresh, sig) {
  const now = new Map(all.map((x) => [rowKeyOf(x), x]))
  const freshKeys = fresh.map(rowKeyOf)
  const same = prev && prev.sig === sig
  const gen = !prev ? 1 : same ? prev.gen : prev.gen + 1
  if (!same || !(prev.held || (prev.all !== all && prev.keys.length > 0))) {
    return { sig, all, keys: freshKeys, last: now, marks: new Map(), held: false, gen, hidden: [] }
  }
  if (prev.all === all) return prev
  const added = freshKeys.filter((k) => !prev.keys.includes(k))
  const keys = [...prev.keys, ...added]
  const marks = new Map(prev.marks)
  for (const k of added) marks.set(k, 'new')
  for (const k of keys) {
    const x = now.get(k)
    if (!x) marks.set(k, 'removed')
    else if (marks.get(k) === 'removed') marks.delete(k)
    if (x && prev.last.has(k) && !sameRow(prev.last.get(k), x)) marks.set(k, 'changed')
  }
  const last = new Map(keys.map((k) => [k, now.get(k) || prev.last.get(k)]))
  const before = new Set(prev.all.map(rowKeyOf))
  const hidden = [...new Set([...(prev.hidden || []), ...[...now.keys()].filter((k) => !before.has(k) && !freshKeys.includes(k))])].filter((k) => now.has(k))
  return { sig, all, keys, last, marks, held: true, gen, hidden }
}

// heldRows: the rows of the list, in the held order.
export const heldRows = (state) => state.keys.map((key) => ({ key, x: state.last.get(key), mark: state.marks.get(key) || '' }))

export { rowKeyOf, sameRow }

// ── last used ───────────────────────────────────────────────────────────

// hasLastUsed: the column shows only when the rows carry the field.
export const hasLastUsed = (rows) => (rows || []).some((r) => 'last_used_at' in r)

const UNITS = [[60, 'second'], [60, 'minute'], [24, 'hour'], [30, 'day'], [12, 'month'], [Infinity, 'year']]

// agoWords: "never" for no time, else how long ago, in plain words.
export function agoWords(iso, now = Date.now()) {
  if (!iso) return 'never'
  const then = Date.parse(iso)
  if (Number.isNaN(then)) return 'never'
  let n = Math.max(0, Math.round((now - then) / 1000))
  if (n < 45) return 'just now'
  for (const [size, unit] of UNITS) {
    if (n < size) return `${n} ${unit}${n === 1 ? '' : 's'} ago`
    n = Math.round(n / size)
  }
  return 'never'
}
