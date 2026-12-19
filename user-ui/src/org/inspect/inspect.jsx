// inspect.jsx — INSPECT + ACT: one view per kind of thing (organization,
// member, credential, sessions, session, namespace, the namespace list).
// Each renders inside the properties panel or its window (Properties.jsx), so
// a page stays where it is while one thing is looked at.
import { useCallback, useEffect, useMemo, useState } from 'react'
import {
  TerminalButton, TerminalInput, TerminalToggle, TerminalTabViewSection, TerminalDialogConfirmation,
  TerminalSecretReveal, TerminalPagedList, usePagedList, FilterChips,
} from '@quantumwake/terminal-ux-components'
import { Plus, Play, Copy, MessagesSquare } from 'lucide-react'
import { api, session } from '../../api'
import { useResource } from '../../lib/cache'
import { ownershipWords } from '../../graph/ownership'
import { Prop, Actions, Empty, Hint, DialogActions, CapsPicker, NamespaceRow, Person, KindTag, CodeLine, Link, shellWord, muted, short, nsLabel, fmtDate, fmtDay } from '../../ui/bits'
import { kindOf, canConvert, KIND_CHANNEL, KIND_LOG, KIND_DATA } from '../../lib/kinds'
import { personName, nameFor, onBehalfOf } from '../../lib/people'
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
import { sourceWords, mayChange, mayRevoke, LOCKED } from '../../lib/teamGrants'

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
        members: { content: <Prop k="Members" v={graph.members.length} /> },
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

