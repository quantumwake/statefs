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
import { useState } from 'react'
import { TerminalButton, TerminalDialogConfirmation, ListRow, ListRows } from '@quantumwake/terminal-ux-components'
import { Share2 } from 'lucide-react'
import { api, session } from '../../api'
import { useResource, invalidate } from '../../lib/cache'
import { useNamespaceMetas } from '../inspect/inspect'
import { GrantKinds } from '../inspect/allowedKinds'
import { rulesOf, effectiveGrants, isDirect } from '../../lib/allowedKinds'
import { sourceWords, mayChange, mayRevoke, LOCKED } from '../../lib/teamGrants'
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

// revokeWords: the question of the revoke window. A direct grant that
// replaces a team grant gives it back.
function revokeWords(x, name) {
  if (x?.access === 'none') {
    const base = `Revoke the no-access grant of ${name}? The grant stops hiding what teams give.`
    if (!x.replaces?.length) return `${base} ${x.replaces_team ? 'The teams then apply again.' : 'Nothing else changes.'}`
    return `${base} The seat then has what ${x.replaces.length === 1 ? 'the team' : 'the teams'} ${x.replaces.join(', ')} gives.`
  }
  const base = `Revoke ${name}'s ${x?.access} access? Tokens already issued keep it until they expire (15 minutes at most).`
  if (!x?.replaces?.length) return base
  const teams = x.replaces.length === 1 ? 'the team' : 'the teams'
  return `${base} The seat then has what ${teams} ${x.replaces.join(', ')} gives.`
}

export default function Grants({ ctx }) {
  const manage = session.canSetKinds()
  const { g, people, select, openTeam, grant, changeGrant, log, grantsTick, routeId } = ctx
  const who = (username) => nameFor(people || g.members, username)
  const res = useResource('grants:' + grantsTick, () => api.grants())
  const list = effectiveGrants(res.data?.grants)
  const metas = useNamespaceMetas([...new Set(list.map((x) => x.namespace))])
  const [revoke, setRevoke] = useState(null)
  const keyOf = (x) => x.membership_id + ':' + x.namespace
  const { open, toggle } = useOpenRows(list.some((x) => keyOf(x) === routeId) ? routeId : '')
  useReveal('grant', routeId, list.some((x) => keyOf(x) === routeId))

  const doRevoke = async (x) => {
    setRevoke(null)
    try { await api.revokeGrant(x.username, x.namespace); log(`${who(x.username)}'s ${x.access} on ${nsLabel(metas[x.namespace])} revoked`); invalidate('grants'); invalidate('graph') } catch (e) { log('revoke failed: ' + errText(e)) }
  }

  return (
    <Page title="Grants"
      description="A namespace belongs to whoever created it; admins need no grant. Everyone else reads or writes it through a grant."
      actions={<TerminalButton icon={<Share2 className="h-4 w-4" />} onClick={() => grant('', '', '')}>Grant access</TerminalButton>}>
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
                    {mayChange(x, manage) ? (
                      <div className="flex flex-wrap gap-2">
                        <TerminalButton size="small" onClick={() => changeGrant(x.username, x.namespace, nsLabel(meta))}>Change</TerminalButton>
                        {mayRevoke(x, manage) && <TerminalButton size="small" variant="ghost" onClick={() => setRevoke(x)}>Revoke</TerminalButton>}
                      </div>
                    ) : <span className="text-xs text-studio-faint">{LOCKED}</span>}
                  </div>
                )} />
            )
          })}
        </ListRows>
      )}
      <TerminalDialogConfirmation isOpen={!!revoke} onClose={() => setRevoke(null)} title="Revoke grant"
        content={revokeWords(revoke, revoke ? who(revoke.username) : '')}
        onCancel={() => setRevoke(null)} onAccept={() => doRevoke(revoke)} />
    </Page>
  )
}
