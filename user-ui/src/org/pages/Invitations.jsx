// Invitations — person invitations (RFC-0031, admins): links that seat
// whoever signs in with them (optionally only one verified email). Create
// one (a dialog; the link is shown once), see which are still usable,
// revoke one (a confirmation).
import { useState } from 'react'
import { TerminalTable, TerminalButton, TerminalDialogConfirmation } from '@quantumwake/terminal-ux-components'
import { MailPlus } from 'lucide-react'
import { api } from '../../api'
import { useResource, invalidate } from '../../lib/cache'
import { Page, Tag, Empty, fmtDay, errText } from '../../ui/bits'
import { nameFor } from '../../lib/people'

// stateOf: an invitation's state, as one word and a tone.
export function stateOf(inv, now = new Date()) {
  if (inv.revoked_at) return ['Revoked', 'dim']
  if (inv.uses_left === 0) return ['Used', 'dim']
  if (new Date(inv.expires_at) < now) return ['Expired', 'warn']
  return ['Active', 'ok']
}

export default function Invitations({ ctx }) {
  const { g, people, openDialog, log } = ctx
  const res = useResource('person-invitations', api.personInvitations)
  const [revoke, setRevoke] = useState(null)
  const list = res.data?.invitations || []

  const doRevoke = async (inv) => {
    setRevoke(null)
    try { await api.revokePersonInvitation(inv.id); log(`invitation${inv.email ? ' for ' + inv.email : ''} revoked`); invalidate('person-invitations') } catch (e) { log('revoke failed: ' + errText(e)) }
  }

  return (
    <Page title="Invitations"
      description="A link seats whoever opens it and signs in — or only the email it names. The link is shown once, when it is made; here you see what is still usable and revoke what is not wanted."
      actions={<TerminalButton icon={<MailPlus className="h-4 w-4" />} onClick={() => openDialog('invite')}>Invite a person</TerminalButton>}>
      {res.error ? <Empty title="Invitations are for admins">{res.error.status === 403 ? 'Only an admin (with the manage capability) sees invitations.' : errText(res.error)}</Empty> : !res.loading && list.length === 0 ? (
        <Empty title="No invitations yet" action={<TerminalButton size="small" icon={<MailPlus className="h-4 w-4" />} onClick={() => openDialog('invite')}>Invite a person</TerminalButton>}>
          An invitation is a link: whoever opens it and signs in gets a seat here — or only the email it names.
        </Empty>
      ) : (
        <TerminalTable look="studio" rows={list} rowKey={(i) => i.id} stickyHeader empty="Loading…"
          columns={[
            { key: 'email', label: 'For', render: (i) => (i.email ? <span className="font-mono text-[13px]">{i.email}</span> : <span className="text-studio-faint">Anyone with the link</span>) },
            { key: 'role', label: 'Joins as', render: (i) => (i.is_admin ? <Tag tone="info">Admin</Tag> : <Tag>Member</Tag>) },
            { key: 'uses', label: 'Uses left', align: 'right', mono: true, render: (i) => `${i.uses_left} of ${i.uses_total}` },
            { key: 'state', label: 'State', render: (i) => { const [w, tone] = stateOf(i); return <Tag tone={tone}>{w}</Tag> } },
            { key: 'expires_at', label: 'Expires', render: (i) => fmtDay(i.expires_at) },
            { key: 'created_by', label: 'Made by', render: (i) => (i.created_by ? nameFor(people || g?.members, i.created_by) : '—') },
            { key: 'act', label: '', align: 'right', render: (i) => (stateOf(i)[0] === 'Active' ? <TerminalButton size="small" variant="ghost" onClick={() => setRevoke(i)}>Revoke</TerminalButton> : null) },
          ]} />
      )}
      <TerminalDialogConfirmation isOpen={!!revoke} onClose={() => setRevoke(null)} title="Revoke invitation"
        content={`Revoke the invitation${revoke?.email ? ' for ' + revoke.email : ''}? The link stops working at once; anyone it already seated stays.`}
        onCancel={() => setRevoke(null)} onAccept={() => doRevoke(revoke)} />
    </Page>
  )
}
