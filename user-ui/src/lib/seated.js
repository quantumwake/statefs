// seated: the members that have a seat now. The directory keeps the row of a
// retired seat (retired_at), but that seat holds nothing: no number counts it.
export const seated = (members) => (members || []).filter((m) => !m.retired_at)
