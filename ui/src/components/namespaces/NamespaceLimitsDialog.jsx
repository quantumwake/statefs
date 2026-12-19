import { useEffect, useState } from 'react'
import { api } from '../../api'
import { RulesDialog } from '../../kinds/RulesDialog'
import * as Kinds from '../../lib/allowedKinds'

// readLimits reads what the dialog needs: the limits as they are now, and
// who can write. The grants and the members are in the tenancy of the
// namespace, so a namespace with no tenancy has no accounts to show. A
// failed read of the accounts stops nothing: the dialog says it.
async function readLimits(row) {
  const accounts = row.tenant_slug
    ? Promise.all([api.namespaceGrants(row.tenant_slug, row.namespace), api.members(row.tenant_slug)]).catch(() => null)
    : Promise.resolve(null)
  const [meta, read] = await Promise.all([api.namespaceMeta(row.namespace), accounts])
  const writers = read && Kinds.writersOf(meta, read[0].grants, read[1].members)
  return { rules: Kinds.rulesOf(meta), writers, grants: read ? read[0].grants || [] : null, names: (username) => username }
}

// MoreAccounts: which accounts have more types of posts here, to read only.
// An administrator of the organization changes them in the home console.
// One card for each account and source, with the grant that the account has
// in the end (RFC-0039): its own grant, or the grants of its teams added up.
// A team grant under a grant of the account's own is replaced: it is named,
// and it does not count.
export function MoreAccounts({ rules, grants }) {
  if (!rules || !grants) return null
  const replacedBy = (g) => (g.replaces || []).map((team) => ({ team, kinds: grants.filter((x) => x.username === g.username && x.source === team).flatMap((x) => x.kinds || []) })).filter((r) => r.kinds.length)
  const rows = Kinds.effectiveGrants(grants).filter((g) => g.kinds?.length || replacedBy(g).length)
  if (!rows.length) return <p className="m-0 text-[13px] text-studio-faint">No account has more types of posts here.</p>
  return (
    <div className="grid gap-1.5">
      <span className="text-xs font-medium text-studio-faint">Accounts with more types of posts (to read only)</span>
      {rows.map((g) => {
        const active = g.access === 'write' ? Kinds.activeKinds(rules, g.kinds) : []
        const idle = (g.kinds || []).filter((k) => !active.includes(k))
        return (
          <div key={`${g.username}:${g.source}`} className="grid gap-0.5 bg-studio-ground px-3 py-2 text-[13px]">
            <span className="break-all text-studio-text">{g.username}{!Kinds.isDirect(g) && <span className="text-studio-faint"> · {g.teams.length === 1 ? 'team' : 'teams'} {g.teams.join(', ')}</span>}</span>
            {active.length > 0 && <span className="text-studio-muted" title={active.join(', ')}>{Kinds.capital(Kinds.join(Kinds.phrases(active)))}</span>}
            {idle.length > 0 && <span className="text-studio-faint" title={idle.join(', ')}>Not active here: {Kinds.join(Kinds.phrases(idle))}</span>}
            {replacedBy(g).map((r) => <span key={r.team} className="text-studio-faint line-through" title={`the team ${r.team} gives ${r.kinds.join(', ')}`}>Team {r.team}: {Kinds.join(Kinds.phrases(r.kinds))}</span>)}
            {replacedBy(g).length > 0 && <span className="text-xs text-studio-faint">The grant of the account replaces the team grant.</span>}
          </div>
        )
      })}
    </div>
  )
}

// NamespaceLimitsDialog: the operator reads, sets and turns off what can be
// posted in a namespace (RFC-0035). The choices, the check step and the
// words are the ones of the home console (src/kinds).
export default function NamespaceLimitsDialog({ row, onClose, onDone, onToast }) {
  const [grants, setGrants] = useState(null)
  useEffect(() => { setGrants(null) }, [row])
  if (!row) return null
  const name = row.display_name || row.namespace
  const load = async () => {
    const read = await readLimits(row)
    setGrants(read.grants)
    return read
  }
  return (
    <RulesDialog open title={`What can be posted in ${name}?`} place={Kinds.placeWord(row.scope)} channel={Kinds.isChannel(row.scope)} you={false}
      load={load} save={(after) => (after ? api.setAllowedKinds(row.namespace, after) : api.removeAllowedKinds(row.namespace))}
      extra={(rules) => <MoreAccounts rules={rules} grants={grants} />}
      onClose={onClose}
      onSaved={(after) => { onToast(`limits of ${name} ${after ? 'saved' : 'turned off'}`); onClose(); onDone() }} />
  )
}