// GrantedList: the namespaces other members shared with this seat — the
// access, the owner (a link), and revoke for the owner or an admin.
export function GrantedList({ member, graph, onSelect, onRefresh, onChangeGrant, log }) {
  const grants = effectiveGrants(graph.grants.filter((g) => g.membership_id === member.id))
  const metas = useNamespaceMetas(grants.map((g) => g.namespace))
  const me = session.claims().membership
  const manage = session.canSetKinds()
  const revoke = async (g) => {
    try { await api.revokeGrant(member.username, g.namespace); log(`${personName(member)}'s ${g.access} on ${nsLabel(metas[g.namespace])} revoked`); onRefresh() } catch (e) { log('revoke failed: ' + (e.message || e)) }
  }
  if (grants.length === 0) return <Empty title="Granted nothing">Nothing is shared with this member yet.</Empty>

  return grants.map((g) => {
    const meta = metas[g.namespace] || { namespace: g.namespace }
    const owner = graph.members.find((m) => m.id === meta.owner_membership_id)
    const mine = session.isAdmin() || meta.owner_membership_id === me
    return (
      <div key={g.namespace} className="flex items-center gap-2 border-b border-studio-rule px-4 py-2 text-[13px] hover:bg-studio-selected">
        <div role="button" tabIndex={0} onClick={() => onSelect({ type: 'namespace', id: g.namespace })} onKeyDown={(e) => e.key === 'Enter' && onSelect({ type: 'namespace', id: g.namespace })} className="min-w-0 flex-1 cursor-pointer text-left">
          <div className="truncate text-studio-text">{nsLabel(meta)}</div>
          <div className="truncate text-xs text-studio-faint">{g.access}{viaWords(g)} · owner {ownerLink(owner, meta, me, onSelect)}</div>
          <GrantKinds kinds={g.kinds} rules={metas[g.namespace] && rulesOf(meta)} />
        </div>
        <GrantButtons g={g} show={mine} manage={manage} onChange={onChangeGrant && (() => onChangeGrant(member.username, g.namespace, nsLabel(meta)))} onRevoke={() => revoke(g)} />
      </div>
    )
  })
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

// GrantButtons: change and revoke for one row of the effective list. A pair
// that a team also reaches is changed by an administrator only (RFC-0039
// rule 8); a team grant is revoked on the Teams page.
export function GrantButtons({ g, show, manage, onChange, onRevoke }) {
  if (!show) return null
  if (!mayChange(g, manage)) return <span className="text-xs text-studio-faint">{LOCKED}</span>
  return (
    <>
      {onChange && <button onClick={onChange} className="text-studio-link hover:opacity-70">change</button>}
      {mayRevoke(g, manage) && <button onClick={onRevoke} className="text-studio-danger hover:opacity-70">revoke</button>}
    </>
  )
}

// SharedWith: the grants on one namespace, in the namespace inspector. `grants`
// is the effective list (one row for each seat).
export function SharedWith({ ns, grants, people, manage, onSelect, onChangeGrant, onRevoke }) {
  if (grants.length === 0) return <Empty title="Not shared yet">The owner and admins can read it.</Empty>
  return grants.map((g) => (
    <div key={g.membership_id} className="flex items-center gap-3 border-b border-studio-rule px-4 py-2 text-[13px]">
      <div className="min-w-0 flex-1">
        <button onClick={() => onSelect({ type: 'member', id: g.membership_id })} className="text-left text-studio-text hover:text-studio-link">{nameFor(people, g.username)}</button>
        <GrantKinds kinds={g.kinds} rules={rulesOf(ns)} />
        {!Kinds.isDirect(g) && <div className="text-xs text-studio-faint">{sourceWords(g)}</div>}
      </div>
      <span className="text-studio-faint">{g.access}</span>
      <GrantButtons g={g} show manage={manage} onChange={() => onChangeGrant(g.username, ns.namespace, nsLabel(ns))} onRevoke={() => onRevoke(g)} />
    </div>
  ))
}

// SeatTeams: the teams of a seat, each a link, or a dash for none.
function SeatTeams({ teams, onSelect }) {
  if (!teams.length) return '—'
  return teams.map((t, i) => <span key={t.name}><Link onClick={() => onSelect({ type: 'team', id: t.name })}>{t.name}</Link>{i < teams.length - 1 && ', '}</span>)
}

export function MemberProperties({ member, graph, grantsTick, onCredential, onGrant, onSelect, onRefresh, onClear, onShare, onChangeGrant, log, enrollment }) {
  const [confirm, setConfirm] = useState(false)
  const self = member.username === session.username()
  const creds = graph.authenticators.filter((a) => a.identity_id === member.identity_id)
  const live = graph.session_counts?.[member.id] || 0
  const owns = graph.owned_counts?.[member.id] || 0
  const granted = graph.granted_counts?.[member.id] || {}
  const canShare = self || session.isAdmin()
  const shared = useSharedCounts(canShare, `${grantsTick}:${graph.grants.length}`)
  const act = async (fn, msg) => { try { await fn(); log(msg); onRefresh() } catch (e) { log(msg + ' failed: ' + (e.message || e)) } }
  // The teams of this seat (RFC-0039): from the list that the shell reads. No
  // list (a directory with no teams) shows no row.
  const teamList = useResource('teams', api.teams).data?.teams
  const teams = teamList && teamList.filter((t) => (t.seats || []).includes(member.username))
  return (
    <>
      <TerminalTabViewSection look="studio" title={personName(member)} items={{
        who: { content: <div className="px-4 py-2"><Person m={member} note={[self ? '(you)' : '', onBehalfOf(member, everyone(graph))].filter(Boolean).join(' · ')} /></div> },
        summary: { content: <div className="px-4 py-2 text-[13px] text-studio-text">{ownershipWords(owns, granted)}{member.is_admin ? ' · admin' : ''}</div> },
        kind: { content: <Prop k="Kind" v={member.kind} /> },
        seated: { content: <Prop k="Seated" v={fmtDate(member.created_at)} /> },
        teams: { content: teams ? <Prop k="Teams" v={<SeatTeams teams={teams} onSelect={onSelect} />} /> : null },
        live: { content: <Prop k="Live sessions" v={live ? <button className="text-studio-link" onClick={() => onSelect({ type: 'sessions', id: member.id })}>{live}</button> : 0} /> },
        admin: { content: member.kind === 'person' && session.isAdmin() ? <div className="flex items-center justify-between px-4 py-2"><span className="text-[13px] text-studio-faint">organization admin</span><TerminalToggle size="small" checked={member.is_admin} disabled={self} onChange={(v) => act(() => api.setAdmin(member.username, v), `${personName(member)} admin=${v}`)} /></div> : null },
        rm: { content: !self && session.isAdmin() && <Actions><TerminalButton size="small" variant="ghost" onClick={() => setConfirm(true)}>Remove from organization</TerminalButton></Actions> },
      }} />
      <TerminalTabViewSection look="studio" title={`Owns · ${owns.toLocaleString()}`} depth={1} items={{
        list: { content: <div className="flex max-h-72 flex-col"><OwnsList member={member} canShare={canShare} shared={shared} onSelect={onSelect} onShare={onShare} /></div> },
      }} />
      <TerminalTabViewSection look="studio" title={`Granted · ${(granted.read || 0) + (granted.write || 0)}`} depth={1} items={{
        add: { content: session.isAdmin() && <Actions><TerminalButton size="small" icon={<Plus className="h-4 w-4" />} onClick={() => onGrant(member.id)}>Add a grant</TerminalButton></Actions> },
        list: { content: <GrantedList member={member} graph={graph} onSelect={onSelect} onRefresh={onRefresh} onChangeGrant={onChangeGrant} log={log} /> },
      }} />
      {(self || session.isAdmin()) && <SeatAccess member={member} onSelectNamespace={(id) => onSelect({ type: 'namespace', id })} />}
      <TerminalTabViewSection look="studio" title="Credentials" depth={1} items={{
        add: { content: (
          <Actions>
            <TerminalButton size="small" icon={<Plus className="h-4 w-4" />} onClick={() => onCredential(member.id)}>Add a credential</TerminalButton>
            {member.kind !== 'person' && session.isAdmin() && <TerminalButton size="small" variant="ghost" onClick={() => enrollment.begin(member)}>Enrollment URL</TerminalButton>}
          </Actions>
        ) },
        enroll: { content: <EnrollmentInline enrollment={enrollment} member={member} /> },
        list: { content: creds.length === 0 ? <Empty>No credentials yet</Empty> : creds.map((a) => (
          <button key={a.id} onClick={() => onSelect({ type: 'credential', id: a.id })} className="flex w-full items-center justify-between px-4 py-2 text-left text-[13px] hover:bg-studio-selected">
            <span className="text-studio-text">{a.kind.replace('_', ' ')}{a.label && <span className="text-studio-muted"> · {a.label}</span>}</span>
            <span className="text-studio-faint">{a.kind === 'password' ? 'full' : (a.caps || []).join(' · ') || '—'}</span>
          </button>
        )) },
      }} />
      <TerminalDialogConfirmation isOpen={confirm} onClose={() => setConfirm(false)} title="Remove member"
        content={`Remove ${personName(member)} (${member.username}) from ${session.tenant()}? Their grants here are revoked; the account survives elsewhere.`}
        onCancel={() => setConfirm(false)} onAccept={() => { setConfirm(false); act(() => api.removeMember(member.username), `${personName(member)} removed`); onClear() }} />
    </>
  )
}

// PersonProperties: a member of the organization as the directory shows
// them to a seat whose graph does not carry them (a non-admin looking at
// anyone but themselves): the name, email, username, kind, role, the
// provider's handle, and the member an agent or service acts for. All of
// it is already on the members listing; nothing here asks the server for
// more (their keys, sessions and grants are an admin's to see). Anyone can
// share with them what they own.
export function PersonProperties({ member, graph, onGrant }) {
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

export function CredentialProperties({ cred, graph, onSelect, onRefresh, onClear, log }) {
  const [confirm, setConfirm] = useState(false)
  const self = cred.username === session.username()
  const member = graph.members.find((m) => m.identity_id === cred.identity_id)
  const fetchPage = useMemo(() => sessionPage(member?.id || '', (x) => x.authenticator_id === cred.id), [member?.id, cred.id])
  const page = usePagedList(fetchPage, cred.id)
  const revoke = async () => {
    try { await api.revokeAuthenticator(cred.id, self ? '' : cred.username); log('credential revoked'); onClear(); onRefresh() } catch (e) { log('revoke failed: ' + (e.message || e)) }
  }
  return (
    <>
      <TerminalTabViewSection look="studio" title={`${cred.kind.replace('_', ' ')} · ${cred.label || '—'}`} items={{
        who: { content: <Prop k="Member" v={nameFor(everyone(graph), cred.username)} /> },
        prefix: { content: cred.key_prefix ? <Prop k="Prefix" v={cred.key_prefix + '…'} /> : null },
        alg: { content: cred.alg ? <Prop k="Algorithm" v={cred.alg} /> : null },
        caps: { content: <Prop k="Capabilities" v={cred.kind === 'password' ? 'full' : (cred.caps || []).join(' · ') || '—'} /> },
        created: { content: <Prop k="Created" v={fmtDate(cred.created_at)} /> },
        expires: { content: <Prop k="Expires" v={cred.expires_at ? fmtDate(cred.expires_at) : 'never'} /> },
        used: { content: <Prop k="Last used" v={fmtDate(cred.last_used_at)} /> },
      }} />
      <TerminalTabViewSection look="studio" title="Sessions minted by this credential" depth={1} items={{ s: { content: (
        <div className="flex max-h-64 flex-col"><TerminalPagedList page={page} rowKey={(x) => x.jti} empty="none live" renderRow={(x) => (
          <button onClick={() => onSelect({ type: 'session', id: x.jti, session: x })} className="flex w-full justify-between px-4 py-2 text-left text-[13px] hover:bg-studio-selected"><span className="text-studio-text">{short(x.jti)}</span><span className="text-studio-faint">until {fmtDate(x.expires_at)}</span></button>
        )} /></div>
      ) } }} />
      {cred.kind !== 'password' && <TerminalTabViewSection look="studio" title="Actions" depth={1} items={{ a: { content: <Actions><TerminalButton size="small" variant="ghost" onClick={() => setConfirm(true)}>Revoke</TerminalButton></Actions> } }} />}
      <TerminalDialogConfirmation isOpen={confirm} onClose={() => setConfirm(false)} title="Revoke credential"
        content={`Revoke this ${cred.kind.replace('_', ' ')}? Anything using it stops exchanging for tokens; tokens already issued run to their expiry.`}
        onCancel={() => setConfirm(false)} onAccept={() => { setConfirm(false); revoke() }} />
    </>
  )
}

// SessionList: one member's live tokens, paged from the server.
export function SessionList({ memberId, graph, onSelect }) {
  const member = graph.members.find((m) => m.id === memberId)
  const page = usePagedList(useMemo(() => sessionPage(memberId), [memberId]), memberId)
  const credOf = (x) => graph.authenticators.find((a) => a.id === x.authenticator_id)
  return (
    <TerminalPagedList page={page} rowKey={(x) => x.jti} empty="no live sessions"
      header={<>Live sessions of <b className="text-studio-text">{member ? personName(member) : 'member'}</b> — {(graph.session_counts?.[memberId] || 0).toLocaleString()} unexpired tokens, newest expiry first.</>}
      renderRow={(x) => {
        const c = credOf(x)
        return (
          <button onClick={() => onSelect({ type: 'session', id: x.jti, session: x })} className="block w-full border-b border-studio-rule px-3 py-2 text-left hover:bg-studio-selected">
            <div className="flex justify-between font-mono text-xs"><span className="text-studio-text">{x.kind.replace('_', ' ')}{c?.label ? ` · ${c.label}` : ''}</span><span className="text-studio-faint">until {fmtDate(x.expires_at)}</span></div>
            <div className="text-xs text-studio-faint">{short(x.jti)} · issued {fmtDate(x.issued_at)}</div>
          </button>
        )
      }} />
  )
}

export function SessionProperties({ s, graph, onSelect }) {
  const cred = graph.authenticators.find((a) => a.id === s.authenticator_id)
  return (
    <TerminalTabViewSection look="studio" title={`session · ${short(s.jti)}`} items={{
      who: { content: <Prop k="Member" v={nameFor(everyone(graph), s.username)} /> },
      via: { content: <Prop k="Minted by" v={cred ? <button className="text-studio-link" onClick={() => onSelect({ type: 'credential', id: cred.id })}>{cred.kind.replace('_', ' ')} · {cred.label || '—'}</button> : `${s.kind.replace('_', ' ')} (credential gone)`} /> },
      issued: { content: <Prop k="Issued" v={fmtDate(s.issued_at)} /> },
      expires: { content: <Prop k="Expires" v={fmtDate(s.expires_at)} /> },
      jti: { content: <Prop k="Jti" v={s.jti} /> },
      back: { content: <Actions><TerminalButton size="small" variant="ghost" onClick={() => onSelect({ type: 'sessions', id: s.membership_id })}>All sessions of this member</TerminalButton></Actions> },
      note: { content: <div className={`px-4 py-2 ${muted}`}>Tokens are short-lived and stateless; this entry ages out at expiry. Revocation by jti is the recorded follow-up (RFC-0012 §4).</div> },
    }} />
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
export function NamespaceProperties({ ns, graph, grantsTick, onQuery, onSelect, onRefresh, onClear, onShare, onChangeGrant, log }) {
  const [confirm, setConfirm] = useState(false)
  const [converting, setConverting] = useState(false)
  const [tick, setTick] = useState(0)
  const owner = graph.members.find((m) => m.id === ns.owner_membership_id)
  const mine = ns.owner_membership_id === session.claims().membership
  const canShare = mine || session.isAdmin()
  const kind = kindOf(ns.scope)
  const scope = ns.scope || {}
  const grants = useNamespaceGrants(ns.namespace, `${tick}:${grantsTick}:${graph.grants.length}`)
  const remove = async () => {
    try { await api.deleteNamespace(ns.namespace); log(`deleted ${nsLabel(ns)}`); onClear(); onRefresh() } catch (e) { log('delete failed: ' + (e.message || e)) }
  }
  const revoke = async (g) => {
    try { await api.revokeGrant(g.username, ns.namespace); log(`${nameFor(everyone(graph), g.username)}'s ${g.access} on ${nsLabel(ns)} revoked`); setTick((t) => t + 1); onRefresh() } catch (e) { log('revoke failed: ' + (e.message || e)) }
  }
  return (
    <>
      <TerminalTabViewSection look="studio" title={ns.display_name || 'namespace'} items={{
        kind: { content: <Prop k="Kind" v={<KindTag kind={kind} />} /> },
        id: { content: <Prop k="Id" v={<span className="flex items-center gap-1">{short(ns.namespace)}<button onClick={() => { navigator.clipboard?.writeText(ns.namespace); log('namespace id copied') }} title="copy id"><Copy className="h-4 w-4 text-studio-link" /></button></span>} /> },
        desc: { content: kind === KIND_LOG ? null : <DescriptionRow ns={ns} onRefresh={onRefresh} log={log} /> },
        records: { content: scope.kind === KIND_LOG ? <Prop k="Records" v={scope.records || '—'} /> : null },
        source: { content: scope.kind === KIND_LOG ? <Prop k="Source" v={scope.source || '—'} /> : null },
        tags: { content: <Prop k="Tags" v={(scope.tags || []).join(' · ') || '—'} /> },
        created: { content: <Prop k="Created" v={fmtDate(ns.pinned_at)} /> },
        owner: { content: <Prop k="Owner" v={owner ? <button className="text-studio-link" title="open the owner — what they own and are granted" onClick={() => onSelect({ type: 'member', id: owner.id })}>{personName(owner)} · {owner.kind}{mine ? ' (you)' : ''}</button> : mine ? 'you' : ns.owner_membership_id ? 'another member' : 'organization-wide'} /> },
        dur: { content: <Prop k="Durability" v={ns.durability || 'async'} /> },
        conv: { content: scope.converted_at ? <div className={`px-4 py-2 ${muted}`}>{convertedWords(scope)}</div> : null },
      }} />
      <TerminalTabViewSection look="studio" title="Use it" depth={1} items={{ use: { content: <UseIt ns={ns} kind={kind} canShare={canShare} onShare={onShare} log={log} /> } }} />
      <TerminalTabViewSection look="studio" title="Allowed kinds" depth={1} items={{ kinds: { content: <AllowedKindsSection ns={ns} people={everyone(graph)} onRefresh={onRefresh} log={log} /> } }} />
      <TerminalTabViewSection look="studio" title="Indexes" depth={1} items={{ idx: { content: <IndexesSection ns={ns} canManage={canShare} log={log} /> } }} />
      {canShare && <TerminalTabViewSection look="studio" title="Shared with" depth={1} items={{
        list: { content: <SharedWith ns={ns} grants={grants} people={everyone(graph)} manage={session.canSetKinds()} onSelect={onSelect} onChangeGrant={onChangeGrant} onRevoke={revoke} /> },
        add: { content: <Actions><TerminalButton size="small" icon={<Plus className="h-4 w-4" />} onClick={onShare}>Share with a member</TerminalButton></Actions> },
      }} />}
      {canShare && <NamespaceAccess ns={ns} onSelectMember={(username) => {
        const m = graph.members.find((x) => x.username === username)
        onSelect(m ? { type: 'member', id: m.id } : { type: 'person', id: username })
      }} />}
      <TerminalTabViewSection look="studio" title="Actions" depth={1} items={{
        a: { content: (
          <Actions>
            <TerminalButton size="small" icon={<Play className="h-4 w-4" />} onClick={onQuery}>Query</TerminalButton>
            {canShare && canConvert(ns) && <TerminalButton size="small" variant="secondary" icon={<MessagesSquare className="h-4 w-4" />} onClick={() => setConverting(true)}>Make it a channel</TerminalButton>}
            <TerminalButton size="small" variant="ghost" onClick={() => onSelect({ type: 'namespaces' })}>All namespaces</TerminalButton>
            {canShare && <TerminalButton size="small" variant="ghost" onClick={() => setConfirm(true)}>Delete</TerminalButton>}
          </Actions>
        ) },
      }} />
      <ConvertDialog ns={converting ? ns : null} onClose={() => setConverting(false)} onDone={onRefresh} log={log} />
      <TerminalDialogConfirmation isOpen={confirm} onClose={() => setConfirm(false)} title="Delete namespace"
        content={`Delete ${ns.display_name || ns.namespace}? Every member's copy of its data is removed. This cannot be undone.`}
        onCancel={() => setConfirm(false)} onAccept={() => { setConfirm(false); remove() }} />
    </>
  )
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
export function NamespaceList({ graph, tick = 0, onSelect, onNew, active = '' }) {
  const [q, setQ] = useState('')
  const [group, setGroup] = useState(DEFAULT_GROUP)
  const { page, counts } = useGroupPage(q, group, { tick })
  const total = graph.namespace_count || 0
  const chips = useMemo(() => groupChips(counts, group), [counts, group])
  return (
    <TerminalPagedList look="studio" page={page} rowKey={(n) => n.namespace} moreLabel="Show more"
      header={(
        <div className="flex flex-col gap-2">
          <span>{total.toLocaleString()} namespace{total === 1 ? '' : 's'}, newest first. Search by name, tag or id; pick one to inspect it.</span>
          <FilterChips label="Group" items={chips} value={group} onChange={setGroup} />
          <span className={muted}>{GROUP_HELP}</span>
        </div>
      )}
      search={{ value: q, onChange: setQ, placeholder: 'Search by name, tag or id', trailing: <TerminalButton size="small" icon={<Plus className="h-4 w-4" />} onClick={onNew} title="New namespace" aria-label="New namespace" /> }}
      empty={(searching) => (searching ? 'Nothing matches' : groupEmpty(group))}
      renderRow={(n) => <NamespaceRow n={n} active={n.namespace === active} onClick={() => onSelect({ type: 'namespace', id: n.namespace })} />} />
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
