// invite.js — reading what a person pastes: an invitation link
// (https://home.<domain>/join#<token>) or just its code (the token).
// Pure, so the account screen and its tests share one reading.

// fragmentToken: the part after '#' when there is one, else the whole
// text, trimmed — for any URL that carries its secret in the fragment
// (enrollment URLs too).
export function fragmentToken(text) {
  const t = (text || '').trim()
  const hash = t.lastIndexOf('#')
  return hash >= 0 ? t.slice(hash + 1).trim() : t
}

// parseInvite answers the invitation code in a pasted link or code, or ''
// when the text holds none: a link without a '#<code>' (the code was cut
// off when it was copied), or anything with spaces in it. The server
// decides whether a code is real; this only finds it.
export function parseInvite(text) {
  const t = (text || '').trim()
  if (!t) return ''
  if (t.includes('#')) return clean(fragmentToken(t))
  if (/^[a-z][a-z0-9+.-]*:\/\//i.test(t) || t.includes('/')) return ''
  return clean(t)
}

const clean = (code) => (code && !/\s/.test(code) ? code : '')
