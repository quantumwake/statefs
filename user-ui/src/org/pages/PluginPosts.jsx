// PluginPosts.jsx: which types of posts one link sends to the plugin. It is
// for the direction from statefs to the plugin only (lib/pluginPosts.js).
import { useState } from 'react'
import { TerminalButton, TerminalCheckbox, Notice } from '@quantumwake/terminal-ux-components'
import { session } from '../../api'
import * as P from '../../lib/plugins'
import { inOneOrg } from '../../lib/oneOrg'
import * as Posts from '../../lib/pluginPosts'
import { ErrorLine, muted } from '../../ui/bits'

export function LinkPosts({ d, url, item, label, log, onSaved }) {
  // The link as it was when the person began. The page reads the links again
  // each 30 seconds; a change of somebody else must not slip in under a
  // selection that began before it.
  const [from, setFrom] = useState(item)
  const [picked, setPicked] = useState(() => Posts.selectionOf(d, item))
  const [busy, setBusy] = useState(false)
  const [err, setErr] = useState('')
  const [note, setNote] = useState('')
  const change = (next) => { setNote(''); setErr(''); setPicked(next) }
  const toggle = (kind, on) => change(on ? [...picked, kind] : picked.filter((k) => k !== kind))
  const save = async () => {
    setBusy(true); setErr(''); setNote('')
    try {
      const tenant = session.tenant()
      const out = await inOneOrg(`Saving the types of posts of ${label}`, (a) => Posts.save(d, url, from, picked, { api: a, tenant }), { plugin: `${d.title} saved the types of posts` })
      const next = { ...from, kinds: out.kinds, sent: out.sent }
      setFrom(next)
      if (out.state === 'refused') {
        setErr(P.reasonText(d, out.reason, item) || 'The plugin refused the link.')
        if (!out.sent && !Posts.changed(d, next, picked)) setNote('The list is saved, but the link does not run now.')
      } else {
        log(`${d.title}: types of posts of ${label} saved`)
        setNote('Saved. It applies to new posts.')
      }
    } catch (e) {
      setErr(P.errorWords(d, e))
      if (e?.now) { setFrom(e.now); setPicked(Posts.selectionOf(d, e.now)) }
    }
    // The rows of the page follow, also after a refusal.
    onSaved()
    setBusy(false)
  }
  return (
    <div className="grid gap-4 border border-studio-rule bg-studio-card px-4 py-3">
      <p className={`m-0 ${muted}`}>Select the posts that {d.title} shows. A type that is not selected stays in statefs only. Everyone who can open the channel in {d.title} can read what you select.</p>
      <fieldset disabled={busy} className="m-0 grid min-w-0 gap-4 border-0 p-0 sm:grid-cols-2">
        {Posts.groupsOf(d, item).map((g) => (
          <div key={g.group} role="group" aria-label={g.group} className="grid content-start gap-2">
            <h4 className="m-0 text-[13px] font-semibold text-studio-text">{g.group}</h4>
            {g.items.map((i) => (
              <TerminalCheckbox key={i.kind} checked={picked.includes(i.kind)} onChange={(e) => toggle(i.kind, e.target.checked)} aria-label={i.name}
                label={(
                  <span className="grid min-w-0">
                    <span className="text-[13px] text-studio-text">{i.name}</span>
                    {i.what && <span className={muted}>{i.what}</span>}
                  </span>
                )} />
            ))}
          </div>
        ))}
      </fieldset>
      {!picked.includes(Posts.QUESTION) && <Notice lead="Questions are off.">An agent that asks for an approval waits for an answer, and nobody in {d.title} sees the question.</Notice>}
      {!picked.length && <p className={`m-0 ${muted}`} role="status">Select at least one type. To send nothing, remove the link.</p>}
      <ErrorLine error={err} />
      <div className="flex flex-wrap items-center gap-3">
        <TerminalButton size="small" disabled={busy || !picked.length || !Posts.changed(d, from, picked)} onClick={save}>{busy ? 'Saving…' : 'Save'}</TerminalButton>
        <TerminalButton size="small" variant="ghost" disabled={busy || Posts.isDefault(d, picked)} onClick={() => change(Posts.offered(d).start)}>Use the default</TerminalButton>
        {note && <span className={muted} role="status">{note}</span>}
      </div>
    </div>
  )
}
