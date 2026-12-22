// Plugins — other tools that connect to this organization, drawn from the
// plugin services the console is configured with (config.plugins).
//
// The page holds no code of any one plugin. Each service describes itself
// (GET <url>/v1/plugin; lib/plugins.js, docs/user-console-plugins.md) and
// this page renders the description: the set-up steps and link, the
// settings (secrets as password fields), Connect, the state, the links
// between statefs channels and the plugin's own, Reconnect and Disconnect.
// It never loads code from a plugin (no iframe, no remote script): only
// text, fields and buttons, and the calls the description names.
//
// The acting token: the list reads only the public descriptions. The token
// goes to a plugin only when the admin opens its page (the state is read,
// and read again every 30 s while the page is visible) or acts on it.
//
// Secrets: held in this component's state only, sent once to the plugin,
// cleared the moment they are sent, never written to the activity log.
import { useCallback, useEffect, useLayoutEffect, useRef, useState } from 'react'
import { PanelGrid, ContentPanel, ListRow, ListRows, TerminalSelect, TerminalButton, TerminalInput, TerminalDialogConfirmation, Notice } from '@quantumwake/terminal-ux-components'
import { ArrowLeft, ArrowRight, ExternalLink, ChevronRight, ChevronDown, Plug, MessageSquare } from 'lucide-react'
import { api, session } from '../../api'
import { useResource, peek } from '../../lib/cache'
import { pluginEntries } from '../../lib/config'
import * as P from '../../lib/plugins'
import { inOneOrg } from '../../lib/oneOrg'
import { Page, Field, Tag, Empty, ErrorLine, Section, muted } from '../../ui/bits'
import { LinkPermissions, PeoplePanel } from './PluginPeople'
import * as People from '../../lib/pluginPeople'
import { useOpenRows, rowId } from '../../lib/openRows'
import * as Posts from '../../lib/pluginPosts'
import { LinkPosts } from './PluginPosts'

const hostOf = (u) => { try { return new URL(u).host } catch { return u } }
const descKey = (url) => 'plugin:' + url
const stateKey = (url) => 'plugin-state:' + url
const STATE_EVERY_MS = 30000

// useDescription: one plugin's public description (no token).
const useDescription = (url) => useResource(descKey(url), () => P.describe(api, url))

// Unavailable: a plugin whose description cannot be read. Its service is
// not deployed, is down, or this console may not call it. The plugin shows
// as Unavailable, with the reason in plain words and Retry, and offers no
// other action.
function Unavailable({ error, onRetry, busy }) {
  return (
    <div className="grid gap-2">
      <div className="flex flex-wrap items-center gap-3">
        <Tag tone="warn">Unavailable</Tag>
        <TerminalButton size="small" variant="ghost" disabled={busy} onClick={onRetry}>Retry</TerminalButton>
      </div>
      <ErrorLine error={`This plugin could not be read: ${P.errorWords(null, error)}`} />
    </div>
  )
}

// Later, the per-tenant gate (docs/user-console-plugins.md): a plugin that
// is not enabled for this tenant answers plugin_not_enabled. Today that
// error shows on the Status panel in its words (lib/plugins.js COMMON); a
// "Not enabled" tag in place of the connect panels goes here when the gate
// is built.

// useVisiblePoll runs fn every `ms` while the page is visible, and when it
// becomes visible again after at least `ms`. Never more often than `ms`.
function useVisiblePoll(fn, ms, on) {
  const ref = useRef(fn)
  ref.current = fn
  useEffect(() => {
    if (!on) return undefined
    let last = Date.now()
    const visible = () => document.visibilityState === 'visible'
    const run = () => { if (!visible() || Date.now() - last < ms - 50) return; last = Date.now(); ref.current() }
    const t = setInterval(run, ms)
    document.addEventListener('visibilitychange', run)
    return () => { clearInterval(t); document.removeEventListener('visibilitychange', run) }
  }, [on, ms])
}

