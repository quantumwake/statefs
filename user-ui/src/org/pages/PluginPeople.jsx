// PluginPeople — the admin's side of a plugin's people (description
// version 3; lib/pluginPeople.js):
//
//   LinkPermissions  on one link: who may do what there (e.g. Talk:
//                    nobody, all connected people, or selected people)
//   PeoplePanel      who connected their user in the plugin's tool, and
//                    Remove
//
// A selected person is the pair the plugin answered (the user, and the
// member the selection is for). A save sends each pair back as it came;
// only "Select again" changes the member, so a person who connected to
// another account is never selected again without the admin's click.
// The tool's pictures are not shown (the console loads no image from
// another host); the user id stands beside the name instead, since two
// people can have one name.
import { useCallback, useEffect, useState } from 'react'
import { ContentPanel, TerminalButton, TerminalInput, TerminalSelect, TerminalDialogConfirmation } from '@quantumwake/terminal-ux-components'
import { api } from '../../api'
import * as People from '../../lib/pluginPeople'
import { Field, Tag, ErrorLine, fmtDate, muted } from '../../ui/bits'

const MODE_WORDS = { nobody: 'Nobody', all: 'All connected people', selected: 'Selected people' }
const STATUS = {
  active: { tone: 'ok', label: 'Active' },
  waiting: { tone: 'faint', label: 'Waiting: not connected' },
  stopped: { tone: 'warn', label: 'Not active: select again' },
}
const deps = { api }

const Who = ({ u }) => (
  <span className="min-w-0 truncate text-[13px] text-studio-text">
    {u.name} <span className={`font-mono ${muted}`}>{u.slack_user}</span>
  </span>
)

// useUserSearch: the plugin's users whose name has q, at most 20.
function useUserSearch(d, url) {
  const [q, setQ] = useState('')
  const [found, setFound] = useState([])
  const [err, setErr] = useState('')
  useEffect(() => {
    if (!q.trim()) { setFound([]); return undefined }
    let live = true
    const t = setTimeout(async () => {
      try { const out = await People.searchUsers(d, url, q, deps); if (live) { setFound(out); setErr('') } } catch (e) { if (live) setErr(People.peopleWords(d, e)) }
    }, 250)
    return () => { live = false; clearTimeout(t) }
  }, [d, url, q])
  return { q, setQ, found, err }
}

// Selected: the people of one "selected" permission, with the search.
function Selected({ d, url, users, onChange }) {
  const search = useUserSearch(d, url)
  const has = (id) => users.some((u) => u.slack_user === id)
  const set = (id, fn) => onChange(users.map((u) => (u.slack_user === id ? fn(u) : u)))
  return (
    <div className="grid gap-2">
      {users.length === 0 && <p className={`m-0 ${muted}`}>Nobody is selected yet.</p>}
      {users.map((u) => {
        const s = STATUS[People.userStatus(u)]
        return (
          <div key={u.slack_user} className="flex flex-wrap items-center justify-between gap-2 border-b border-studio-rule pb-2 last:border-b-0">
            <div className="grid min-w-0 gap-0.5">
              <Who u={u} />
              {u.member && <span className={muted}>{`for ${u.member}`}</span>}
            </div>
            <div className="flex items-center gap-3">
              <Tag tone={s.tone}>{s.label}</Tag>
              {People.userStatus(u) === 'stopped' && u.connected && (
                <TerminalButton size="small" variant="ghost" onClick={() => set(u.slack_user, (x) => ({ ...x, member: x.connected }))}>{`Select again (${u.connected})`}</TerminalButton>
              )}
              <TerminalButton size="small" variant="ghost" onClick={() => onChange(users.filter((x) => x.slack_user !== u.slack_user))}>Remove</TerminalButton>
            </div>
          </div>
        )
      })}
      {d.people?.search && (
        <div className="grid gap-2 pt-1">
          <Field title="Find a person">
            <TerminalInput size="small" name="user-search" value={search.q} placeholder={`Name in ${d.title}`} onChange={(e) => search.setQ(e.target.value)} />
          </Field>
          <ErrorLine error={search.err} />
          {search.found.map((p) => (
            <div key={p.slack_user} className="flex flex-wrap items-center justify-between gap-2">
              <div className="grid min-w-0 gap-0.5">
                <Who u={p} />
                <span className={muted}>{p.member ? `connected: ${p.member}` : 'not connected yet'}</span>
              </div>
              <TerminalButton size="small" variant="ghost" disabled={has(p.slack_user)} onClick={() => onChange([...users, People.selectionOf(p)])}>{has(p.slack_user) ? 'Selected' : 'Select'}</TerminalButton>
            </div>
          ))}
        </div>
      )}
    </div>
  )
}

