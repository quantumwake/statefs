// Credentials — how members prove themselves: passwords, API keys and
// registered public keys, with what each may do. Issue a key or register
// a public key (a dialog; a new key's secret is shown once). A click on a row
// opens the credential under it (its facts, the sessions it minted, revoke);
// a second click closes it. A link /o/<org>/credentials/<id> opens one.
import { useMemo, useState } from 'react'
import { TerminalButton, TerminalSelect, ListRow, ListRows } from '@quantumwake/terminal-ux-components'
import { KeyRound } from 'lucide-react'
import { session } from '../../api'
import { Page, Tag, Hint, fmtDay } from '../../ui/bits'
import { useOpenRows, useReveal, rowId } from '../../lib/openRows'
import { CredentialDetails } from '../inspect/inspect'
import { expiryWords } from '../../lib/credentials'
import { personName, memberOption } from '../../lib/people'

const KINDS = [{ value: '', label: 'Every kind' }, { value: 'api_key', label: 'API keys' }, { value: 'public_key', label: 'Public keys' }, { value: 'password', label: 'Passwords' }]
const KIND_WORD = { api_key: 'API key', public_key: 'Public key', password: 'Password' }

const expired = (a) => a.expires_at && new Date(a.expires_at) < new Date()

export default function Credentials({ ctx }) {
  const { g, gi, select, credential, loaded, routeId, refresh, log } = ctx
  const isAdmin = session.isAdmin()
  const [kind, setKind] = useState('')
  const [owner, setOwner] = useState('')
  const byIdentity = useMemo(() => Object.fromEntries(g.members.map((m) => [m.identity_id, m])), [g.members])
  const rows = useMemo(() => g.authenticators.filter((a) => (!kind || a.kind === kind) && (!owner || byIdentity[a.identity_id]?.id === owner)), [g.authenticators, kind, owner, byIdentity])
  const linked = routeId && g.authenticators.find((a) => a.id === routeId)
  const { open, toggle } = useOpenRows(linked ? linked.id : '')
  useReveal('credential', linked ? linked.id : '', !!linked)
  const me = g.members.find((m) => m.username === session.username())
  const memberOptions = [{ value: '', label: 'Every member' }, ...g.members.map((m) => ({ value: m.id, label: memberOption(m).label }))]
  const other = owner && owner !== me?.id ? g.members.find((m) => m.id === owner) : null

  return (
    <Page title="Credentials"
      description={`Keys carry capabilities that only ever narrow what the member can do. A new API key is shown once; the SDK trades it for short-lived tokens.${isAdmin ? '' : ' These are your own; an admin sees every member\'s.'}`}
      actions={(
        <>
          {me && <TerminalButton icon={<KeyRound className="h-4 w-4" />} onClick={() => credential(me.id)}>Add a sign-in key for me</TerminalButton>}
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
      {rows.length === 0 ? <Hint>{loaded ? 'No credentials match' : 'Loading…'}</Hint> : (
        <ListRows label="Credentials">
          {rows.map((a) => (
            <ListRow key={a.id} id={rowId('credential', a.id)} leading={<KeyRound className="h-4 w-4" />}
              title={<>{byIdentity[a.identity_id] ? personName(byIdentity[a.identity_id]) : a.username || '—'}<span className="font-normal text-studio-faint"> · {KIND_WORD[a.kind] || a.kind}{a.label ? ` · ${a.label}` : ''}</span></>}
              subtitle={<>{a.kind === 'password' ? 'full' : (a.caps || []).join(' · ') || '—'} · {a.expires_at ? `expires ${fmtDay(a.expires_at)} · ${expiryWords(a.expires_at)}` : 'never expires'} · last used {fmtDay(a.last_used_at)}</>}
              meta={expired(a) ? <Tag tone="bad">Expired</Tag> : <Tag tone="ok">Active</Tag>}
              expanded={open.has(a.id)} onClick={() => toggle(a.id)}
              details={<CredentialDetails cred={a} graph={gi} onSelect={select} onRefresh={refresh} log={log} />} />
          ))}
        </ListRows>
      )}
    </Page>
  )
}
