// The statefs user console (RFC-0011 §6a; accounts RFC-0031) — one app
// for a person and the organizations (tenants) they belong to:
//
//   /signin        sign in: the identity provider when one is configured,
//                  otherwise password or API key
//   /signin/key    sign in with a password or API key (never linked from
//                  /signin when the identity provider is on)
//   /sso/callback  back from the identity provider → the directory redeems
//                  the code (POST /auth/oidc/code) → ensure the account →
//                  an invitation waiting? redeem it → one organization?
//                  enter it → otherwise the account screen
//   /join#<token>  an invitation link: sign in (or sign up), then redeem
//   /plugins/<name>/connect#code=<code>
//                  a plugin's connect link (a Slack user to this person's
//                  member): the code is held across the sign-in, then the
//                  person confirms (account/PluginConnect.jsx)
//   /account       organizations: open, create, join, leave
//   /o/<org>/…     inside one organization (OrgShell)
//
// The organization's screens are mounted KEYED BY THE ORGANIZATION and
// the data cache is dropped on every switch and sign-out (lib/cache.js):
// nothing read in one organization is ever shown in another.
import { useCallback, useEffect, useState } from 'react'
import { ThemeProvider, defaultTheme, TerminalContainer } from '@quantumwake/terminal-ux-components'
import { api, session, signOut, onSessionEnd, movedAway } from './api'
import * as sso from './sso'
import { captureReturn, heldReturn } from './lib/plugins'
import { connectLink, holdConnect, heldConnect, connectPath } from './lib/pluginPeople'
import { load as loadConfig, DEFAULTS } from './lib/config'
import { onClearing } from './lib/cache'
import { useRoute, navigate, orgPath } from './lib/router'
import { afterIdToken, holdJoin, pendingJoin, redeemAndEnter } from './auth/flow'
import SignIn, { Card } from './auth/SignIn'
import Account from './account/Account'
import OrgShell from './org/OrgShell'
import PluginConnect from './account/PluginConnect'
import Stopped from './ui/Stopped'
import { errText, muted } from './ui/bits'

// useActivity: the console's event log for this browser session — the header
// flashes the newest, the overview lists them. It belongs to ONE
// organization: a switch or a sign-out empties it.
function useActivity() {
  const [events, setEvents] = useState([])
  const [flash, setFlash] = useState(null)
  const log = useCallback((m) => {
    setEvents((e) => [{ at: new Date(), m }, ...e].slice(0, 50))
    setFlash(m); setTimeout(() => setFlash(null), 3500)
  }, [])
  useEffect(() => onClearing(() => { setEvents([]); setFlash(null) }), [])
  return { events, flash, log }
}

function Waiting({ config, children }) {
  return <Card product={config.product}><p className={`m-0 text-center ${muted}`}>{children}</p></Card>
}

// landing: where a signed-in person enters an organization: a plugin's
// connect card when its link is held, the Plugins page when a plugin's
// install just sent them back, else the overview.
const landing = (tenant) => {
  const c = heldConnect()
  if (c) return connectPath(c.plugin)
  return heldReturn() ? orgPath(tenant, 'plugins') : orgPath(tenant)
}