// usePluginState: the state of an open plugin, read with the acting token
// when the page opens (fresh, not the last answer) and polled while visible.
function usePluginState(url, d) {
  const act = d?.state
  const key = act ? stateKey(url) : null
  const state = useResource(key, () => api.plugin.call(url, act.method, P.actionPath(act, { tenant: session.tenant() })))
  const { reload } = state
  useEffect(() => {
    const e = key ? peek(key) : null
    if (e && !e.loading) reload()
  }, [key]) // eslint-disable-line react-hooks/exhaustive-deps
  useVisiblePoll(reload, STATE_EVERY_MS, !!key)
  // readState: the state now, or the error that reading it raised.
  const readState = useCallback(async () => {
    if (!key) throw new P.StepError('This plugin does not report a state.', 'no_state', 'state')
    const v = await reload()
    if (v === undefined) throw peek(key)?.error || new P.StepError('The plugin state could not be read.', 'state_unreadable', 'state')
    return v
  }, [key, reload])
  return { state, reload, readState, known: !!d && (!act || (!state.error && state.data != null)) }
}

// The plugin's icon: a chat bubble for a chat tool, a plug otherwise.
const iconOf = (d) => (/slack|chat/i.test(`${d?.name || ''} ${d?.title || ''}`) ? MessageSquare : Plug)

// PluginDetails: what a plugin row shows when it is open: its state, the
// connect or reconnect that applies, and what it holds (people, links, the
// links that choose their types of posts). Its page, with the forms and the
// links, is one click deeper ("Open plugin"). The state is read with the acting
// token only now, when the row opens.
function PluginDetails({ entry, d, onOpen, log }) {
  const url = entry.url
  const { state, reload, known } = usePluginState(url, d)
  const answer = state.data
  const word = P.stateWord(d, P.stateOf(answer))
  const subject = P.subjectOf(d, answer)
  const down = known && word.word === 'disconnected'
  const up = known && !down
  const reason = answer?.reason ? P.reasonText(d, answer.reason, answer) : ''
  const canReconnect = up && !!d.reconnect && word.word !== 'connected' && word.word !== 'running'
  const links = Array.isArray(answer?.links) ? answer.links : []
  const withPosts = links.filter((it) => !!(typeof it?.conversation === 'string' && it.conversation) && Posts.canChoose(d, it)).length
  const [people, setPeople] = useState(null)
  const hasPeople = up && !!d.people?.list
  useEffect(() => {
    if (!hasPeople) return undefined
    let live = true
    People.listPeople(d, url, { api }).then((rows) => live && setPeople(rows.length), () => live && setPeople(null))
    return () => { live = false }
  }, [hasPeople, d, url])
  return (
    <div className="grid gap-3">
      <div className="grid gap-2 bg-studio-card px-4 py-3">
        {state.error ? (
          <div className="flex flex-wrap items-center gap-3">
            <ErrorLine error={P.errorWords(d, state.error)} />
            <TerminalButton size="small" variant="ghost" onClick={reload}>Retry</TerminalButton>
          </div>
        ) : !known ? <p className={`m-0 ${muted}`}>Reading its state…</p> : (
          <div className="flex flex-wrap items-center gap-x-3 gap-y-1">
            <Tag tone={word.tone}>{word.label}</Tag>
            {subject && <span className="text-[13px] text-studio-text">{subject}</span>}
            {(word.text || reason) && <span className={muted}>{word.text || reason}</span>}
          </div>
        )}
        {up && (
          <p className={`m-0 ${muted}`}>
            {[`${links.length} ${links.length === 1 ? 'link' : 'links'}`, withPosts > 0 && `${withPosts} choose their types of posts`, people !== null && `${people} ${people === 1 ? 'person' : 'people'}`].filter(Boolean).join(' · ')}
          </p>
        )}
      </div>
      <div className="flex flex-wrap items-start gap-3">
        {down && d.install && <Install d={d} entry={entry} log={log} />}
        {down && !d.install && d.connect && <TerminalButton size="small" onClick={onOpen}>Connect</TerminalButton>}
        {canReconnect && <TerminalButton size="small" variant="secondary" onClick={onOpen}>Reconnect</TerminalButton>}
        <TerminalButton size="small" variant="secondary" icon={<ArrowRight className="h-4 w-4" aria-hidden />} onClick={onOpen}>Open plugin</TerminalButton>
      </div>
    </div>
  )
}

