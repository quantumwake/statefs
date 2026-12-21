// inspect.jsx — INSPECT + ACT: one view per kind of thing (organization,
// member, credential, sessions, session, namespace, the namespace list).
// Each renders inside the properties panel or its window (Properties.jsx), so
// a page stays where it is while one thing is looked at.
import { useCallback, useEffect, useMemo, useState } from 'react'
import {
  TerminalButton, TerminalInput, TerminalToggle, TerminalTabViewSection, TerminalDialogConfirmation,
  TerminalSecretReveal, TerminalDialog, TerminalPagedList, usePagedList, FilterChips,
} from '@quantumwake/terminal-ux-components'
import { Plus, Play, Copy, MessagesSquare } from 'lucide-react'
import { seated } from '../../lib/seated'
import { api, session } from '../../api'
import { useResource } from '../../lib/cache'
import { deleteWords } from '../../lib/trash'
import { ownershipWords } from '../../graph/ownership'
import { Prop, Actions, Empty, Section, Hint, DialogActions, CapsPicker, NamespaceRow, Person, KindTag, CodeLine, Link, shellWord, muted, short, nsLabel, fmtDate, fmtDay } from '../../ui/bits'
import { kindOf, canConvert, KIND_CHANNEL, KIND_LOG, KIND_DATA } from '../../lib/kinds'
import { personName, nameFor, onBehalfOf } from '../../lib/people'
import { rowId } from '../../lib/openRows'
import { useGrantRemoval, RowActions, RemovalNotice, teamsOf, ownsNamespace, keptFor } from '../pages/grantRemoval'
import { RefusalNotice } from '../dialogs/RefusalNotice'

// everyone: the organization's people (OrgShell puts the member list on
// the graph as `people`; every member sees it), else the graph's seats.
const everyone = (graph) => graph.people || graph.members
import { nsPage, useGroupPage, NS_PAGE, ConvertDialog } from '../dialogs/dialogs'
import { DEFAULT_GROUP, GROUP_HELP, groupChips, groupEmpty } from '../../lib/groups'
import { IndexesSection } from './indexes'
import { SeatAccess, NamespaceAccess } from './accessPaths'
import { AllowedKindsSection, GrantKinds } from './allowedKinds'
import * as Kinds from '../../lib/allowedKinds'
import { rulesOf, effectiveGrants } from '../../lib/allowedKinds'
import { sourceWords } from '../../lib/teamGrants'

// useNamespaceMetas: the records of the namespaces a list names, read
// through the organization's cache (dropped on a switch, like all data).
export function useNamespaceMetas(ids) {
  const key = ids.length ? 'ns-meta:' + [...ids].sort().join(',') : null
  const { data } = useResource(key, () => Promise.all(ids.map((id) => api.namespaceMeta(id).catch(() => ({ namespace: id })))).then((list) => Object.fromEntries(list.map((m, i) => [ids[i], m]))))
  return data || {}
}

