// Enrollment — PKI for machines (admins): an ENROLLMENT URL lets a host
// generate its own key pair and register the public half for a service or
// agent member (single use, 15 minutes, optionally passphrase-protected);
// AGENT INVITATIONS are the policy-bound kind (in_ tokens) that create the
// identity on redemption — listed here with their use, revocable.
import { useState } from 'react'
import { PanelGrid, ContentPanel, TerminalSelect, TerminalButton, TerminalInput, TerminalDialogConfirmation, ListRow, ListRows } from '@quantumwake/terminal-ux-components'
import { api } from '../../api'
import { useResource, invalidate } from '../../lib/cache'
import { EnrollmentInline } from '../inspect/inspect'
import { fragmentToken as tokenOf } from '../../lib/invite'
import { Page, Field, Tag, Empty, Prop, fmtDay, muted, errText } from '../../ui/bits'
import { useOpenRows, useReveal, rowId } from '../../lib/openRows'
import { personName } from '../../lib/people'

function MintPanel({ ctx }) {
  const { g, enrollment } = ctx
  const machines = g.members.filter((m) => m.kind !== 'person')
  const picked = machines.find((m) => m.id === enrollment.enroll?.memberId)
  const choose = (id) => { const m = machines.find((x) => x.id === id); if (m) enrollment.begin(m); else enrollment.dismiss() }
  return (
    <ContentPanel span={6} padding={0} title="Mint an enrollment URL" subtitle="Single use, 15 minutes, optionally passphrase-protected.">
      <div className="grid gap-3 px-4 py-3">
        <p className={`m-0 ${muted}`}>For a service or agent member. On the host: <code>statefs keygen --username &lt;member&gt;</code>, then <code>statefs enroll &lt;URL&gt;</code>. The private key never leaves that machine.</p>
        {machines.length === 0 ? <Empty title="No service or agent members yet">Seat one on the Members page.</Empty> : (
          <Field title="Member">
            <TerminalSelect size="small" value={picked?.id || ''} onChange={choose}
              options={[{ value: '', label: 'Choose a service or agent…' }, ...machines.map((m) => ({ value: m.id, label: `${personName(m)}${personName(m) !== m.username ? ` — ${m.username}` : ''} · ${m.kind}` }))]} />
          </Field>
        )}
      </div>
      {picked && <EnrollmentInline enrollment={enrollment} member={picked} />}
    </ContentPanel>
  )
}

function RevokePanel({ log }) {
  const [text, setText] = useState('')
  const [confirm, setConfirm] = useState(false)
  const revoke = async () => {
    setConfirm(false)
    try { await api.revokeEnrollToken(tokenOf(text)); log('enrollment URL revoked (if it was still unused)'); setText('') } catch (e) { log('revoke failed: ' + errText(e)) }
  }
  return (
    <ContentPanel span={6} padding={0} title="Revoke an unused enrollment URL" subtitle="A used or expired one is already dead.">
      <div className="grid gap-3 px-4 py-3">
        <p className={`m-0 ${muted}`}>Paste a URL you minted and no longer want redeemed.</p>
        <Field title="Enrollment URL or token"><TerminalInput size="small" placeholder="https://…/enroll#en_…" value={text} onChange={(e) => setText(e.target.value)} /></Field>
        <div><TerminalButton size="small" variant="ghost" disabled={!tokenOf(text)} onClick={() => setConfirm(true)}>Revoke</TerminalButton></div>
      </div>
      <TerminalDialogConfirmation isOpen={confirm} onClose={() => setConfirm(false)} title="Revoke enrollment URL" acceptLabel="Revoke" acceptVariant="danger"
        content="Revoke this enrollment URL? A host that has not enrolled yet can no longer use it." onCancel={() => setConfirm(false)} onAccept={revoke} />
    </ContentPanel>
  )
}

function AgentInvitations({ log, routeId }) {
  const res = useResource('agent-invitations', api.agentInvitations)
  const [revoke, setRevoke] = useState(null)
  const list = res.data?.invitations || []
  const doRevoke = async (inv) => {
    setRevoke(null)
    try { await api.revokeAgentInvitation(inv.id); log(`agent invitation ${inv.name_prefix || inv.id} revoked`); invalidate('agent-invitations') } catch (e) { log('revoke failed: ' + errText(e)) }
  }
  const { open, toggle } = useOpenRows(list.some((i) => i.id === routeId) ? routeId : '')
  useReveal('agent-invitation', routeId, list.some((i) => i.id === routeId))
  const live = (i) => !i.revoked_at && new Date(i.expires_at) > new Date() && i.uses_left !== 0
  return (
    <ContentPanel span={12} padding={0} title={`Agent invitations · ${list.length}`}
      subtitle="Policy-bound enrollment: each redemption creates a service or agent member under the policy (kind, capability ceiling, name prefix). Minted with the SDK or CLI; listed and revoked here.">
      {res.error ? <Empty title="Agent invitations could not be read">{errText(res.error)}</Empty> : (
        <div className="px-3 pb-3">
          {list.length === 0 ? <Empty plain title={res.loading ? 'Loading…' : 'No agent invitations'} /> : (
            <ListRows label="Agent invitations">
              {list.map((i) => {
                const state = i.revoked_at ? <Tag>Revoked</Tag> : live(i) ? <Tag tone="ok">Active</Tag> : <Tag tone="warn">Expired</Tag>
                return (
                  <ListRow key={i.id} id={rowId('agent-invitation', i.id)} title={i.name_prefix || i.id} titleMono
                    subtitle={`${i.kind} · ${(i.caps || []).join(' · ') || 'no capabilities'} · ${i.uses_left < 0 ? 'unlimited' : `${i.uses_left} of ${i.uses_total}`} uses left`}
                    meta={state} expanded={open.has(i.id)} onClick={() => toggle(i.id)}
                    details={(
                      <div className="flex flex-col gap-3">
                        <div className="bg-studio-card">
                          <Prop k="Prefix" v={i.name_prefix || '—'} mono />
                          <Prop k="Kind" v={i.kind} />
                          <Prop k="Ceiling" v={(i.caps || []).join(' · ') || '—'} />
                          <Prop k="Uses left" v={i.uses_left < 0 ? 'unlimited' : `${i.uses_left} of ${i.uses_total}`} />
                          <Prop k="Members made" v={`${i.created_identities || 0} (${i.live_identities || 0} active)`} />
                          <Prop k="Expires" v={fmtDay(i.expires_at)} />
                        </div>
                        {live(i) && <div><TerminalButton size="small" variant="ghost" onClick={() => setRevoke(i)}>Revoke</TerminalButton></div>}
                      </div>
                    )} />
                )
              })}
            </ListRows>
          )}
        </div>
      )}
      <TerminalDialogConfirmation isOpen={!!revoke} onClose={() => setRevoke(null)} title="Revoke agent invitation" acceptLabel="Revoke" acceptVariant="danger"
        content="Revoke this agent invitation? It can no longer be redeemed; members it already made stay." onCancel={() => setRevoke(null)} onAccept={() => doRevoke(revoke)} />
    </ContentPanel>
  )
}

export default function Enrollment({ ctx }) {
  return (
    <Page title="Enrollment" description="Keys for machines: an enrollment URL lets a host make its own key pair and register the public half for a service or agent member. The private key never leaves that host.">
      <PanelGrid padding={0}>
        <MintPanel ctx={ctx} />
        <RevokePanel log={ctx.log} />
        <AgentInvitations log={ctx.log} routeId={ctx.routeId} />
      </PanelGrid>
    </Page>
  )
}