// PluginRow: one plugin in the list. A click opens its summary under it. The
// quick Open button leads to its page too.
function PluginRow({ entry, onOpen, rows, routeId, log }) {
  const url = entry.url
  const desc = useDescription(url)
  const d = desc.data
  const Icon = iconOf(d)
  const ok = d && !desc.error
  const { add } = rows
  // a link names a plugin by its host or its name
  useEffect(() => { if (routeId && (hostOf(url) === routeId || d?.name === routeId)) add(url) }, [routeId, url, d?.name]) // eslint-disable-line react-hooks/exhaustive-deps
  return (
    <div className="grid gap-2">
      <ListRow id={rowId('plugin', hostOf(url))} leading={<Icon className="h-4 w-4" aria-hidden />} title={d ? d.title : 'Plugin'} subtitle={d ? d.description : (desc.error ? '' : 'Loading…')}
        meta={<span className="font-mono text-xs text-studio-quiet max-sm:hidden">{hostOf(url)}</span>}
        trailing={ok && <TerminalButton size="small" variant="secondary" icon={<ArrowRight className="h-4 w-4" aria-hidden />} onClick={onOpen} aria-label={`Open ${d?.title || 'plugin'}`}>Open</TerminalButton>}
        {...(ok ? { expanded: rows.open.has(url), onClick: () => rows.toggle(url), details: <PluginDetails entry={entry} d={d} onOpen={onOpen} log={log} /> } : {})} />
      {desc.error && <div className="px-4"><Unavailable error={desc.error} onRetry={desc.reload} busy={desc.loading} /></div>}
    </div>
  )
}

// SettingFields: one input per setting; a secret is a password field, and
// the browser is asked not to offer or keep it (autocomplete off).
function SettingFields({ fields, values, onChange, disabled }) {
  const box = useRef(null)
  useLayoutEffect(() => {
    box.current?.querySelectorAll('input[type="password"]').forEach((i) => i.setAttribute('autocomplete', 'off'))
  })
  return (
    <div ref={box} className="grid gap-3">
      {fields.map((f) => (
        <Field key={f.name} title={f.label}>
          <TerminalInput size="small" type={f.type === 'secret' ? 'password' : 'text'} name={f.name} value={values[f.name] || ''} disabled={disabled}
            onChange={(e) => onChange({ ...values, [f.name]: e.target.value })} />
          {f.help && <span className={muted}>{f.help}</span>}
        </Field>
      ))}
    </div>
  )
}

const STEP_WORDS = { member: 'Checking the member…', enroll: 'Making its key…', connect: 'Connecting…', reconnect: 'Reconnecting…', install: 'Starting…', redirect: 'Opening the sign-in page…' }
const stepWords = (s) => (Object.hasOwn(STEP_WORDS, s) ? STEP_WORDS[s] : '')

// useBusy: the step words of a running action. Reset on pageshow: a page
// the browser brings back from its cache (Back from the authorize page)
// must not stay busy.
function useBusy() {
  const [busy, setBusy] = useState('')
  useEffect(() => {
    const reset = () => setBusy('')
    window.addEventListener('pageshow', reset)
    return () => window.removeEventListener('pageshow', reset)
  }, [])
  return [busy, setBusy]
}

// useConfirmReuse: before an action reuses a member that already exists
// (one it did not just add), the admin confirms it. Answers the dialog to
// render and ask(name) → Promise<boolean>.
function useConfirmReuse(d) {
  const [asking, setAsking] = useState(null) // {name, answer}
  const ask = (name) => new Promise((answer) => setAsking({ name, answer }))
  const done = (yes) => { asking?.answer(yes); setAsking(null) }
  const dialog = (
    <TerminalDialogConfirmation isOpen={!!asking} onClose={() => done(false)} title="Use an existing member" acceptLabel="Use this member" acceptVariant="primary"
      content={asking ? `Use the existing member ${asking.name} for ${d.title}?` : ''} onCancel={() => done(false)} onAccept={() => done(true)} />
  )
  return [dialog, ask]
}

// Access: the secret fields and Connect / Reconnect.
function Access({ d, url, which, onDone, log, intro }) {
  const act = d[which]
  const fields = P.neededSettings(d, act)
  const [values, setValues] = useState({})
  const [busy, setBusy] = useBusy()
  const [err, setErr] = useState('')
  const [dialog, confirmReuse] = useConfirmReuse(d)
  const go = async () => {
    const bad = P.invalidField(fields, values)
    if (bad) return setErr(bad)
    setErr('')
    setBusy(STEP_WORDS.member)
    try {
      const tenant = session.tenant()
      await inOneOrg(`Connecting ${d.title}`, (a) => P.runAction(d, which, url, values, {
        api: a, tenant, confirmReuse,
        onStep: (s) => setBusy(stepWords(s)),
        onSent: () => setValues({}), // the secrets are used: gone from the screen
      }), { plugin: `${d.title} took the new connection` })
      log(`${d.title}: ${act.label.toLowerCase() || which} done`)
      onDone()
    } catch (e) {
      setErr(P.errorWords(d, e))
      if (!(e instanceof P.StepError)) onDone() // the plugin may have changed state
    } finally { setBusy('') }
  }
  return (
    <div className="grid gap-3 px-4 py-3">
      {intro}
      <SettingFields fields={fields} values={values} onChange={setValues} disabled={!!busy} />
      <ErrorLine error={err} />
      <div className="flex items-center gap-3">
        <TerminalButton size="small" disabled={!!busy} onClick={go}>{act.label || which}</TerminalButton>
        {busy && <span className={muted} role="status">{busy}</span>}
      </div>
      {dialog}
    </div>
  )
}

