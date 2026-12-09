// SignIn — the front door. Three ways in, all exchanged at /auth/token
// for a short-lived acting token:
//   • the identity provider ("Sign in with SSO", sso.js) when the runtime
//     config names one — the person's ACCOUNT (RFC-0031): organizations,
//     create one, join with an invitation;
//   • a username + password (an organization's admin, or anyone given one);
//   • an API key.
// Where they show (`keys`: the route is /signin/key):
//   /signin, identity provider configured  → the provider's button only
//   /signin, none configured               → password and API key
//   /signin/key                            → password and API key, always
// The front page never links to /signin/key: it is the operator's door
// (put it behind basic auth if you like). An application's tenant refuses
// a password or key either way (403 application_tenant).
// Several organizations and none named → pick one here.
import { useState } from 'react'
import { TerminalButton, TerminalInput, TerminalSelect, ThemeSwitch, TopMenu } from '@quantumwake/terminal-ux-components'
import { api, session, ChooseTenant } from '../api'
import * as sso from '../sso'
import { Field, muted, errText } from '../ui/bits'

// FrontBar: the top bar of the screens outside an organization, as App
// v2's join screen draws it — the brand at the left; at the right the
// theme, who is signed in (their email in mono), and the screen's quiet
// actions (sign out).
function FrontBar({ product, who, actions }) {
  const name = product.name || 'statefs'
  return (
    <TopMenu size="large" brand={{ mark: name.slice(0, 1).toUpperCase(), name }}
      trailing={(
        <div className="flex items-center gap-3 text-[13px] text-studio-faint">
          <ThemeSwitch />
          {who && <span className="hidden truncate sm:inline">Signed in as <span className="font-mono text-studio-text">{who}</span></span>}
          {actions}
        </div>
      )} />
  )
}

// Card: the screens outside an organization (sign in, the account,
// waiting), laid out as App v2's "Where do you work?": the bar, then a
// centred title and sentence, then the content. Narrow content (`wide`
// false) sits in one panel; wide content (the account's cards) sits on the
// ground. `footer` holds the screen's quiet actions (sign out), drawn in
// the bar.
export function Card({ product, title, subtitle, who, children, footer = null, wide = false, widest = false }) {
  const width = widest ? 'max-w-4xl' : wide ? 'max-w-2xl' : 'max-w-md'
  return (
    <div className="flex min-h-full flex-col">
      <FrontBar product={product} who={who} actions={footer} />
      <main className="flex flex-1 items-start justify-center px-4 pb-16 pt-14 max-sm:pt-8">
        <div className={`flex w-full ${width} flex-col gap-6`}>
          {(title || subtitle) && (
            <div className="flex flex-col items-center gap-2 text-center">
              {title && <h1 className="m-0 text-[30px] font-semibold leading-tight text-studio-text max-sm:text-2xl">{title}</h1>}
              {subtitle && <p className="m-0 max-w-xl break-words text-[15px] leading-relaxed text-studio-muted">{subtitle}</p>}
            </div>
          )}
          {wide || widest ? children : <div className="border border-studio-line bg-studio-panel p-6 max-sm:p-4">{children}</div>}
        </div>
      </main>
    </div>
  )
}

