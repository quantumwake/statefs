// groups.js — the Namespaces list's GROUPS: Shared, Private, Data, All,
// then every other class the organization's namespaces carry.
//
// A class is a label a PRODUCT writes into a namespace's scope, under
// "class", as a list of strings — a chat product writes ["shared"] on its
// channels and ["private", "session"] on an agent's session records. The
// directory knows no product's class names; it filters by any class
// (GET /api/v1/cluster/namespaces?q=&class=<name>), by "no class at all"
// (&unclassified=true), and counts every group (&counts=true), always
// over exactly what the caller's plain search lists.
//
// Groups are NOT exclusive: a session record is in Private and in
// "session". And a group is a DISPLAY label, never an access rule — who
// can read a namespace is decided by sharing (grants) alone.
//
// Group keys are prefixed so no class a product invents ("all", "data")
// can collide with the two groups that are not classes.

export const GROUP_SHARED = 'class:shared'
export const GROUP_PRIVATE = 'class:private'
export const GROUP_DATA = 'data'
export const GROUP_ALL = 'all'

// DEFAULT_GROUP: the list opens on the shared namespaces, so agent
// session records never crowd the channels people come to find.
export const DEFAULT_GROUP = GROUP_SHARED

// GROUP_HELP: the one line under the chips. "Private" must never read as
// a permission.
export const GROUP_HELP = 'Groups are labels apps put on namespaces. They do not change who can open one: sharing does.'

const WELL_KNOWN = ['shared', 'private']

// classKey is the group key of a class.
export const classKey = (c) => 'class:' + c

// groupParams answers the search parameters a group adds: one class, no
// class (Data), or nothing (All).
export function groupParams(key) {
  if (key === GROUP_DATA) return { unclassified: true }
  if (typeof key === 'string' && key.startsWith('class:') && key.length > 6) return { class: key.slice(6) }
  return {}
}

// classesOf reads a namespace's classes from its scope: the strings of
// scope.class (a lone string counts as one), in order, without repeats.
export function classesOf(scope) {
  const raw = scope && scope.class
  const list = Array.isArray(raw) ? raw : typeof raw === 'string' ? [raw] : []
  return [...new Set(list.filter((c) => typeof c === 'string' && c !== ''))]
}

// label is the chip's word for a class: its first letter capitalised.
const label = (c) => c.charAt(0).toUpperCase() + c.slice(1)

// groupChips builds the chips: Shared, Private, Data, All, then every
// other class the counts name (busiest first, as the server orders them).
// Without counts yet, the four fixed chips show without numbers. A chip
// the user has chosen stays even when its class has no count (a search
// that empties it must not make the chosen chip vanish).
export function groupChips(counts, chosen = DEFAULT_GROUP) {
  const per = {}
  for (const c of (counts && counts.classes) || []) per[c.class] = c.count
  const n = (v) => (counts ? v || 0 : undefined)
  const chips = [
    { key: GROUP_SHARED, name: 'Shared', count: n(per.shared) },
    { key: GROUP_PRIVATE, name: 'Private', count: n(per.private) },
    { key: GROUP_DATA, name: 'Data', count: n(counts && counts.unclassified) },
    { key: GROUP_ALL, name: 'All', count: n(counts && counts.all) },
  ]
  for (const c of (counts && counts.classes) || []) {
    if (WELL_KNOWN.includes(c.class)) continue
    chips.push({ key: classKey(c.class), name: label(c.class), count: c.count })
  }
  if (!chips.some((c) => c.key === chosen)) {
    const p = groupParams(chosen)
    if (p.class) chips.push({ key: chosen, name: label(p.class), count: n(0) })
  }
  return chips
}

// groupEmpty is what an empty group says (no search active).
export function groupEmpty(key) {
  if (key === GROUP_ALL) return 'No namespaces yet'
  if (key === GROUP_DATA) return 'No namespaces without a group'
  const p = groupParams(key)
  return `No namespaces labelled ${p.class || ''}. All shows every namespace.`
}
