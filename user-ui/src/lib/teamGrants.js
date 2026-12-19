// teamGrants.js: the words about a grant that comes from a team
// (RFC-0039 §6.3). This file decides nothing about access: the directory
// has the one rule set, and the lists of grants only carry its answer. It
// shapes the rows for the screens (effectiveGrants, in allowedKinds.js, is
// the shape) and says in plain words what a direct grant changes for a seat
// that is in a team with a grant on the same namespace.
import * as Kinds from './allowedKinds'

// sourceWords: where an effective grant comes from. "Direct", or the
// teams. A direct grant over a team grant says so.
export function sourceWords(g) {
  if (!g || Kinds.isDirect(g) || !g.teams?.length) {
    if (!g?.replaces?.length) return 'Direct'
    return `Direct, replaces ${g.replaces.length === 1 ? 'team' : 'teams'} ${g.replaces.join(', ')}`
  }
  return `${g.teams.length === 1 ? 'Team' : 'Teams'} ${g.teams.join(', ')}`
}

// fromTeams: what the teams of one account give on one namespace, from the
// raw rows of the grants list (the same union as the directory's): or null
// when no team gives anything.
export function fromTeams(rows, username) {
  const mine = (rows || []).filter((g) => g.username === username && !Kinds.isDirect(g))
  if (!mine.length) return null
  const [row] = Kinds.effectiveGrants(mine)
  return { names: row.teams, access: row.access, kinds: row.kinds }
}

const teamWords = (names) => `${names.length === 1 ? 'the team' : 'the teams'} ${Kinds.join(names)}`

// directLoss: what a direct grant of `access` and `kinds` changes for an
// account that its teams give access to. It is a notice with a lead and a
// text, or null when no team gives access. `rules` are the limits of the
// namespace: a kind that the limits do not name has no effect, so it is not
// counted. With no limits, kinds do not matter.
export function directLoss({ who, team, access, kinds, rules }) {
  if (!team) return null
  const was = team.access === 'write' ? team.kinds : []
  const will = access === 'write' ? kinds : []
  const active = (list) => (rules ? Kinds.activeKinds(rules, list) : [])
  const lostKinds = active(was).filter((k) => !active(will).includes(k))
  const newKinds = active(will).filter((k) => !active(was).includes(k))
  const changes = [
    team.access === 'write' && access !== 'write' && `${who} can no longer write.`,
    lostKinds.length > 0 && `${who} can no longer ${Kinds.join(Kinds.phrases(lostKinds))}.`,
    team.access !== 'write' && access === 'write' && `${who} can then write.`,
    newKinds.length > 0 && `${who} can then ${Kinds.join(Kinds.phrases(newKinds))}.`,
  ].filter(Boolean)
  return {
    lead: `${who} is in ${teamWords(team.names)}, which ${team.names.length === 1 ? 'gives' : 'give'} access here.`,
    text: `A direct grant replaces what the team gives, all of it. ${changes.length ? changes.join(' ') : `Nothing changes for ${who} now.`}`,
    loses: changes.length > 0 && (team.access === 'write' && access !== 'write' || lostKinds.length > 0),
  }
}
