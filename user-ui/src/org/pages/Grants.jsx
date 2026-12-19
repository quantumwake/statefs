// Grants — who may read or write which namespace beyond its owner. An
// admin sees every grant; an owner sees the grants on what they own.
// Grant access (a dialog: member, namespace, access, and for an
// administrator the more types of posts of RFC-0035), change or revoke one.
// Each row is the grant that the seat has in the end, and where it comes
// from: its own grant, or its teams (RFC-0039). A team grant is changed on the
// Teams page; a change here makes a grant of the seat's own, which replaces it.
import { useState } from 'react'
import { TerminalTable, TerminalButton, TerminalDialogConfirmation } from '@quantumwake/terminal-ux-components'
import { Share2 } from 'lucide-react'
import { api, session } from '../../api'
import { useResource, invalidate } from '../../lib/cache'
import { useNamespaceMetas } from '../inspect/inspect'
import { GrantKinds } from '../inspect/allowedKinds'
import { rulesOf, effectiveGrants, isDirect } from '../../lib/allowedKinds'
import { sourceWords, mayChange, mayRevoke, LOCKED } from '../../lib/teamGrants'
import { Page, Tag, Empty, Link, nsLabel, errText } from '../../ui/bits'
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

// revokeWords: the question of the revoke window. A direct grant that
// replaces a team grant gives it back.
function revokeWords(x, name) {
  const base = `Revoke ${name}'s ${x?.access} access? Tokens already issued keep it until they expire (15 minutes at most).`
  if (!x?.replaces?.length) return base
  const teams = x.replaces.length === 1 ? 'the team' : 'the teams'
  return `${base} The seat then has what ${teams} ${x.replaces.join(', ')} gives.`
}

export default function Grants({ ctx }) {
  const manage = session.canSetKinds()
  const { g, people, select, go, grant, changeGrant, log, grantsTick } = ctx
  const who = (username) => nameFor(people || g.members, username)
  const res = useResource('grants:' + grantsTick, () => api.grants())
  const list = effectiveGrants(res.data?.grants)
  const metas = useNamespaceMetas([...new Set(list.map((x) => x.namespace))])
  const [revoke, setRevoke] = useState(null)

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
        <TerminalTable look="studio" rows={list} rowKey={(x) => x.membership_id + ':' + x.namespace} stickyHeader empty="Loading…"
          columns={[
            { key: 'username', label: 'Member', render: (x) => <Link onClick={() => select({ type: 'member', id: x.membership_id })}>{who(x.username)}</Link> },
            { key: 'namespace', label: 'Namespace', render: (x) => <Link onClick={() => select({ type: 'namespace', id: x.namespace })}>{nsLabel(metas[x.namespace] || { namespace: x.namespace })}</Link> },
            { key: 'access', label: 'Access', render: (x) => <Tag tone={x.access === 'write' ? 'warn' : 'dim'}>{ACCESS_WORD[x.access] || 'No access'}</Tag> },
            { key: 'source', label: 'From', render: (x) => <Source x={x} onTeam={(name) => { go('teams'); select({ type: 'team', id: name }) }} /> },
            { key: 'kinds', label: 'More types of posts', render: (x) => (x.kinds?.length ? <GrantKinds kinds={x.kinds} rules={metas[x.namespace] && rulesOf(metas[x.namespace])} /> : '—') },
            { key: 'owner', label: 'Owner', render: (x) => { const o = g.members.find((m) => m.id === metas[x.namespace]?.owner_membership_id); return o ? personName(o) : '—' } },
            { key: 'act', label: '', align: 'right', render: (x) => {
              if (!mayChange(x, manage)) return <span className="text-xs text-studio-faint">{LOCKED}</span>
              return (
                <span className="inline-flex gap-1">
                  <TerminalButton size="small" variant="ghost" onClick={() => changeGrant(x.username, x.namespace, nsLabel(metas[x.namespace] || { namespace: x.namespace }))}>Change</TerminalButton>
                  {mayRevoke(x, manage) && <TerminalButton size="small" variant="ghost" onClick={() => setRevoke(x)}>Revoke</TerminalButton>}
                </span>
              )
            } },
          ]} />
      )}
      <TerminalDialogConfirmation isOpen={!!revoke} onClose={() => setRevoke(null)} title="Revoke grant"
        content={revokeWords(revoke, revoke ? who(revoke.username) : '')}
        onCancel={() => setRevoke(null)} onAccept={() => doRevoke(revoke)} />
    </Page>
  )
}