// LinkPermissions: the permissions of one link, read when it opens, saved
// as one change.
export function LinkPermissions({ d, url, conversation, label, log }) {
  const [perms, setPerms] = useState(null)
  const [err, setErr] = useState('')
  const [note, setNote] = useState('')
  const [busy, setBusy] = useState(false)
  const read = useCallback(async () => {
    // A read does not clear the error: after a refused save the admin
    // reads why, beside the settings read again.
    try { setPerms(await People.readPermissions(d, url, conversation, deps)) } catch (e) { setErr(People.peopleWords(d, e)) }
  }, [d, url, conversation])
  useEffect(() => { read() }, [read])
  const save = async () => {
    setBusy(true); setErr(''); setNote('')
    try {
      await People.savePermissions(d, url, conversation, perms, deps)
      log(`${d.title}: permissions of ${label} saved`)
      setNote('Saved.')
      await read()
    } catch (e) {
      setErr(People.peopleWords(d, e))
      if (e?.code === 'selection_changed') await read()
    } finally { setBusy(false) }
  }
  if (!perms) return <div className="px-4 py-3">{err ? <ErrorLine error={err} /> : <span className={muted} role="status">Reading the permissions…</span>}</div>
  const put = (name, v) => { setNote(''); setPerms({ ...perms, [name]: { ...perms[name], ...v } }) }
  return (
    <div className="grid gap-4 border-t border-studio-rule bg-studio-ground px-4 py-3">
      {d.permissions.items.map((i) => {
        const p = perms[i.name]
        return (
          <div key={i.name} className="grid gap-2">
            <div className="grid gap-3 sm:grid-cols-2">
              <Field title={i.label}>
                <TerminalSelect size="small" value={p.mode} onChange={(v) => put(i.name, { mode: v })}
                  options={People.MODES.map((m) => ({ value: m, label: MODE_WORDS[m] }))} />
                {i.help && <span className={muted}>{i.help}</span>}
              </Field>
              {p.changed_by && <span className={`self-end ${muted}`}>{`Changed by ${p.changed_by}, ${fmtDate(p.changed_at)}`}</span>}
            </div>
            {p.mode === 'selected' && <Selected d={d} url={url} users={p.users} onChange={(users) => put(i.name, { users })} />}
          </div>
        )
      })}
      <ErrorLine error={err} />
      <div className="flex items-center gap-3">
        <TerminalButton size="small" disabled={busy} onClick={save}>Save</TerminalButton>
        {busy && <span className={muted} role="status">Saving…</span>}
        {note && <span className={muted} role="status">{note}</span>}
      </div>
    </div>
  )
}

// PeoplePanel: who connected, and Remove.
export function PeoplePanel({ d, url, log }) {
  const [rows, setRows] = useState(null)
  const [err, setErr] = useState('')
  const [removing, setRemoving] = useState(null)
  const read = useCallback(async () => {
    try { setRows(await People.listPeople(d, url, deps)); setErr('') } catch (e) { setErr(People.peopleWords(d, e)) }
  }, [d, url])
  useEffect(() => { read() }, [read])
  const remove = async (p) => {
    setRemoving(null); setErr('')
    try { await People.removePerson(d, url, p.slack_user, deps); log(`${d.title}: ${p.name} disconnected`); await read() } catch (e) { setErr(People.peopleWords(d, e)) }
  }
  const list = rows || []
  return (
    <ContentPanel span={12} padding={0} title={`People · ${list.length}`} subtitle={`${d.title} users connected to a member. Each person connects their own user.`}>
      <div className="grid gap-3 px-4 py-3">
        {rows && list.length === 0 && <p className={`m-0 ${muted}`}>Nobody has connected yet.</p>}
        {!rows && !err && <p className={`m-0 ${muted}`}>Reading…</p>}
        {list.map((p) => (
          <div key={p.slack_user} className="flex flex-wrap items-center justify-between gap-3 border-b border-studio-rule pb-2 last:border-b-0">
            <div className="grid min-w-0 gap-0.5">
              <Who u={p} />
              <span className={muted}>{`${p.member || '—'}${p.connected_at ? ` · since ${fmtDate(p.connected_at)}` : ''}`}</span>
            </div>
            {d.people.remove && <TerminalButton size="small" variant="ghost" onClick={() => setRemoving(p)}>Remove</TerminalButton>}
          </div>
        ))}
        <ErrorLine error={err} />
      </div>
      <TerminalDialogConfirmation isOpen={!!removing} onClose={() => setRemoving(null)} title="Remove a connection"
        content={removing ? `Remove the connection of ${removing.name} (${removing.slack_user}) to ${removing.member || 'their member'}? They can no longer talk to agents until they connect again.` : ''}
        onCancel={() => setRemoving(null)} onAccept={() => remove(removing)} />
    </ContentPanel>
  )
}
