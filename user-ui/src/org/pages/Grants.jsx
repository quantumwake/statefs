// Grants: who may read or write which namespace beyond its owner. An
// admin sees every grant; an owner sees the grants on what they own.
// Grant access (a dialog: member, namespace, access, and for an
// administrator the more types of posts of RFC-0035), change or revoke one.
// Each row is the grant that the seat has in the end, and where it comes
// from: its own grant, or its teams (RFC-0039). A team grant is changed on the
// Teams page; a change here makes a grant of the seat's own, which replaces it.
//
// The list is a TerminalTable with sortable headers (Member, Namespace,
// Access, Source, and Last used when the directory sends it). A click on a row
// opens the grant under it (who, which namespace, the access, where it comes
// from, the types, Change and Revoke); a second click closes it; a link
// /o/<org>/grants/<member id>:<namespace> opens one.
//
// The filters (source, access, member, namespace, free text) and the sort are
// query parameters of the address, so Back, Forward and a reload keep them
// (lib/grantList.js). After an action a row keeps its place: the order holds
// until the next sort, filter or reload; a row that is gone shows "Removed"
// where it was, a changed row "Changed" and a new row "New" (the page scrolls
// to it), with the result line. A result line belongs to the row as the first
// answer after the action shows it: it goes when the row changes again, when
// another action starts in the row, and when the hold ends.
//
// A direct none says what the seat keeps: an administrator, an owner, a
// sponsor or an open namespace still reaches it (PERMISSIONS.md §5.8), so the
// Access column says "None granted · still writes as administrator", and "No
// access" only when nothing is kept.
import { useMemo, useRef, useState, useEffect } from 'react'
import { TerminalButton, TerminalInput, TerminalSelect, TerminalTable, FilterChips } from '@quantumwake/terminal-ux-components'
import { Share2 } from 'lucide-react'
import { api, session } from '../../api'
import { useResource } from '../../lib/cache'
import { useSearch, setSearch, useQueryText } from '../../lib/router'
import { useNamespaceMetas } from '../inspect/inspect'
import { GrantKinds } from '../inspect/allowedKinds'
import { effectiveGrants } from '../../lib/allowedKinds'
import { limitsOf, sourceParts, keptWords } from '../../lib/teamGrants'
import { ended } from '../../lib/seated'
import { filtersFrom, anyFilter, matches, sortFrom, sortRows, holdOrder, heldRows, hasLastUsed, agoWords, NO_FILTERS, teamsNamed, sameRow } from '../../lib/grantList'
import { useGrantRemoval, RemovalNotice, ownsNamespace, keptFor } from './grantRemoval'
import { AccessWords, ChangeAccess } from './changeAccess'
import { Page, Tag, Empty, Link, Prop, nsLabel, errText, muted } from '../../ui/bits'
import { useOpenRows, useReveal, rowId } from '../../lib/openRows'
import { nameFor, personName } from '../../lib/people'

// Source: where the grant comes from, one line: "Team reviewers", "Direct",
// "Direct · replaces team reviewers", "No-access grant · overrides team reviewers".
// Each team is a link to the team. A click on a link does not open the row; a
// click on the words does, as on any other cell.
function Source({ x, onTeam }) {
  const { lead, tie, teams } = sourceParts(x)
  return (
    <span className="flex flex-wrap items-baseline gap-x-1">
      <span className="text-studio-muted">{lead}{tie && ` \u00b7 ${tie}`}{teams.length > 0 && ' '}</span>
      {teams.map((name, i) => <span key={name} onClick={(e) => e.stopPropagation()}><Link onClick={() => onTeam(name)}>{name}</Link>{i < teams.length - 1 && ', '}</span>)}
    </span>
  )
}

const ACCESS_WORD = { write: 'Write', read: 'Read' }

