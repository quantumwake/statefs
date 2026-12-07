// dialogs.jsx — every change to the provider's users opens a dialog, so
// the reading surface stays calm (the consoles' rule). A test id_token
// appears ONCE, inside its dialog, through the library's
// TerminalSecretReveal.
import { useEffect, useState } from 'react'
import { TerminalDialog, TerminalInput, TerminalTagField, TerminalSecretReveal, TerminalTable, TerminalButton } from '@quantumwake/terminal-ux-components'
import { api, errText } from './api'
import { Field, DialogActions, ErrorLine, muted } from './bits'
import { check, claimItems, formOf, toInput } from './lib/users'

// ClaimsTable: decoded claims, one row each. The library's KeyValueList
// has a fixed 96px label column, too narrow for names such as
// local_development_only, so a two-column studio table draws them.
function ClaimsTable({ claims }) {
  return (
    <TerminalTable look="studio" dense stack={false} maxHeight="55vh" rows={claimItems(claims)} rowKey={(r) => r.label}
      columns={[
        { key: 'label', label: 'Claim', mono: true, width: '36%' },
        { key: 'value', label: 'Value', mono: true, render: (r) => <span className="break-all">{r.value}</span> },
      ]} />
  )
}

// UserDialog adds a user (target 'new') or edits one (target a user).
export function UserDialog({ target, info, onClose, onDone }) {
  const editing = !!target && target !== 'new'
  const [form, setForm] = useState(formOf(null))
  const [busy, setBusy] = useState(false)
  const [err, setErr] = useState('')
  useEffect(() => { setForm(formOf(editing ? target : null)); setErr('') }, [target]) // eslint-disable-line react-hooks/exhaustive-deps
  const set = (k) => (e) => setForm((f) => ({ ...f, [k]: e && e.target ? e.target.value : e }))

  const save = async () => {
    const problem = check(form, editing)
    if (problem) return setErr(problem)
    setErr(''); setBusy(true)
    try {
      const body = toInput(form)
      const out = editing ? await api.update(target.username, body) : await api.create(body)
      onDone(editing ? `changed ${out.username}` : `added ${out.username}`)
    } catch (e) {
      setErr(errText(e))
    } finally {
      setBusy(false)
    }
  }

  const defaultScope = info ? info.login_scope.replace('{user}', form.username || '<username>') : 'openid'
  return (
    <TerminalDialog isOpen={!!target} onClose={onClose} title={editing ? `Edit ${target.username}` : 'Add a user'} width="min(92vw, 40rem)">
      <div className="flex flex-col gap-4">
        {editing && target.in_seed && (
          <p className={`m-0 ${muted}`}>This user is in the seed. The provider writes the seed over it on its next start, so a change here lasts until then. Export the users and put them in the seed to keep it.</p>
        )}
        <div className="grid grid-cols-2 gap-3 max-sm:grid-cols-1">
          <Field title="Username" hint={editing ? 'A user is not renamed: remove it and add another.' : 'Lower case: a-z, 0-9, ".", "_", "-".'}>
            <TerminalInput value={form.username} onChange={set('username')} disabled={editing} placeholder="ana" />
          </Field>
          <Field title="Email" hint="The id_token's email; email_verified is always true.">
            <TerminalInput value={form.email} onChange={set('email')} placeholder="ana@example.test" />
          </Field>
          <Field title="Password" hint={editing ? 'Leave empty to keep the password.' : '8 to 72 bytes.'}>
            <TerminalInput type="password" value={form.password} onChange={set('password')} placeholder={editing ? 'unchanged' : ''} />
          </Field>
          <Field title="Subject (sub)" hint={editing ? `Empty: ${target.sub}` : 'Empty: derived from the username.'}>
            <TerminalInput value={form.subject} onChange={set('subject')} placeholder="derived" />
          </Field>
          <Field title="First name"><TerminalInput value={form.given_name} onChange={set('given_name')} /></Field>
          <Field title="Last name"><TerminalInput value={form.family_name} onChange={set('family_name')} /></Field>
          <Field title="Scope" hint={`Empty: "${defaultScope}".`} className="col-span-2 max-sm:col-span-1">
            <TerminalInput value={form.scope} onChange={set('scope')} placeholder="openid statefs:demo:ana:active" />
          </Field>
          <Field title="Firm"><TerminalInput value={form.firm} onChange={set('firm')} /></Field>
          <div />
          <Field title="Groups" className="col-span-2 max-sm:col-span-1" hint="Empty: no groups claim.">
            <TerminalTagField selectedTags={form.groups} onTagsChange={set('groups')} allowCustomTags placeholder="statefs-read, then Enter" />
          </Field>
          <Field title="Extra claims" className="col-span-2 max-sm:col-span-1" hint="name=value, one per tag. Strings only.">
            <TerminalTagField selectedTags={form.claims} onTagsChange={set('claims')} allowCustomTags placeholder="team=core, then Enter" />
          </Field>
        </div>
        <ErrorLine error={err} />
        <DialogActions onCancel={onClose} onOk={save} ok={busy ? 'Saving…' : editing ? 'Save' : 'Add user'} disabled={busy} />
      </div>
    </TerminalDialog>
  )
}