// Install: the plugin's redirect action ("Add to Slack"). The same member
// steps as connect, the plugin's call, then the top window goes to the
// address the plugin answered, only on an origin the operator allows.
function Install({ d, entry, log }) {
  const act = d.install
  const [busy, setBusy] = useBusy()
  const [err, setErr] = useState('')
  const [dialog, confirmReuse] = useConfirmReuse(d)
  const go = async () => {
    setErr('')
    setBusy(STEP_WORDS.member)
    try {
      const tenant = session.tenant()
      await inOneOrg(`Installing ${d.title}`, (a, stay) => P.runInstall(d, entry.url, { api: a, stay, tenant, confirmReuse, redirectOrigins: entry.redirectOrigins, onStep: (s) => setBusy(stepWords(s)), navigate: (u) => P.nav.to(u) }), { plugin: `${d.title} started the install` })
      log(`${d.title}: install started`)
    } catch (e) { setErr(P.errorWords(d, e)); setBusy('') }
  }
  return (
    <div className="grid gap-3 px-4 py-3">
      <ErrorLine error={err} />
      <div className="flex items-center gap-3">
        <TerminalButton size="small" disabled={!!busy} onClick={go}>{act.label || 'Install'}</TerminalButton>
        {busy && <span className={muted} role="status">{busy}</span>}
      </div>
      {dialog}
    </div>
  )
}

// Advanced: the bring-your-own way, collapsed under its label.
function Advanced({ d, children }) {
  const [open, setOpen] = useState(false)
  const Icon = open ? ChevronDown : ChevronRight
  return (
    <div className="border-t border-studio-rule">
      <button type="button" aria-expanded={open} onClick={() => setOpen(!open)}
        className="flex w-full items-center gap-2 bg-transparent px-4 py-3 text-left text-[13px] text-studio-text hover:underline">
        <Icon className="h-4 w-4" aria-hidden />{d.advanced.label}
      </button>
      {open && children}
    </div>
  )
}

// One settle per return, even when the page mounts twice.
const settling = new Map()

// Settle: the end of an install the plugin sent back (lib/plugins.js
// settleReturn): the finish call, then the state read. It says
// "Finished" only when the state confirms it.
function Settle({ d, url, ret, readState, onDone }) {
  const [out, setOut] = useState(null)
  useEffect(() => {
    const k = `${url}|${ret.finish || ''}|${ret.result || ''}|${ret.code || ''}`
    if (!settling.has(k)) {
      const tenant = session.tenant()
      settling.set(k, inOneOrg(`Finishing the install of ${d.title}`, (a) => P.settleReturn(d, url, ret, { api: a, tenant, readState }), { plugin: `${d.title} finished the install` })
        .catch((e) => ({ tone: 'bad', connected: false, text: P.errorWords(d, e) })))
    }
    let live = true
    settling.get(k).then((o) => { if (live) { setOut(o); onDone(o) } })
    return () => { live = false }
  }, []) // eslint-disable-line react-hooks/exhaustive-deps
  if (!out) return <div className="px-4 py-3"><span className={muted} role="status">{ret.finish ? 'Finishing the install…' : 'Checking the state…'}</span></div>
  if (out.tone === 'bad') return <div className="px-4 py-3"><ErrorLine error={out.text} /></div>
  return <div className="px-4 py-3"><Notice lead={d.install?.label || 'Install'}>{out.text}</Notice></div>
}