export default function App() {
  const [config, setConfig] = useState({ ...DEFAULTS, loaded: false })
  const route = useRoute()
  const [finishing, setFinishing] = useState(sso.isCallback())
  const [, setTick] = useState(0) // the session lives in api.js; bump to re-read it
  const [choices, setChoices] = useState(null)
  const [signInError, setSignInError] = useState('')
  const [accountNote, setAccountNote] = useState({})
  const activity = useActivity()

  // Back from a plugin's install (?plugin=…&finish=… or &result=…): hold it and take the
  // query out of the address; the Plugins page shows it (lib/plugins.js).
  // Declared first, so it runs before the effects that route.
  useEffect(() => { captureReturn() }, [])

  useEffect(() => { loadConfig().then((c) => setConfig({ ...c, loaded: true })) }, [])
  useEffect(() => onSessionEnd(() => { setTick((t) => t + 1); navigate('/signin', { replace: true }) }), [])

  // apply routes a sign-in outcome (auth/flow.js).
  const apply = useCallback((out) => {
    setTick((t) => t + 1)
    if (out.to === 'org') return navigate(landing(out.tenant || session.tenant()), { replace: true })
    if (out.to === 'choose') { setChoices(out.memberships); return navigate('/signin', { replace: true }) }
    setAccountNote({ notice: out.notice || '', error: out.error || '' })
    return navigate('/account', { replace: true })
  }, [])

  // Back from the identity provider.
  useEffect(() => {
    if (!finishing) return
    Promise.all([sso.finish(), loadConfig()])
      .then(([signedIn, c]) => afterIdToken(signedIn.idToken, { configTenant: c.oidc?.tenant || '', exchanged: signedIn.exchanged }))
      .then(apply)
      .catch((e) => { setSignInError(errText(e)); navigate('/signin', { replace: true }) })
      .finally(() => setFinishing(false))
  }, []) // eslint-disable-line react-hooks/exhaustive-deps

  // An invitation link: keep the token for the sign-in round trip and
  // take it out of the address bar at once.
  useEffect(() => {
    if (route.name !== 'join') return
    const token = window.location.hash.replace(/^#/, '')
    if (token) { holdJoin(token); window.history.replaceState(null, '', '/join') }
    if (session.hasAccount() && pendingJoin()) redeemAndEnter(pendingJoin()).then(apply)
  }, [route.name, apply])

  // A plugin's connect link: hold the code for the sign-in round trip and
  // take it out of the address bar at once.
  // A link pasted into a tab already on this page changes only the
  // fragment: hashchange catches it, and the card opens again for it.
  const [linkRound, setLinkRound] = useState(0)
  useEffect(() => {
    if (route.name !== 'connect') return undefined
    const take = () => {
      const { code, org } = connectLink(window.location.hash)
      if (code) { holdConnect({ plugin: route.plugin, code, org }); setLinkRound((n) => n + 1) }
      if (window.location.hash) window.history.replaceState(null, '', connectPath(route.plugin))
    }
    take()
    window.addEventListener('hashchange', take)
    return () => window.removeEventListener('hashchange', take)
  }, [route.name, route.plugin])

  const out = useCallback(() => { signOut(); setChoices(null); setTick((t) => t + 1); navigate('/signin') }, [])
  const switchTo = useCallback(async (tenant) => {
    try { await api.switchTenant(tenant); setTick((t) => t + 1); navigate(orgPath(tenant)) } catch (e) { if (!movedAway(e)) activity.log('switch failed: ' + errText(e)) }
  }, [activity])
  // enterFor: into the organization a plugin's connect link names (the
  // connect card reads the link again there).
  const enterFor = useCallback(async (tenant) => { await api.enter(tenant); setTick((t) => t + 1) }, [])
  // signInFor: sign in again for a held connect link (no credential is
  // held after a page load): sign-out drops the link, so it is held again.
  const signInFor = useCallback(() => {
    const h = heldConnect()
    signOut(); setChoices(null)
    if (h) holdConnect({ plugin: h.plugin, code: h.code, org: h.org })
    setTick((t) => t + 1); navigate('/signin')
  }, [])
  const toAccount = useCallback(() => { setAccountNote({}); navigate('/account') }, [])

  // leftOrg: the person left the organization that they are in. The page goes
  // first, then the token of the organization, which is worth nothing now. With
  // Back or Forward they can be in another one when the answer comes: they stay
  // there, with its token.
  const leftOrg = useCallback((slug) => {
    if (session.tenant() !== slug) return activity.log(`left ${slug}`)
    setAccountNote({ notice: `You left ${slug}.` }); navigate('/account')
    api.leaveActing(); setTick((t) => t + 1)
  }, [activity.log]) // eslint-disable-line react-hooks/exhaustive-deps

  // Inside an organization, the address names the organization: one the
  // token is not for is entered (when the credential is still held) or
  // corrected back to the token's own.
  const tenant = session.tenant()
  useEffect(() => {
    if (finishing || route.name !== 'org' || !session.active() || !tenant || route.org === tenant) return
    // Overtaken by a later switch or a sign-out: the address is theirs now.
    api.enter(route.org).then(() => setTick((t) => t + 1)).catch((e) => { if (!movedAway(e)) navigate(orgPath(tenant), { replace: true }) })
  }, [finishing, route.name, route.org, tenant])

  // Where an address with no organization goes.
  useEffect(() => {
    if (finishing) return
    if ((route.name === 'home' || route.name === 'signin') && session.active() && !choices) navigate(landing(session.tenant()), { replace: true })
    else if (route.name === 'home') navigate('/signin', { replace: true })
    else if ((route.name === 'org' || route.name === 'connect') && !session.active()) navigate('/signin', { replace: true })
    // A held connect link wins once the person is inside an organization,
    // however they got there (a choice, the account screen, a switch).
    else if (route.name === 'org' && session.active() && heldConnect()) navigate(connectPath(heldConnect().plugin), { replace: true })
  }, [finishing, route.name, choices])

  let screen
  if (!config.loaded || finishing) screen = <Waiting config={config}>{finishing ? 'Signing you in…' : 'Loading…'}</Waiting>
  else if (route.name === 'org' && session.active() && route.org === tenant) {
    screen = <OrgShell key={tenant} config={config} route={route} activity={activity} onSwitch={switchTo} onAccount={toAccount} onSignOut={out} onLeft={leftOrg} />
  } else if (route.name === 'account') {
    screen = <Account key={session.idToken() ? 'in' : 'out'} config={config} notice={accountNote.notice} error={accountNote.error} onOutcome={apply} onSignOut={out} />
  } else if (route.name === 'join') {
    screen = session.hasAccount()
      ? <Waiting config={config}>Joining…</Waiting>
      : config.oidc
        ? <SignIn config={config} joining onIn={apply} />
        : <Waiting config={config}>Invitations need an identity provider, and this installation has none configured.</Waiting>
  } else if (route.name === 'connect' && session.active()) {
    screen = <PluginConnect key={`${tenant}|${linkRound}`} config={config} plugin={route.plugin} onLeave={() => navigate(orgPath(session.tenant()), { replace: true })} onEnter={enterFor} onSignIn={signInFor} />
  } else if (route.name === 'org' || route.name === 'connect') screen = <Waiting config={config}>Opening the organization…</Waiting>
  else screen = <SignIn key={choices ? 'choose' : route.keys ? 'keys' : 'in'} keys={!!route.keys} config={config} choices={choices} error={signInError} onIn={(o) => { setChoices(null); apply(o) }} />

  return (
    // choice: the library's named themes (Graphite by default; the person
    // picks another from the status bar or the sign-in card). Only the
    // theme id is saved in the browser — never a token.
    <ThemeProvider theme={defaultTheme} choice={{ storageKey: 'statefs.console.theme', allowSystem: true }}>
      <TerminalContainer className="h-screen overflow-auto bg-studio-ground text-studio-text">
        {screen}
        <Stopped />
      </TerminalContainer>
    </ThemeProvider>
  )
}