export function TenantProperties({ graph, onSeat, onNewNamespace, onSelect }) {
  const t = graph.tenant || {}
  const live = Object.values(graph.session_counts || {}).reduce((a, b) => a + b, 0)
  return (
    <>
      <TerminalTabViewSection look="studio" title={t.display_name || t.slug || 'organization'} items={{
        name: { content: <Prop k="Name" v={t.display_name || '—'} /> },
        members: { content: <Prop k="Members" v={seated(graph.members).length} /> },
        ns: { content: <Prop k="Namespaces" v={<button className="text-studio-link" onClick={() => onSelect({ type: 'namespaces' })}>{(graph.namespace_count || 0).toLocaleString()}</button>} /> },
        live: { content: <Prop k="Live sessions" v={live} /> },
        created: { content: <Prop k="Created" v={fmtDate(t.created_at)} /> },
      }} />
      <TerminalTabViewSection look="studio" title="Actions" depth={1} items={{
        a: { content: (
          <Actions>
            {session.isAdmin() && <TerminalButton size="small" icon={<Plus className="h-4 w-4" />} onClick={onSeat}>Seat a member</TerminalButton>}
            <TerminalButton size="small" variant="secondary" icon={<Plus className="h-4 w-4" />} onClick={onNewNamespace}>New namespace</TerminalButton>
          </Actions>
        ) },
        h: { content: <div className={`px-3 pb-2 ${muted}`}>Drag a member's right-hand dot onto the namespaces node to grant access; click a member (or its edge into namespaces) to see what it owns and what it is granted.</div> },
      }} />
    </>
  )
}

// useEnrollment mints an enrollment URL for a member and holds it until
// dismissed — inline, no dialog, so a refresh cannot wipe it.
//
// `protect` starts ON (the passphrase is optional but
// recommended). An enrollment URL is a bearer secret and URLs get pasted
// into chats and transcripts, so the default is two secrets down two
// channels; one click turns it off.
export function useEnrollment(log) {
  const [enroll, setEnroll] = useState(null) // { memberId, value, caps, passphrase?, advice? } | { memberId, picking: true, caps, protect }
  const begin = useCallback((m) => setEnroll({ memberId: m.id, picking: true, caps: ['read', 'write', 'own'], protect: true }), [])
  const setCaps = (caps) => setEnroll((e) => (e ? { ...e, caps } : e))
  const setProtect = (protect) => setEnroll((e) => (e ? { ...e, protect } : e))
  const mint = useCallback(async (m, caps, protect) => {
    try {
      const out = await api.enrollToken(m.username, caps, protect)
      setEnroll({ memberId: m.id, value: out.enroll_url || out.token, caps: out.caps || caps,
        passphrase: out.passphrase || '', protected: !!out.passphrase_required, advice: out.advice || '' })
      log(`enrollment URL minted for ${m.username} (${(out.caps || caps).join(' · ')})${out.passphrase_required ? ' · passphrase' : ' · no passphrase'}`)
    } catch (e) {
      setEnroll((x) => (x && x.memberId === m.id ? { ...x, error: e } : x))
      log('enrollment failed: ' + (e.message || e))
    }
  }, [log])
  return { enroll, begin, setCaps, setProtect, mint, dismiss: () => setEnroll(null) }
}

// EnrollmentInline: pick the capabilities the enrolled key will carry and
// whether a passphrase protects it, mint, and reveal — all in the
// inspector. The host may only narrow the capabilities.
//
// Two secrets come back when protection is on, and they are shown as two
// separate reveals on purpose: they are meant to travel by two channels,
// and one box holding both invites one paste holding both.
export function EnrollmentInline({ enrollment, member }) {
  const e = enrollment.enroll
  if (!e || e.memberId !== member.id) return null
  if (e.picking) {
    return (
      <div className="grid gap-3 px-3 pb-2">
        <CapsPicker caps={e.caps} onChange={enrollment.setCaps} />
        <p className={muted}>The enrolled key — and every token it exchanges for — carries these. The host can ask for fewer, never more.</p>
        <TerminalToggle size="small" className="border border-midnight-border px-3 py-2.5" label="Protect with a passphrase" checked={e.protect} onChange={() => enrollment.setProtect(!e.protect)}
          description={e.protect
            ? 'A six-word phrase, shown once beside the URL. Send the two by different channels — then a URL pasted into a chat is not a credential.'
            : 'Without one the URL is the whole credential: anyone who sees it can redeem it.'} />
        <RefusalNotice error={e.error} kind={member.kind} />
        <DialogActions onCancel={enrollment.dismiss} onOk={() => enrollment.mint(member, e.caps, e.protect)} ok="Mint enrollment URL" disabled={e.caps.length === 0} />
      </div>
    )
  }

  return (
    <div className="grid gap-2 px-3 pb-2">
      <TerminalSecretReveal value={e.value} label={`${e.protected ? '🔒 ' : ''}enrollment URL — single use, 15 minutes · ${e.caps.join(' · ')}`}
        note={<>On the host: <code>statefs keygen --username {member.username}</code> then <code>statefs enroll &lt;this URL&gt;</code>. The URL names this installation and carries the token; the private key never leaves that machine.</>}
        onDone={e.passphrase ? undefined : enrollment.dismiss} />
      {e.passphrase && (
        <TerminalSecretReveal value={e.passphrase} label="🔒 passphrase — shown once"
          note={<>Send this by a <b className="text-studio-text">different channel</b> than the URL. The host is prompted for it, or reads it from <code>STATEFS_ENROLL_PASSPHRASE</code>. Five wrong tries destroy the token.</>}
          onDone={enrollment.dismiss} />
      )}
      {e.advice && <p className={muted}>{e.advice}</p>}
    </div>
  )
}

// useSharedCounts: how many members each namespace is shared with, from
// the grant list the server walls for the caller (admin: every grant;
// owner: grants on what they own). Re-read on `tick`.
export function useSharedCounts(enabled, tick) {
  const [counts, setCounts] = useState({})
  useEffect(() => {
    if (!enabled) return setCounts({})
    let alive = true
    api.grants().then((out) => {
      if (!alive) return
      const by = {}
      for (const g of effectiveGrants(out.grants).filter((x) => x.access !== 'none')) by[g.namespace] = (by[g.namespace] || 0) + 1
      setCounts(by)
    }).catch(() => alive && setCounts({}))
    return () => { alive = false }
  }, [enabled, tick])
  return counts
}

// OwnsList: the namespaces one seat created — searched and paged by the
// server (?owner=), each row with its group, how many members it is
// shared with, and, for the owner or an admin, a share action.
export function OwnsList({ member, canShare, shared, onSelect, onShare }) {
  const [q, setQ] = useState('')
  const page = usePagedList(useMemo(() => nsPage(q, member.id), [q, member.id]), `${member.id}:${q}`, NS_PAGE)
  return (
    <TerminalPagedList page={page} rowKey={(n) => n.namespace}
      search={{ value: q, onChange: setQ, placeholder: 'search by name or id' }}
      empty={(searching) => (searching ? 'nothing matches' : 'owns nothing yet — namespaces belong to whoever creates them')}
      renderRow={(n) => (
        <div className="flex items-center gap-2 border-b border-studio-rule px-4 py-2 text-[13px] hover:bg-studio-selected">
          <button onClick={() => onSelect({ type: 'namespace', id: n.namespace })} className="min-w-0 flex-1 text-left">
            <div className="truncate text-studio-text">{n.display_name || <i className="text-studio-faint">{short(n.namespace)}</i>}</div>
            <div className="truncate text-xs text-studio-faint">{n.node_id || '—'}{canShare && <> · shared with {shared[n.namespace] || 0}</>}</div>
          </button>
          {canShare && <button onClick={() => onShare(n)} title="share with a member" className="text-studio-link hover:opacity-70">share</button>}
        </div>
      )} />
  )
}

// useSeatGrants: the rows of the Granted list of a seat. An administrator reads
// the seat's effective grants (the graph holds the direct ones only, so it
// cannot show a team grant, nor a direct grant that replaces one). Any other
// seat reads the graph. `source` is undefined until the rows are read.
export function useSeatGrants(member, graph) {
  const admin = session.isAdmin()
  const seatGrants = useResource(`grants:seat:${member.id}`, () => (admin ? api.grants('', member.username) : Promise.resolve(null)))
  const source = admin ? seatGrants.data?.grants : graph.grants.filter((g) => g.membership_id === member.id)
  return { source, grants: effectiveGrants(source) }
}

// GrantedList: the namespaces other members shared with this seat — the
// access, the owner (a link), and the actions of the Grants page for the owner
// or an admin (RowActions: the same rules and confirmations; the line that
// says what is left shows above the list, and the row stays in view).
export function GrantedList({ member, graph, onSelect, onRefresh, onChangeGrant, log }) {
  const { source, grants } = useSeatGrants(member, graph)
  const metas = useNamespaceMetas(grants.map((g) => g.namespace))
  const me = session.claims().membership
  const manage = session.canSetKinds()
  const teamList = useResource('teams', api.teams).data?.teams
  const [focus, setFocus] = useState(null)
  const removal = useGrantRemoval({
    who: () => personName(member), nsName: (id) => nsLabel(metas[id] || { namespace: id }), teams: teamList, kept: keptFor(graph.members, (id) => metas[id]), log,
    onDone: (k) => { setFocus({ key: k, before: source }); onRefresh() },
  })
  // After a change the row stays in view: it scrolls into place once the new list is drawn.
  useEffect(() => {
    if (!focus || source === focus.before) return
    document.getElementById(rowId('granted', `${member.id}:${focus.key}`))?.scrollIntoView?.({ block: 'center' })
    setFocus(null)
  }, [focus, source]) // eslint-disable-line react-hooks/exhaustive-deps
  if (!source) return <Hint>Loading…</Hint>
  if (grants.length === 0) return <Empty title="Granted nothing">Nothing is shared with this member yet.</Empty>

  return (
    <>
      <RemovalNotice removal={removal} />
      {grants.map((g) => {
        const meta = metas[g.namespace] || { namespace: g.namespace }
        const owner = graph.members.find((m) => m.id === meta.owner_membership_id)
        const mine = session.isAdmin() || meta.owner_membership_id === me
        return (
          <div key={g.namespace} id={rowId('granted', `${member.id}:${g.namespace}`)} className="flex flex-col gap-2 border-b border-studio-rule px-4 py-2 text-[13px] hover:bg-studio-selected">
            <div role="button" tabIndex={0} onClick={() => onSelect({ type: 'namespace', id: g.namespace })} onKeyDown={(e) => e.key === 'Enter' && onSelect({ type: 'namespace', id: g.namespace })} className="min-w-0 cursor-pointer text-left">
              <div className="truncate text-studio-text">{nsLabel(meta)}</div>
              <div className="truncate text-xs text-studio-faint">{g.access === 'none' ? 'no access' : g.access}{viaWords(g)} · owner {ownerLink(owner, meta, me, onSelect)}</div>
              <GrantKinds kinds={g.kinds} rules={metas[g.namespace] && rulesOf(meta)} />
            </div>
            {mine && (
              <RowActions x={g} manage={manage} owner={ownsNamespace(meta)} ns={nsLabel(meta)} who={personName(member)} teams={teamsOf(g)} self={member.username === session.username()}
                canLeave={(t) => (teamList || []).some((tm) => tm.name === t)}
                onChange={onChangeGrant && (() => onChangeGrant(member.username, g.namespace, nsLabel(meta)))} ask={(a) => removal.ask({ ...a, rowKey: g.namespace })} />
            )}
          </div>
        )
      })}
      {removal.dialog}
    </>
  )
}

// viaWords: " · team reviewers" for a grant that a team gives, or nothing for
// a plain direct grant.
function viaWords(g) {
  const words = sourceWords(g)
  return words === 'Direct' ? '' : ` · ${words.toLowerCase()}`
}

// ownerLink: the owner of a namespace in a line of text.
function ownerLink(owner, meta, me, onSelect) {
  if (owner) return <button onClick={(e) => { e.stopPropagation(); onSelect({ type: 'member', id: owner.id }) }} className="text-studio-link">{personName(owner)}</button>
  if (meta.owner_membership_id === me) return 'you'
  return meta.owner_membership_id ? 'another member' : 'organization-wide'
}

// SharedWith: the grants on one namespace, in the namespace inspector. `grants`
// is the effective list (one row for each seat). Each row has the actions of the
// Grants page (RowActions: the same rules and the same confirmations), and
// `ask` is the removal of useGrantRemoval. `teams` is the list of teams.
export function SharedWith({ ns, grants, people, manage, teams, onSelect, onChangeGrant, ask }) {
  if (grants.length === 0) return <Empty title="Not shared yet">The owner and admins can read it.</Empty>
  return grants.map((g) => (
    <div key={g.membership_id} id={rowId('shared', g.membership_id)} className="flex flex-col gap-2 border-b border-studio-rule px-4 py-2 text-[13px]">
      <div className="flex items-center gap-3">
        <div className="min-w-0 flex-1">
          <button onClick={() => onSelect({ type: 'member', id: g.membership_id })} className="text-left text-studio-text hover:text-studio-link">{nameFor(people, g.username)}</button>
          <GrantKinds kinds={g.kinds} rules={rulesOf(ns)} />
          {!Kinds.isDirect(g) && <div className="text-xs text-studio-faint">{sourceWords(g)}</div>}
        </div>
        <span className="text-studio-faint">{g.access === 'none' ? 'no access' : g.access}</span>
      </div>
      <RowActions x={g} manage={manage} owner={ownsNamespace(ns)} ns={nsLabel(ns)} who={nameFor(people, g.username)} teams={teamsOf(g)} self={g.username === session.username()}
        canLeave={(t) => (teams || []).some((tm) => tm.name === t)}
        onChange={() => onChangeGrant(g.username, ns.namespace, nsLabel(ns))} ask={(a) => ask({ ...a, rowKey: g.membership_id })} />
    </div>
  ))
}

// SeatTeams: the teams of a seat, each a link, or a dash for none.
function SeatTeams({ teams, onTeam }) {
  if (!teams.length) return '—'
  return teams.map((t, i) => <span key={t.name}><Link onClick={() => onTeam(t.name)}>{t.name}</Link>{i < teams.length - 1 && ', '}</span>)
}

// MemberDetails: what a seat shows when its row is open on the Members page
// (an administrator, or the seat itself): the facts and the buttons to act,
// then what it owns, what it is granted, its access, its credentials. A
// seat that is not in the graph is a PersonDetails (the directory card).
export function MemberDetails({ member, graph, grantsTick, onCredential, onGrant, onSelect, onRefresh, onShare, onChangeGrant, onTeam, log, enrollment }) {
  const [confirm, setConfirm] = useState(false)
  const self = member.username === session.username()
  const creds = graph.authenticators.filter((a) => a.identity_id === member.identity_id)
  const live = graph.session_counts?.[member.id] || 0
  const owns = graph.owned_counts?.[member.id] || 0
  const granted = graph.granted_counts?.[member.id] || {}
  // The heading counts the rows of the list under it: every namespace the seat is granted,
  // a none and a team grant too (granted_counts has only the read and write grants).
  const rowsOfGranted = useSeatGrants(member, graph)
  const canShare = self || session.isAdmin()
  const shared = useSharedCounts(canShare, `${grantsTick}:${graph.grants.length}`)
  const act = async (fn, msg) => { try { await fn(); log(msg); onRefresh() } catch (e) { log(msg + ' failed: ' + (e.message || e)) } }
  // The teams of this seat (RFC-0039): from the list that the shell reads. No
  // list (a directory with no teams) shows no row.
  const teamList = useResource('teams', api.teams).data?.teams
  const teams = teamList && teamList.filter((t) => (t.seats || []).includes(member.username))
  return (
    <div className="flex flex-col gap-4">
      <div className="grid gap-1 text-[13px] text-studio-muted">
        <span>{ownershipWords(owns, granted)}{member.is_admin ? ' · admin' : ''}</span>
        <span>Seated {fmtDate(member.created_at)} · {live ? <Link onClick={() => onSelect({ type: 'sessions', id: member.id })}>{live} live {live === 1 ? 'session' : 'sessions'}</Link> : 'no live sessions'}</span>
        {teams && <span>Teams: <SeatTeams teams={teams} onTeam={onTeam} /></span>}
      </div>
      <div className="flex flex-wrap items-center gap-2">
        {session.isAdmin() && <TerminalButton size="small" icon={<Plus className="h-4 w-4" />} onClick={() => onGrant(member.id)}>Add a grant</TerminalButton>}
        <TerminalButton size="small" variant="secondary" icon={<Plus className="h-4 w-4" />} onClick={() => onCredential(member.id)}>Add a credential</TerminalButton>
        {member.kind !== 'person' && session.isAdmin() && <TerminalButton size="small" variant="secondary" onClick={() => enrollment.begin(member)}>Enrollment URL</TerminalButton>}
        {!self && session.isAdmin() && <TerminalButton size="small" variant="ghost" onClick={() => setConfirm(true)}>Remove from organization</TerminalButton>}
        {member.kind === 'person' && session.isAdmin() && (
          <span className="ml-auto flex items-center gap-2 text-[13px] text-studio-faint">organization admin <TerminalToggle size="small" checked={member.is_admin} disabled={self} onChange={(v) => act(() => api.setAdmin(member.username, v), `${personName(member)} admin=${v}`)} /></span>
        )}
      </div>
      <EnrollmentInline enrollment={enrollment} member={member} />
      <div className="bg-studio-card"><TerminalTabViewSection look="studio" title={`Owns · ${owns.toLocaleString()}`} depth={1} items={{
        list: { content: <div className="flex max-h-72 flex-col"><OwnsList member={member} canShare={canShare} shared={shared} onSelect={onSelect} onShare={onShare} /></div> },
      }} /></div>
      <div className="bg-studio-card"><TerminalTabViewSection look="studio" title={rowsOfGranted.source ? `Granted · ${rowsOfGranted.grants.length}` : 'Granted'} depth={1} items={{
        list: { content: <GrantedList member={member} graph={graph} onSelect={onSelect} onRefresh={onRefresh} onChangeGrant={onChangeGrant} log={log} /> },
      }} /></div>
      {(self || session.isAdmin()) && (
        <div><Deeper label="Access paths" title={`Access · ${personName(member)}`}><SeatAccess member={member} onSelectNamespace={(id) => onSelect({ type: 'namespace', id })} /></Deeper></div>
      )}
      <div className="bg-studio-card"><TerminalTabViewSection look="studio" title={`Credentials · ${creds.length}`} depth={1} items={{
        list: { content: creds.length === 0 ? <Empty>No credentials yet</Empty> : creds.map((a) => (
          <button key={a.id} onClick={() => onSelect({ type: 'credential', id: a.id })} className="flex w-full items-center justify-between px-4 py-2 text-left text-[13px] hover:bg-studio-selected">
            <span className="text-studio-text">{a.kind.replace('_', ' ')}{a.label && <span className="text-studio-muted"> · {a.label}</span>}</span>
            <span className="text-studio-faint">{a.kind === 'password' ? 'full' : (a.caps || []).join(' · ') || '—'}</span>
          </button>
        )) },
      }} /></div>
      <TerminalDialogConfirmation isOpen={confirm} onClose={() => setConfirm(false)} title="Remove member"
        content={`Remove ${personName(member)} (${member.username}) from ${session.tenant()}? Their grants here are revoked; the account survives elsewhere.`}
        onCancel={() => setConfirm(false)} onAccept={() => { setConfirm(false); act(() => api.removeMember(member.username), `${personName(member)} removed`) }} />
    </div>
  )
}

// PersonProperties: a member of the organization as the directory shows
// them to a seat whose graph does not carry them (a non-admin looking at
// anyone but themselves): the name, email, username, kind, role, the
// provider's handle, and the member an agent or service acts for. All of
// it is already on the members listing; nothing here asks the server for
// more (their keys, sessions and grants are an admin's to see). Anyone can
// share with them what they own.
export function PersonDetails({ member, graph, onGrant }) {
  const sponsor = onBehalfOf(member, everyone(graph))
  return (
    <TerminalTabViewSection look="studio" title={personName(member)} items={{
      who: { content: <div className="px-4 py-2"><Person m={member} /></div> },
      role: { content: <Prop k="Role" v={member.is_admin ? 'Admin' : 'Member'} /> },
      kind: { content: <Prop k="Kind" v={member.kind} /> },
      email: { content: member.email ? <Prop k="Email" v={member.email} /> : null },
      username: { content: <Prop k="Username" v={member.username} mono /> },
      handle: { content: member.provider_username ? <Prop k="Sign-in handle" v={member.provider_username} mono /> : null },
      sponsor: { content: sponsor ? <Prop k="Acts" v={sponsor} /> : null },
      note: { content: <p className={`m-0 px-4 py-2 ${muted}`}>Their keys, sessions and grants are shown to admins only.</p> },
      add: { content: member.username !== session.username() && <Actions><TerminalButton size="small" icon={<Plus className="h-4 w-4" />} onClick={onGrant}>Add a grant</TerminalButton></Actions> },
    }} />
  )
}

// sessionPage adapts the server's session list to usePagedList.
export const sessionPage = (memberId, keep = () => true) => async (limit, offset) => {
  const out = await api.sessions(memberId, limit, offset)
  return { items: (out.sessions || []).filter(keep), pageCap: out.page_cap }
}

// CredentialDetails: what a credential shows when its row is open on the
// Credentials page: its facts, the live sessions that it minted (a link to
// each session), and revoke.
export function CredentialDetails({ cred, graph, onSelect, onRefresh, log }) {
  const [confirm, setConfirm] = useState(false)
  const self = cred.username === session.username()
  const member = graph.members.find((m) => m.identity_id === cred.identity_id)
  const fetchPage = useMemo(() => sessionPage(member?.id || '', (x) => x.authenticator_id === cred.id), [member?.id, cred.id])
  const page = usePagedList(fetchPage, cred.id)
  const [openJti, setOpenJti] = useState('') // the session shown under its row, from the object the row holds
  const revoke = async () => {
    try { await api.revokeAuthenticator(cred.id, self ? '' : cred.username); log('credential revoked'); onRefresh() } catch (e) { log('revoke failed: ' + (e.message || e)) }
  }
  return (
    <div className="flex flex-col gap-4">
      <div className="bg-studio-card">
        <Prop k="Member" v={nameFor(everyone(graph), cred.username)} />
        {cred.key_prefix && <Prop k="Prefix" v={cred.key_prefix + '…'} />}
        {cred.alg && <Prop k="Algorithm" v={cred.alg} />}
        <Prop k="Capabilities" v={cred.kind === 'password' ? 'full' : (cred.caps || []).join(' · ') || '—'} />
        <Prop k="Created" v={fmtDate(cred.created_at)} />
        <Prop k="Expires" v={cred.expires_at ? fmtDate(cred.expires_at) : 'never'} />
        <Prop k="Last used" v={fmtDate(cred.last_used_at)} />
      </div>
      <Section title="Live sessions it minted">
        <div className="flex max-h-64 flex-col bg-studio-card"><TerminalPagedList page={page} rowKey={(x) => x.jti} empty="none live" renderRow={(x) => (
          <div>
            <button aria-expanded={openJti === x.jti} onClick={() => setOpenJti((j) => (j === x.jti ? '' : x.jti))} className="flex w-full justify-between px-4 py-2 text-left text-[13px] hover:bg-studio-selected"><span className="text-studio-text">{short(x.jti)}</span><span className="text-studio-faint">until {fmtDate(x.expires_at)}</span></button>
            {openJti === x.jti && <div className="px-4 pb-3"><SessionDetails s={x} graph={graph} onSelect={onSelect} minter={false} /></div>}
          </div>
        )} /></div>
      </Section>
      {cred.kind !== 'password' && <div><TerminalButton size="small" variant="ghost" onClick={() => setConfirm(true)}>Revoke</TerminalButton></div>}
      <TerminalDialogConfirmation isOpen={confirm} onClose={() => setConfirm(false)} title="Revoke credential"
        content={`Revoke this ${cred.kind.replace('_', ' ')}? Anything using it stops exchanging for tokens; tokens already issued run to their expiry.`}
        onCancel={() => setConfirm(false)} onAccept={() => { setConfirm(false); revoke() }} />
    </div>
  )
}

// SessionDetails: what a live token shows when its row is open on the Sessions
// page: who, which credential minted it (a link to it), when it was made and
// when it ends.
// minter=false hides the credential line: the credential's own card shows it.
export function SessionDetails({ s, graph, onSelect, minter = true }) {
  const cred = graph.authenticators.find((a) => a.id === s.authenticator_id)
  return (
    <div className="flex flex-col gap-3">
      <div className="bg-studio-card">
        <Prop k="Member" v={nameFor(everyone(graph), s.username)} />
        {minter && <Prop k="Minted by" v={cred ? <button className="text-studio-link" onClick={() => onSelect({ type: 'credential', id: cred.id })}>{cred.kind.replace('_', ' ')} · {cred.label || '—'}</button> : `${s.kind.replace('_', ' ')} (credential gone)`} />}
        <Prop k="Issued" v={fmtDate(s.issued_at)} />
        <Prop k="Expires" v={fmtDate(s.expires_at)} />
        <Prop k="Jti" v={s.jti} mono />
      </div>
      <p className={`m-0 ${muted}`}>Tokens are short-lived and stateless; this entry ages out at expiry. Revocation by jti is the recorded follow-up (RFC-0012 §4).</p>
    </div>
  )
}

// DescriptionRow: the namespace's description, edited in place (Enter
// saves, Escape cancels) — the one mutation small enough to skip a dialog.
export function DescriptionRow({ ns, onRefresh, log }) {
  const current = ns.scope?.description || ''
  const [editing, setEditing] = useState(false)
  const [text, setText] = useState(current)
  useEffect(() => { setText(current); setEditing(false) }, [current, ns.namespace])
  const save = async () => {
    try { await api.enrichNamespace(ns.namespace, { description: text.trim() }); log('description saved'); setEditing(false); onRefresh() } catch (e) { log('description failed: ' + (e.message || e)) }
  }
  if (!editing) {
    return (
      <div className="flex items-start justify-between gap-3 px-4 py-2 text-[13px]">
        <span className="text-studio-faint">Description</span>
        <button onClick={() => setEditing(true)} title="edit" className={`text-right ${current ? 'text-studio-muted' : 'italic text-studio-faint'} hover:text-studio-link`}>{current || 'add one'}</button>
      </div>
    )
  }

  return (
    <div className="grid gap-1.5 px-4 py-2">
      <TerminalInput size="small" value={text} onChange={(e) => setText(e.target.value)} placeholder="what lives here" onKeyDown={(e) => { if (e.key === 'Enter') save(); if (e.key === 'Escape') setEditing(false) }} />
      <div className="flex justify-end gap-1.5"><TerminalButton size="small" variant="ghost" onClick={() => setEditing(false)}>Cancel</TerminalButton><TerminalButton size="small" onClick={save}>Save</TerminalButton></div>
    </div>
  )
}

// useNamespaceGrants: the grants on one namespace, from the grants list
// the server walls for the caller — an admin sees every grant, an owner
// those on namespaces they own, anyone else none. Re-read on `tick`.
export function useNamespaceGrants(namespace, tick) {
  const [grants, setGrants] = useState([])
  useEffect(() => {
    let alive = true
    api.grants(namespace).then((out) => alive && setGrants(effectiveGrants(out.grants))).catch(() => alive && setGrants([]))
    return () => { alive = false }
  }, [namespace, tick])
  return grants
}

// NamespaceProperties: one namespace — its record, its kind (lib/kinds.js)
// and the one line that puts it to use: `parley join <name>` for a
// channel, the Python write call (and, for data, a query) otherwise.
// Deeper: long detail stays one click deeper. A button opens it in a window.
function Deeper({ label, title, children }) {
  const [open, setOpen] = useState(false)
  return (
    <>
      <TerminalButton size="small" variant="secondary" onClick={() => setOpen(true)}>{label}</TerminalButton>
      <TerminalDialog isOpen={open} onClose={() => setOpen(false)} title={title} width="min(96vw, 56rem)">
        <div className="max-h-[70vh] overflow-y-auto">{open && children}</div>
      </TerminalDialog>
    </>
  )
}

// NamespaceDetails: what a namespace shows when its row is open (the
// Namespaces page, the overview, a team): its facts, how to use it, who it is
// shared with, and the buttons to act. The allowed kinds, the indexes and the
// access paths are long: each is one click deeper, in a window.
export function NamespaceDetails({ ns, graph, grantsTick, onQuery, onSelect, onRefresh, onDeleted = () => {}, onShare, onChangeGrant, log }) {
  const [confirm, setConfirm] = useState(false)
  const trash = useResource(confirm ? 'trash' : null, api.trashedNamespaces)
  const [converting, setConverting] = useState(false)
  const [tick, setTick] = useState(0)
  const owner = graph.members.find((m) => m.id === ns.owner_membership_id)
  const mine = ns.owner_membership_id === session.claims().membership
  const canShare = mine || session.isAdmin()
  const kind = kindOf(ns.scope)
  const scope = ns.scope || {}
  const grants = useNamespaceGrants(ns.namespace, `${tick}:${grantsTick}:${graph.grants.length}`)
  const remove = async () => {
    try { const out = await api.deleteNamespace(ns.namespace); log(`deleted ${nsLabel(ns)}${out?.purge_after ? `; it can be restored until ${fmtDate(out.purge_after)}` : ''}`); onRefresh(); onDeleted(ns.namespace) } catch (e) { log('delete failed: ' + (e.message || e)) }
  }
  const teamList = useResource('teams', api.teams).data?.teams
  const [focus, setFocus] = useState(null)
  const removal = useGrantRemoval({
    who: (u) => nameFor(everyone(graph), u), nsName: () => nsLabel(ns), teams: teamList, kept: keptFor(graph.members, () => ns), log,
    onDone: (k) => { setFocus({ key: k, before: grants }); setTick((t) => t + 1); onRefresh() },
  })
  // After a change the row stays in view: it scrolls into place once the new list is drawn.
  useEffect(() => {
    if (!focus || grants === focus.before) return
    document.getElementById(rowId('shared', focus.key))?.scrollIntoView?.({ block: 'center' })
    setFocus(null)
  }, [focus, grants])
  return (
    <div className="flex flex-col gap-4">
      <div className="bg-studio-card">
        <Prop k="Kind" v={<KindTag kind={kind} />} />
        <Prop k="Id" v={<span className="flex items-center gap-1">{short(ns.namespace)}<button onClick={() => { navigator.clipboard?.writeText(ns.namespace); log('namespace id copied') }} title="copy id"><Copy className="h-4 w-4 text-studio-link" /></button></span>} />
        {kind !== KIND_LOG && <DescriptionRow ns={ns} onRefresh={onRefresh} log={log} />}
        {scope.kind === KIND_LOG && <Prop k="Records" v={scope.records || '—'} />}
        {scope.kind === KIND_LOG && <Prop k="Source" v={scope.source || '—'} />}
        <Prop k="Tags" v={(scope.tags || []).join(' · ') || '—'} />
        <Prop k="Created" v={fmtDate(ns.pinned_at)} />
        <Prop k="Owner" v={<OwnerLink owner={owner} ns={ns} mine={mine} onSelect={onSelect} />} />
        <Prop k="Durability" v={ns.durability || 'async'} />
        {scope.converted_at && <div className={`px-4 py-2 ${muted}`}>{convertedWords(scope)}</div>}
      </div>
      <div className="flex flex-wrap gap-2">
        <TerminalButton size="small" icon={<Play className="h-4 w-4" />} onClick={onQuery}>Query</TerminalButton>
        {canShare && <TerminalButton size="small" variant="secondary" icon={<Plus className="h-4 w-4" />} onClick={() => onShare(ns)}>Share with a member</TerminalButton>}
        {canShare && canConvert(ns) && <TerminalButton size="small" variant="secondary" icon={<MessagesSquare className="h-4 w-4" />} onClick={() => setConverting(true)}>Make it a channel</TerminalButton>}
        {canShare && <TerminalButton size="small" variant="ghost" onClick={() => setConfirm(true)}>Delete</TerminalButton>}
      </div>
      <Section title="Use it"><div className="bg-studio-card"><UseIt ns={ns} kind={kind} canShare={false} onShare={onShare} log={log} /></div></Section>
      {canShare && <Section title="Shared with" count={grants.length}>{removal.dialog}<RemovalNotice removal={removal} /><div className="bg-studio-card"><SharedWith ns={ns} grants={grants} people={everyone(graph)} manage={session.canSetKinds()} teams={teamList} onSelect={onSelect} onChangeGrant={onChangeGrant} ask={removal.ask} /></div></Section>}
      <div className="flex flex-wrap gap-2">
        <Deeper label="Allowed kinds" title={`Allowed kinds · ${nsLabel(ns)}`}><AllowedKindsSection ns={ns} people={everyone(graph)} onRefresh={onRefresh} log={log} /></Deeper>
        <Deeper label="Indexes" title={`Indexes · ${nsLabel(ns)}`}><IndexesSection ns={ns} canManage={canShare} log={log} /></Deeper>
        {canShare && (
          <Deeper label="Who has access" title={`Who has access · ${nsLabel(ns)}`}>
            <NamespaceAccess ns={ns} onSelectMember={(username) => {
              const m = graph.members.find((x) => x.username === username)
              onSelect(m ? { type: 'member', id: m.id } : { type: 'person', id: username })
            }} />
          </Deeper>
        )}
      </div>
      <ConvertDialog ns={converting ? ns : null} onClose={() => setConverting(false)} onDone={onRefresh} log={log} />
      <TerminalDialog isOpen={confirm} onClose={() => setConfirm(false)} title="Delete namespace" width="30rem">
        <div className="grid gap-3">
          <p className="m-0 text-[13px] leading-relaxed text-studio-text">{deleteWords(ns, trash)}</p>
          <DialogActions onCancel={() => setConfirm(false)} onOk={() => { setConfirm(false); remove() }} ok="Delete" />
        </div>
      </TerminalDialog>
    </div>
  )
}

// OwnerLink: the owner of a namespace, a link to the seat when it is known.
function OwnerLink({ owner, ns, mine, onSelect }) {
  if (owner) return <button className="text-studio-link" title="open the owner — what they own and are granted" onClick={() => onSelect({ type: 'member', id: owner.id })}>{personName(owner)} · {owner.kind}{mine ? ' (you)' : ''}</button>
  if (mine) return 'you'
  return ns.owner_membership_id ? 'another member' : 'organization-wide'
}

// NamespaceDetailsOf: the details of a namespace that a list knows by its row
// only: it reads the full record (limits, description) when the row opens.
export function NamespaceDetailsOf({ id, ...rest }) {
  const res = useResource('ns:' + id, () => api.namespaceMeta(id))
  if (res.error) return <div className="text-[13px] text-studio-danger" role="alert">{String(res.error.message || res.error)}</div>
  if (!res.data || res.data.namespace !== id) return <Hint>Loading namespace…</Hint>
  return <NamespaceDetails ns={res.data} {...rest} />
}

// convertedWords: "Converted to a channel on <day>; it had <n> rows before."
function convertedWords(scope) {
  const rows = Number.isInteger(scope.converted_rows) ? `; it had ${scope.converted_rows.toLocaleString()} row${scope.converted_rows === 1 ? '' : 's'} before` : ''
  return `Converted to a channel on ${fmtDay(scope.converted_at)}${rows}.`
}

// UseIt: the one line that puts a namespace to use, by kind. The Python
// call carries the FULL namespace id: a shortened id in a snippet is a
// call that fails when pasted.
function UseIt({ ns, kind, canShare, onShare, log }) {
  if (kind === KIND_CHANNEL) {
    return (
      <>
        <div className={`px-4 pt-2 ${muted}`}>Join it from a terminal or an agent with parley:</div>
        <CodeLine code={`parley join ${shellWord(ns.display_name || ns.namespace)}`} onCopied={() => log('command copied')} />
        {canShare && <div className={`flex flex-wrap items-center gap-2 px-4 pb-3 ${muted}`}>Members need access to join.<Link onClick={onShare}>Share with members</Link></div>}
      </>
    )
  }

  const py = `client.append("${ns.namespace}", rows)`
  return (
    <>
      <CodeLine label="Python:" code={py} onCopied={() => log('snippet copied')} />
      {kind === KIND_DATA && <div className={`px-4 pb-3 ${muted}`}>Query it with SQL on the Query page: the table is <code>rows</code>, e.g. <code>SELECT * FROM rows LIMIT 100</code>.</div>}
    </>
  )
}

// NamespaceList: the tenant's namespaces, searched and paged by the server
// (NS_PAGE at a time, "more" appends, the server's cap invites a search),
// in GROUPS (lib/groups.js): Shared — the default — Private, Data (no
// group), All, then every other class the organization's namespaces
// carry. The server filters by group and counts every group over the same
// search, so a chip's number is what that chip lists, and both are only
// ever what this seat may see.
export function NamespaceList({ graph, tick = 0, onNew, open, toggle, details, hide = '' }) {
  const [q, setQ] = useState('')
  const [group, setGroup] = useState(DEFAULT_GROUP)
  const { page, counts } = useGroupPage(q, group, { tick })
  const total = graph.namespace_count || 0
  const chips = useMemo(() => groupChips(counts, group), [counts, group])
  return (
    <TerminalPagedList look="studio" page={page} rowKey={(n) => n.namespace} moreLabel="Show more"
      header={(
        <div className="flex flex-col gap-2">
          <span>{total.toLocaleString()} namespace{total === 1 ? '' : 's'}, newest first. Search by name, tag or id; click one to open it.</span>
          <FilterChips label="Group" items={chips} value={group} onChange={setGroup} />
          <span className={muted}>{GROUP_HELP}</span>
        </div>
      )}
      search={{ value: q, onChange: setQ, placeholder: 'Search by name, tag or id', trailing: <TerminalButton size="small" icon={<Plus className="h-4 w-4" />} onClick={onNew} title="New namespace" aria-label="New namespace" /> }}
      empty={(searching) => (searching ? 'Nothing matches' : groupEmpty(group))}
      renderRow={(n) => (n.namespace === hide ? null : (
        <NamespaceRow n={n} id={rowId('namespace', n.namespace)} expanded={open.has(n.namespace)} onClick={() => toggle(n.namespace)} details={details(n)} />
      ))} />
  )
}

export function ActivityPanel({ events }) {
  return (
    <div className="flex h-full flex-col">
      <Hint>What happened in this session, newest first.</Hint>
      <div className="min-h-0 flex-1 overflow-auto">
        {events.length === 0 ? <Empty>Nothing yet</Empty> : events.map((e, i) => (
          <div key={i} className="flex gap-3 border-b border-studio-rule px-4 py-2 text-[13px]"><span className="flex-none font-mono text-xs text-studio-faint">{e.at.toLocaleTimeString()}</span><span className="text-studio-text">{e.m}</span></div>
        ))}
      </div>
    </div>
  )
}
