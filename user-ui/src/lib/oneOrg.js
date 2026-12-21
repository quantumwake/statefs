// oneOrg.js — an action of many steps stays in ONE organization.
//
// The acting token moves with the person. An action that makes several calls
// (make a namespace, set its limits, share it) would run its next step in
// the organization the person switched to in between. inOneOrg gives such an
// action a client that belongs to the organization it started in (api.js
// boundApi): after a switch it refuses every call, so the rest does not run
// in any organization.
//
// Some steps ran already, and the screen that started them is gone with its
// organization. So the stop is told to the App, which shows it until the
// person closes it: what the action was, where, and which steps ran.
import { boundApi, movedAway, session } from '../api'
import { StepError } from './plugins'

const listeners = new Set()

// onStopped(fn): fn gets every stop: { title, org, done, samePerson }.
// Answers the unsubscribe.
export function onStopped(fn) {
  listeners.add(fn)
  return () => listeners.delete(fn)
}

// The calls that change something, in words, once they succeeded. `name`
// turns an id or a username into what the person knows. A call that is not
// here changes nothing (a read), or has no words (it shows as its method).
const accessTo = (name, who, ns, access) => (access === 'none' ? `${name(who)} has no access to ${name(ns)}` : `${name(who)} got ${access} access to ${name(ns)}`)
const WORDS = {
  createNamespace: (n, [called]) => `“${called}” was created`,
  setAllowedKinds: (n, [ns]) => `The limits of ${n(ns)} were set`,
  addGrant: (n, [who, ns, access]) => accessTo(n, who, ns, access),
  revokeGrant: (n, [who, ns]) => `The direct access of ${n(who)} to ${n(ns)} was taken back`,
  addTeamSeat: (n, [team, who]) => `${n(who)} was added to team ${team}`,
  addMember: (n, [body], out) => `The member ${out?.username || body.username} was added`,
  enrollToken: (n, [who]) => `An enrollment URL was made for ${n(who)}. It expires if it is not used`,
  revokeEnrollToken: () => 'The enrollment URL was revoked',
}
const READS = ['members', 'grants', 'namespaceMeta', 'trashedNamespaces', 'namespaces', 'namespaceAccess']

// inOneOrg runs `run(api, stay)`, an action of many steps, with the bound
// client. `stay()` is for a step that is no call (it leaves the page): it
// throws after a switch.
//   title   what the person asked for, as a sentence part: “Sharing Trades”
//   plugin  what the plugin's own call did, in words, for a plugin action
//   nameOf  an id or a username to the name the person knows
// When a step was refused because the person moved, it throws a StepError
// with code "org_changed" however the action itself ended: an action that
// goes on after a failed step would else report the refusals as its own.
export async function inOneOrg(title, run, { plugin = 'The plugin did its step', nameOf = (x) => x } = {}) {
  const org = session.orgName(session.tenant())
  const made = new Map() // the namespaces this action made: id -> name
  const name = (x) => made.get(x) || nameOf(x) || x
  const done = []
  const bound = boundApi((method, args, out) => {
    if (method === 'plugin.call') { if (args[1] !== 'GET') done.push(plugin); return }
    if (method === 'createNamespace' && out?.namespace) made.set(out.namespace, args[0])
    if (READS.includes(method) || method === 'plugin.describe') return
    done.push(WORDS[method] ? WORDS[method](name, args, out) : method)
  })
  const [end] = await Promise.allSettled([(async () => run(bound.api, bound.stay))()])
  if (!bound.stopped()) {
    if (end.status === 'rejected') throw end.reason
    return end.value
  }

  const stop = { title, org, done, samePerson: bound.samePerson }
  listeners.forEach((fn) => fn(stop))
  throw new StepError(stopWords(stop), 'org_changed', 'stopped')
}

// stopWords: a stop as one line, for a screen that is still there.
export const stopWords = ({ title, org, done }) => `${title} stopped, because you left ${org}. ${done.length ? `Done before that: ${done.join('; ')}.` : 'Nothing was changed.'}`

// endIfMoved(e): in a loop that goes on after a failed step. A refusal because
// the person moved is not one more failed step: it ends the loop.
export function endIfMoved(e) { if (movedAway(e)) throw e }

// stopTold(e): for a caller with nothing to add. The App shows the stop, and
// the screen of the caller is gone.
export function stopTold(e) { if (e?.step !== 'stopped') throw e }
