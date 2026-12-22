// seated: the members that have a seat now. The directory keeps the row of a
// retired seat (retired_at), but that seat holds nothing: no number counts it.
export const seated = (members) => (members || []).filter((m) => !m.retired_at)

// ended: the seat of this member ended.
export const ended = (members, username) => !!(members || []).find((m) => m.username === username)?.retired_at

// liveTeam: the team with only the members that have a seat now. The directory
// keeps a seat that ended in its teams.
export const liveTeam = (team, members) => ({ ...team, seats: (team?.seats || []).filter((u) => !ended(members, u)) })
