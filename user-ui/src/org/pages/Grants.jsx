// Grants — who may read or write which namespace beyond its owner. An
// admin sees every grant; an owner sees the grants on what they own.
// Grant access (a dialog: member, namespace, access, and for an
// administrator the more types of posts of RFC-0035), change or revoke one.
// Each row is the grant that the seat has in the end, and where it comes
// from: its own grant, or its teams (RFC-0039). A team grant is changed on the
// Teams page; a change here makes a grant of the seat's own, which replaces it.
// A click on a row opens the grant under it (who, which namespace, the access,
// where it comes from, the types, Change and Revoke); a second click closes
// it; a link /o/<org>/grants/<member id>:<namespace> opens one.
import { TerminalButton, ListRow, ListRows } from '@quantumwake/terminal-ux-components'
import { Share2 } from 'lucide-react'
import { api, session } from '../../api'
import { useState, useEffect } from 'react'
import { useResource } from '../../lib/cache'
import { useNamespaceMetas } from '../inspect/inspect'
import { GrantKinds } from '../inspect/allowedKinds'
import { rulesOf, effectiveGrants, isDirect } from '../../lib/allowedKinds'
import { sourceWords } from '../../lib/teamGrants'
import { useGrantRemoval, RowActions, RemovalNotice, teamsOf, ownsNamespace, keptFor } from './grantRemoval'
import { Page, Tag, Empty, Link, Prop, Hint, nsLabel, errText } from '../../ui/bits'
import { useOpenRows, useReveal, rowId } from '../../lib/openRows'
import { nameFor, personName } from '../../lib/people'

// Source: where the grant comes from. A team is a link to the team.
function Source({ x, onTeam }) {
  if (isDirect(x) || !x.teams?.length) return <span className="text-studio-muted">{sourceWords(x)}</span>
  return (
    <span className="flex flex-wrap gap-x-1.5">
      {x.teams.map((name, i) => <span key={name}><Link onClick={() => onTeam(name)}>{name}</Link>{i < x.teams.length - 1 && ','}</span>)}
    </span>
  )
}

const ACCESS_WORD = { write: 'Write', read: 'Read' }

// AccessTag: a direct none is "No access", in the danger tone: it takes the
// seat out of what its teams give.
const AccessTag = ({ x }) => <Tag tone={x.access === 'write' ? 'warn' : x.access === 'none' ? 'bad' : 'dim'}>{ACCESS_WORD[x.access] || 'No access'}</Tag>

export default function Grants({ ctx }) {
  const manage = session.canSetKinds()
  const { g, people, select, openTeam, grant, changeGrant, log, grantsTick, routeId, teams } = ctx
  const who = (username) => nameFor(people || g.members, username)
  const res = useResource('grants:' + grantsTick, () => api.grants())
  const list = effectiveGrants(res.data?.grants)
  const metas = useNamespaceMetas([...new Set(list.map((x) => x.namespace))])
  const keyOf = (x) => x.membership_id + ':' + x.namespace
  const { open, toggle, add } = useOpenRows(list.some((x) => keyOf(x) === routeId) ? routeId : '')
  useReveal('grant', routeId, list.some((x) => keyOf(x) === routeId))

  const removal = useGrantRemoval({ who, nsName: (id) => nsLabel(metas[id] || { namespace: id }), teams, kept: keptFor(g.members, (id) => metas[id]), log, onDone: (k) => setFocusKey(k) })
  // After a change the row stays in view: it opens and scrolls into place once the new list is drawn.
  const [focusKey, setFocusKey] = useState('')
  useEffect(() => {
    if (!focusKey || res.loading || !list.some((x) => keyOf(x) === focusKey)) return
    add(focusKey)
    document.getElementById(rowId('grant', focusKey))?.scrollIntoView?.({ block: 'center' })
    setFocusKey('')
  }, [focusKey, res.loading, res.data]) // eslint-disable-line react-hooks/exhaustive-deps

  return (
    <Page title="Grants"
      description="A namespace belongs to whoever created it; admins need no grant. Everyone else reads or writes it through a grant."
      actions={<TerminalButton icon={<Share2 className="h-4 w-4" />} onClick={() => grant('', '', '')}>Grant access</TerminalButton>}>
      <RemovalNotice removal={removal} sticky />
      {res.error ? <Empty title="Grants could not be read">{errText(res.error)}</Empty> : !res.loading && list.length === 0 ? (
        <Empty title="Nothing shared yet" action={<TerminalButton size="small" icon={<Share2 className="h-4 w-4" />} onClick={() => grant('', '', '')}>Grant access</TerminalButton>}>
          Give a member read or write access to a namespace they do not own.
        </Empty>
      ) : (
        <ListRows label="Grants">
          {list.map((x) => {
            const meta = metas[x.namespace] || { namespace: x.namespace }
            const owner = g.members.find((m) => m.id === metas[x.namespace]?.owner_membership_id)
            const rules = metas[x.namespace] && rulesOf(metas[x.namespace])
            return (
              <ListRow key={keyOf(x)} id={rowId('grant', keyOf(x))} leading={<Share2 className="h-4 w-4" />}
                title={<>{who(x.username)}<span className="font-normal text-studio-faint"> · {nsLabel(meta)}</span></>}
                subtitle={`${sourceWords(x)}${x.kinds?.length ? ` · ${x.kinds.length} more ${x.kinds.length === 1 ? 'type' : 'types'} of posts` : ''}`}
                meta={<AccessTag x={x} />}
                expanded={open.has(keyOf(x))} onClick={() => toggle(keyOf(x))}
                details={(
                  <div className="flex flex-col gap-3">
                    <div className="bg-studio-card">
                      <Prop k="Member" v={<Link onClick={() => select({ type: 'member', id: x.membership_id })}>{who(x.username)}</Link>} />
                      <Prop k="Namespace" v={<Link onClick={() => select({ type: 'namespace', id: x.namespace })}>{nsLabel(meta)}</Link>} />
                      <Prop k="Access" v={<AccessTag x={x} />} />
                      <Prop k="From" v={<Source x={x} onTeam={openTeam} />} />
                      <Prop k="Owner" v={owner ? personName(owner) : '—'} />
                      {x.kinds?.length > 0 && <div className="px-4 py-2"><span className="text-[13px] text-studio-faint">More types of posts</span><GrantKinds kinds={x.kinds} rules={rules} /></div>}
                    </div>
                    <RowActions x={x} manage={manage} owner={ownsNamespace(metas[x.namespace])} ns={nsLabel(meta)} who={who(x.username)} teams={teamsOf(x)} self={x.username === session.username()}
                      canLeave={(t) => (teams || []).some((tm) => tm.name === t)}
                      onChange={() => changeGrant(x.username, x.namespace, nsLabel(meta))} ask={(a) => removal.ask({ ...a, rowKey: keyOf(x) })} />
                  </div>
                )} />
            )
          })}
        </ListRows>
      )}
      {removal.dialog}
    </Page>
  )
}
