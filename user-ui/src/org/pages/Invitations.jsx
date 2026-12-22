// Invitations — person invitations (RFC-0031, admins): links that seat
// whoever signs in with them (optionally only one verified email). Create
// one (a dialog; the link is shown once), see which are still usable,
// revoke one (a confirmation). A click on a row opens the invitation under
// it (its facts and Revoke); a second click closes it; a link
// /o/<org>/invitations/<id> opens one.
import { useState } from 'react'
import { TerminalButton, TerminalDialogConfirmation, ListRow, ListRows } from '@quantumwake/terminal-ux-components'
import { MailPlus } from 'lucide-react'
import { api } from '../../api'
import { useResource, invalidate } from '../../lib/cache'
import { Page, Tag, Empty, Prop, fmtDay, errText } from '../../ui/bits'
import { useOpenRows, useReveal, rowId } from '../../lib/openRows'
import { nameFor } from '../../lib/people'

// stateOf: an invitation's state, as one word and a tone.
export function stateOf(inv, now = new Date()) {
  if (inv.revoked_at) return ['Revoked', 'dim']
  if (inv.uses_left === 0) return ['Used', 'dim']
  if (new Date(inv.expires_at) < now) return ['Expired', 'warn']
  return ['Active', 'ok']
}

export default function Invitations({ ctx }) {
  const { g, people, openDialog, log, routeId } = ctx
  const res = useResource('person-invitations', api.personInvitations)
  const [revoke, setRevoke] = useState(null)
  const list = res.data?.invitations || []
  const { open, toggle } = useOpenRows(list.some((i) => i.id === routeId) ? routeId : '')
  useReveal('invitation', routeId, list.some((i) => i.id === routeId))

  const doRevoke = async (inv) => {
    setRevoke(null)
    try { await api.revokePersonInvitation(inv.id); log(`invitation${inv.email ? ' for ' + inv.email : ''} revoked`); invalidate('person-invitations') } catch (e) { log('revoke failed: ' + errText(e)) }
  }

  return (
    <Page title="Invitations"
      description="A link adds whoever opens it and signs in as a member — or only the person with the email it names. The link is shown once, when it is made; here you see what is still usable and revoke what is not wanted."
      actions={<TerminalButton icon={<MailPlus className="h-4 w-4" />} onClick={() => openDialog('invite')}>Invite a person</TerminalButton>}>
      {res.error ? <Empty title="Invitations are for admins">{res.error.status === 403 ? 'Only an admin (with the manage capability) sees invitations.' : errText(res.error)}</Empty> : !res.loading && list.length === 0 ? (
        <Empty title="No invitations yet" action={<TerminalButton size="small" icon={<MailPlus className="h-4 w-4" />} onClick={() => openDialog('invite')}>Invite a person</TerminalButton>}>
          An invitation is a link: whoever opens it and signs in gets a seat here — or only the email it names.
        </Empty>
      ) : (
        <ListRows label="Invitations">
          {list.map((i) => {
            const [word, tone] = stateOf(i)
            return (
              <ListRow key={i.id} id={rowId('invitation', i.id)} leading={<MailPlus className="h-4 w-4" />}
                title={i.email ? <span className="font-mono text-[13px]">{i.email}</span> : 'Anyone with the link'}
                subtitle={`Joins as ${i.is_admin ? 'admin' : 'member'} · ${i.uses_left} of ${i.uses_total} uses left · expires ${fmtDay(i.expires_at)}`}
                meta={<Tag tone={tone}>{word}</Tag>}
                expanded={open.has(i.id)} onClick={() => toggle(i.id)}
                details={(
                  <div className="flex flex-col gap-3">
                    <div className="bg-studio-card">
                      <Prop k="For" v={i.email || 'Anyone with the link'} />
                      <Prop k="Joins as" v={i.is_admin ? <Tag tone="info">Admin</Tag> : <Tag>Member</Tag>} />
                      <Prop k="Uses left" v={`${i.uses_left} of ${i.uses_total}`} />
                      <Prop k="Expires" v={fmtDay(i.expires_at)} />
                      <Prop k="Made by" v={i.created_by ? nameFor(people || g?.members, i.created_by) : '—'} />
                    </div>
                    {word === 'Active' && <div><TerminalButton size="small" variant="ghost" onClick={() => setRevoke(i)}>Revoke</TerminalButton></div>}
                  </div>
                )} />
            )
          })}
        </ListRows>
      )}
      <TerminalDialogConfirmation isOpen={!!revoke} onClose={() => setRevoke(null)} title="Revoke invitation" acceptLabel="Revoke" acceptVariant="danger"
        content={`Revoke the invitation${revoke?.email ? ' for ' + revoke.email : ''}? The link stops working at once; anyone it already added stays.`}
        onCancel={() => setRevoke(null)} onAccept={() => doRevoke(revoke)} />
    </Page>
  )
}