function Steps({ d }) {
  const c = d.create
  if (!c) return null
  return (
    <div className="grid gap-2">
      {c.url && (
        <div><TerminalButton size="small" variant="secondary" icon={<ExternalLink className="h-4 w-4" aria-hidden />}
          onClick={() => window.open(c.url, '_blank', 'noopener,noreferrer')}>{c.label}</TerminalButton></div>
      )}
      {c.steps.length > 0 && <ol className={`m-0 grid list-decimal gap-1 pl-5 ${muted}`}>{c.steps.map((s, i) => <li key={i}>{s}</li>)}</ol>}
    </div>
  )
}

// useChannelPicker: the organization's channels, searched on the server by
// name and read one page at a time. Every channel seen is kept by id, so a
// pick survives a new search.
function useChannelPicker(enabled) {
  const [q, setQ] = useState('')
  const [page, setPage] = useState({ channels: [], more: false, offset: 0 })
  const [err, setErr] = useState('')
  const seen = useRef(new Map())
  const keep = (list) => list.forEach((c) => seen.current.set(c.namespace, c))
  useEffect(() => {
    if (!enabled) return undefined
    let live = true
    const t = setTimeout(async () => {
      try {
        const out = await P.findChannels(api, q, 0)
        if (!live) return
        keep(out.channels); setErr('')
        setPage({ channels: out.channels, more: out.more, offset: P.CHANNEL_PAGE })
      } catch (e) { if (live) setErr(P.errorWords(null, e)) }
    }, q ? 250 : 0)
    return () => { live = false; clearTimeout(t) }
  }, [enabled, q])
  const more = async () => {
    try {
      const out = await P.findChannels(api, q, page.offset)
      keep(out.channels)
      setPage((p) => ({ channels: [...p.channels, ...out.channels], more: out.more, offset: p.offset + P.CHANNEL_PAGE }))
    } catch (e) { setErr(P.errorWords(null, e)) }
  }
  return { q, setQ, channels: page.channels, hasMore: page.more, more, err, byId: (id) => seen.current.get(id) || null }
}

// A list a plugin answers for a picker: an array, or an object holding one.
const choiceList = (a) => (Array.isArray(a) ? a : Object.values(a || {}).find(Array.isArray) || [])

// pluginDeps: what the steps of lib/plugins.js need. Only an administrator with
// "manage" sees every grant; another credential sees the ones it may share.
// `a` is the client of the whole action (lib/oneOrg.js).
const pluginDeps = (a, tenant) => ({ api: a, tenant, seesAllGrants: session.canSetKinds() })

// The plugin's member, found by the rules of lib/plugins.js (never another).
const memberName = async (d, a, tenant) => (d.member ? P.memberOf(d, (await a.members())?.members, tenant)?.username || '' : '')

// withPlugin runs an action on the plugin's links in one organization: `run`
// gets the plugin's member and the deps.
const withPlugin = (d, title, plugin, readLinks, run, nameOf) => {
  const tenant = session.tenant()
  return inOneOrg(title, async (a) => { const deps = { ...pluginDeps(a, tenant), readLinks }; return run(await memberName(d, a, tenant), deps) }, { plugin, nameOf })
}

