// holds: the sign-in has this capability, by the directory's rule
// (cluster/pkg/auth Identity.Can): manage includes own. A token that lists no
// capabilities is a full sign-in.
export function holds(claims, cap) {
  const caps = claims?.caps
  if (!Array.isArray(caps)) return true
  return caps.includes(cap) || (cap === 'own' && caps.includes('manage'))
}
