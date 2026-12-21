// Stopped: an action of many steps that ended half done, because the person
// changed organization while it ran (lib/oneOrg.js). It stays until it is
// closed: the screen that ran the action is gone, and some steps are done.
import { useEffect, useState } from 'react'
import { TerminalButton, TerminalDialog } from '@quantumwake/terminal-ux-components'
import { onStopped } from '../lib/oneOrg'
import { muted } from './bits'

export default function Stopped() {
  const [stops, setStops] = useState([])
  // After a sign-out nothing of the last person is shown to the next one.
  useEffect(() => onStopped((s) => { if (s.samePerson()) setStops((all) => [...all, s]) }), [])
  const s = stops.find((x) => x.samePerson())
  if (!s) return null
  const close = () => setStops((all) => all.filter((x) => x !== s && x.samePerson()))
  return (
    <TerminalDialog isOpen onClose={close} title="An action stopped" width="32rem">
      <div className="grid gap-3 text-[13px] text-studio-text">
        <p className="m-0">{s.title} did not finish, because you left <b>{s.org}</b> while it ran.</p>
        {s.done.length > 0 && (
          <div>
            <p className="m-0">These steps are done in {s.org}:</p>
            <ul className="m-0 mt-1 list-disc pl-5">{s.done.map((d, i) => <li key={i}>{d}</li>)}</ul>
          </div>
        )}
        <p className={`m-0 ${muted}`}>{s.done.length ? 'The other steps did not run.' : 'Nothing was changed.'} Go back to {s.org} to finish it.</p>
        <div className="flex justify-end"><TerminalButton size="small" onClick={close}>Close</TerminalButton></div>
      </div>
    </TerminalDialog>
  )
}
