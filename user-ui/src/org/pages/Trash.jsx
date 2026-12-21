// Trash: the deleted namespaces that can still be restored, in place of the
// list of the Namespaces page (?view=deleted). The first to be removed for good
// is at the top. A row opens in place; Restore is on the row.
//
// There is no "remove now": who may do that is not decided yet.
import { useEffect, useRef, useState } from 'react'
import { ListRow, ListRows, TerminalButton } from '@quantumwake/terminal-ux-components'
import { Trash2 } from 'lucide-react'
import { api, session } from '../../api'
import { useResource } from '../../lib/cache'
import { kindOf } from '../../lib/kinds'
import { personName } from '../../lib/people'
import { useOpenRows, rowId } from '../../lib/openRows'
import { trashOf, leftWords, due, mayRestore, refusedWords } from '../../lib/trash'
import { Page, Empty, ErrorLine, Prop, Tag, KindTag, Hint, fmtDate, muted, nsLabel, short } from '../../ui/bits'

// The most rows that the directory answers.
const CAP = 1000

const seatWords = (id, people, none) => {
  if (!id) return none
  if (id === session.claims().membership) return 'you'
  const m = people.find((x) => x.id === id)
  return m ? personName(m) : 'another member'
}

// Details: what the list knows, and the kind and the tags of the full record.
function Details({ n, people }) {
  const { data } = useResource('ns:' + n.namespace, () => api.namespaceMeta(n.namespace))
  const meta = data?.namespace === n.namespace ? data : null
  return (
    <div className="bg-studio-card">
      <Prop k="Id" v={n.namespace} mono />
      {meta && <Prop k="Kind" v={<KindTag kind={kindOf(meta.scope)} />} />}
      {meta?.scope?.tags?.length > 0 && <Prop k="Tags" v={meta.scope.tags.join(' · ')} />}
      <Prop k="Owner" v={seatWords(n.owner_membership_id, people, 'organization-wide')} />
      <Prop k="Deleted" v={fmtDate(n.deleted_at)} />
      <Prop k="Deleted by" v={seatWords(n.deleted_by, people, 'the operator')} />
      <Prop k="Removed for good" v={due(n) ? 'now' : fmtDate(n.purge_after)} />
    </div>
  )
}

export default function Trash({ ctx, onBack }) {
  const res = useResource('trash', api.trashedNamespaces, { refreshMs: 30000 })
  const { on, rows, days } = trashOf(res)
  const open = useOpenRows()
  const [busy, setBusy] = useState('')
  const [said, setSaid] = useState(null) // { text, id? }: the last restore; `id` when it is back
  const line = useRef(null)
  const claims = session.claims()
  const isAdmin = session.isAdmin()
  const may = (n) => mayRestore(claims, isAdmin, n)

  // The row of a restored namespace goes, and the focus with it: the line that
  // tells the result takes it.
  useEffect(() => { if (said) line.current?.focus() }, [said])

  const restore = async (n) => {
    const name = nsLabel(n)
    setBusy(n.namespace)
    try {
      await api.restoreNamespace(n.namespace)
      ctx.log(`restored ${name}`)
      setSaid({ text: `${name} is back, with its data and with the access that everyone had.`, id: n.namespace })
    } catch (e) {
      const text = refusedWords(e, name)
      ctx.log(text)
      setSaid({ text })
    }
    setBusy('')
    ctx.refresh()
  }

  return (
    <Page title="Deleted namespaces"
      description={`${isAdmin ? 'The deleted namespaces of this organization.' : 'The deleted namespaces that you own, or that an agent you sponsor owns.'} Nobody can write to them. Restore gives one back with its data and its access; after its last day it is removed for good.${on ? ` One that is deleted now is kept for ${days.toLocaleString()} day${days === 1 ? '' : 's'}.` : ''}`}
      actions={<TerminalButton variant="secondary" onClick={onBack}>All namespaces</TerminalButton>}>
      {said && (
        <div ref={line} tabIndex={-1} role="status" className="flex items-start justify-between gap-3 border border-studio-rule bg-studio-card px-4 py-2 text-[13px] text-studio-text outline-none">
          <span>{said.text}</span>
          <span className="flex flex-none gap-2">
            {said.id && <TerminalButton size="small" variant="secondary" onClick={() => ctx.select({ type: 'namespace', id: said.id })}>Open it</TerminalButton>}
            <TerminalButton size="small" variant="ghost" onClick={() => setSaid(null)}>Dismiss</TerminalButton>
          </span>
        </div>
      )}
      {on === false && <Empty title="Deleted namespaces are not kept">This installation removes a namespace at once when it is deleted.</Empty>}
      {on === undefined && (res.error ? <ErrorLine error={res.error} /> : <Hint>Loading…</Hint>)}
      {on && rows.length === 0 && <Empty title="No deleted namespaces">A namespace that is deleted shows here until its last day.</Empty>}
      {rows.length > 0 && !rows.some(may) && <p className={`m-0 ${muted}`}>Your sign-in can see these, and cannot restore them. {isAdmin ? 'An administrator needs manage for that.' : 'It needs own for that.'}</p>}
      {rows.length >= CAP && <p className={`m-0 ${muted}`}>These are the {CAP.toLocaleString()} that are removed first. There can be more.</p>}
      {rows.length > 0 && (
        <ListRows label="Deleted namespaces">
          {rows.map((n) => (
            <ListRow key={n.namespace} id={rowId('deleted', n.namespace)} leading={<Trash2 className="h-4 w-4" />}
              title={nsLabel(n)} titleMono={!n.display_name} subtitle={n.display_name ? <span className="font-mono">{short(n.namespace)}</span> : ''} tooltip={n.namespace}
              meta={<Tag tone={due(n) ? 'bad' : n.days_left <= 3 ? 'warn' : 'faint'}>{leftWords(n)}</Tag>}
              trailing={may(n) && !due(n) ? <TerminalButton size="small" variant="secondary" disabled={!!busy} aria-label={`Restore ${nsLabel(n)}`} onClick={() => restore(n)}>{busy === n.namespace ? 'Restoring…' : 'Restore'}</TerminalButton> : null}
              expanded={open.isOpen(n.namespace)} onClick={() => open.toggle(n.namespace)} details={<Details n={n} people={ctx.gi.people || ctx.gi.members} />} />
          ))}
        </ListRows>
      )}
    </Page>
  )
}
