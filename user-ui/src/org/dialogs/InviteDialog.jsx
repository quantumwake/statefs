// InviteDialog — invite a PERSON (RFC-0031): a link that seats whoever
// signs in with it, optionally only for one verified email. The raw link
// is shown ONCE, here; the server keeps only its hash.
import { useState } from 'react'
import { TerminalDialog, TerminalInput, TerminalToggle, TerminalSelect, TerminalSecretReveal } from '@quantumwake/terminal-ux-components'
import { api, joinLink } from '../../api'
import { Field, DialogActions, muted, errText } from '../../ui/bits'

const EXPIRY = [
  { value: '86400', label: '1 day' },
  { value: '604800', label: '7 days' },
  { value: '2592000', label: '30 days' },
]

const BLANK = { email: '', admin: false, uses: '1', expires_in: '604800' }

// inviteError: the words for a refused invitation (by code).
function inviteError(e) {
  switch (e && e.code) {
    case 'application_tenant': return 'An organization an application created takes no person invitations.'
    case 'invalid_request': return 'Check the email, the number of uses (1–1000) and the expiry.'
    default: return e && e.status === 403 ? 'Only an admin of this organization (with the manage capability) can invite people.' : errText(e)
  }
}

export function InviteDialog({ open, onClose, onDone, log }) {
  const [form, setForm] = useState(BLANK)
  const [link, setLink] = useState('')
  const [err, setErr] = useState('')
  const [busy, setBusy] = useState(false)
  const set = (k) => (v) => setForm((f) => ({ ...f, [k]: v }))

  const finish = () => { setLink(''); setForm(BLANK); setErr(''); onClose() }
  const create = async () => {
    setErr(''); setBusy(true)
    try {
      const body = { admin: form.admin, uses: Math.max(1, Number(form.uses) || 1), expires_in: Number(form.expires_in) }
      if (form.email.trim()) body.email = form.email.trim()
      const out = await api.createPersonInvitation(body)
      setLink(joinLink(out.token))
      log(`invitation created${body.email ? ' for ' + body.email : ''}${body.admin ? ' (admin)' : ''}`)
      onDone()
    } catch (e) { setErr(inviteError(e)) } finally { setBusy(false) }
  }

  return (
    <TerminalDialog isOpen={open} onClose={link ? finish : onClose} title="Invite a person" width="30rem">
      <div className="grid gap-3">
        {link ? (
          <TerminalSecretReveal value={link} label="invitation link — copy now, shown only once"
            note={<>Send it to the person. They open it, sign in (or sign up) with the identity provider, and land in this organization{form.admin ? ' as an admin' : ''}. Anyone holding the link can use it{form.email ? ' — but only signed in as ' + form.email : ''}; revoke it on the Invitations page.</>}
            onDone={finish} />
        ) : (
          <>
            <p className={muted}>A link that seats a person when they sign in with it. Leave the email empty to let anyone with the link join.</p>
            <Field title="Email (optional — only this verified email may use it)"><TerminalInput placeholder="ana@example.com" value={form.email} onChange={(e) => set('email')(e.target.value)} /></Field>
            <div className="grid grid-cols-2 gap-3">
              <Field title="Uses"><TerminalInput value={form.uses} onChange={(e) => set('uses')(e.target.value.replace(/\D/g, ''))} /></Field>
              <Field title="Expires in"><TerminalSelect value={form.expires_in} options={EXPIRY} onChange={set('expires_in')} /></Field>
            </div>
            <TerminalToggle size="small" label="Joins as an admin" checked={form.admin} onChange={set('admin')} />
            {err && <div className="text-[13px] text-studio-danger" role="alert">{err}</div>}
            <DialogActions onCancel={onClose} onOk={create} ok={busy ? 'Creating…' : 'Create link'} disabled={busy} />
          </>
        )}
      </div>
    </TerminalDialog>
  )
}
