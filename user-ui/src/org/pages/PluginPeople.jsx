// PluginPeople — the admin's side of a plugin's people (description
// version 3; lib/pluginPeople.js):
//
//   LinkPermissions  on one link: who may do what there. One grid: a row
//                    for each person, a column for each permission (e.g.
//                    Talk), a toggle in each cell, and a first row for all
//                    connected people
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
import { ContentPanel, ListRow, ListRows, TerminalButton, TerminalInput, TerminalToggle, TerminalDialogConfirmation } from '@quantumwake/terminal-ux-components'
import { api } from '../../api'
import * as People from '../../lib/pluginPeople'
import { Field, Tag, ErrorLine, Prop, fmtDate, muted } from '../../ui/bits'
import { useOpenRows, rowId } from '../../lib/openRows'

const STATUS = {
  waiting: { tone: 'faint', label: 'Waiting: not connected' },
  stopped: { tone: 'warn', label: 'Not active: select again' },
}
const deps = { api }

const Who = ({ u }) => (
  <span className="min-w-0 truncate text-[13px] text-studio-text">
    {u.name} <span className={`font-mono ${muted}`}>{u.slack_user}</span>
  </span>
)

// useUserSearch: the people of the link whose name has q, at most 20.
// `done` = the search that `found` answers, or ''.
const NOBODY = { people: [], more: false, done: '' }
function useUserSearch(d, url, conversation) {
  const [q, setQ] = useState('')
  const [found, setFound] = useState(NOBODY)
  const [err, setErr] = useState('')
  useEffect(() => {
    setErr('')
    if (!q.trim()) { setFound(NOBODY); return undefined }
    let live = true
    const t = setTimeout(async () => {
      try { const out = await People.searchUsers(d, url, conversation, q, deps); if (live) setFound({ ...out, done: q.trim() }) } catch (e) { if (live) { setFound(NOBODY); setErr(People.peopleWords(d, e)) } }
    }, 250)
    return () => { live = false; clearTimeout(t) }
  }, [d, url, conversation, q])
  return { q, setQ, ...found, err }
}

// Grid: one row for each person and one column for each permission, with a
// toggle in each cell. The first row is everyone who connected. A toggle
// that is on for another reason (everyone has it, or another permission
// includes it) is on and cannot be changed, and says why.
//
// A sub-permission (parent) sits beside its parent, under one heading, and
// is locked until the parent is on.
const WHY = { all: () => 'All connected people have it', included: (by) => `Included in ${by}`, needs: (by) => `Turn on ${by} first` }
function Grid({ d, perms, rows, onToggle, onSelectAgain, onRemove }) {
  const tops = d.permissions.items.filter((i) => !i.parent)
  const subs = (i) => d.permissions.items.filter((x) => x.parent === i.name)
  const items = tops.flatMap((i) => [i, ...subs(i)])
  const grouped = items.length > tops.length
  const Cell = ({ i, r }) => {
    const c = People.cell(perms, items, i.name, r)
    const who = r ? r.name : 'all connected people'
    return (
      <td className="px-2 py-2 text-center align-middle" title={c.locked ? WHY[c.locked](c.by) : undefined}>
        <span className="inline-flex justify-center">
          <TerminalToggle size="small" checked={c.on} disabled={!!c.locked} aria-label={`${i.label}: ${who}`} onChange={(on) => onToggle(i.name, r, on)} />
        </span>
      </td>
    )
  }
  return (
    <div className="overflow-x-auto">
      <table className="w-full border-collapse text-left text-[13px]">
        <thead>
          <tr className={grouped ? '' : 'border-b border-studio-rule'}>
            <th scope="col" rowSpan={grouped ? 2 : 1} className={`py-2 pr-3 align-bottom font-medium ${muted}`}>Person</th>
            {tops.map((i) => (subs(i).length
              ? <th key={i.name} scope="colgroup" colSpan={1 + subs(i).length} className="border-b border-studio-rule px-2 py-2 text-center font-medium text-studio-text">{i.label}</th>
              : <th key={i.name} scope="col" rowSpan={grouped ? 2 : 1} className="w-24 px-2 py-2 text-center align-bottom font-medium text-studio-text">{i.label}</th>))}
            <th scope="col" rowSpan={grouped ? 2 : 1} className="w-24 py-2 pl-2"><span className="sr-only">Remove</span></th>
          </tr>
          {grouped && (
            <tr className="border-b border-studio-rule">
              {tops.filter((i) => subs(i).length).flatMap((i) => [
                <th key={i.name} scope="col" className={`w-24 px-2 py-1.5 text-center font-normal ${muted}`}>On</th>,
                ...subs(i).map((x) => <th key={x.name} scope="col" className={`w-24 px-2 py-1.5 text-center font-normal ${muted}`}>{x.label}</th>),
              ])}
            </tr>
          )}
        </thead>
        <tbody>
          <tr className="border-b border-studio-rule">
            <th scope="row" className="py-2 pr-3 font-normal text-studio-text">All connected people</th>
            {items.map((i) => <Cell key={i.name} i={i} r={null} />)}
            <td />
          </tr>
          {rows.map((r) => {
            const status = People.rowStatus(r)
            return (
              <tr key={r.slack_user} className="border-b border-studio-rule last:border-b-0">
                <th scope="row" className="min-w-44 py-2 pr-3 font-normal">
                  <div className="grid gap-0.5">
                    <Who u={r} />
                    <span className="flex flex-wrap items-center gap-x-3 gap-y-1">
                      {status === 'active' ? <span className={muted}>{r.connected}</span> : <Tag tone={STATUS[status].tone}>{STATUS[status].label}</Tag>}
                      {status === 'stopped' && r.connected && (
                        <TerminalButton size="small" variant="ghost" onClick={() => onSelectAgain(r)}>{`Select again (${r.connected})`}</TerminalButton>
                      )}
                    </span>
                  </div>
                </th>
                {items.map((i) => <Cell key={i.name} i={i} r={r} />)}
                <td className="py-2 pl-2 text-right"><TerminalButton size="small" variant="ghost" aria-label={`Remove ${r.name}`} onClick={() => onRemove(r)}>Remove</TerminalButton></td>
              </tr>
            )
          })}
        </tbody>
      </table>
    </div>
  )
}

