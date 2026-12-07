// indexes.js — what the Indexes panel says about a namespace's indexes,
// kept apart from the components so it is tested on its own.
//
// The directory's detail (GET …/namespaces/{ns}/indexes) lists every
// declared index and, for each member of the namespace's group, the
// member's own state: "ready", "building" (a background build is filling
// it over rows that existed before it was declared), or "unreported" with
// a reason. built_through is the last position indexed (positions start
// at 0) and head is a row COUNT, so a member has indexed built_through+1
// rows of head.

// KINDS: the index types a namespace can declare, in the words the
// console uses. hash and btree are one structure on the member; the type
// records what the index is for.
export const KINDS = [
  { value: 'hash', label: 'Exact match (hash)' },
  { value: 'btree', label: 'Range (btree)' },
  { value: 'vector', label: 'Vector search (exact, vector)' },
]

export const KIND_WORDS = { hash: 'exact match', btree: 'range', vector: 'vector' }

export const METRICS = [
  { value: 'cosine', label: 'cosine' },
  { value: 'dot', label: 'dot product' },
  { value: 'l2', label: 'euclidean (l2)' },
]

// NAME_RULE mirrors the directory's: no separator, no zero byte, not
// starting with _ or . (cluster/pkg/api/indexes.go validateIndexDefinition).
const NAME_RULE = /^[^_.\\/\u0000][^\\/\u0000]*$/

// definitionError answers why a draft definition cannot be sent, or ''.
export function definitionError(draft, declared = []) {
  const name = (draft.name || '').trim()
  if (!name) return 'a name is required'
  if (!NAME_RULE.test(name)) return 'a name may not contain / or \\, or start with _ or .'
  if (declared.some((d) => d.name === name)) return `an index named ${name} already exists`
  if (!(draft.column || '').trim()) return 'choose the field to index'
  if (draft.type !== 'vector') return ''
  if (!(Number(draft.dimensions) > 0)) return 'a vector index needs its dimensions'
  if (!(draft.model || '').trim()) return 'name the model that made the vectors'
  return ''
}

// definitionOf turns a draft into the wire definition: the vector fields
// only for a vector index.
export function definitionOf(draft) {
  const out = { name: draft.name.trim(), type: draft.type, column: draft.column.trim() }
  if (draft.type !== 'vector') return out
  return { ...out, dimensions: Number(draft.dimensions), metric: draft.metric || 'cosine', model: draft.model.trim() }
}

// REASON_WORDS: why a member has no report for an index, in the
// console's words (cluster/pkg/cluster/indexes.go names the reasons).
const REASON_WORDS = {
  namespace_not_in_heartbeat: 'not in its last report',
  index_not_open: 'not open on it now (idle)',
  older_declaration: 'has not taken the change yet',
}

// memberProgress is one member's line: its state, the rows it has indexed
// and the ratio of the head (undefined when either is unknown, which the
// meter shows as unmeasured, never as 0).
export function memberProgress(member, head) {
  const indexed = member.built_through == null ? undefined : member.built_through + 1
  const known = indexed !== undefined && head != null && head > 0
  return {
    state: member.state,
    indexed,
    ratio: known ? Math.min(1, indexed / head) : undefined,
    reason: member.reason ? REASON_WORDS[member.reason] || member.reason.replace(/_/g, ' ') : '',
    error: member.error || '',
    dead: (member.status || '').toUpperCase() === 'DEAD',
  }
}

// indexStatus folds every live member into one word for the index:
// "ready" when every live member is ready, "building" when any builds,
// "waiting" when a live member has not reported it yet.
export function indexStatus(row) {
  const live = (row.members || []).filter((m) => (m.status || '').toUpperCase() !== 'DEAD')
  if (live.length === 0) return 'waiting'
  if (live.some((m) => m.state === 'building')) return 'building'
  if (live.every((m) => m.state === 'ready')) return 'ready'
  return 'waiting'
}

// needsPolling: the panel re-reads while any index is not ready.
export const needsPolling = (detail) => (detail?.indexes || []).some((row) => indexStatus(row) !== 'ready')

// rowsWord: "523,000 / 1,000,000 rows", or what is known of it.
export function rowsWord(indexed, head) {
  const n = (v) => Number(v).toLocaleString('en-US')
  if (indexed === undefined) return head != null ? `— / ${n(head)} rows` : '—'
  return head != null ? `${n(Math.min(indexed, head))} / ${n(head)} rows` : `${n(indexed)} rows`
}

// columnOptions: the namespace's columns for the field picker, the ones a
// type can index first (a vector column for a vector index, a scalar one
// otherwise); the rest stay choosable, marked.
export function columnOptions(columns, type) {
  const fits = (c) => (type === 'vector' ? c.type === 'vector' || c.type === 'json' : c.type !== 'vector')
  const sorted = [...(columns || [])].sort((a, b) => Number(fits(b)) - Number(fits(a)) || a.name.localeCompare(b.name))
  return sorted.map((c) => ({ value: c.name, label: c.name, hint: c.type + (fits(c) ? '' : ' · not usual for this kind') }))
}