// Links: what the plugin shows, with Remove, and the "show one" form.
function Links({ d, url, answer, reload, readLinks, log }) {
  const add = d.links.add
  const conv = P.channelField(d)
  const picker = useChannelPicker(!!add && !!conv)
  const pickers = P.pickerFields(d)
  const choices = pickers.filter((f) => f.source && f.source !== 'statefs_channels')
  const [picked, setPicked] = useState({})
  const [lists, setLists] = useState({})
  const [err, setErr] = useState('')
  const [note, setNote] = useState('')
  const [busy, setBusy] = useState(false)
  const [removing, setRemoving] = useState(null)
  // A link opens under its row: its types of posts and its permissions (version 3).
  const rows = useOpenRows()
  const items = Array.isArray(answer?.links) ? answer.links : []
  const convOf = (it) => (typeof it?.conversation === 'string' ? it.conversation : '')

  const loadLists = useCallback(async () => {
    const out = {}
    for (const f of choices) {
      const a = Object.hasOwn(d.choices, f.source) ? d.choices[f.source] : null
      if (!a) continue
      try { out[f.source] = choiceList(await api.plugin.call(url, a.method, P.actionPath(a, { tenant: session.tenant() }))) } catch (e) { setErr(P.errorWords(d, e)) }
    }
    setLists(out)
  }, [d, url]) // eslint-disable-line react-hooks/exhaustive-deps
  useEffect(() => { if (add) loadLists() }, [add]) // eslint-disable-line react-hooks/exhaustive-deps

  const optionsOf = (f) => {
    if (f.source === 'statefs_channels') return picker.channels.map((n) => ({ value: n.namespace, label: n.display_name || n.namespace }))
    return (lists[f.source] || []).map((x) => ({ value: String(x.id ?? x.name), label: String(x.name ?? x.id) + (x.member === false ? ' (not joined yet)' : '') }))
  }

  const show = async () => {
    setErr(''); setNote('')
    const missing = pickers.find((f) => !picked[f.name])
    if (missing) return setErr(`Choose a ${missing.label.toLowerCase()}.`)
    const channel = conv ? picker.byId(picked[conv]) : null
    setBusy(true)
    try {
      const out = await withPlugin(d, `Adding a link to ${d.title}`, `${d.title} added the link`, readLinks,
        (m, deps) => P.addLink(d, url, picked, channel, m, deps), (x) => (x === channel?.namespace ? channel.display_name : x))
      const nameOf = (f) => (f.name === conv ? channel.display_name || channel.namespace : String((lists[f.source] || []).find((x) => String(x.id ?? x.name) === picked[f.name])?.name ?? picked[f.name]))
      const item = Object.fromEntries(pickers.map((f) => [f.name + '_name', nameOf(f)]))
      if (out?.state === 'refused') setNote(P.reasonText(d, out.reason, { ...picked, ...item }))
      log(`${d.title}: link added`)
      setPicked({})
      reload()
      loadLists()
    } catch (e) { setErr(P.errorWords(d, e)) } finally { setBusy(false) }
  }
  const remove = async (item) => {
    setRemoving(null); setErr('')
    try {
      await withPlugin(d, `Removing a link of ${d.title}`, `${d.title} removed the link`, readLinks, (m, deps) => P.removeLink(d, url, item, m, items, deps))
      log(`${d.title}: link removed`)
      reload()
    } catch (e) {
      setErr(P.errorWords(d, e))
      if (e?.code === 'access_left') { log(`${d.title}: link removed; check the plugin's access in Grants`); reload() }
    }
  }

  return (
    <ContentPanel span={12} padding={0} title={`Links · ${items.length}`} subtitle={add ? `${add.label}: what is shown where.` : undefined}>
      <div className="grid gap-3 p-3">
        {items.length === 0 && <p className={`m-0 ${muted}`}>No links yet.</p>}
        {items.length > 0 && (
          <ListRows label="Links">
            {items.map((it) => {
              const word = P.stateWord(d, it.state)
              const why = P.reasonText(d, it.reason, it)
              const conversation = convOf(it)
              const posts = !!conversation && Posts.canChoose(d, it)
              const perms = !!conversation && !!d.permissions
              const key = P.linkLabel(d, it) || JSON.stringify(it)
              // A link with types of posts or permissions opens under its row; a link with neither is a plain row.
              const more = posts || perms ? { expanded: rows.open.has(key), onClick: () => rows.toggle(key) } : {}
              return (
                <ListRow key={key} title={P.linkLabel(d, it)} subtitle={[why, posts && Posts.summary(d, it)].filter(Boolean).join(' · ')}
                  meta={<Tag tone={word.tone}>{word.label}</Tag>} {...more}
                  trailing={(
                    <span className="flex flex-wrap items-center gap-2">
                      {it.state === 'refused' && <TerminalButton size="small" variant="ghost" onClick={reload}>Check again</TerminalButton>}
                      {d.links.remove && <TerminalButton size="small" variant="ghost" onClick={() => setRemoving(it)}>{d.links.remove.label || 'Remove'}</TerminalButton>}
                    </span>
                  )}
                  details={posts || perms ? (
                    <div className="grid gap-3">
                      {posts && <Section title="Types of posts"><LinkPosts d={d} url={url} item={it} label={P.linkLabel(d, it)} log={log} onSaved={reload} /></Section>}
                      {perms && <Section title="Permissions"><LinkPermissions d={d} url={url} conversation={conversation} label={P.linkLabel(d, it)} log={log} /></Section>}
                    </div>
                  ) : undefined} />
              )
            })}
          </ListRows>
        )}
      </div>
      {add && (
        <div className="m-3 mt-0 grid gap-3 border border-studio-rule bg-studio-ground px-4 py-3">
          <h3 className="m-0 text-[13px] font-semibold text-studio-text">{add.label}</h3>
          {conv && (
            <div className="grid gap-3 sm:grid-cols-2">
              <Field title="Find a channel">
                <TerminalInput size="small" name="channel-search" value={picker.q} placeholder="Name of a statefs channel" onChange={(e) => picker.setQ(e.target.value)} />
              </Field>
              <div className="flex items-end gap-3">
                {picker.hasMore && <TerminalButton size="small" variant="ghost" onClick={picker.more}>More channels</TerminalButton>}
                <span className={muted}>{`${picker.channels.length} shown`}</span>
              </div>
            </div>
          )}
          <div className="grid gap-3 sm:grid-cols-2">
            {pickers.map((f) => (
              <Field key={f.name} title={f.label}>
                <TerminalSelect size="small" value={picked[f.name] || ''} onChange={(v) => setPicked({ ...picked, [f.name]: v })}
                  options={[{ value: '', label: `Choose…` }, ...optionsOf(f)]} />
              </Field>
            ))}
          </div>
          {add.notice && <Notice lead="Before you show it">{add.notice}</Notice>}
          <ErrorLine error={err || picker.err} />
          {note && <Notice lead="Not shown yet">{note}</Notice>}
          <div><TerminalButton size="small" disabled={busy} onClick={show}>{add.label}</TerminalButton></div>
        </div>
      )}
      {!add && err && <div className="px-4 pb-3"><ErrorLine error={err} /></div>}
      <TerminalDialogConfirmation isOpen={!!removing} onClose={() => setRemoving(null)} title={d.links.remove?.label || 'Remove'} acceptLabel={d.links.remove?.label || 'Remove'} acceptVariant="danger"
        content={`Remove the link ${removing ? P.linkLabel(d, removing) : ''}? ${removing && conv && d.links.remove?.revoke && !P.linkedId(d, removing) ? 'The plugin does not say which channel it is on, so the access stays: check it in Grants after.' : 'The access given to the plugin for it is taken back when no other link uses the channel.'}`}
        onCancel={() => setRemoving(null)} onAccept={() => remove(removing)} />
    </ContentPanel>
  )
}