// AddPerson: find a person once, and add their row.
function AddPerson({ d, url, conversation, has, onAdd }) {
  const search = useUserSearch(d, url, conversation)
  return (
    <div className="grid gap-2">
      <Field title="Add a person">
        <TerminalInput size="small" name="user-search" value={search.q} placeholder={`Name in ${d.title}`} onChange={(e) => search.setQ(e.target.value)} />
      </Field>
      <ErrorLine error={search.err} />
      {search.people.map((p) => (
        <div key={p.slack_user} className="flex flex-wrap items-center justify-between gap-2">
          <div className="grid min-w-0 gap-0.5">
            <Who u={p} />
            <span className={muted}>{p.member ? `connected: ${p.member}` : 'not connected yet'}</span>
          </div>
          <TerminalButton size="small" variant="ghost" disabled={has(p.slack_user)} onClick={() => { onAdd(p); search.setQ('') }}>{has(p.slack_user) ? 'Added' : 'Add'}</TerminalButton>
        </div>
      ))}
      {search.done && !search.people.length && <p className={`m-0 ${muted}`} role="status">{search.more ? 'Nobody found yet.' : `Nobody matches “${search.done}”.`}</p>}
      {search.more && <p className={`m-0 ${muted}`}>{d.title} still reads the names of this channel, so more people can show later. A search for the exact user id works now.</p>}
    </div>
  )
}

