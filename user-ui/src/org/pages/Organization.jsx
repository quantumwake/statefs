// Organization: what this organization is set to, and who sets each value. Most
// of it is the operator's and is only shown here; the one action is Leave.
//
// Each setting is a row that opens in place: closed it shows the value, open it
// says more. /o/<org>/organization/<row> opens one.
//
// What needs a new route is not here yet: a rename by an administrator, when and
// by whom the organization was made, a change of the days, and Delete.
import { useState } from 'react'
import { ListRow, ListRows, TerminalButton, TerminalDialog, TerminalInput } from '@quantumwake/terminal-ux-components'
import { Building2, DoorOpen, LogOut, Trash2, UserRound } from 'lucide-react'
import { api, session } from '../../api'
import { useResource } from '../../lib/cache'
import { personName } from '../../lib/people'
import { sponsorOf } from '../../lib/sponsors'
import { navigate } from '../../lib/router'
import { useOpenRows, useReveal, rowId } from '../../lib/openRows'
import { trashOf, deletedPath } from '../../lib/trash'
import { seated } from '../../lib/seated'
import { hasLeft, leaveError } from '../../account/view'
import { Page, Prop, Link, Field, DialogActions, ErrorLine, muted } from '../../ui/bits'

const plural = (n, one) => `${n.toLocaleString()} ${one}${n === 1 ? '' : 's'}`
const Card = ({ children }) => <div className="bg-studio-card">{children}</div>
const Said = ({ children }) => <p className={`m-0 px-4 py-2 ${muted}`}>{children}</p>

const SIGNUP = {
  open: ['Open', 'Anyone who signs in can make an account. A seat here still needs an invitation, or an administrator.'],
  invite: ['By invitation', 'A new person needs an invitation to make an account.'],
  closed: ['Closed', 'New people cannot make an account. Only a person who has one can use an invitation.'],
}

function Joining({ account, mapped, isAdmin, go }) {
  const [word, more] = SIGNUP[account?.signup] || []
  return (
    <Card>
      {word && <Prop k="New accounts" v={word} />}
      {word && <Prop k="Set by" v="the operator" />}
      {more && <Said>{more} This is for people who sign in where you signed in.</Said>}
      <Said>A person joins with an invitation link, or an administrator adds them. An organization that an application made takes no invitation links. An administrator adds an agent or a service, or enrolls one.</Said>
      {mapped && <Said>Your identity provider also adds people here when they sign in. The operator sets that.</Said>}
      {isAdmin && <div className="flex gap-4 px-4 py-2 text-[13px]"><Link onClick={() => go('invitations')}>Invitations</Link><Link onClick={() => go('enrollment')}>Enrollment</Link></div>}
    </Card>
  )
}

function Kept({ res }) {
  const { on, days } = trashOf(res)
  if (on === undefined) return res.error ? <ErrorLine error={res.error} /> : <Said>Loading…</Said>
  if (!on) return <Card><Said>This installation removes a namespace at once when it is deleted. It cannot be restored.</Said></Card>
  return (
    <Card>
      <Prop k="Kept for" v={plural(days, 'day')} />
      <Prop k="Set by" v="the operator" />
      <Said>A deleted namespace can be restored until then. A change of the days is only for namespaces that are deleted after it.</Said>
      <div className="px-4 pb-3 text-[13px]"><Link onClick={() => navigate(deletedPath())}>Show the deleted namespaces</Link></div>
    </Card>
  )
}
const keptWords = (res) => {
  const { on, days } = trashOf(res)
  if (on) return `Kept for ${plural(days, 'day')}`
  return on === false ? 'Not kept' : ''
}

// cannotLeave: why this person has no Leave here, or ''. The last administrator
// is not one of the reasons: the directory counts them, and refuses.
function cannotLeave({ account, error, slug }) {
  if (!session.hasAccount()) return 'You signed in with a password or a key. To leave, sign in through your identity provider, or ask an administrator to remove your seat.'
  if (error) return 'Home could not read your account. Load the page again, or sign in again, to leave.'
  if (!account) return 'Loading…'
  // First: in a mapped organization the person acts on the mapped seat, also when
  // the account has a seat of its own there. Leave would end that other one.
  if ((account.mapped_tenants || []).includes(slug)) return 'Your identity provider gives you this seat, so it cannot be left here. Ask the operator.'
  if ((account.tenants || []).some((t) => t.slug === slug)) return ''
  return 'This organization is managed by an application or by the operator. Ask them to remove your seat.'
}

// sponsorWords: the seats that end too, by name when home knows them. An empty
// list can also be one that was not read, so it is never told as "none".
const sponsorWords = (sponsored) => (sponsored.length
  ? `${plural(sponsored.length, 'seat')} that you sponsor ${sponsored.length === 1 ? 'ends' : 'end'} too: ${sponsored.map((m) => m.username).join(', ')}.`
  : 'The agents and services that you sponsor here end too.')

