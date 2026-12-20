// Members — every seat in the organization: people, services, agents.
// A person reads as their full name (bold), email and identity (the
// statefs username, muted monospace); a name the provider never gave
// falls back to the email, then the username (lib/people personName).
//
// An agent, service or application seat with a sponsor sits under the seat
// that sponsors it (lib/memberList): the list shows the people first, and a
// sponsor's row carries a count button ("3 sponsored") that opens its seats
// under it. A click on the row itself still opens the seat's details; the
// two never share a click (the library's ListGroup). A seat whose sponsor a
// filter hides is a top-level row and says "on behalf of …".
//
// Filters in the address: kind (People is one click), sponsor, role (admin
// or not), and a search; then a sort, stable. The line under the filters
// counts what they show.
//
// Every member sees the list; a click on a row opens the seat under it
// (a second click closes it), and several can be open. A graph seat opens in
// full (what it owns, what is shared with it, its keys, admin, remove); anyone
// else as the directory card (PersonDetails). A link to /o/<org>/members/<id or
// username> opens that seat, and the groups it sits in. Sessions and
// credentials are counted from the identity graph, which carries every seat
// for an admin and only their own seat for a member: a member sees '—' in
// those counts for everyone else.
import { useContext, useEffect, useMemo, useRef, useState } from 'react'
import { TerminalButton, TerminalInput, TerminalSelect, ListRow, ListRows, ListGroup, PersonBadge, FilterChips, SortControl, groupKeys, initialsOf } from '@quantumwake/terminal-ux-components'
import { UserPlus, MailPlus } from 'lucide-react'
import { session } from '../../api'
import { Page, Tag, Hint } from '../../ui/bits'
import { personParts, personName, onBehalfOf } from '../../lib/people'
import { useOpenRows, useReveal, rowId, OpenNonce } from '../../lib/openRows'
import { useSearch, setSearch, useQueryText } from '../../lib/router'
import { filtersFrom, anyFilter, sortFrom, chips, sponsored, sponsorOptions, memberTree, sponsorChain, sponsorOf, NO_FILTERS, SORT_WORD } from '../../lib/memberList'
import { MemberDetails, PersonDetails } from '../inspect/inspect'

const KIND_WORD = { person: 'Person', service: 'Service', agent: 'Agent', application: 'Application' }
const plural = (n, one, many) => `${n} ${n === 1 ? one : many}`

// keyOf: a row's key. A graph seat has an id; a seat that only the directory
// lists has its username.
const keyOf = (m) => m.id || 'u:' + m.username

