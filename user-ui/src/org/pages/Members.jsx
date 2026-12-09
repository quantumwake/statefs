// Members — every seat in the organization: people, services, agents.
// A person reads as their full name (bold), email and identity (the
// statefs username, muted monospace); a name the provider never gave
// falls back to the email, then the username (lib/people personName).
// An agent or service shows the member it acts for ("on behalf of …").
//
// Every member sees the list. Sessions and
// credentials are counted from the identity graph, which carries every
// seat for an admin and only their own seat for a member: a member sees
// '—' in those columns for everyone else. Seat one by hand or invite a
// person (dialogs, admins). Every row opens in the inspector window: a
// graph seat in full (what it owns, what is shared with it, its keys, its
// sessions, admin, remove), anyone else as the directory card
// (PersonProperties: name, email, username, kind, role, who it acts for).
import { useMemo, useState } from 'react'
import { TerminalTable, TerminalButton, TerminalInput, TerminalSelect, PersonBadge, initialsOf } from '@quantumwake/terminal-ux-components'
import { UserPlus, MailPlus } from 'lucide-react'
import { session } from '../../api'
import { Page, Tag, fmtDay } from '../../ui/bits'
import { personParts, onBehalfOf, matchesMember } from '../../lib/people'

const KINDS = [{ value: '', label: 'Every kind' }, { value: 'person', label: 'People' }, { value: 'service', label: 'Services' }, { value: 'agent', label: 'Agents' }]
const KIND_WORD = { person: 'Person', service: 'Service', agent: 'Agent' }
const dash = <span className="text-studio-quiet">—</span>

// Who: the member's cell, as App v2's people table draws a person — the
// initials badge, the name, and under it the email (or, with none, the
// username) in mono.
function Who({ m, note }) {
  const { name, email, username } = personParts(m)
  return (
    <span className="flex min-w-0 items-center gap-3">
      <PersonBadge glyph={initialsOf(name)} size={32} />
      <span className="flex min-w-0 flex-col">
        <span className="truncate"><span className="font-medium text-studio-text">{name}</span>{note && <span className="text-studio-faint"> {note}</span>}</span>
        <span className="truncate font-mono text-xs text-studio-faint">{email || username}</span>
      </span>
    </span>
  )
}

export default function Members({ ctx }) {
  const { g, people, select, openDialog, loaded, sel } = ctx
  const isAdmin = session.isAdmin()
  const [q, setQ] = useState('')
  const [kind, setKind] = useState('')
  const all = people || g.members
  const rows = useMemo(() => all.filter((m) => (!kind || m.kind === kind) && matchesMember(m, q)), [all, q, kind])
  const seated = (m) => !!m.id // a graph row: counts and the inspector apply
  const creds = (m) => (seated(m) ? g.authenticators.filter((a) => a.identity_id === m.identity_id).length : dash)
  const live = (m) => (seated(m) ? g.session_counts?.[m.id] || 0 : dash)
  const note = (m) => [m.username === session.username() ? '(you)' : '', onBehalfOf(m, all) ? '· ' + onBehalfOf(m, all) : ''].filter(Boolean).join(' ')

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
      <TerminalTable look="studio" rows={rows} rowKey={(m) => m.id || 'u:' + m.username} stickyHeader truncate empty={loaded ? 'No members match' : 'Loading…'}
        activeKey={sel?.type === 'member' ? sel.id : sel?.type === 'person' ? 'u:' + sel.id : null}
        onRowClick={(m) => select(seated(m) ? { type: 'member', id: m.id } : { type: 'person', id: m.username })}
        columns={[
          { key: 'name', label: 'Member', width: '34%', render: (m) => <Who m={m} note={note(m)} /> },
          { key: 'username', label: 'Username', mono: true, render: (m) => m.username },
          { key: 'role', label: 'Role', render: (m) => (m.is_admin ? <Tag tone="info">Admin</Tag> : <Tag>Member</Tag>) },
          { key: 'kind', label: 'Kind', render: (m) => KIND_WORD[m.kind] || m.kind },
          { key: 'live', label: 'Sessions', align: 'right', mono: true, render: live },
          { key: 'creds', label: 'Credentials', align: 'right', mono: true, render: creds },
          { key: 'created_at', label: 'Seated', render: (m) => (m.created_at ? fmtDay(m.created_at) : dash) },
        ]} />
    </Page>
  )
}
