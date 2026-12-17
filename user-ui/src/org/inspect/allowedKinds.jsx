// allowedKinds.jsx: the namespace inspector's section "Allowed kinds"
// (RFC-0035): which types of posts are allowed here. All members of the
// organization who can open the namespace read it. Only an administrator
// changes it, in a dialog; the owner of the namespace cannot.
import { useState } from 'react'
import { TerminalButton } from '@quantumwake/terminal-ux-components'
import { SlidersHorizontal } from 'lucide-react'
import { api, session } from '../../api'
import { nsLabel } from '../../ui/bits'
import { nameFor } from '../../lib/people'
import * as Kinds from '../../lib/allowedKinds'
import { RulesSummary } from '../../kinds/RulesEditor'
import { RulesDialog } from '../../kinds/RulesDialog'

// loadRules reads the limits as they are now, and the accounts that can
// write. The names are only help, so a failed read of them stops nothing.
async function loadRules(namespace, people) {
  const [meta, grants] = await Promise.all([api.namespaceMeta(namespace), api.grants(namespace).catch(() => null)])
  return { rules: Kinds.rulesOf(meta), writers: grants && Kinds.writersOf(meta, grants.grants, people), names: (u) => nameFor(people, u) }
}

// LimitsButton: opens the editor for the limits. `subject` names whose
// limits, when the button sits beside something else (an account's access).
export function LimitsButton({ rules, onClick, subject }) {
  const verb = rules ? 'Change the limits' : 'Set limits'
  return <TerminalButton size="small" variant="secondary" icon={<SlidersHorizontal className="h-4 w-4" />} onClick={onClick}>{subject ? `${verb} of ${subject}` : verb}</TerminalButton>
}

// LimitsDialog: an administrator sets, changes or turns off the limits of
// the namespace `ns` (namespace, display_name, scope).
export function LimitsDialog({ ns, people, open, onClose, onSaved, log, embedded = false, compact = false, cancelLabel }) {
  return (
    <RulesDialog open={open} embedded={embedded} compact={compact} cancelLabel={cancelLabel} title={`What can be posted in ${nsLabel(ns)}?`} place={Kinds.placeWord(ns.scope)} channel={Kinds.isChannel(ns.scope)} you
      load={() => loadRules(ns.namespace, people)}
      save={(after) => (after ? api.setAllowedKinds(ns.namespace, after) : api.removeAllowedKinds(ns.namespace))}
      onClose={onClose}
      onSaved={(after) => { log(`limits of ${nsLabel(ns)} ${after ? 'saved' : 'turned off'}`); onSaved(after) }} />
  )
}

export function AllowedKindsSection({ ns, people, onRefresh, log }) {
  const [editing, setEditing] = useState(false)
  const rules = Kinds.rulesOf(ns)
  const admin = session.canSetKinds()
  return (
    <div className="grid gap-3 px-4 py-3">
      <RulesSummary rules={rules} you={admin} />
      {admin
        ? <div><LimitsButton rules={rules} onClick={() => setEditing(true)} /></div>
        : <p className="m-0 text-[13px] text-studio-faint">Only an administrator can change this.</p>}
      <LimitsDialog ns={ns} people={people} open={editing} log={log} onClose={() => setEditing(false)} onSaved={() => { setEditing(false); onRefresh() }} />
    </div>
  )
}

// GrantKinds: the more types of one account, in one line, for the lists of
// grants. `rules` are the limits of the namespace of the grant, or undefined
// while they are not read.
export function GrantKinds({ kinds, rules }) {
  if (!kinds?.length || rules === undefined) return null
  const active = Kinds.activeKinds(rules, kinds)
  const { idle } = Kinds.moreKinds(rules, kinds)
  return (
    <span className="grid text-xs text-studio-muted">
      {active.length > 0 && <span title={active.join(', ')}>{Kinds.capital(Kinds.join(Kinds.phrases(active)))}</span>}
      {idle.length > 0 && <span className="text-studio-faint" title={idle.join(', ')}>Not active here: {Kinds.join(Kinds.phrases(idle))}</span>}
    </span>
  )
}