export default function Members({ ctx }) {
  const { g, gi, people, openDialog, loaded, routeId, grantsTick, credential, grant, changeGrant, share, openTeam, refresh, log, select, enrollment } = ctx
  const isAdmin = session.isAdmin()
  const all = people || g.members

  // The filters and the sort live in the address.
  const search = useSearch()
  const filters = filtersFrom(search)
  const sort = sortFrom(search)
  const put = (patch, replace = false) => setSearch({ ...search, ...patch }, { replace })
  const setFilter = (k) => (v) => put({ [k]: v })
  const [qText, setQText] = useQueryText(filters.q, (q) => put({ q }, true))
  const clear = () => put({ ...NO_FILTERS })
  const filtered = anyFilter(filters)

  const counts = useMemo(() => sponsored(all), [all])
  const { rows, roots } = useMemo(() => memberTree(all, filters, sort), [all, search.kind, search.sponsor, search.role, search.q, search.sort, search.dir]) // eslint-disable-line react-hooks/exhaustive-deps

  const linked = routeId ? all.find((m) => m.id === routeId || m.username === routeId) : null
  const { open, toggle } = useOpenRows(linked ? keyOf(linked) : '')

  // groups: the sponsors whose seats show under them. A link to a seat opens
  // the groups it sits in: when the link comes (again), and when the seat is
  // picked again (the nonce). A refresh of the list changes neither, so it
  // never opens a group again that the person closed.
  const nonce = useContext(OpenNonce)
  const chain = linked ? sponsorChain(all, linked.username) : []
  const [groups, setGroups] = useState(() => new Set(chain))
  useEffect(() => {
    if (!linked || !chain.length) return
    setGroups((s) => (chain.every((u) => s.has(u)) ? s : new Set([...s, ...chain])))
  }, [linked?.username, nonce]) // eslint-disable-line react-hooks/exhaustive-deps
  const toggleGroup = (u) => setGroups((s) => { const n = new Set(s); if (!n.delete(u)) n.add(u); return n })
  const parents = groupKeys(roots)
  const allOpen = parents.length > 0 && parents.every((u) => groups.has(u))

  // A linked seat that the filters hide is not drawn: say so (below). One that
  // is drawn scrolls into view once its groups are open and its row is there.
  // Once the row was brought into view, a group opened by hand later does not
  // scroll back to it (`revealed` keeps `ready` up); a new pick does (the nonce).
  const linkedHidden = !!linked && !rows.includes(linked)
  // The latch is for one link and one pick: it clears when the link goes, and a
  // new pick (the nonce) waits for its groups to open again.
  const revealed = useRef('')
  const pick = linked ? `${keyOf(linked)}#${nonce}` : ''
  if (!linked) revealed.current = ''
  const readyNow = !!linked && !linkedHidden && chain.every((u) => groups.has(u))
  if (readyNow) revealed.current = pick
  useReveal('member', linked ? keyOf(linked) : '', readyNow || (!!linked && revealed.current === pick))

  const seated = (m) => !!m.id // a graph row: counts and the full view apply
  const creds = (m) => (seated(m) ? g.authenticators.filter((a) => a.identity_id === m.identity_id).length : null)
  const live = (m) => (seated(m) ? g.session_counts?.[m.id] || 0 : null)
  const note = (m, depth) => [m.username === session.username() ? '(you)' : '', depth === 0 && onBehalfOf(m, all) ? '· ' + onBehalfOf(m, all) : ''].filter(Boolean).join(' ')
  // What a sponsor sponsors comes first, so a narrow row never cuts it off.
  // An administrator it sponsors is a row of its own (never in the group), so
  // the line says why the group holds fewer seats than the sponsor sponsors.
  const admins = useMemo(() => all.reduce((c, m) => (m.is_admin && sponsorOf(m) ? { ...c, [sponsorOf(m)]: (c[sponsorOf(m)] || 0) + 1 } : c), Object.create(null)), [all])
  const sponsors = (m) => {
    const n = counts[m.username]
    if (!n) return ''
    const a = admins[m.username] || 0
    return `sponsors ${plural(n, 'seat', 'seats')}${a ? ` (${plural(a, 'administrator', 'administrators')} listed on ${a === 1 ? 'its' : 'their'} own)` : ''}`
  }
  const facts = (m) => (seated(m) ? `${plural(live(m), 'session', 'sessions')} · ${plural(creds(m), 'credential', 'credentials')}` : '')

  const rowOf = (m, depth) => {
    const { name, email, username } = personParts(m)
    return {
      id: rowId('member', keyOf(m)),
      leading: <PersonBadge glyph={initialsOf(name)} size={32} />,
      title: <>{name}{note(m, depth) && <span className="font-normal text-studio-faint"> {note(m, depth)}</span>}</>,
      subtitle: [sponsors(m), email, username, facts(m)].filter(Boolean).join(' · '),
      meta: <span className="flex items-center gap-3">{m.is_admin ? <Tag tone="info">Admin</Tag> : <Tag>Member</Tag>}<span className="max-sm:hidden">{KIND_WORD[m.kind] || m.kind}</span></span>,
      expanded: open.has(keyOf(m)),
      onClick: () => toggle(keyOf(m)),
      details: seated(m)
        ? <MemberDetails member={m} graph={gi} grantsTick={grantsTick} onCredential={credential} onGrant={grant} onSelect={select} onRefresh={refresh} onShare={share} onChangeGrant={changeGrant} onTeam={openTeam} log={log} enrollment={enrollment} />
        : <PersonDetails member={m} graph={gi} onGrant={() => changeGrant(m.username)} />,
    }
  }

  const draw = (node) => {
    const m = node.item
    if (!node.children.length) return <ListRow key={keyOf(m)} {...rowOf(m, node.depth)} />
    const who = personName(m)
    return (
      <ListGroup key={keyOf(m)} row={rowOf(m, node.depth)} count={node.children.length} open={groups.has(m.username)} onToggle={() => toggleGroup(m.username)}
        noun="sponsored" toggleLabel={`${plural(node.children.length, 'seat', 'seats')} sponsored by ${who}`} label={`Sponsored by ${who}`}>
        {node.children.map(draw)}
      </ListGroup>
    )
  }

  const sortOptions = Object.entries(SORT_WORD).map(([key, label]) => ({ key, label }))
  return (
    <Page title="Members"
      description={isAdmin
        ? 'People sign in; services and agents use keys only, and sit under the member that sponsors them. Invite a person with a link, or seat an account by hand.'
        : 'Everyone in this organization — find a person by name or email to share a namespace with, and open one to see their details. Their keys and sessions are shown to admins only.'}
      actions={isAdmin && (
        <>
          <TerminalButton icon={<MailPlus className="h-4 w-4" />} onClick={() => openDialog('invite')}>Invite a person</TerminalButton>
          <TerminalButton variant="secondary" icon={<UserPlus className="h-4 w-4" />} onClick={() => openDialog('seat')}>Seat a member</TerminalButton>
        </>
      )}>
      <div className="flex flex-col gap-2" role="search" aria-label="Filter the members">
        <div className="flex flex-wrap items-center gap-2"><span className="w-14 text-xs text-studio-faint">Kind</span><FilterChips label="Kind" items={chips(all, filters, 'kind')} value={filters.kind || 'all'} onChange={(k) => setFilter('kind')(k === 'all' ? '' : k)} /></div>
        <div className="flex flex-wrap items-center gap-2"><span className="w-14 text-xs text-studio-faint">Role</span><FilterChips label="Role" items={chips(all, filters, 'role')} value={filters.role || 'all'} onChange={(k) => setFilter('role')(k === 'all' ? '' : k)} /></div>
        <div className="flex flex-wrap items-center gap-2">
          <label className="w-56 max-sm:w-full"><span className="sr-only">Sponsor</span><TerminalSelect size="small" value={filters.sponsor} onChange={setFilter('sponsor')} options={sponsorOptions(all, filters)} /></label>
          <label className="w-56 max-sm:w-full"><span className="sr-only">Search the members</span><TerminalInput size="small" name="members-search" placeholder="Name, email or username" value={qText} onChange={(e) => setQText(e.target.value)} /></label>
          {/* A list of cards has no column headers: the library's sort control. */}
          <SortControl className="w-80 max-sm:w-full" options={sortOptions} value={sort} onChange={({ key, direction }) => put({ sort: key === 'name' ? '' : key, dir: direction === 'desc' ? 'desc' : '' })} />
        </div>
        <div className="flex flex-wrap items-center gap-3 text-[13px] text-studio-faint">
          <span role="status">{filtered ? `${rows.length} of ${plural(all.length, 'member', 'members')}` : plural(all.length, 'member', 'members')}</span>
          {parents.length > 0 && <TerminalButton size="small" variant="ghost" onClick={() => setGroups(allOpen ? new Set() : new Set(parents))}>{allOpen ? 'Close every group' : 'Open every group'}</TerminalButton>}
          {filtered && <TerminalButton size="small" variant="ghost" onClick={clear}>Clear filters</TerminalButton>}
        </div>
      </div>
      {linkedHidden && (
        <div role="note" className="flex flex-wrap items-center gap-3 border border-studio-rule bg-studio-card px-4 py-2 text-[13px] text-studio-text">
          <span>{personName(linked)} is hidden by the filters.</span>
          <TerminalButton size="small" variant="ghost" onClick={clear}>Clear filters</TerminalButton>
        </div>
      )}
      {rows.length === 0 ? <Hint>{!loaded ? 'Loading…' : filtered ? 'No member matches these filters.' : 'No members.'}</Hint> : (
        <ListRows label="Members">{roots.map(draw)}</ListRows>
      )}
    </Page>
  )
}
