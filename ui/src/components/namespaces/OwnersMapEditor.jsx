import { TerminalTable, TerminalSelect, TerminalFileInput } from '@quantumwake/terminal-ux-components'
import { Upload } from 'lucide-react'
import { Field, Chip, muted, label as labelClass } from '../TenantsPanel'
import { csvToOwnerPairs } from './shared'

// OwnersMapEditor — the request's `owners` map. It is named `owners` on
// the wire but it is an IDENTITY map, and the editor says so: the planner
// resolves a namespace's OWNER through it (planNamespaceMove) *and* every
// GRANTEE's username through it (planGrantsForMove,
// cluster/pkg/postgres/namespacemove.go:503), so one entry moves both.
// Mapping `bob → carol` to solve bob's ownership also hands every grant
// bob held to carol — which is why the rows below name what each entry
// governs, and why an owner with no seat in the target belongs in
// `default_owner` (their namespaces go to the default owner and their
// grants are dropped and reported) rather than aliased onto somebody else.
//
// It is a map of SEATS, not of people (RFC-0023 §1): the usual case for
// this migration is one identity that already holds a seat in both
// tenancies, so the entry maps the name to ITSELF — not a no-op, it says
// "resolve this to that identity's seat in the TARGET tenancy", a
// different membership id from the one the pin carries today. Hence both
// tenancies on every row.
//
// Grantees are only knowable from a dry run (the listing rows carry the
// owner, never the grantees), so the grantee rows appear after the first
// dry run, taken from the grants the plan reports DROPPED.
export default function OwnersMapEditor({
  sourceTenant, targetTenant, distinctOldOwners, droppedGrantees = [], targetMembers,
  ownersMap, onOwnersMapChange, defaultOwner, onDefaultOwner, unownedCount = 0,
  ownedCounts, grantCounts,
}) {
  const memberOptions = [{ value: '', label: '— unmapped —' }, ...targetMembers.map((m) => ({ value: m.username, label: m.username }))]
  const targetHasUsername = (u) => targetMembers.some((m) => m.username === u)
  // Pre-fill the same username ONLY where the target actually seats it;
  // anything else would be a suggestion the planner refuses.
  const valueFor = (u) => ownersMap[u] ?? (targetHasUsername(u) ? u : '')

  // consequenceFor — the plain-words line under each row: an explicit
  // rename to a DIFFERENT seat says so by name (this is exactly the step where the operator meant one seat and picked
  // another); an unmapped identity with a default owner set says where its
  // namespaces land instead; anything else — a same-username pre-fill, or
  // unmapped with no default — is the plain count, which is all there is
  // to say before that choice changes anything.
  //
  // Leaving a row unmapped decides OWNERSHIP only. A GRANT still falls back
  // to a live same-username seat in the target and is dropped only when
  // there is none (planGrantsForMove, cluster/pkg/postgres/namespacemove.go:571),
  // so "their grants are dropped" is true exactly when the target seats no
  // such username — never merely because this row was left unmapped.
  const consequenceFor = (row) => {
    const explicit = ownersMap[row.username] !== undefined
    const value = valueFor(row.username)
    if (explicit && value && value !== row.username) {
      return `${row.username}'s namespaces here, and every grant ${row.username} holds on them, go to ${value}`
    }
    if (!value && defaultOwner) {
      return targetHasUsername(row.username)
        ? `${row.username}'s namespaces here go to ${defaultOwner}; ${row.username}'s own grants stay with the ${row.username} seat in ${targetTenant}`
        : `${row.username}'s namespaces here go to ${defaultOwner}; ${row.username}'s own grants are dropped`
    }
    return row.role === 'owner'
      ? `owns ${ownedCounts?.get(row.username) || 0} of the chosen namespaces`
      : `holds grants on ${grantCounts?.get(row.username) || 0}`
  }

  // unmappedChip names what leaving THIS row unmapped actually produces —
  // never a blanket "refuses no_owner", which is only the answer when no
  // default owner covers it (planNamespaceMove, namespacemove.go:284), and
  // never a blanket "grants dropped", which is only the answer when the
  // target seats no such username (planGrantsForMove, namespacemove.go:571).
  const unmappedChip = (row) => {
    if (row.role === 'owner' && defaultOwner) return { color: '#fbbf24', text: `unmapped — falls to ${defaultOwner}` }
    if (row.role === 'owner') return { color: '#f87171', text: 'unmapped — refuses no_owner' }
    if (targetHasUsername(row.username)) return { color: '#34d399', text: `unmapped — the ${row.username} seat there keeps the grants` }
    return { color: '#fbbf24', text: 'unmapped — grants dropped' }
  }

  const ownerRows = distinctOldOwners.map((u) => ({ username: u, role: 'owner' }))
  const granteeRows = droppedGrantees
    .filter((u) => !distinctOldOwners.includes(u))
    .map((u) => ({ username: u, role: 'grantee' }))
  const rows = [...ownerRows, ...granteeRows]
  const unmappedOwners = distinctOldOwners.filter((u) => !valueFor(u))

  const setMap = (oldU, newU) => onOwnersMapChange({ ...ownersMap, [oldU]: newU })

  const applyCsv = (text) => {
    const pairs = csvToOwnerPairs(text)
    if (pairs.length === 0) return
    const next = { ...ownersMap }
    for (const { oldUsername, newUsername } of pairs) next[oldUsername] = newUsername
    onOwnersMapChange(next)
  }

  const onFile = (e) => {
    const file = e.target.files?.[0]
    if (!file) return
    const reader = new FileReader()
    reader.onload = () => applyCsv(String(reader.result || ''))
    reader.readAsText(file)
    e.target.value = ''
  }

  return (
    <div className="grid gap-3">
      <div>
        <span className={labelClass}>identity map (owners and grantees)</span>
        <p className={`${muted} mt-1`}>
          One entry maps an identity from <span className="font-mono text-midnight-text-body">{sourceTenant}</span> to a live seat in{' '}
          <span className="font-mono text-midnight-text-body">{targetTenant || 'the target tenancy'}</span>, and it governs BOTH what that
          identity owns and every grant it holds. Pre-filled where the target already seats the same username; only live seats are offered,
          since a retired one only produces an <code>owner_not_seated</code> refusal.
        </p>
      </div>

      {rows.length === 0 ? (
        <p className="text-[11px] italic text-midnight-text-subdued">every chosen namespace is unowned — nothing to map here yet. Grantees appear after the first dry run.</p>
      ) : (
        <>
          <TerminalTable
            columns={[
              { key: 'old', label: `identity (in ${sourceTenant})`, render: (r) => (
                <span className="flex items-center gap-2">
                  <span className="font-mono text-midnight-text-body">{r.username}<span className="text-midnight-text-subdued"> @{sourceTenant}</span></span>
                  <Chip color={r.role === 'owner' ? '#60a5fa' : '#a78bfa'}>{r.role}</Chip>
                </span>
              ) },
              { key: 'arrow', label: '', align: 'center', render: () => <span className="text-midnight-text-subdued">→</span> },
              { key: 'new', label: `seat (in ${targetTenant || '…'})`, render: (r) => (
                <div className="flex flex-col gap-1">
                  <span className="flex flex-wrap items-center gap-2">
                    <TerminalSelect size="small" value={valueFor(r.username)} options={memberOptions} onChange={(v) => setMap(r.username, v)} />
                    {ownersMap[r.username] === undefined && targetHasUsername(r.username) && (
                      <Chip color="#34d399">pre-filled: same username is seated there</Chip>
                    )}
                    {!valueFor(r.username) && <Chip color={unmappedChip(r).color}>{unmappedChip(r).text}</Chip>}
                  </span>
                  <span className="text-[10px] italic text-midnight-text-subdued">{consequenceFor(r)}</span>
                </div>
              ) },
            ]}
            rows={rows}
            rowKey={(r) => r.role + ':' + r.username}
          />
          {unmappedOwners.length > 0 && (
            <p className="border border-midnight-danger/40 bg-midnight-danger/10 px-2 py-1.5 text-[11px] leading-relaxed text-midnight-danger-bright">
              {unmappedOwners.length} owner{unmappedOwners.length === 1 ? '' : 's'} unmapped ({unmappedOwners.join(', ')}). Everything they own is
              refused <code>no_owner</code> unless the default owner below covers it — and one refusal refuses the whole batch. If they have no seat
              in the target at all, use the default owner rather than aliasing them onto somebody else: an alias would hand that person their grants too.
            </p>
          )}
        </>
      )}

      <div className="grid gap-3 md:grid-cols-2">
        <Field title="default owner for anything unmapped">
          <TerminalSelect size="small" value={defaultOwner} options={memberOptions} onChange={onDefaultOwner} />
        </Field>
        <Field title="paste or upload an old,new CSV">
          <div className="flex items-start gap-2">
            <textarea
              placeholder={'old-username,new-username\none per line'}
              rows={2}
              onBlur={(e) => { applyCsv(e.target.value); e.target.value = '' }}
              className="w-full resize-none border border-midnight-border bg-midnight-surface px-2 py-1 font-mono text-[11px] text-midnight-text-body placeholder:text-midnight-text-hint focus:outline-none"
            />
            <TerminalFileInput accept=".csv,text/csv,text/plain" onChange={onFile} icon={<Upload className="h-3 w-3" />} />
          </div>
        </Field>
      </div>

      {defaultOwner && unownedCount > 0 && (
        // The planner applies default_owner to a namespace with NO owner
        // too (newOwnerUsername falls back to DefaultOwner whether or not
        // OldOwner is nil), so this is a real ownership change, not just a
        // fallback for mapped seats.
        <p className="border border-midnight-warning/40 bg-midnight-warning/10 px-2 py-1.5 text-[11px] leading-relaxed text-midnight-warning-bright">
          {unownedCount.toLocaleString()} chosen namespace{unownedCount === 1 ? ' is' : 's are'} currently UNOWNED. With a default owner set they
          will come out of this move owned by <span className="font-mono">{defaultOwner}</span>.
        </p>
      )}

      <span className={labelClass}>paste applies on blur (click away); usernames are matched exactly, case-sensitive</span>
    </div>
  )
}
