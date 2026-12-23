// view.js — which account screen a person sees (no
// organization is ever made for anyone automatically; a person with none
// chooses, on purpose, between creating one and joining one).
//
//   'signin'   signed in with a password or key: no account to show
//   'loading'  the account answer has not come back yet
//   'invite'   no account yet, and sign-up is by invitation: the
//              invitation link or code is the one way in
//   'closed'   no account yet, and sign-up is closed: nothing to do here
//   'choose'   no organization: two equal choices, create or join
//   'list'     organizations: the list first, create and join secondary
import { candidates } from '../auth/flow'

export function accountView({ hasAccount, account }) {
  if (!hasAccount) return 'signin'
  if (!account) return 'loading'
  const orgs = candidates(account).length
  // A person with no account under invite or closed sign-up; one the
  // trust file maps into an organization still sees it.
  if (account.exists === false && orgs === 0 && account.signup === 'invite') return 'invite'
  if (account.exists === false && orgs === 0 && account.signup === 'closed') return 'closed'
  return orgs === 0 ? 'choose' : 'list'
}

// role: how a person holds an organization, as its card says it —
// 'mapped' (the trust file maps the token there; nothing to leave),
// 'admin' or 'member'.
export function role(t) {
  if (t.mapped) return 'mapped'
  return t.is_admin ? 'admin' : 'member'
}

// leavable: the organizations a person can leave — every seat of theirs;
// a mapped tenant is not a seat, so it is not offered.
export function leavable(orgs) {
  return (orgs || []).filter((t) => !t.mapped)
}

// hasLeft: the refusal of a "leave" that says the person has no seat there. An
// earlier try did it, and its answer was lost.
export const hasLeft = (e) => e?.code === 'not_a_member'

// leaveError: the words for a "leave an organization" that did not end well.
export function leaveError(e, slug) {
  if (e?.code === 'last_admin') return `You are the last administrator of ${slug}. Make another member an administrator first.`
  if ((!e?.status && !e?.code) || e.status >= 500) return 'No answer came from the directory, so home does not know if you left. Press Leave again to find out.'
  return String(e?.message || e)
}

// quotaLeft: how many more organizations this account may create, or
// null when the server did not say.
export function quotaLeft(account) {
  const q = account && account.quota
  if (!q || typeof q.limit !== 'number') return null
  return Math.max(0, q.limit - (q.used || 0))
}
