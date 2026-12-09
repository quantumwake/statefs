// RefusalNotice — why the directory refused a credential (an API key, a
// public key, a password, an enrollment URL) and what to do instead. The
// words live in lib/credentials.js; the box is the library's Notice.
import { Notice } from '@quantumwake/terminal-ux-components'
import { credentialRefusal } from '../../lib/credentials'
import { muted } from '../../ui/bits'

// RefusalNotice shows why the directory refused a credential and what to
// do instead (lib/credentials.js), or the server's message for any other
// refusal. Nothing when there is no error.
export function RefusalNotice({ error, self, kind }) {
  if (!error) return null
  const r = credentialRefusal(error, { self, kind })
  if (!r) return <div className="text-[13px] text-studio-danger" role="alert">{String(error.message || error)}</div>
  return (
    <div role="alert" className="grid gap-1.5">
      <Notice lead={r.lead}>{r.text}</Notice>
      <p className={`m-0 ${muted}`}>{r.path}</p>
      {r.detail && <p className="m-0 text-xs text-studio-quiet">Directory: {r.detail}</p>}
    </div>
  )
}