function LeaveDialog({ open, slug, name, sponsored, mine, onClose, onLeft }) {
  const [typed, setTyped] = useState('')
  const [err, setErr] = useState('')
  const [busy, setBusy] = useState(false)
  const ready = typed.trim() === slug && !busy
  const close = () => { setTyped(''); setErr(''); onClose() }
  const leave = async () => {
    if (!ready) return
    const who = session.username()
    setErr(''); setBusy(true)
    try { await api.account.leave(slug) } catch (e) {
      if (!hasLeft(e)) { setErr(leaveError(e, slug)); return setBusy(false) }
    }
    if (session.username() === who) onLeft(slug) // not for the next person at this tab
  }
  return (
    <TerminalDialog isOpen={open} onClose={close} title={`Leave ${name}`} width="min(92vw, 30rem)">
      <div className="grid gap-3 p-1">
        <ul className={`m-0 grid list-disc gap-1 pl-5 ${muted}`}>
          <li>Your seat ends now. An administrator can invite you again.</li>
          <li>{sponsorWords(sponsored)}</li>
          <li>The invitations that you made stop.</li>
          <li>Your namespaces stay in the organization.</li>
          {mine && <li>You made this organization. It still counts in the number of organizations that you can make.</li>}
        </ul>
        <Field title={`Type ${slug} to confirm`}><TerminalInput autoFocus placeholder={slug} value={typed} onChange={(e) => { setTyped(e.target.value); setErr('') }} onKeyDown={(e) => e.key === 'Enter' && leave()} /></Field>
        {err && <div className="text-[13px] text-studio-danger" role="alert">{err}</div>}
        <DialogActions onCancel={close} onOk={leave} ok={busy ? 'Leaving…' : 'Leave'} disabled={!ready} />
      </div>
    </TerminalDialog>
  )
}

export default function Organization({ ctx, onLeft }) {
  const { g, gi, go, routeId } = ctx
  const slug = session.tenant()
  const isAdmin = session.isAdmin()
  const people = seated(gi.people || gi.members)
  const admins = people.filter((m) => m.is_admin)
  const trash = useResource('trash', api.trashedNamespaces)
  const { data: account, error } = useResource(session.hasAccount() ? 'account' : null, api.account.get)
  const [leaving, setLeaving] = useState(false)
  const rows = useOpenRows(routeId)
  useReveal('organization', routeId)
  const seat = (account?.tenants || []).find((t) => t.slug === slug)
  // The tenant record of a seat has no name: only an account sign-in knows it.
  const known = g.tenant?.display_name || seat?.display_name || ''
  const why = cannotLeave({ account, error, slug })
  const mapped = (account?.mapped_tenants || []).includes(slug)

  const row = (id, title, Icon, subtitle, details) => (
    <ListRow id={rowId('organization', id)} leading={<Icon className="h-4 w-4" />} title={title} subtitle={subtitle}
      expanded={rows.isOpen(id)} onClick={() => rows.toggle(id)} details={details} />
  )
  return (
    <Page title="Organization" description="What this organization is set to, and who sets it. The operator is who runs this installation.">
      <ListRows label="Settings of the organization">
        {row('name', 'Name', Building2, known && known !== slug ? `${known} · ${slug}` : slug, (
          <Card>
            {known && <Prop k="Name" v={known} />}
            <Prop k="Short name" v={slug} mono />
            <Said>The operator sets the name. If an application made the organization, the application sets it. The short name is in every link and in every sign-in. It never changes.</Said>
          </Card>
        ))}
        {row('role', 'Your role', UserRound, isAdmin ? 'Administrator' : 'Member', (
          <Card>
            <Prop k="Your role" v={isAdmin ? 'Administrator' : 'Member'} />
            <Prop k="Set by" v="an administrator, or the operator" />
            {admins.length > 0 && <Prop k="Administrators" v={admins.map((m) => personName(m)).join(', ')} />}
          </Card>
        ))}
        {row('joining', 'How people join', DoorOpen, 'Invitations, and seats that an administrator makes', <Joining account={account} mapped={mapped} isAdmin={isAdmin} go={go} />)}
        {row('deleted', 'Deleted namespaces', Trash2, keptWords(trash), <Kept res={trash} />)}
        {row('leave', 'Leave this organization', LogOut, 'Your seat ends, and the agents and services that you sponsor end too', (
          <Card>
            {why ? <Said>{why}</Said> : (
              <>
                <Said>Home asks you to confirm first. The last administrator cannot leave.</Said>
                <div className="px-4 pb-3"><TerminalButton size="small" variant="secondary" onClick={() => setLeaving(true)}>Leave…</TerminalButton></div>
              </>
            )}
          </Card>
        ))}
      </ListRows>
      <LeaveDialog open={leaving} slug={slug} name={known || slug} mine={!!seat?.created_by_me} sponsored={people.filter((m) => sponsorOf(m) === session.username())} onClose={() => setLeaving(false)} onLeft={onLeft} />
    </Page>
  )
}