// PluginScreen: one plugin's page.
export function PluginScreen({ entry, onBack, log, ret }) {
  const url = entry.url
  const desc = useDescription(url)
  const d = desc.data
  const { state, reload, readState, known } = usePluginState(url, d)
  const [confirm, setConfirm] = useState(false)
  const [err, setErr] = useState('')
  const [settled, setSettled] = useState(!ret)
  const back = <TerminalButton size="small" variant="ghost" icon={<ArrowLeft className="h-4 w-4" aria-hidden />} onClick={onBack}>All plugins</TerminalButton>
  // A read that failed wins over a description the cache kept from an
  // earlier read: the plugin shows as Unavailable, with no other action.
  if (!d || desc.error) {
    return (
      <Page title={hostOf(url)} actions={back}>
        {desc.error ? <Unavailable error={desc.error} onRetry={desc.reload} busy={desc.loading} /> : <Empty>Loading…</Empty>}
      </Page>
    )
  }
  const answer = state.data
  const word = P.stateWord(d, P.stateOf(answer))
  const subject = P.subjectOf(d, answer)
  const down = known && word.word === 'disconnected'
  const up = known && !down
  const reason = answer?.reason ? P.reasonText(d, answer.reason, answer) : ''
  const canReconnect = up && !!d.reconnect && word.word !== 'connected' && word.word !== 'running'
  const items = Array.isArray(answer?.links) ? answer.links : []
  // readLinks: the plugin's links as they are now, not as the page last saw them.
  const readLinks = async () => (await readState())?.links || []
  const doDisconnect = async () => {
    setConfirm(false); setErr('')
    try {
      await withPlugin(d, `Disconnecting ${d.title}`, `${d.title} was disconnected`, readLinks, (m, deps) => P.disconnect(d, url, items, m, deps))
      log(`${d.title}: disconnected`); reload()
    } catch (e) {
      setErr(P.errorWords(d, e))
      if (e?.code === 'access_left') { log(`${d.title}: disconnected; check the plugin's access in Grants`); reload() }
    }
  }
  const showConnect = down && settled
  const both = !!d.install && !!d.connect && !d.advanced
  return (
    <Page title={d.title} description={d.description} actions={back}>
      <PanelGrid padding={0}>
        <ContentPanel span={12} padding={0} title="Status" subtitle={hostOf(url)}>
          <div className="grid gap-2 px-4 py-3">
            {state.error ? (
              <div className="flex flex-wrap items-center gap-3">
                <ErrorLine error={P.errorWords(d, state.error)} />
                <TerminalButton size="small" variant="ghost" onClick={reload}>Retry</TerminalButton>
              </div>
            ) : !known ? <p className={`m-0 ${muted}`}>Reading its state…</p> : (
              <div className="flex flex-wrap items-center gap-x-3 gap-y-1">
                <Tag tone={word.tone}>{word.label}</Tag>
                {subject && <span className="text-[13px] text-studio-text">{subject}</span>}
                {(word.text || reason) && <span className={muted}>{word.text || reason}</span>}
              </div>
            )}
            <ErrorLine error={err} />
          </div>
          {ret && <Settle d={d} url={url} ret={ret} readState={readState} onDone={() => setSettled(true)} />}
          {canReconnect && <Access d={d} url={url} which="reconnect" onDone={reload} log={log} />}
          {up && d.disconnect && (
            <div className="px-4 pb-3"><TerminalButton size="small" variant="ghost" onClick={() => setConfirm(true)}>{d.disconnect.label || 'Disconnect'}</TerminalButton></div>
          )}
        </ContentPanel>
        {showConnect && d.install && (
          <ContentPanel span={12} padding={0} title={`Connect ${d.title}`} subtitle={d.install.help || 'You go to the service to allow it, and come back here when it is done.'}>
            <Install d={d} entry={entry} log={log} />
            {d.advanced && d.connect && (
              <Advanced d={d}><Access d={d} url={url} which="connect" onDone={reload} log={log} intro={<Steps d={d} />} /></Advanced>
            )}
            {both && <div className="border-t border-studio-rule"><Access d={d} url={url} which="connect" onDone={reload} log={log} intro={<Steps d={d} />} /></div>}
          </ContentPanel>
        )}
        {showConnect && !d.install && d.connect && (
          <ContentPanel span={12} padding={0} title={`Connect ${d.title}`} subtitle="Follow the steps, then paste what the service gives you.">
            <Access d={d} url={url} which="connect" onDone={reload} log={log} intro={<Steps d={d} />} />
          </ContentPanel>
        )}
        {up && <Links d={d} url={url} answer={answer} reload={reload} readLinks={readLinks} log={log} />}
        {up && d.people?.list && <PeoplePanel d={d} url={url} log={log} />}
      </PanelGrid>
      <TerminalDialogConfirmation isOpen={confirm} onClose={() => setConfirm(false)} title={`${d.disconnect?.label || 'Disconnect'} ${d.title}`} acceptLabel={d.disconnect?.label || 'Disconnect'} acceptVariant="danger"
        content={d.disconnect?.confirm || `Disconnect ${d.title}?`} onCancel={() => setConfirm(false)} onAccept={doDisconnect} />
    </Page>
  )
}

