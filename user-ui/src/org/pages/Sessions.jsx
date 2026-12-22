// Sessions — the tokens that did not expire yet: an admin sees every
// seat's, a member their own. A token lives 15 minutes and each sign-in with a
// key adds one, so the page counts the members that signed in, not the tokens
// (lib/accessWords.js, signedInCount). Paged by the server; a click on a row opens the
// session under it (which credential minted it, when it ends), a second click
// closes it. A link /o/<org>/sessions/<jti> opens one that the first pages hold;
// "Signed in …" on a member limits the list to that member (focus.sessions).
import { useEffect, useMemo, useState } from 'react'
import { TerminalPagedList, TerminalSelect, ListRow, usePagedList } from '@quantumwake/terminal-ux-components'
import { Radio } from 'lucide-react'
import { session } from '../../api'
import { sessionPage, SessionDetails } from '../inspect/inspect'
import { useOpenRows, useReveal, rowId } from '../../lib/openRows'
import { Page, fmtDate, short } from '../../ui/bits'
import { personName, memberOption } from '../../lib/people'
import { signedInCount } from '../../lib/accessWords'

export default function Sessions({ ctx }) {
  const { g, gi, select, routeId, focus } = ctx
  const isAdmin = session.isAdmin()
  const [member, setMember] = useState(focus?.sessions || '')
  useEffect(() => { if (focus?.sessions) setMember(focus.sessions) }, [focus?.sessions])
  const { open, toggle } = useOpenRows(routeId)
  const page = usePagedList(useMemo(() => sessionPage(member), [member]), member)
  useReveal('session', routeId, page.rows.some((x) => x.jti === routeId))
  const byId = useMemo(() => Object.fromEntries(g.members.map((m) => [m.id, m])), [g.members])
  const credOf = (x) => g.authenticators.find((a) => a.id === x.authenticator_id)
  const active = signedInCount(g.session_counts)

  return (
    <Page fill title="Sessions"
      description={`${active.toLocaleString()} ${active === 1 ? 'member' : 'members'} signed in during the last 15 minutes. Each row is one sign-in: it gives a token that ends by itself after 15 minutes at most, so one busy agent can have many rows.`}
      toolbar={isAdmin && <span className="w-56"><TerminalSelect size="small" value={member} onChange={setMember} options={[{ value: '', label: 'Every member' }, ...g.members.map((m) => ({ value: m.id, label: memberOption(m).label }))]} /></span>}>
      <div className="-mx-3 -mt-3 flex min-h-[24rem] flex-1 flex-col">
        <TerminalPagedList look="studio" page={page} rowKey={(x) => x.jti} empty="No sign-in during the last 15 minutes" moreLabel="Show more"
          renderRow={(x) => {
            const c = credOf(x)
            return (
              <ListRow id={rowId('session', x.jti)} leading={<Radio className="h-4 w-4" />}
                title={byId[x.membership_id] ? personName(byId[x.membership_id]) : x.username || '—'}
                subtitle={<>{x.kind.replace('_', ' ')}{c?.label ? ` · ${c.label}` : ''} · <span className="font-mono">{short(x.jti)}</span></>}
                meta={`until ${fmtDate(x.expires_at)}`}
                expanded={open.has(x.jti)} onClick={() => toggle(x.jti)}
                details={<SessionDetails s={x} graph={gi} onSelect={select} />} />
            )
          }} />
      </div>
    </Page>
  )
}