// LinkPermissions: the permissions of one link, read when it opens, saved
// as one change.
export function LinkPermissions({ d, url, conversation, label, log }) {
  const { items } = d.permissions
  const [perms, setPerms] = useState(null)
  // Rows on the page that no permission selects yet: just added, or with
  // their last toggle turned off. They are not saved.
  const [added, setAdded] = useState([])
  const [err, setErr] = useState('')
  const [note, setNote] = useState('')
  const [busy, setBusy] = useState(false)
  const read = useCallback(async () => {
    // A read does not clear the error: after a refused save the admin
    // reads why, beside the settings read again.
    try { setPerms(await People.readPermissions(d, url, conversation, deps)); setAdded([]) } catch (e) { setErr(People.peopleWords(d, e)) }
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
  const rows = People.gridRows(perms, items, added)
  const keep = (r) => setAdded((a) => (a.some((x) => x.slack_user === r.slack_user) ? a : [...a, { slack_user: r.slack_user, name: r.name, connected: r.connected }]))
  // A row stays on the page when its last toggle goes off.
  const toggle = (name, r, on) => { setNote(''); rows.forEach(keep); setPerms(People.change(perms, items, name, r, on)) }
  const again = (r) => { setNote(''); setPerms(Object.fromEntries(Object.entries(perms).map(([n, p]) => [n, People.selectAgain(p, r.slack_user)]))) }
  const remove = (r) => {
    setNote(''); setAdded((a) => a.filter((x) => x.slack_user !== r.slack_user))
    setPerms((all) => Object.fromEntries(Object.entries(all).map(([n, p]) => {
      if (!p.users.some((u) => u.slack_user === r.slack_user)) return [n, p]
      const left = People.setPerson(p, r, false)
      return [n, p.mode === 'all' ? { ...left, mode: 'all' } : left]
    })))
  }
  return (
    <div className="grid gap-4 border border-studio-rule bg-studio-card px-4 py-3">
      <Grid d={d} perms={perms} rows={rows} onToggle={toggle} onSelectAgain={again} onRemove={remove} />
      {People.canSearch(d) && <AddPerson d={d} url={url} conversation={conversation} has={(id) => rows.some((r) => r.slack_user === id)} onAdd={(p) => { setNote(''); keep({ slack_user: p.slack_user, name: p.name, connected: p.member }) }} />}
      <ErrorLine error={err} />
      <div className="flex items-center gap-3">
        <TerminalButton size="small" disabled={busy} onClick={save}>Save</TerminalButton>
        {busy && <span className={muted} role="status">Saving…</span>}
        {note && <span className={muted} role="status">{note}</span>}
      </div>
      <dl className="m-0 grid gap-2 border-t border-studio-rule pt-3">
        {items.map((i) => (
          <div key={i.name} className="grid gap-0.5">
            <dt className="text-[13px] font-medium text-studio-text">{i.label}</dt>
            <dd className={`m-0 ${muted}`}>{i.help}{perms[i.name].changed_by && ` Changed by ${perms[i.name].changed_by}, ${fmtDate(perms[i.name].changed_at)}.`}</dd>
          </div>
        ))}
      </dl>
    </div>
  )
}

// PeoplePanel: who connected. A click on a person opens it under its row (the
// user, the member it is connected to, since when, and Remove); a second click
// closes it; several can be open.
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
  const { open, toggle } = useOpenRows()
  return (
    <ContentPanel span={12} padding={0} title={`People · ${list.length}`} subtitle={`${d.title} users connected to a member. Each person connects their own user.`}>
      <div className="grid gap-3 p-3">
        {rows && list.length === 0 && <p className={`m-0 ${muted}`}>Nobody has connected yet.</p>}
        {!rows && !err && <p className={`m-0 ${muted}`}>Reading…</p>}
        {list.length > 0 && (
          <ListRows label="People">
            {list.map((p) => (
              <ListRow key={p.slack_user} id={rowId('person', p.slack_user)} title={p.name} subtitle={`${p.member || '—'}${p.connected_at ? ` · since ${fmtDate(p.connected_at)}` : ''}`}
                meta={<span className="font-mono text-xs text-studio-quiet max-sm:hidden">{p.slack_user}</span>}
                expanded={open.has(p.slack_user)} onClick={() => toggle(p.slack_user)}
                details={(
                  <div className="grid gap-3">
                    <div className="bg-studio-card">
                      <Prop k="Name" v={p.name} />
                      <Prop k="User id" v={p.slack_user} mono />
                      <Prop k="Connected to" v={p.member || '—'} />
                      {p.connected_at && <Prop k="Since" v={fmtDate(p.connected_at)} />}
                    </div>
                    {d.people.remove && <div><TerminalButton size="small" variant="ghost" onClick={() => setRemoving(p)}>Remove</TerminalButton></div>}
                  </div>
                )} />
            ))}
          </ListRows>
        )}
        <ErrorLine error={err} />
      </div>
      <TerminalDialogConfirmation isOpen={!!removing} onClose={() => setRemoving(null)} title="Remove a connection" acceptLabel="Remove" acceptVariant="danger"
        content={removing ? `Remove the connection of ${removing.name} (${removing.slack_user}) to ${removing.member || 'their member'}? They can no longer talk to agents until they connect again.` : ''}
        onCancel={() => setRemoving(null)} onAccept={() => remove(removing)} />
    </ContentPanel>
  )
}