// AccessTag: a direct none is "No access", in the danger tone: it takes the
// seat out of what its teams give. A seat that keeps access by another route
// (`kept`, keptWords) reads "None granted", with what it still has.
const AccessTag = ({ x, kept = '', ended: over = false }) => {
  if (over) return <Tag tone="dim">The seat ended</Tag>
  if (x.access === 'none' && kept) return <span className="inline-flex flex-wrap items-center gap-x-2"><Tag tone="dim">None granted</Tag><span className="text-studio-muted">{kept}</span></span>
  return <Tag tone={x.access === 'write' ? 'warn' : x.access === 'none' ? 'bad' : 'dim'}>{ACCESS_WORD[x.access] || 'No access'}</Tag>
}

// A row after an action: marked, in the place it had.
const MARK = { changed: <Tag tone="info">Changed</Tag>, removed: <Tag tone="faint">Removed</Tag>, new: <Tag tone="info">New</Tag> }

const SOURCE_NAME = { direct: 'Direct', team: 'Teams' }

export default function Grants({ ctx }) {
  const manage = session.canSetKinds()
  const { g, people, select, openTeam, grant, changeGrant, log, grantsTick, routeId, teams } = ctx
  const who = (username) => nameFor(people || g.members, username)
  const res = useResource('grants:' + grantsTick, () => api.grants())
  // While a new answer is on its way the last one stays on the page.
  const seen = useRef(null)
  if (res.data) seen.current = res.data
  const data = res.data || seen.current
  const all = useMemo(() => effectiveGrants(data?.grants), [data])
  const used = hasLastUsed(data?.grants)
  const metas = useNamespaceMetas([...new Set(all.map((x) => x.namespace))])
  const keyOf = (x) => x.membership_id + ':' + x.namespace
  const label = (x) => ({ member: who(x.username), namespace: nsLabel(metas[x.namespace] || { namespace: x.namespace }) })

  // The filters and the sort live in the address.
  const search = useSearch()
  const filters = filtersFrom(search)
  const sort = sortFrom(search, used)
  const put = (patch, replace = false) => setSearch({ ...search, ...patch }, { replace })
  const setFilter = (k) => (v) => put({ [k]: v })
  const [qText, setQText] = useQueryText(filters.q, (q) => put({ q }, true))
  const onSort = ({ key, direction }) => put({ sort: key === 'member' && direction === 'asc' ? '' : key, dir: direction === 'desc' ? 'desc' : '' })
  const clear = () => put(NO_FILTERS)

  // The order of the rows: fresh, or held after an action (lib/grantList.js).
  const fresh = useMemo(() => sortRows(all.filter((x) => matches(x, filters, label(x))), sort, label), [all, metas, search.source, search.access, search.member, search.namespace, search.q, search.sort, search.dir, used, people]) // eslint-disable-line react-hooks/exhaustive-deps
  const state = useRef(null)
  state.current = holdOrder(state.current, all, fresh, JSON.stringify([filters, sort]))
  const rows = heldRows(state.current)
  // `people` lists every seat with its admin flag; a viewer who is not an
  // administrator has only its own seat in the graph (g.members).
  const kept = keptFor(people || g.members, (id) => metas[id])
  const keptOf = (x) => (x.access === 'none' ? keptWords(kept(x.username, x.namespace)) : '')

  // The result line under a row (F1 of the review): `base` is the data the
  // action started from, `gen` the hold it belongs to. It binds to the row as
  // the first newer answer shows it (`bound`), and shows only while the row is
  // that row, in that hold. A new action in the row clears it at once.
  const allNow = useRef(all)
  allNow.current = all
  const started = useRef({})
  const bound = useRef({})
  const [results, setResults] = useState({})
  const forget = (k) => { delete bound.current[k]; setResults((r) => { if (!(k in r)) return r; const n = { ...r }; delete n[k]; return n }) }
  const resultOf = (r) => {
    const res = results[r.key]
    if (!res || res.gen !== state.current.gen) return ''
    if (all === res.base) return res.text
    const now = { x: r.x, mark: r.mark === 'removed' ? 'removed' : '' }
    if (!bound.current[r.key]) bound.current[r.key] = now
    const was = bound.current[r.key]
    return was.mark === now.mark && sameRow(was.x, now.x) ? res.text : ''
  }
  const { open, toggle, add } = useOpenRows(rows.some((r) => r.key === routeId) ? routeId : '')
  useReveal('grant', routeId, rows.some((r) => r.key === routeId))

  // After a change the row stays in view: it opens and scrolls into place once the new list is drawn.
  const [focusKey, setFocusKey] = useState('')
  const [noticeKey, setNoticeKey] = useState('')
  const removal = useGrantRemoval({
    who, nsName: (id) => nsLabel(metas[id] || { namespace: id }), teams, kept, log,
    onRun: (k) => { started.current[k] = allNow.current },
    onDone: (k, notice) => {
      delete bound.current[k]
      setResults((r) => ({ ...r, [k]: { text: notice, base: started.current[k] || allNow.current, gen: state.current.gen } }))
      setNoticeKey(k)
      setFocusKey(k)
    },
  })
  // The page notice says the same as the row's line, and goes with it.
  const noticeRow = rows.find((r) => r.key === noticeKey)
  const noticeShows = !noticeKey || (noticeRow && !!resultOf(noticeRow))
  // ask, save, change: a new action in a row ends what the page said about the last one.
  // The notice is no longer a row's: a failure of the new action shows in it.
  const ask = (a, k) => { forget(k); setNoticeKey(''); removal.dismiss(); removal.ask({ ...a, rowKey: k }) }
  const save = (a, k) => { forget(k); setNoticeKey(''); return removal.save({ ...a, rowKey: k }) }
  const change = (x, k, ns) => { forget(k); setNoticeKey(''); removal.dismiss(); changeGrant(x.username, x.namespace, ns) }

  // A row that a later answer adds (the Grant access dialog) is marked New and
  // scrolled to, once in each hold: a pair granted again later is new again.
  const seenNew = useRef({ gen: 0, keys: new Set() })
  if (seenNew.current.gen !== state.current.gen) seenNew.current = { gen: state.current.gen, keys: new Set() }
  useEffect(() => {
    const fresh = rows.find((r) => r.mark === 'new' && !seenNew.current.keys.has(r.key))
    rows.forEach((r) => { if (r.mark === 'new') seenNew.current.keys.add(r.key) })
    if (fresh) setFocusKey(fresh.key)
  }, [rows.map((r) => r.key + r.mark).join()]) // eslint-disable-line react-hooks/exhaustive-deps
  useEffect(() => {
    if (!focusKey || res.loading || !rows.some((r) => r.key === focusKey)) return
    add(focusKey)
    // Scroll once the row is open, so its details count in the place it lands.
    const id = rowId('grant', focusKey)
    setTimeout(() => document.getElementById(id)?.scrollIntoView?.({ block: 'center' }), 0)
    setFocusKey('')
  }, [focusKey, res.loading, res.data]) // eslint-disable-line react-hooks/exhaustive-deps

  // The chips count what each choice would show with the other filters kept.
  const count = (k, v) => all.filter((x) => matches(x, { ...filters, [k]: v }, label(x))).length
  const names = [...new Set(all.flatMap(teamsNamed))].sort()
  const sourceChips = [
    { key: 'all', name: 'All', count: count('source', '') },
    ...['direct', 'team'].map((k) => ({ key: k, name: SOURCE_NAME[k], count: count('source', k) })),
    ...names.map((t) => ({ key: 'team:' + t, name: `team ${t}`, count: count('source', 'team:' + t) })),
  ]
  const accessChips = [
    { key: 'all', name: 'All', count: count('access', '') },
    ...[['read', 'Read'], ['write', 'Write'], ['none', 'No access']].map(([k, name]) => ({ key: k, name, count: count('access', k) })),
  ]
  const memberOptions = [{ value: '', label: 'Every member' }, ...[...new Set(all.map((x) => x.username))].map((u) => ({ value: u, label: who(u) })).sort((a, b) => a.label.localeCompare(b.label))]
  const nsOptions = [{ value: '', label: 'Every namespace' }, ...[...new Set(all.map((x) => x.namespace))].map((n) => ({ value: n, label: nsLabel(metas[n] || { namespace: n }) })).sort((a, b) => a.label.localeCompare(b.label))]

  const columns = [
    { key: 'member', label: 'Member', sortable: true, render: (r) => who(r.x.username) },
    { key: 'namespace', label: 'Namespace', sortable: true, render: (r) => label(r.x).namespace },
    { key: 'access', label: 'Access', sortable: true, render: (r) => (
      <span className="flex flex-wrap items-center gap-x-3">{r.mark === 'removed' ? MARK.removed : <AccessTag x={r.x} kept={keptOf(r.x)} ended={ended(people || g.members, r.x.username)} />}{(r.mark === 'changed' || r.mark === 'new') && MARK[r.mark]}</span>
    ) },
    { key: 'source', label: 'Source', sortable: true, render: (r) => <Source x={r.x} onTeam={openTeam} /> },
    ...(used ? [{ key: 'used', label: 'Last used', sortable: true, render: (r) => <span title={r.x.last_used_at ? new Date(r.x.last_used_at).toLocaleString() : 'No use on record'}>{agoWords(r.x.last_used_at)}</span> }] : []),
  ]

  const details = (r) => {
    const x = r.x
    const meta = metas[x.namespace] || { namespace: x.namespace }
    const owner = g.members.find((m) => m.id === metas[x.namespace]?.owner_membership_id)
    const rules = limitsOf(metas[x.namespace])
    const gone = r.mark === 'removed'
    // A changed row that the filters no longer match stays in its place too (F4).
    const stray = r.mark === 'changed' && !matches(x, filters, label(x))
    const line = resultOf(r)
    const pair = { x, who: who(x.username), ns: nsLabel(meta), member: (people || g.members).find((m) => m.username === x.username), meta: metas[x.namespace], kept: kept(x.username, x.namespace), onSelectNamespace: (id) => select({ type: 'namespace', id }) }
    return (
      <div className="flex flex-col gap-3">
        {line && <p data-result className="m-0 border border-studio-rule bg-studio-card px-4 py-2 text-[13px] text-studio-text">{line}</p>}
        {gone && <p className={`m-0 ${muted}`}>This grant is removed. The row stays here until you sort, filter or reload.</p>}
        {stray && <p className={`m-0 ${muted}`}>This row no longer matches the filters. It stays here until you sort, filter or reload.</p>}
        <div className="bg-studio-card">
          <Prop k="Member" v={<Link onClick={() => select({ type: 'member', id: x.membership_id })}>{who(x.username)}</Link>} />
          <Prop k="Namespace" v={<Link onClick={() => select({ type: 'namespace', id: x.namespace })}>{nsLabel(meta)}</Link>} />
          <Prop k="Access" v={gone ? MARK.removed : <AccessTag x={x} kept={keptOf(x)} ended={!!pair.member?.retired_at} />} />
          <Prop k="From" v={<AccessWords only {...pair} />} />
          {used && <Prop k="Last used" v={x.last_used_at ? `${agoWords(x.last_used_at)} (${new Date(x.last_used_at).toLocaleString()})` : 'never'} />}
          <Prop k="Owner" v={owner ? personName(owner) : '\u2014'} />
          {x.kinds?.length > 0 && rules !== undefined && <div className="px-4 py-2"><span className="text-[13px] text-studio-faint">More types of posts</span><GrantKinds kinds={x.kinds} rules={rules} /></div>}
        </div>
        {!gone && (
          <div>
            <ChangeAccess {...pair} manage={manage} owner={ownsNamespace(metas[x.namespace])} people={people || g.members} self={x.username === session.username()}
              canLeave={(t) => (teams || []).some((tm) => tm.name === t)}
              onMore={() => change(x, r.key, nsLabel(meta))} ask={(a) => ask(a, r.key)} save={(a) => save(a, r.key)} />
          </div>
        )}
      </div>
    )
  }

  const filtered = anyFilter(filters)
  // What the filters hide that the person would look for: a grant a later
  // answer added (the Grant access dialog), and the grant a link names.
  const hiddenNew = state.current.hidden.length
  const linkedHidden = !!routeId && !rows.some((r) => r.key === routeId) && all.some((x) => keyOf(x) === routeId)
  return (
    <Page title="Grants"
      description="A namespace belongs to whoever created it; admins need no grant. Everyone else reads or writes it through a grant."
      actions={<TerminalButton icon={<Share2 className="h-4 w-4" />} onClick={() => { removal.dismiss(); grant('', '', '') }}>Give access</TerminalButton>}>
      {/* Not sticky: the row keeps its place and shows the same result line, so a
          notice that stuck to the top only covered the filters as the page scrolled. */}
      {noticeShows && <RemovalNotice removal={removal} />}
      {res.error ? <Empty title="Grants could not be read">{errText(res.error)}</Empty> : !res.loading && all.length === 0 ? (
        <Empty title="Nothing shared yet" action={<TerminalButton size="small" icon={<Share2 className="h-4 w-4" />} onClick={() => { removal.dismiss(); grant('', '', '') }}>Give access</TerminalButton>}>
          Give a member read or write access to a namespace they do not own.
        </Empty>
      ) : (
        <>
          <div className="flex flex-col gap-2" role="search" aria-label="Filter the grants">
            <div className="flex flex-wrap items-center gap-2"><span className="w-14 text-xs text-studio-faint">Source</span><FilterChips label="Source" items={sourceChips} value={filters.source || 'all'} onChange={(k) => setFilter('source')(k === 'all' ? '' : k)} /></div>
            <div className="flex flex-wrap items-center gap-2"><span className="w-14 text-xs text-studio-faint">Access</span><FilterChips label="Access" items={accessChips} value={filters.access || 'all'} onChange={(k) => setFilter('access')(k === 'all' ? '' : k)} /></div>
            <div className="flex flex-wrap items-center gap-2">
              <label className="w-56 max-sm:w-full"><span className="sr-only">Member</span><TerminalSelect size="small" value={filters.member} onChange={setFilter('member')} options={memberOptions} /></label>
              <label className="w-56 max-sm:w-full"><span className="sr-only">Namespace</span><TerminalSelect size="small" value={filters.namespace} onChange={setFilter('namespace')} options={nsOptions} /></label>
              <label className="w-56 max-sm:w-full"><span className="sr-only">Search the grants</span><TerminalInput size="small" name="grants-search" placeholder="Search the grants" value={qText} onChange={(e) => setQText(e.target.value)} /></label>
              {filtered && rows.length > 0 && <TerminalButton size="small" variant="ghost" onClick={clear}>Clear filters</TerminalButton>}
            </div>
          </div>
          {(hiddenNew > 0 || linkedHidden) && (
            <div role="note" className="flex flex-wrap items-center gap-3 border border-studio-rule bg-studio-card px-4 py-2 text-[13px] text-studio-text">
              <span>{[linkedHidden && 'The linked grant is hidden by the filters.', hiddenNew > 0 && `${hiddenNew} new ${hiddenNew === 1 ? 'grant does' : 'grants do'} not match the filters.`].filter(Boolean).join(' ')}</span>
              <TerminalButton size="small" variant="ghost" onClick={clear}>Clear filters</TerminalButton>
            </div>
          )}
          <TerminalTable look="studio" columns={columns} rows={rows} rowKey={(r) => r.key}
            rowId={(r) => rowId('grant', r.key)} rowLabel={(r) => `${who(r.x.username)} on ${label(r.x).namespace}`}
            rowClassName={(r) => (r.mark === 'removed' ? 'opacity-60' : '')}
            sort={sort} onSortChange={onSort}
            onRowClick={(r) => toggle(r.key)} expandedKeys={open} renderDetails={details}
            empty={(
              <span className="flex flex-wrap items-center gap-3">
                <span>{filtered ? 'No grant matches these filters.' : 'No grants.'}</span>
                {filtered && <TerminalButton size="small" variant="ghost" onClick={clear}>Clear filters</TerminalButton>}
              </span>
            )} />
        </>
      )}
      {removal.dialog}
    </Page>
  )
}