// ConfirmDialog asks once before a change that cannot be undone.
export function ConfirmDialog({ open, title, children, ok, onClose, onConfirm }) {
  const [busy, setBusy] = useState(false)
  const [err, setErr] = useState('')
  useEffect(() => { setErr('') }, [open])
  const go = async () => {
    setBusy(true); setErr('')
    try {
      await onConfirm()
    } catch (e) {
      setErr(errText(e))
    } finally {
      setBusy(false)
    }
  }

  return (
    <TerminalDialog isOpen={open} onClose={onClose} title={title}>
      <div className="flex flex-col gap-3">
        <div className={muted}>{children}</div>
        <ErrorLine error={err} />
        <DialogActions onCancel={onClose} onOk={go} ok={busy ? 'Working…' : ok} disabled={busy} danger />
      </div>
    </TerminalDialog>
  )
}

// TokenDialog signs a test id_token for a user and shows it once.
export function TokenDialog({ user, onClose, onDone }) {
  const [out, setOut] = useState(null)
  const [err, setErr] = useState('')
  useEffect(() => {
    setOut(null); setErr('')
    if (!user) return
    api.testToken(user.username).then((o) => { setOut(o); onDone(`signed a test id_token for ${user.username}`) }).catch((e) => setErr(errText(e)))
  }, [user]) // eslint-disable-line react-hooks/exhaustive-deps

  return (
    <TerminalDialog isOpen={!!user} onClose={onClose} title={user ? `Test id_token for ${user.username}` : ''} width="min(92vw, 40rem)">
      <div className="flex flex-col gap-3">
        <p className={`m-0 ${muted}`}>
          LOCAL DEVELOPMENT ONLY. This token is signed: the directory accepts it while it lasts. Copy it now; it is not shown again and the
          provider does not keep it.
        </p>
        <ErrorLine error={err} />
        {out && (
          <>
            <TerminalSecretReveal value={out.id_token} label="id_token" note={`Expires in ${Math.round(out.expires_in / 60)} minutes.`} onDone={onClose} doneLabel="I copied it" />
            <ClaimsTable claims={out.claims} />
          </>
        )}
      </div>
    </TerminalDialog>
  )
}

// ClaimsDialog shows one activity entry: its decoded claims.
export function ClaimsDialog({ entry, onClose }) {
  return (
    <TerminalDialog isOpen={!!entry} onClose={onClose} title="Decoded claims" width="min(92vw, 40rem)">
      <div className="flex flex-col gap-3">
        <p className={`m-0 ${muted}`}>The claims of the id_token issued. The provider keeps no token, so none is shown.</p>
        {entry && <ClaimsTable claims={entry.claims} />}
        <div className="flex justify-end"><TerminalButton size="small" variant="ghost" onClick={onClose}>Close</TerminalButton></div>
      </div>
    </TerminalDialog>
  )
}

// ExportDialog says what to do with the seed.json just downloaded.
export function ExportDialog({ open, count, onClose }) {
  return (
    <TerminalDialog isOpen={open} onClose={onClose} title="seed.json downloaded" width="min(92vw, 36rem)">
      <div className={`flex flex-col gap-3 ${muted}`}>
        <p className="m-0">The file holds {count} user{count === 1 ? '' : 's'}. Each password is a bcrypt hash (password_hash), never the password.</p>
        <p className="m-0">To keep these users when the kind cluster is made again, run <code>STATEFS_DEMO_IDP_SEED=seed.json deploy/kind/up.sh idp</code>. Or put the file's users under <code>devIdp.seedUsers</code> in your chart values.</p>
        <p className="m-0">To run the provider by hand with them, pass <code>-seed seed.json</code>.</p>
        <div className="flex justify-end"><TerminalButton size="small" onClick={onClose}>Done</TerminalButton></div>
      </div>
    </TerminalDialog>
  )
}
