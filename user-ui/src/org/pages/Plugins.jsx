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
// Secrets: held in this component's state only, sent once to the plugin,
// cleared the moment they are sent, never written to the activity log.
import { useCallback, useEffect, useMemo, useState } from 'react'
import { PanelGrid, ContentPanel, TerminalSelect, TerminalButton, TerminalInput, TerminalDialogConfirmation, Notice } from '@quantumwake/terminal-ux-components'
import { ArrowLeft, ExternalLink, ChevronRight, ChevronDown } from 'lucide-react'
import { api, session } from '../../api'
import { useResource } from '../../lib/cache'
import { KIND_CHANNEL, kindOf } from '../../lib/kinds'
import * as P from '../../lib/plugins'
import { Page, Field, Tag, Empty, ErrorLine, Section, muted } from '../../ui/bits'

const hostOf = (u) => { try { return new URL(u).host } catch { return u } }
const descKey = (url) => 'plugin:' + url
const stateKey = (url) => 'plugin-state:' + url

// useDescription: one plugin's description and, once it is known, its state.
function usePlugin(url) {
  const desc = useResource(descKey(url), () => P.describe(api, url))
  const d = desc.data
  const stateAction = d?.state
  const state = useResource(stateAction ? stateKey(url) : null, () => api.plugin.call(url, stateAction.method, P.fill(stateAction.path, { tenant: session.tenant() })), { refreshMs: 30000 })
  // A state is read again each time a screen opens (a list, a plugin), so
  // what shows is what the plugin says now, not the last timer's answer.
  const read = state.reload
  useEffect(() => { if (stateAction) read() }, [!!stateAction]) // eslint-disable-line react-hooks/exhaustive-deps
  return { desc, d, state, reload: read }
}

// The channel (conversation) namespaces of this organization, for a link's
// statefs side: read once, by the picker.
function useChannels(enabled) {
  const res = useResource(enabled ? 'plugin-statefs-channels' : null, () => api.namespaces('', 200, 0))
  return useMemo(() => (res.data?.namespaces || []).filter((n) => kindOf(n.scope) === KIND_CHANNEL), [res.data])
}

// A list a plugin answers for a picker: an array, or an object holding one.
const choiceList = (a) => (Array.isArray(a) ? a : Object.values(a || {}).find(Array.isArray) || [])

function Overview({ url, onOpen }) {
  const { desc, d, state } = usePlugin(url)
  const word = d ? P.stateWord(d, P.stateOf(state.data)) : null
  const subject = d ? P.subjectOf(d, state.data) : ''
  return (
    <ContentPanel span={6} title={d ? d.title : hostOf(url)} subtitle={d?.description || (desc.error ? hostOf(url) : '')}
      actions={d && <TerminalButton size="small" variant="ghost" onClick={onOpen}>Open</TerminalButton>}>
      <div className="grid gap-2">
        {!d && !desc.error && <p className={`m-0 ${muted}`}>Loading…</p>}
        {desc.error && <ErrorLine error={`This plugin could not be read: ${P.errorWords(null, desc.error)}`} />}
        {d && state.error && <ErrorLine error={P.errorWords(d, state.error)} />}
        {d && !state.error && (state.data
          ? <div className="flex flex-wrap items-center gap-x-3 gap-y-1"><Tag tone={word.tone}>{word.label}</Tag>{subject && <span className="text-[13px] text-studio-text">{subject}</span>}</div>
          : <p className={`m-0 ${muted}`}>Reading its state…</p>)}
      </div>
    </ContentPanel>
  )
}

// SecretFields: one input per setting; a secret is a password field.
function SettingFields({ fields, values, onChange, disabled }) {
  return fields.map((f) => (
    <Field key={f.name} title={f.label}>
      <TerminalInput size="small" type={f.type === 'secret' ? 'password' : 'text'} name={f.name} value={values[f.name] || ''} disabled={disabled}
        onChange={(e) => onChange({ ...values, [f.name]: e.target.value })} />
      {f.help && <span className={muted}>{f.help}</span>}
    </Field>
  ))
}