export default function SignIn({ config, choices: initialChoices, error: initialError, onIn, joining = false, keys = false }) {
  const [mode, setMode] = useState('login')
  const [u, setU] = useState('')
  const [p, setP] = useState('')
  const [key, setKey] = useState('')
  const [choices, setChoices] = useState(initialChoices || null)
  const [tenant, setTenant] = useState((initialChoices && initialChoices[0]) || '')
  const [err, setErr] = useState(initialError || '')
  // pending: the credential the chooser re-presents (an SSO id_token has
  // no form fields to re-read). Only a "choose" answer keeps it; any other
  // failure, or editing the form, drops it.
  const [pending, setPending] = useState(initialChoices ? { id_token: session.idToken() } : null)
  const [busy, setBusy] = useState(false)
  const oidc = config.oidc

  const attempt = async (credential, t) => {
    setBusy(true)
    try {
      await api.signIn(credential, t)
      onIn({ to: 'org', tenant: session.tenant() })
    } catch (e) {
      if (e instanceof ChooseTenant) { setPending(credential); setChoices(e.memberships); setTenant(e.memberships[0]); return }
      setPending(null)
      setErr(errText(e))
    } finally { setBusy(false) }
  }

  const editing = (set) => (v) => { setPending(null); set(v) }

  const submit = () => {
    setErr('')
    const typed = mode === 'key' ? { api_key: key.trim() } : { username: u.trim(), password: p }
    return attempt(pending || typed, tenant)
  }

  const signInWithSSO = async () => {
    setErr(''); setPending(null); setBusy(true)
    try { await sso.start(oidc) } catch (e) { setBusy(false); setErr(errText(e)) }
  }

  // showSSO / showForms: exactly one of the two on any one screen.
  const showSSO = !!oidc && !keys
  const showForms = !joining && !showSSO
  const ssoButton = showSSO && (
    <TerminalButton className="w-full" disabled={busy} onClick={signInWithSSO}>{oidc.label || 'Sign in with SSO'}</TerminalButton>
  )

  const product = config.product.name || 'statefs'
  const title = joining ? 'You were invited' : keys && oidc ? 'Sign in with a password or key' : `Sign in to ${product}`
  return (
    <Card product={config.product} title={title}
      subtitle={joining ? 'Sign in — or sign up at your identity provider — to accept the invitation.' : config.product.tagline || 'Your organizations, their members, keys and namespaces.'}>
      {ssoButton && (
        <div className="grid gap-3">
          {ssoButton}
          <p className={`m-0 ${muted}`}>{busy && !pending ? 'Signing you in…' : 'Your own account: your organizations, create one, or join with an invitation. The same account comes back as the same person.'}</p>
        </div>
      )}
      {showForms && (
        <>
          <div className="mb-3 flex gap-1 border-b border-studio-line text-[13px]" role="tablist">
            {['login', 'key'].map((m) => (
              <button key={m} role="tab" aria-selected={mode === m} onClick={() => editing(setMode)(m)}
                className={`-mb-px border-b-2 px-3 py-2 ${mode === m ? 'border-studio-accent text-studio-text' : 'border-transparent text-studio-faint hover:text-studio-text'}`}>{m === 'login' ? 'Username' : 'API key'}</button>
            ))}
          </div>
          {mode === 'login' ? (
            <div className="grid gap-3">
              <Field title="Username"><TerminalInput placeholder="username" value={u} onChange={(e) => editing(setU)(e.target.value)} /></Field>
              <Field title="Password"><TerminalInput type="password" placeholder="password" value={p} onChange={(e) => editing(setP)(e.target.value)} onKeyDown={(e) => e.key === 'Enter' && submit()} /></Field>
            </div>
          ) : (
            <Field title="API key"><TerminalInput placeholder="sk_…" value={key} onChange={(e) => editing(setKey)(e.target.value)} onKeyDown={(e) => e.key === 'Enter' && submit()} /></Field>
          )}
        </>
      )}
      {choices && (
        <Field title="You belong to several organizations — act in" className="mt-4">
          <TerminalSelect value={tenant} options={choices} onChange={setTenant} />
        </Field>
      )}
      {err && <div className="mt-3 text-[13px] text-studio-danger" role="alert">{err}</div>}
      {(showForms || choices) && <TerminalButton variant="primary" className="mt-5 w-full" disabled={busy} onClick={submit}>{choices ? 'Continue' : 'Sign in'}</TerminalButton>}
      <p className={`mb-0 mt-4 ${muted}`}>Your credential is exchanged for a short-lived token; it never rides ordinary requests.</p>
    </Card>
  )
}