export default function Plugins({ ctx, config }) {
  const entries = pluginEntries(config?.plugins)
  const [open, setOpen] = useState('')
  const rows = useOpenRows()
  // Back from an install: open that plugin's page, which settles it once.
  const [ret, setRet] = useState(null)
  useEffect(() => {
    const r = P.heldReturn()
    if (!r) return undefined
    let live = true
    Promise.all(entries.map((e) => P.describe(api, e.url).then((d) => ({ url: e.url, name: d.name }), () => ({ url: e.url, name: '' })))).then((named) => {
      if (!live) return // a remount reads the return again: it is held until used
      const u = P.returnTarget(named, r)
      P.clearReturn() // used, or for no plugin configured here: dropped
      if (!u) return
      setRet(r); setOpen(u)
    })
    return () => { live = false }
  }, []) // eslint-disable-line react-hooks/exhaustive-deps
  const current = entries.find((e) => e.url === open)
  if (current) return <PluginScreen entry={current} onBack={() => { setOpen(''); setRet(null) }} log={ctx.log} ret={ret} />
  return (
    <Page title="Plugins" description="Other tools that connect to this organization. Each is a service that describes itself; this page draws what it describes.">
      <Section title="Available" count={entries.length}>
        <ListRows label="Plugins">{entries.map((e) => <PluginRow key={e.url} entry={e} rows={rows} routeId={ctx.routeId} log={ctx.log} onOpen={() => setOpen(e.url)} />)}</ListRows>
      </Section>
    </Page>
  )
}
