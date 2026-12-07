// Credentials — how members prove themselves: passwords, API keys and
// registered public keys, with what each may do. Issue a key or register
// a public key (a dialog; a new key's secret is shown once); a row opens
// the credential in the inspector window (its sessions, revoke).
import { useMemo, useState } from 'react'
import { TerminalTable, TerminalButton, TerminalSelect } from '@quantumwake/terminal-ux-components'
import { KeyRound } from 'lucide-react'
import { session } from '../../api'
import { Page, Tag, fmtDay } from '../../ui/bits'
import { expiryWords } from '../../lib/credentials'
import { personName, memberOption } from '../../lib/people'

const KINDS = [{ value: '', label: 'Every kind' }, { value: 'api_key', label: 'API keys' }, { value: 'public_key', label: 'Public keys' }, { value: 'password', label: 'Passwords' }]
const KIND_WORD = { api_key: 'API key', public_key: 'Public key', password: 'Password' }

const expired = (a) => a.expires_at && new Date(a.expires_at) < new Date()

export default function Credentials({ ctx }) {
  const { g, select, credential, loaded, sel } = ctx
  const isAdmin = session.isAdmin()
  const [kind, setKind] = useState('')
  const [owner, setOwner] = useState('')
  const byIdentity = useMemo(() => Object.fromEntries(g.members.map((m) => [m.identity_id, m])), [g.members])
  const rows = useMemo(() => g.authenticators.filter((a) => (!kind || a.kind === kind) && (!owner || byIdentity[a.identity_id]?.id === owner)), [g.authenticators, kind, owner, byIdentity])
  const me = g.members.find((m) => m.username === session.username())
  const memberOptions = [{ value: '', label: 'Every member' }, ...g.members.map((m) => ({ value: m.id, label: memberOption(m).label }))]
  const other = owner && owner !== me?.id ? g.members.find((m) => m.id === owner) : null

  return (
    <Page title="Credentials"
      description={`Keys carry capabilities that only ever narrow what the seat allows. A new API key is shown once; the SDK trades it for short-lived tokens.${isAdmin ? '' : ' These are your own; an admin sees every member\'s.'}`}
      actions={(
        <>
          {me && <TerminalButton icon={<KeyRound className="h-4 w-4" />} onClick={() => credential(me.id)}>Add a credential for me</TerminalButton>}
          {isAdmin && other && <TerminalButton variant="secondary" icon={<KeyRound className="h-4 w-4" />} onClick={() => credential(other.id)}>Add one for {personName(other)}</TerminalButton>}
        </>
      )}
      toolbar={(
        <>
          <span className="w-40"><TerminalSelect size="small" value={kind} options={KINDS} onChange={setKind} /></span>
          {isAdmin && <span className="w-52"><TerminalSelect size="small" value={owner} options={memberOptions} onChange={setOwner} /></span>}
          <span className="text-[13px] text-studio-faint">{rows.length} {rows.length === 1 ? 'credential' : 'credentials'}</span>
        </>
      )}>
      <TerminalTable look="studio" rows={rows} rowKey={(a) => a.id} stickyHeader truncate empty={loaded ? 'No credentials match' : 'Loading…'}
        activeKey={sel?.type === 'credential' ? sel.id : null} onRowClick={(a) => select({ type: 'credential', id: a.id })}
        columns={[
          { key: 'member', label: 'Member', render: (a) => <span className="font-medium">{byIdentity[a.identity_id] ? personName(byIdentity[a.identity_id]) : a.username || '—'}</span> },
          { key: 'kind', label: 'Kind', render: (a) => KIND_WORD[a.kind] || a.kind },
          { key: 'label', label: 'Label', render: (a) => a.label || <span className="text-studio-quiet">—</span> },
          { key: 'caps', label: 'May', render: (a) => <span className="text-studio-muted">{a.kind === 'password' ? 'full' : (a.caps || []).join(' · ') || '—'}</span> },
          { key: 'state', label: 'State', render: (a) => (expired(a) ? <Tag tone="bad">Expired</Tag> : <Tag tone="ok">Active</Tag>) },
          { key: 'last_used_at', label: 'Last used', render: (a) => fmtDay(a.last_used_at) },
          { key: 'expires_at', label: 'Expires', render: (a) => (a.expires_at ? <span title={a.sponsor_id ? 'Works only while its sponsor keeps signing in' : undefined}>{fmtDay(a.expires_at)} <span className="text-studio-muted">· {expiryWords(a.expires_at)}</span></span> : 'Never') },
        ]} />
    </Page>
  )
}