const STEP_WORDS = { member: 'Checking the member…', enroll: 'Making its key…', connect: 'Connecting…', reconnect: 'Reconnecting…', install: 'Starting…', redirect: 'Opening the sign-in page…' }

// SetUp: the steps, the link, the secret fields and Connect / Reconnect.
function Access({ d, url, which, onDone, log, intro }) {
  const act = d[which]
  const fields = P.neededSettings(d, act)
  const [values, setValues] = useState({})
  const [busy, setBusy] = useState('')
  const [err, setErr] = useState('')
  const go = async () => {
    const bad = P.invalidField(fields, values)
    if (bad) return setErr(bad)
    setErr('')
    setBusy(STEP_WORDS.member)
    try {
      await P.runAction(d, which, url, values, {
        api, tenant: session.tenant(),
        onStep: (s) => setBusy(STEP_WORDS[s] || ''),
        onSent: () => setValues({}), // the secrets are used: gone from the screen
      })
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
    </div>
  )
}

// Install: the plugin's redirect action ("Add to Slack"). The same member
// steps as connect, the plugin's call, then the top window goes to the
// address the plugin answered (only an address lib/plugins.js allows).
function Install({ d, url, log }) {
  const act = d.install
  const [busy, setBusy] = useState('')
  const [err, setErr] = useState('')
  const go = async () => {
    setErr('')
    setBusy(STEP_WORDS.member)
    try {
      await P.runInstall(d, url, { api, tenant: session.tenant(), onStep: (s) => setBusy(STEP_WORDS[s] || ''), navigate: (u) => P.nav.to(u) })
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

// Returned: what the install ended with, in the description's words.
function Returned({ d, ret }) {
  const w = P.returnWords(d, ret)
  if (w.tone === 'bad') return <div className="px-4 py-3"><ErrorLine error={w.text} /></div>
  return <div className="px-4 py-3"><Notice lead={ret.result === 'connected' ? 'Connected' : 'Cancelled'}>{w.text}</Notice></div>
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

// Links: what the plugin shows, with Remove, and the "show one" form.
function Links({ d, url, answer, reload, log }) {
  const add = d.links.add
  const channels = useChannels(!!add)
  const choices = (add?.fields || []).filter((f) => f.source && f.source !== 'statefs_channels')
  const [picked, setPicked] = useState({})
  const [lists, setLists] = useState({})
  const [err, setErr] = useState('')
  const [note, setNote] = useState('')
  const [busy, setBusy] = useState(false)
  const [removing, setRemoving] = useState(null)
  const items = Array.isArray(answer?.links) ? answer.links : []

  const loadLists = useCallback(async () => {
    const out = {}
    for (const f of choices) {
      const a = d.choices[f.source]
      if (!a) continue
      try { out[f.source] = choiceList(await api.plugin.call(url, a.method, P.fill(a.path, { tenant: session.tenant() }))) } catch (e) { setErr(P.errorWords(d, e)) }
    }
    setLists(out)
  }, [d, url]) // eslint-disable-line react-hooks/exhaustive-deps
  useEffect(() => { if (add) loadLists() }, [add]) // eslint-disable-line react-hooks/exhaustive-deps

  const optionsOf = (f) => {
    if (f.source === 'statefs_channels') return channels.map((n) => ({ value: n.display_name || n.namespace, label: n.display_name || n.namespace }))
    return (lists[f.source] || []).map((x) => ({ value: String(x.id ?? x.name), label: String(x.name ?? x.id) + (x.member === false ? ' (not joined yet)' : '') }))
  }
  const members = async () => (await api.members())?.members
  const channelNamed = (name) => channels.find((n) => (n.display_name || n.namespace) === name)

  const show = async () => {
    setErr(''); setNote('')
    const missing = add.fields.find((f) => !picked[f.name])
    if (missing) return setErr(`Choose a ${missing.label.toLowerCase()}.`)
    const channel = channelNamed(picked[add.fields.find((f) => f.source === 'statefs_channels')?.name])
    setBusy(true)
    try {
      const member = P.memberOf(d, await members(), session.tenant())
      const out = await P.addLink(d, url, picked, channel || {}, member?.username || '', { api, tenant: session.tenant() })
      const nameOf = (f) => (f.source === 'statefs_channels' ? picked[f.name] : String((lists[f.source] || []).find((x) => String(x.id ?? x.name) === picked[f.name])?.name ?? picked[f.name]))
      const item = Object.fromEntries(add.fields.map((f) => [f.name + '_name', nameOf(f)]))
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
      const convField = add?.fields.find((f) => f.source === 'statefs_channels')?.name
      const member = P.memberOf(d, await members(), session.tenant())
      await P.removeLink(d, url, item, channelNamed(item[convField]), member?.username || '', { api, tenant: session.tenant() })
      log(`${d.title}: link removed`)
      reload()
    } catch (e) { setErr(P.errorWords(d, e)) }
  }

  return (
    <ContentPanel span={12} padding={0} title={`Links · ${items.length}`} subtitle={add ? `${add.label}: what is shown where.` : undefined}>
      <div className="grid gap-3 px-4 py-3">
        {items.length === 0 && <p className={`m-0 ${muted}`}>No links yet.</p>}
        {items.map((it) => {
          const word = P.stateWord(d, it.state)
          const why = P.reasonText(d, it.reason, it)
          return (
            <div key={P.linkLabel(d, it) || JSON.stringify(it)} className="flex flex-wrap items-center justify-between gap-3 border-b border-studio-rule pb-2 last:border-b-0">
              <div className="grid min-w-0 gap-0.5">
                <span className="truncate text-[13px] text-studio-text">{P.linkLabel(d, it)}</span>
                {why && <span className={muted}>{why}</span>}
              </div>
              <div className="flex items-center gap-3">
                <Tag tone={word.tone}>{word.label}</Tag>
                {it.state === 'refused' && <TerminalButton size="small" variant="ghost" onClick={reload}>Check again</TerminalButton>}
                {d.links.remove && <TerminalButton size="small" variant="ghost" onClick={() => setRemoving(it)}>{d.links.remove.label || 'Remove'}</TerminalButton>}
              </div>
            </div>
          )
        })}
      </div>
      {add && (
        <div className="grid gap-3 border-t border-studio-rule px-4 py-3">
          <div className="grid gap-3 sm:grid-cols-2">
            {add.fields.map((f) => (
              <Field key={f.name} title={f.label}>
                <TerminalSelect size="small" value={picked[f.name] || ''} onChange={(v) => setPicked({ ...picked, [f.name]: v })}
                  options={[{ value: '', label: `Choose…` }, ...optionsOf(f)]} />
              </Field>
            ))}
          </div>
          {add.notice && <Notice lead="Before you show it">{add.notice}</Notice>}
          <ErrorLine error={err} />
          {note && <Notice lead="Not shown yet">{note}</Notice>}
          <div><TerminalButton size="small" disabled={busy} onClick={show}>{add.label}</TerminalButton></div>
        </div>
      )}
      {!add && err && <div className="px-4 pb-3"><ErrorLine error={err} /></div>}
      <TerminalDialogConfirmation isOpen={!!removing} onClose={() => setRemoving(null)} title={d.links.remove?.label || 'Remove'}
        content={`Remove the link ${removing ? P.linkLabel(d, removing) : ''}? The access given to the plugin for it is taken back.`}
        onCancel={() => setRemoving(null)} onAccept={() => remove(removing)} />
    </ContentPanel>
  )
}

function Screen({ url, onBack, log, ret }) {
  const { d, state, reload } = usePlugin(url)
  const [confirm, setConfirm] = useState(false)
  const [err, setErr] = useState('')
  if (!d) return <Page title={hostOf(url)} actions={<TerminalButton size="small" variant="ghost" onClick={onBack}>Back</TerminalButton>}><Empty>Loading…</Empty></Page>
  const answer = state.data
  const word = P.stateWord(d, P.stateOf(answer))
  const subject = P.subjectOf(d, answer)
  const down = word.word === 'disconnected'
  const reason = answer?.reason ? P.reasonText(d, answer.reason, answer) : ''
  const canReconnect = !!d.reconnect && !down && word.word !== 'connected' && word.word !== 'running'
  const disconnect = async () => {
    setConfirm(false); setErr('')
    try { await api.plugin.call(url, d.disconnect.method, P.fill(d.disconnect.path, { tenant: session.tenant() })); log(`${d.title}: disconnected`); reload() } catch (e) { setErr(P.errorWords(d, e)) }
  }
  return (
    <Page title={d.title} description={d.description}
      actions={<TerminalButton size="small" variant="ghost" icon={<ArrowLeft className="h-4 w-4" aria-hidden />} onClick={onBack}>All plugins</TerminalButton>}>
      <PanelGrid padding={0}>
        <ContentPanel span={12} padding={0} title="Status">
          <div className="grid gap-2 px-4 py-3">
            {state.error ? <ErrorLine error={P.errorWords(d, state.error)} /> : (
              <div className="flex flex-wrap items-center gap-x-3 gap-y-1">
                <Tag tone={word.tone}>{word.label}</Tag>
                {subject && <span className="text-[13px] text-studio-text">{subject}</span>}
                {(word.text || reason) && <span className={muted}>{word.text || reason}</span>}
              </div>
            )}
            <ErrorLine error={err} />
          </div>
          {!down && ret && <Returned d={d} ret={ret} />}
          {canReconnect && <Access d={d} url={url} which="reconnect" onDone={reload} log={log} />}
          {!down && d.disconnect && (
            <div className="px-4 pb-3"><TerminalButton size="small" variant="ghost" onClick={() => setConfirm(true)}>{d.disconnect.label || 'Disconnect'}</TerminalButton></div>
          )}
        </ContentPanel>
        {down && d.install && (
          <ContentPanel span={12} padding={0} title={`Connect ${d.title}`} subtitle="Allow statefs in the service. You come back here when it is done.">
            {ret && <Returned d={d} ret={ret} />}
            <Install d={d} url={url} log={log} />
            {d.advanced && d.connect && (
              <Advanced d={d}><Access d={d} url={url} which="connect" onDone={reload} log={log} intro={<Steps d={d} />} /></Advanced>
            )}
          </ContentPanel>
        )}
        {down && !d.install && d.connect && (
          <ContentPanel span={12} padding={0} title={`Connect ${d.title}`} subtitle="Follow the steps, then paste what the service gives you.">
            {ret && <Returned d={d} ret={ret} />}
            <Access d={d} url={url} which="connect" onDone={reload} log={log} intro={<Steps d={d} />} />
          </ContentPanel>
        )}
        {!down && <Links d={d} url={url} answer={answer} reload={reload} log={log} />}
      </PanelGrid>
      <TerminalDialogConfirmation isOpen={confirm} onClose={() => setConfirm(false)} title={`${d.disconnect?.label || 'Disconnect'} ${d.title}`}
        content={d.disconnect?.confirm || `Disconnect ${d.title}?`} onCancel={() => setConfirm(false)} onAccept={disconnect} />
    </Page>
  )
}

export default function Plugins({ ctx, config }) {
  const urls = config?.plugins || []
  const [open, setOpen] = useState('')
  // Back from an install: open that plugin's page and show the result once.
  const [ret, setRet] = useState(null)
  useEffect(() => {
    const r = P.heldReturn()
    if (!r) return
    let live = true
    Promise.all(urls.map((u) => P.describe(api, u).then((d) => d.name === r.plugin ? u : '', () => ''))).then((hit) => {
      if (!live) return // a remount reads the return again: it is held until shown
      P.clearReturn()
      const u = hit.find(Boolean)
      if (!u) return
      setRet(r); setOpen(u)
    })
    return () => { live = false }
  }, []) // eslint-disable-line react-hooks/exhaustive-deps
  if (open && urls.includes(open)) return <Screen url={open} onBack={() => { setOpen(''); setRet(null) }} log={ctx.log} ret={ret} />
  return (
    <Page title="Plugins" description="Other tools that connect to this organization. Each is a service that describes itself; this page draws what it describes.">
      <Section title="Available" count={urls.length}>
        <PanelGrid padding={0}>{urls.map((u) => <Overview key={u} url={u} onOpen={() => setOpen(u)} />)}</PanelGrid>
      </Section>
    </Page>
  )
}
