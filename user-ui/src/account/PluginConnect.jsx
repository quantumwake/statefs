// PluginConnect — a person connects their user in a plugin's tool (a Slack
// user) to their own member of this organization. They come here from the
// plugin's private link (<home>/plugins/<name>/connect#code=…); App holds
// the code across the sign-in (lib/pluginPeople.js).
//
// What it does:
//   1. finds the configured plugin with that name and a connect action;
//   2. asks the plugin who the code is for (lookup). The answer names the
//      organization; when it is not the one this token is for, the person
//      enters it once (they must be a member of it) and the card is read
//      again;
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

// One try to enter each organization a code names, per page load: a
// plugin that keeps naming another organization cannot loop the page.
const entered = new Set()

const words = People.peopleWords

// findPlugin: the configured plugin with this name that offers connect.
async function findPlugin(config, name) {
  for (const e of pluginEntries(config?.plugins)) {
    let d
    try { d = await P.describe(api, e.url) } catch { continue }
    if (d.name === name && d.people?.connect) return { url: e.url, d }
  }
  return null
}

export default function PluginConnect({ config, plugin, onLeave, onEnter }) {
  const [view, setView] = useState({ is: 'loading' })
  const [busy, setBusy] = useState(false)
  // The code is read once, when the card opens: it is dropped from the tab
  // once used, and the card must not lose it while it shows the result.
  const [code] = useState(() => { const h = People.heldConnect(); return h && h.plugin === plugin ? h.code : '' })

  useEffect(() => {
    if (!code) { setView({ is: 'none' }); return undefined }
    let live = true
    ;(async () => {
      const found = await findPlugin(config, plugin)
      if (!live) return
      if (!found) return setView({ is: 'error', text: `This console has no plugin named ${plugin} that connects people.` })
      try {
        const c = await People.lookupConnect(found.d, found.url, code, { api })
        if (!live) return
        const tenant = session.tenant()
        if (c.organization !== tenant) {
          if (entered.has(c.organization)) return setView({ is: 'error', text: People.CONNECT_ERRORS.wrong_tenant })
          entered.add(c.organization)
          setView({ is: 'loading', text: `Opening ${c.organization}…` })
          try { await onEnter(c.organization) } catch { if (live) setView({ is: 'error', text: `This link is for the organization ${c.organization}, and you are not a member of it.` }) }
          return
        }
        setView({ is: 'card', card: c, ...found })
      } catch (e) {
        if (!live) return
        if (e?.code === 'code_expired') People.clearConnect()
        setView({ is: 'error', text: words(found.d, e) })
      }
    })()
    return () => { live = false }
  }, [code, plugin]) // eslint-disable-line react-hooks/exhaustive-deps

  const cancel = () => { People.clearConnect(); onLeave() }
  const connect = async () => {
    setBusy(true)
    try {
      const out = await People.confirmConnect(view.d, view.url, code, { api })
      People.clearConnect()
      setView({ ...view, is: 'done', member: out.member || view.card.member })
    } catch (e) {
      if (e?.code === 'code_expired') People.clearConnect()
      setView({ ...view, is: 'failed', text: words(view.d, e) })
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
  if (view.is === 'error') return <Card product={config.product} title={title}><div className="grid gap-4"><ErrorLine error={view.text} /><div>{leave}</div></div></Card>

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
          <TerminalButton size="small" disabled={busy || view.is === 'failed'} onClick={connect}>Connect</TerminalButton>
          <TerminalButton size="small" variant="ghost" disabled={busy} onClick={cancel}>Cancel</TerminalButton>
          {busy && <span className={muted} role="status">Connecting…</span>}
        </div>
      </div>
    </Card>
  )
}
