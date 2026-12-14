// PluginConnect — a person connects their user in a plugin's tool (a Slack
// user) to their own member of this organization. They come here from the
// plugin's private link (<home>/plugins/<name>/connect#code=…); App holds
// the code across the sign-in (lib/pluginPeople.js).
//
// What it does:
//   1. finds the configured plugin with that name and a connect action;
//   2. enters the organization the link names, once, when it is not the
//      one this token is for (a held credential does it; after a page load
//      there is none, and the person signs in again, the link kept), then
//      asks the plugin who the code is for (lookup). An answer for another
//      organization is refused, never a second switch;
//   3. shows only what the plugin answered, and calls confirm only on the
//      person's click. The person's own token says who they are: home
//      sends no member name.
// The code is dropped once it is used, refused as expired, or cancelled.
import { useEffect, useState } from 'react'
import { TerminalButton } from '@quantumwake/terminal-ux-components'
import { api, session } from '../api'
import { pluginEntries } from '../lib/config'
import * as P from '../lib/plugins'
import * as People from '../lib/pluginPeople'
import { Card } from '../auth/SignIn'
import { ErrorLine, muted } from '../ui/bits'

const words = People.peopleWords

// findPlugin: the configured plugin with this name that offers connect,
// or {failed} when it was not found and a description could not be read
// (the service may be down for a moment: a new try can find it).
async function findPlugin(config, name) {
  let failed = null
  for (const e of pluginEntries(config?.plugins)) {
    let d
    try { d = await P.describe(api, e.url) } catch (err) { failed = err || new Error('unreadable'); continue }
    if (d.name === name && d.people?.connect) return { url: e.url, d }
  }
  return { failed }
}

// failure: the error view; `retry` when a new try of the same link can work.
const failure = (text, e) => ({ is: 'error', text, retry: !!e && !People.isTerminal(e) && e.status !== 403 })

