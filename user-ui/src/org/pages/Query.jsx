// Query — the SQL workspace: pick a namespace (searched on the server as
// you type), write SQL against `rows`, run it on the organization's query
// service (resolved by the directory, called directly, cross-origin).
import { useEffect, useMemo, useState } from 'react'
import { TerminalButton, TerminalAutocomplete, TerminalTable } from '@quantumwake/terminal-ux-components'
import { Play } from 'lucide-react'
import { api } from '../../api'
import { useResource } from '../../lib/cache'
import { Page, Field, Empty, muted, short } from '../../ui/bits'

const fmtCell = (cell) => cell === null ? '' : typeof cell === 'object' ? JSON.stringify(cell) : String(cell)

const NS_PICK = 20 // matches shown under the query tab's namespace box

export default function Query({ ns, nsMeta, onSelect, log }) {
  const [sql, setSql] = useState('SELECT * FROM rows LIMIT 100')
  const [result, setResult] = useState(null)
  const [busy, setBusy] = useState(false)
  const [q, setQ] = useState('')
  const [hits, setHits] = useState([])
  const [searching, setSearching] = useState(false)

  // The organization's query endpoint, read once through the cache (and
  // dropped with it on an organization switch).
  const ep = useResource('query-endpoint', api.queryEndpoint)
  const endpoint = { url: ep.data?.url || '', error: ep.error ? String(ep.error.message || ep.error) : '' }
  // The namespace box searches the SERVER as you type (a tenant may hold
  // millions): the first NS_PICK matches, newest first when nothing is typed.
  useEffect(() => {
    let alive = true
    setSearching(true)
    api.namespaces(q, NS_PICK).then((out) => alive && setHits(out.namespaces || [])).catch(() => {}).finally(() => alive && setSearching(false))
    return () => { alive = false }
  }, [q])
  // The chosen namespace stays pickable (and displayed) even when the
  // current search does not include it.
  const items = useMemo(() => {
    const list = hits.map((n) => ({ id: n.namespace, label: n.display_name ? `${n.display_name}  (${short(n.namespace)})` : n.namespace }))
    if (ns && !hits.some((n) => n.namespace === ns)) list.unshift({ id: ns, label: nsMeta?.display_name ? `${nsMeta.display_name}  (${short(ns)})` : ns })
    return list
  }, [hits, ns, nsMeta])

  const run = async () => {
    if (!endpoint.url) return setResult({ error: 'no query endpoint for this organization' + (endpoint.error ? ` — ${endpoint.error}` : '') })

    setBusy(true); setResult(null)
    try { const r = await api.query(endpoint.url, ns, sql); setResult(r); log(`query: ${(r.rows || []).length} rows in ${r.elapsed}`) } catch (e) { setResult({ error: String(e.message || e) }) }
    setBusy(false)
  }

  return (
    <Page fill title="Query" description={<>SQL over one namespace, on this organization's query service. The table is <code>rows</code>; ⌘⏎ runs.</>}>
      <div className="flex flex-col border border-studio-line bg-studio-panel">
        <div className="flex flex-wrap items-end gap-3 border-b border-studio-line px-4 py-3">
          <Field title="Namespace — type to search by name or id" className="w-[28rem] max-w-full">
            <TerminalAutocomplete items={items} value={ns} valueField="id" displayField="label" placeholder="Choose a namespace…"
              onSearchChange={setQ} filterFn={(all) => all} loading={searching} emptyText="No namespaces match"
              onSelect={(item) => onSelect(item.id)} />
          </Field>
          <TerminalButton icon={<Play className="h-4 w-4" />} onClick={run} disabled={busy || !ns}>{busy ? 'Running…' : 'Run'}</TerminalButton>
          {endpoint.error && <span className="text-[13px] text-studio-danger">Query service unreachable</span>}
        </div>
        <textarea value={sql} onChange={(e) => setSql(e.target.value)} rows={5} aria-label="SQL"
          onKeyDown={(e) => { if ((e.metaKey || e.ctrlKey) && e.key === 'Enter') run() }}
          className="w-full resize-y border-0 bg-studio-terminal p-4 font-mono text-[13px] leading-relaxed text-studio-text focus:outline-none" />
      </div>
      <div className="flex min-h-0 flex-1 flex-col">
        {!result ? (
          <Empty title={ns ? 'No results yet' : 'Choose a namespace'}>{ns ? 'Run a query to see its rows here.' : 'Pick the namespace to query above, then write SQL against rows.'}</Empty>
        ) : result.error ? (
          <div className="border border-studio-danger px-4 py-3 text-[13px] text-studio-danger" role="alert">{result.error}</div>
        ) : (
          <>
            <TerminalTable look="studio" dense stickyHeader className="min-h-0 flex-1" columns={(result.columns || []).map((c, j) => ({ key: `${j}:${c}`, label: c, mono: true, render: (r) => fmtCell(r[j]) }))} rows={result.rows || []} empty="No rows" />
            <div className={`pt-2 ${muted}`}>{(result.rows || []).length} rows · scanned {result.scanned} · {result.elapsed}</div>
          </>
        )}
      </div>
    </Page>
  )
}
