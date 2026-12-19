// afterDelete: the row of a deleted namespace is gone, so keyboard focus would fall to the page.
// A deleted namespace that a link named leaves its link too (a new namespace opens by the same
// route, and the old link would show a row that is not there). Focus goes to a control that stays
// on the page: New namespace, else Show all namespaces (the list of one team has no New
// namespace), else All namespaces (the overview's panel).
import { session } from '../../api'
import { navigate, orgPath } from '../../lib/router'

const STAY = ['New namespace', 'Show all namespaces', 'All namespaces']

export function afterDelete(id, routeId) {
  if (routeId && routeId === id) navigate(orgPath(session.tenant(), 'namespaces'), { replace: true })
  const buttons = [...document.querySelectorAll('button')]
  for (const label of STAY) {
    const target = buttons.find((b) => b.textContent.trim() === label)
    if (target) return target.focus()
  }
}