export default function PluginConnect({ config, plugin, onLeave, onEnter, onSignIn }) {
  const [view, setView] = useState({ is: 'loading' })
  const [busy, setBusy] = useState(false)
  const [round, setRound] = useState(0) // Try again
  // The link is read once, when the card opens: it is dropped from the tab
  // once used, and the card must not lose it while it shows the result.
  const [link] = useState(() => { const h = People.heldConnect(); return h && h.plugin === plugin ? h : null })
  const code = link?.code || ''

  useEffect(() => {
    if (!code) { setView({ is: 'none' }); return undefined }
    let live = true
    ;(async () => {
      const tenant = session.tenant()
      // The link names the organization: enter it before lookup, once.
      // `org` only chooses; the plugin checks the token, and the card
      // shows the organization lookup answers.
      if (link.org && link.org !== tenant) {
        if (People.heldConnect()?.tried === link.org) return setView(failure(People.CONNECT_ERRORS.wrong_tenant))
        if (!session.canEnter()) return setView({ is: 'signin' })
        setView({ is: 'loading', text: 'Opening the organization of this link…' })
        // `tried` is written only once the enter worked: a failed or
        // interrupted enter (a reload, a second effect run) can be tried
        // again, and the card that opens in the entered organization reads it.
        try { await onEnter(link.org); People.markTried(link.org) } catch (e) {
          if (!live) return
          if (e?.status === 403) return setView(failure('This link is for an organization that you are not a member of.'))
          if (e?.status === 401) return setView({ is: 'signin' })
          setView(failure(words(null, e), e))
        }
        return // entered: the card opens again in that organization
      }
      const found = await findPlugin(config, plugin)
      if (!live) return
      if (!found.d) {
        if (found.failed) return setView(failure(P.errorWords(null, found.failed), found.failed))
        return setView(failure(`This console has no plugin named ${plugin} that connects people.`))
      }
      try {
        const c = await People.lookupConnect(found.d, found.url, code, { api })
        if (!live) return
        if (c.organization !== tenant) return setView(failure(People.CONNECT_ERRORS.wrong_tenant))
        setView({ is: 'card', card: c, ...found })
      } catch (e) {
        if (!live) return
        if (e?.code === 'code_expired') People.clearConnect()
        setView(failure(words(found.d, e), e))
      }
    })()
    return () => { live = false }
  }, [code, plugin, round]) // eslint-disable-line react-hooks/exhaustive-deps

  const cancel = () => { People.clearConnect(); onLeave() }
  const connect = async () => {
    setBusy(true)
    try {
      const out = await People.confirmConnect(view.d, view.url, code, { api })
      People.clearConnect()
      setView({ ...view, is: 'done', member: out.member || view.card.member })
    } catch (e) {
      if (e?.code === 'code_expired') People.clearConnect()
      // A temporary failure (rate_limited, the network) keeps Connect.
      setView({ ...view, is: 'failed', text: words(view.d, e), final: People.isTerminal(e) })
    } finally { setBusy(false) }
  }

  const title = view.d ? `Connect ${view.d.title}` : 'Connect'
  const leave = <TerminalButton size="small" variant="ghost" onClick={cancel}>Go to my organization</TerminalButton>
  if (view.is === 'loading') return <Card product={config.product} title={title}><p className={`m-0 text-center ${muted}`} role="status">{view.text || 'Reading the link…'}</p></Card>
  if (view.is === 'none') {
    return (
      <Card product={config.product} title={title} subtitle="There is no connect link to use here.">
        <div className="grid gap-4">
          <p className={`m-0 ${muted}`}>The link was used, is older than 10 minutes, or was opened in another tab. In Slack, type /statefs connect again.</p>
          <div>{leave}</div>
        </div>
      </Card>
    )
  }
  if (view.is === 'signin') {
    return (
      <Card product={config.product} title={title} subtitle="This link is for another organization.">
        <div className="grid gap-4">
          <p className={`m-0 ${muted}`}>Sign in again and choose the organization of that Slack workspace. The link is kept for 10 minutes.</p>
          <div className="flex flex-wrap gap-3"><TerminalButton size="small" onClick={onSignIn}>Sign in again</TerminalButton>{leave}</div>
        </div>
      </Card>
    )
  }
  if (view.is === 'error') {
    return (
      <Card product={config.product} title={title}>
        <div className="grid gap-4">
          <ErrorLine error={view.text} />
          <div className="flex flex-wrap gap-3">{view.retry && <TerminalButton size="small" onClick={() => { setView({ is: 'loading' }); setRound((r) => r + 1) }}>Try again</TerminalButton>}{leave}</div>
        </div>
      </Card>
    )
  }

  const c = view.card
  const user = <><strong>{c.name || c.slack_user}</strong> (<span className="font-mono">{c.slack_user}</span>{c.team_name ? `, ${c.team_name}` : ''})</>
  if (view.is === 'done') {
    return (
      <Card product={config.product} title="Connected" subtitle={`${view.d.title} can now tell who you are.`}>
        <div className="grid gap-4">
          <p className="m-0 text-[15px] leading-relaxed text-studio-text">The user {user} is connected to your account <strong>{view.member}</strong> in <strong>{c.organization}</strong>.</p>
          <p className={`m-0 ${muted}`}>An admin decides, on each channel, whether you can talk to agents there. To undo this, type /statefs disconnect in Slack.</p>
          <div><TerminalButton size="small" onClick={onLeave}>Go to my organization</TerminalButton></div>
        </div>
      </Card>
    )
  }
  return (
    <Card product={config.product} title={title} subtitle="Check that this is you. Only connect a user that is yours.">
      <div className="grid gap-4">
        <p className="m-0 text-[15px] leading-relaxed text-studio-text">Connect the {view.d.title} user {user} to your account <strong>{c.member}</strong> in <strong>{c.organization}</strong>?</p>
        <p className={`m-0 ${muted}`}>If someone sent you this link, do not connect: they could then act as you in {view.d.title}.</p>
        {view.is === 'failed' && <ErrorLine error={view.text} />}
        <div className="flex flex-wrap items-center gap-3">
          <TerminalButton size="small" disabled={busy || (view.is === 'failed' && view.final)} onClick={connect}>Connect</TerminalButton>
          <TerminalButton size="small" variant="ghost" disabled={busy} onClick={cancel}>Cancel</TerminalButton>
          {busy && <span className={muted} role="status">Connecting…</span>}
        </div>
      </div>
    </Card>
  )
}
