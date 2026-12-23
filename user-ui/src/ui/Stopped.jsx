// Stopped: an action of many steps that ended half done, because the person
// changed organization while it ran (lib/oneOrg.js). It stays until it is
// closed: the screen that ran the action is gone, and some steps are done.
import { useEffect, useState } from 'react'
import { TerminalButton, TerminalDialog } from '@quantumwake/terminal-ux-components'
import { onStopped } from '../lib/oneOrg'
import { muted } from './bits'

function Steps({ lead, steps }) {
  if (!steps.length) return null
  return (
    <div>
      <p className="m-0">{lead}</p>
      <ul aria-label={lead} className="m-0 mt-1 list-disc pl-5">{steps.map((d, i) => <li key={i}>{d}</li>)}</ul>
    </div>
  )
}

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
        <Steps lead={`These steps are done in ${s.org}:`} steps={s.done} />
        <Steps lead={`It is not known if this is done. Check it in ${s.org}:`} steps={s.unclear} />
        <p className={`m-0 ${muted}`}>{s.done.length || s.unclear.length ? `The other steps did not run. Do the rest in ${s.org}.` : `Nothing was changed. Do it again in ${s.org}.`}</p>
        <div className="flex justify-end"><TerminalButton size="small" onClick={close}>Close</TerminalButton></div>
      </div>
    </TerminalDialog>
  )
}
