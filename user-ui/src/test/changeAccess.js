// The window "Change access", as a person uses it: open it from a row, choose,
// save. `el` is the element that holds the row's button.
import { expect } from 'vitest'
import { screen, fireEvent, waitFor, within } from '@testing-library/react'

export const changeButton = (el) => within(el).queryByRole('button', { name: /^Change access/ })

// openChange: opens the window of a row and answers its queries.
export async function openChange(el) {
  fireEvent.click(changeButton(el))
  return within(await screen.findByRole('dialog', { name: /^Change access/ }))
}

export const choices = (win) => win.queryAllByRole('radio').map((r) => r.getAttribute('aria-label'))
export const chosen = (win) => win.queryAllByRole('radio').find((r) => r.checked)?.getAttribute('aria-label') || ''
export const saveButton = (win) => win.queryByRole('button', { name: /^Save for this / })
export const close = (win) => fireEvent.click(win.getByRole('button', { name: 'Cancel' }))

export async function saveChoice(win, name) {
  fireEvent.click(win.getByRole('radio', { name }))
  await waitFor(() => expect(saveButton(win).disabled).toBe(false))
  fireEvent.click(saveButton(win))
}

export const noAccess = async (el) => saveChoice(await openChange(el), 'No access')

// revoke: the choice that takes the member's own grant away. Under a team it is
// "Same as the team"; with no team it is "No access", or "Nothing set" when no
// access is what is set now.
export async function revoke(el) {
  const win = await openChange(el)
  const back = choices(win).find((c) => c.startsWith('Same as'))
  return saveChoice(win, back || (chosen(win) === 'No access' ? 'Nothing set' : 'No access'))
}

export const stopSharing = async (el, ns, team) => fireEvent.click((await openChange(el)).getByRole('button', { name: `Stop sharing ${ns} with the team ${team}` }))
export const takeOut = async (el, who, team) => fireEvent.click((await openChange(el)).getByRole('button', { name: `Take ${who} out of the team ${team}` }))
