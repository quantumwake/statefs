// Members — every seat in the organization: people, services, agents.
// A person reads as their full name (bold), email and identity (the
// statefs username, muted monospace); a name the provider never gave
// falls back to the email, then the username (lib/people personName).
// An agent or service shows the member it acts for ("on behalf of …").
//
// Every member sees the list; a click on a row opens the seat under it
// (a second click closes it), and several can be open. A graph seat opens in
// full (what it owns, what is shared with it, its keys, admin, remove); anyone
// else as the directory card (PersonDetails). A link to /o/<org>/members/<id or
// username> opens that seat. Sessions and credentials are counted from the
// identity graph, which carries every seat for an admin and only their own
// seat for a member: a member sees '—' in those counts for everyone else.
import { useMemo, useState } from 'react'
import { TerminalButton, TerminalInput, TerminalSelect, ListRow, ListRows, PersonBadge, initialsOf } from '@quantumwake/terminal-ux-components'
import { UserPlus, MailPlus } from 'lucide-react'
import { session } from '../../api'
import { Page, Tag, Hint } from '../../ui/bits'
import { personParts, onBehalfOf, matchesMember } from '../../lib/people'
import { useOpenRows, rowId } from '../../lib/openRows'
import { MemberDetails, PersonDetails } from '../inspect/inspect'

const KINDS = [{ value: '', label: 'Every kind' }, { value: 'person', label: 'People' }, { value: 'service', label: 'Services' }, { value: 'agent', label: 'Agents' }]
const KIND_WORD = { person: 'Person', service: 'Service', agent: 'Agent' }

// keyOf: a row's key. A graph seat has an id; a seat that only the directory
// lists has its username.
const keyOf = (m) => m.id || 'u:' + m.username

export default function Members({ ctx }) {
  const { g, gi, people, openDialog, loaded, routeId, grantsTick, credential, grant, changeGrant, share, openTeam, refresh, log, select, enrollment } = ctx
  const isAdmin = session.isAdmin()
  const [q, setQ] = useState('')
  const [kind, setKind] = useState('')
  const all = people || g.members
  const rows = useMemo(() => all.filter((m) => (!kind || m.kind === kind) && matchesMember(m, q)), [all, q, kind])
  const linked = routeId ? all.find((m) => m.id === routeId || m.username === routeId) : null
  const { open, toggle } = useOpenRows(linked ? keyOf(linked) : '')
  const seated = (m) => !!m.id // a graph row: counts and the full view apply
  const creds = (m) => (seated(m) ? g.authenticators.filter((a) => a.identity_id === m.identity_id).length : null)
  const live = (m) => (seated(m) ? g.session_counts?.[m.id] || 0 : null)
  const note = (m) => [m.username === session.username() ? '(you)' : '', onBehalfOf(m, all) ? '· ' + onBehalfOf(m, all) : ''].filter(Boolean).join(' ')
  const counts = (m) => (seated(m) ? [`${live(m)} ${live(m) === 1 ? 'session' : 'sessions'}`, `${creds(m)} ${creds(m) === 1 ? 'credential' : 'credentials'}`].join(' · ') : '')

  return (
    <Page title="Members"
      description={isAdmin
        ? 'People sign in; services and agents use keys only. Invite a person with a link, or seat an account by hand.'
        : 'Everyone in this organization — find a person by name or email to share a namespace with, and open one to see their details. Their keys and sessions are shown to admins only.'}
      actions={isAdmin && (
        <>
          <TerminalButton icon={<MailPlus className="h-4 w-4" />} onClick={() => openDialog('invite')}>Invite a person</TerminalButton>
          <TerminalButton variant="secondary" icon={<UserPlus className="h-4 w-4" />} onClick={() => openDialog('seat')}>Seat a member</TerminalButton>
        </>
      )}
      toolbar={(
        <>
          <span className="w-72 max-sm:w-full"><TerminalInput size="small" placeholder="Filter by name, email or username" value={q} onChange={(e) => setQ(e.target.value)} /></span>
          <span className="w-40"><TerminalSelect size="small" value={kind} options={KINDS} onChange={setKind} /></span>
          <span className="text-[13px] text-studio-faint">{rows.length === all.length ? `${all.length} members` : `${rows.length} of ${all.length}`}</span>
        </>
      )}>
      {rows.length === 0 ? <Hint>{loaded ? 'No members match' : 'Loading…'}</Hint> : (
        <ListRows label="Members">
          {rows.map((m) => {
            const { name, email, username } = personParts(m)
            return (
              <ListRow key={keyOf(m)} id={rowId('member', keyOf(m))} leading={<PersonBadge glyph={initialsOf(name)} size={32} />}
                title={<>{name}{note(m) && <span className="font-normal text-studio-faint"> {note(m)}</span>}</>}
                subtitle={<>{email || username}{email && username ? <span className="font-mono"> · {username}</span> : null}{counts(m) ? ` · ${counts(m)}` : ''}</>}
                meta={<span className="flex items-center gap-3">{m.is_admin ? <Tag tone="info">Admin</Tag> : <Tag>Member</Tag>}<span className="max-sm:hidden">{KIND_WORD[m.kind] || m.kind}</span></span>}
                expanded={open.has(keyOf(m))} onClick={() => toggle(keyOf(m))}
                details={seated(m)
                  ? <MemberDetails member={m} graph={gi} grantsTick={grantsTick} onCredential={credential} onGrant={grant} onSelect={select} onRefresh={refresh} onShare={share} onChangeGrant={changeGrant} onTeam={openTeam} log={log} enrollment={enrollment} />
                  : <PersonDetails member={m} graph={gi} onGrant={() => changeGrant(m.username)} />} />
            )
          })}
        </ListRows>
      )}
    </Page>
  )
}
