import { useCallback, useEffect, useMemo, useState } from 'react'
import { TerminalButton, TerminalSelect, TerminalInput, TerminalToggle } from '@quantumwake/terminal-ux-components'
import { ChevronLeft, ChevronRight } from 'lucide-react'
import { api } from '../../api'
import { Field, muted, label as labelClass } from '../TenantsPanel'
import OwnersMapEditor from './OwnersMapEditor'
import DryRunResult from './DryRunResult'
import ConfirmMoveDialog from './ConfirmMoveDialog'
import MoveSuccess from './MoveSuccess'
import { MAX_MOVE_BATCH, MAX_NOTE_LEN, CONSOLE_ERROR_TEXT, OUTCOME_UNKNOWN } from './shared'

const GRANTS_OPTIONS = [
  { value: 'map', label: 'map each grant to a same-named seat (drop where there is none)' },
  { value: 'drop', label: 'drop every grant' },
]

const STEPS = [
  { key: 'select', label: 'choose' },
  { key: 'target', label: 'target & owners' },
  { key: 'dryrun', label: 'dry run' },
  { key: 'done', label: 'done' },
]

// snapshotOf: the request body MINUS dry_run — the one comparison that
// decides whether the last dry run still describes what the REAL run
// would do. Everything the request carries is in it (both tenancies, the
// id list or all:true, the owners map, the default owner, the grants mode
// and the note), so ANY change to any of them makes the plan stale and
// puts the real run out of reach again. Namespace ids are sorted so a
// list that only reordered never reads as stale.
function snapshotOf(body) {
  const { dry_run, ...rest } = body
  if (rest.namespaces) rest.namespaces = [...rest.namespaces].sort()
  return JSON.stringify(rest)
}

// Rail: the three facts that must never leave the operator's sight while
// they work through the steps — where from, how many, where to.
function Rail({ sourceTenant, chosenCount, targetTenant, overCap }) {
  return (
    <div className="flex flex-wrap items-center gap-x-4 gap-y-1 px-3 py-1.5 font-mono text-[11px]">
      <span className="text-midnight-text-subdued">
        from <span className="text-midnight-text-body">{sourceTenant}</span>
      </span>
      <span className="text-midnight-text-subdued">
        chosen <span className={overCap ? 'text-midnight-danger-bright' : 'text-midnight-text-body'}>{chosenCount.toLocaleString()}</span>
      </span>
      <span className="text-midnight-text-subdued">
        to {targetTenant
          ? <span className="text-midnight-text-body">{targetTenant}</span>
          : <span className="italic text-midnight-text-hint">not chosen yet</span>}
      </span>
    </div>
  )
}

// StepHeader is wiring, not a widget: the library has no stepper, and a
// row of labels that reflects `step` is four lines of markup. Steps are
// not clickable — Back/Next in the footer is the one way through, so
// there is a single place that decides whether a step may be left.
function StepHeader({ step }) {
  const at = STEPS.findIndex((s) => s.key === step)
  return (
    <div className="flex flex-wrap items-center gap-1 px-3 py-1.5">
      {STEPS.map((s, i) => (
        <span key={s.key} className={`flex items-center gap-1 px-1.5 py-0.5 font-mono text-[11px] ${
          i === at ? 'bg-midnight-accent/15 text-midnight-accent-bright'
            : i < at ? 'text-midnight-text-subdued' : 'text-midnight-text-hint'}`}>
          <span className="tabular-nums">{i + 1}</span>{s.label}
          {i < STEPS.length - 1 && <ChevronRight className="ml-1 h-3 w-3 opacity-40" />}
        </span>
      ))}
    </div>
  )
}

function Banner({ tone = 'danger', children }) {
  const tones = {
    danger: 'border-midnight-danger/40 bg-midnight-danger/10 text-midnight-danger-bright',
    warning: 'border-midnight-warning/40 bg-midnight-warning/10 text-midnight-warning-bright',
    info: 'border-midnight-accent/40 bg-midnight-accent/10 text-midnight-accent-bright',
  }
  return <p className={`border px-2 py-1.5 text-[11px] leading-relaxed ${tones[tone]}`}>{children}</p>
}

// MoveWizard — move mode, as four steps that each fit one screen: choose,
// target & owners, dry run, done. The console is a fixed-height workbench
// and every panel scrolls inside itself (App.jsx, TenantsPanel), so this
// is a flex column with a pinned header (steps + the source/count/target
// rail), ONE bounded scrolling body, and a pinned footer carrying
// Back/Next — never one long page the whole document scrolls.
//
// Step 1's body comes in as `selectBody`: the parent owns the listing and
// the filter state (they belong to the browse view too, and must survive
// move mode being toggled), so the wizard frames that step without owning
// it. Everything about the MOVE itself — target, owners, grants, note,
// the dry run and its staleness — lives here.
export default function MoveWizard({
  sourceTenant, tenants, chosen, getRow, eligibleForAll,
  selectBody, onToast, onMoved, onReset, onViewHistory, onExit,
}) {
  const [step, setStep] = useState('select')
  const [targetTenant, setTargetTenant] = useState('')
  const [targetMembers, setTargetMembers] = useState([])
  const [ownersMap, setOwnersMap] = useState({})
  const [defaultOwner, setDefaultOwner] = useState('')
  const [grantsMode, setGrantsMode] = useState('map')
  const [note, setNote] = useState('')
  // sendAsAll is OPT-IN and starts false: `all: true` re-plans whatever is
  // in the tenancy at the instant the server runs, which is not
  // necessarily the list the operator reviewed. It is only ever sent
  // because the operator ticked this box (RFC-0023 §6.3).
  const [sendAsAll, setSendAsAll] = useState(false)

  // dryRun is ONE object, set only by a dry run that ANSWERED A PLAN, and
  // cleared by every attempt before it starts. An errored or refused dry
  // run therefore leaves nothing behind that could enable a real run —
  // the alternative (a plan and a snapshot in two states) let a stale
  // plan survive a failed re-run with the same inputs.
  const [dryRun, setDryRun] = useState(null) // {plan, snapshot}
  const [dryRunError, setDryRunError] = useState(null)
  const [busy, setBusy] = useState(null) // null | 'dry' | 'run' — also the double-submit guard
  const [elapsed, setElapsed] = useState(0)
  const [confirmOpen, setConfirmOpen] = useState(false)
  const [result, setResult] = useState(null) // {plan} of a completed real run
  const [unknownOutcome, setUnknownOutcome] = useState(null)
  const [disabledCode, setDisabledCode] = useState(null) // console_credential_unset / console_only / cross_site

  // A long dry run or move needs a visible clock, not a frozen button: a
  // 3,000-namespace batch took ~12s against a local Postgres (RFC-0023 §8)
  // and nothing here times out, so silence would read as a hang.
  useEffect(() => {
    if (!busy) { setElapsed(0); return }
    const started = Date.now()
    const t = setInterval(() => setElapsed(Math.floor((Date.now() - started) / 1000)), 1000)
    return () => clearInterval(t)
  }, [busy])

  // The target may be any tenancy but the source itself and _cluster: the
  // planner refuses both outright (same_tenant, target_is_cluster_tenant),
  // so they are never offered.
  const targetOptions = useMemo(() => [
    { value: '', label: 'choose a target tenancy' },
    ...tenants.filter((t) => t.slug !== sourceTenant && t.slug !== '_cluster').map((t) => ({ value: t.slug, label: t.slug })),
  ], [tenants, sourceTenant])

  useEffect(() => {
    if (!targetTenant) { setTargetMembers([]); return }
    let live = true
    api.members(targetTenant)
      // Only a LIVE seat can own anything after the move: the planner's
      // own liveness test is `retired_at IS NULL`
      // (cluster/pkg/postgres/namespacemove.go:476), so offering a retired
      // seat here would only manufacture owner_not_seated refusals.
      .then((out) => { if (live) setTargetMembers((out.members || []).filter((m) => !m.retired_at)) })
      .catch((e) => onToast('target members: ' + (e.message || e)))
    return () => { live = false }
  }, [targetTenant, onToast])

  // ownedCounts/grantCounts feed the identity map's per-row consequence
  // line (OwnersMapEditor): "owns N of the chosen namespaces" reads
  // straight off the listing rows the wizard already has, before any dry
  // run; "holds grants on N" can only come from a dry run's plan, since no
  // listing row names a namespace's grantees.
  //
  // A row whose owner seat has since been removed carries an
  // owner_membership_id but NO owner_username (the listing coalesces it to
  // '' and omitempty drops it — postgres.NamespaceListingRow, scopes.go:370),
  // so it counts as unowned here. That matches what the planner does with
  // it: an unresolvable old owner is never found in the owners map either,
  // and falls to default_owner exactly as a never-owned pin does.
  const ownedCounts = useMemo(() => {
    const m = new Map()
    for (const item of chosen) {
      const row = getRow(item.key)
      if (row?.owner_username) m.set(row.owner_username, (m.get(row.owner_username) || 0) + 1)
    }
    return m
  }, [chosen, getRow])

  // distinctOldOwners is ownedCounts' key set — derived, never counted a
  // second time, so the map's rows and its counts cannot disagree.
  const distinctOldOwners = useMemo(() => [...ownedCounts.keys()].sort(), [ownedCounts])

  const unownedCount = useMemo(
    () => chosen.reduce((n, item) => n + (getRow(item.key)?.owner_username ? 0 : 1), 0),
    [chosen, getRow])

  const plan = dryRun?.plan || null
  // `namespaces` carries no omitempty but IS a nil slice when a plan found
  // nothing, so it arrives as JSON `null`, not `[]`. Every read of it goes
  // through this — the same defensiveness every optional key on these
  // bodies needs (`refusal`, `grants`, `old_owner`, `display_name` and the
  // reversal's own items are all `omitempty`).
  const planItems = useMemo(() => plan?.namespaces || [], [plan])

  const grantCounts = useMemo(() => {
    const m = new Map()
    for (const item of planItems) for (const g of item.grants || []) if (g.username) m.set(g.username, (m.get(g.username) || 0) + 1)
    return m
  }, [planItems])

  // The `owners` map is an IDENTITY map: the planner resolves every
  // GRANTEE's username through it too (planGrantsForMove), not just a
  // namespace's owner. A listing row never names a namespace's grantees,
  // so the only place they can be learned is a dry run's plan — which is
  // why grantee rows appear after the first dry run and not before.
  //
  // `knownGrantees` ACCUMULATES and is only ever cleared by starting over.
  // It must: deriving the set from the LATEST plan alone oscillates.
  // Mapping a dropped grantee makes the next plan stop reporting them
  // dropped, which would drop them out of the set, which would prune the
  // very mapping that fixed them — and, worse, silently change the
  // request body after the dry run had already approved it, so the real
  // run read as permanently stale. (Found driving this against the rig.)
  const [knownGrantees, setKnownGrantees] = useState([])
  const learnGrantees = useCallback((items) => {
    const found = new Set()
    for (const item of items || []) for (const g of item.grants || []) if (g.username) found.add(g.username)
    setKnownGrantees((prev) => (
      [...found].every((u) => prev.includes(u)) ? prev : [...new Set([...prev, ...found])].sort()
    ))
  }, [])

  const droppedGrantees = useMemo(
    () => knownGrantees.filter((u) => !distinctOldOwners.includes(u)),
    [knownGrantees, distinctOldOwners])

  // A mapping for an identity that is no longer relevant — neither an
  // owner of anything chosen nor a grantee any plan has named — must not
  // ride along into the request.
  const mappableIdentities = useMemo(
    () => [...new Set([...distinctOldOwners, ...droppedGrantees])],
    [distinctOldOwners, droppedGrantees])

  useEffect(() => {
    setOwnersMap((prev) => {
      const next = {}
      for (const u of mappableIdentities) if (prev[u] !== undefined) next[u] = prev[u]
      return next
    })
  }, [mappableIdentities])

  const overCap = chosen.length > MAX_MOVE_BATCH
  const useAll = sendAsAll && eligibleForAll
  useEffect(() => { if (!eligibleForAll) setSendAsAll(false) }, [eligibleForAll])

  // effectiveOwner: what the identity-map row actually SHOWS selected — an
  // explicit mapping if the operator made one, else the same-username seat
  // when the target tenancy seats one, else unmapped. The request has to
  // carry the same value or the pre-fill would be a lie the backend never
  // sees: the planner has no same-username fallback for OWNERS (only
  // grants get one, in planGrantsForMove), so an owner left out of
  // `owners` is `no_owner`, not "the same seat".
  const effectiveOwner = useCallback((oldUsername) => {
    if (ownersMap[oldUsername] !== undefined) return ownersMap[oldUsername]
    return targetMembers.some((m) => m.username === oldUsername) ? oldUsername : ''
  }, [ownersMap, targetMembers])

  const buildBody = useCallback((dry) => {
    const owners = {}
    // Owners AND grantees: one map, because the planner reads one map.
    // An OWNER's same-username pre-fill must be sent (the planner has no
    // fallback for owners). A grantee-only identity's pre-fill must NOT:
    // the planner already maps a grantee to the same username's live seat
    // (planGrantsForMove), and grantees are only learned FROM a dry run —
    // sending the pre-fill would change the body the moment the plan
    // arrived, so every first dry run would read as stale with nothing
    // changed. Only an explicit choice rides along for a grantee.
    for (const u of distinctOldOwners) { const v = effectiveOwner(u); if (v) owners[u] = v }
    for (const u of droppedGrantees) { const v = ownersMap[u]; if (v) owners[u] = v }
    return {
      from_tenant: sourceTenant,
      to_tenant: targetTenant,
      // Exactly one of the two, never both and never neither — the API
      // refuses a body carrying both or neither with a 400
      // (cluster/pkg/api/namespacemove.go:98).
      ...(useAll ? { all: true } : { namespaces: chosen.map((c) => c.key) }),
      owners,
      default_owner: defaultOwner,
      grants: grantsMode,
      dry_run: dry,
      note,
    }
  }, [sourceTenant, targetTenant, useAll, chosen, distinctOldOwners, droppedGrantees, ownersMap, effectiveOwner, defaultOwner, grantsMode, note])

  const currentSnapshot = snapshotOf(buildBody(true))
  const stale = dryRun != null && dryRun.snapshot !== currentSnapshot
  const readyForRun = !!plan && !stale && !busy && !overCap &&
    plan.totals.refused === 0 && plan.totals.movable > 0

  // consoleRefusal handles the credential gate's own answers. The console
  // never sends a token of its own — its nginx injects one — so the only
  // one it should ever see is 503 console_credential_unset (the feature is
  // off on this deployment). A 403 cross_site means this build lost its own
  // X-Requested-With header, and a 401 or a 403 console_only means the
  // credential the nginx injects is wrong or missing: all three are a
  // deployment fault, not something an operator typed, so they get one
  // plain sentence naming the credential rather than a raw status.
  const consoleRefusal = (status, data) => {
    if (status !== 503 && status !== 403 && status !== 401) return false
    const code = data?.code || (status === 503 ? 'console_credential_unset' : 'console_only')
    setDisabledCode(code)
    setDryRunError(CONSOLE_ERROR_TEXT[code] ||
      'The console is not allowed to do this: check the console credential this deployment injects.')
    return true
  }

  const runDryRun = async () => {
    if (busy) return
    // An ATTEMPT invalidates the last plan before it even goes out: if this
    // one errors, there must be nothing left behind that still enables the
    // real run.
    setDryRun(null)
    setDryRunError(null)
    setUnknownOutcome(null)
    setBusy('dry')
    const body = buildBody(true)
    const { status, data, transportError } = await api.namespaceMove(body)
    setBusy(null)
    if (status === 200) { setDisabledCode(null); learnGrantees(data?.namespaces); setDryRun({ plan: data, snapshot: snapshotOf(body) }); return }
    if (consoleRefusal(status, data)) return
    if (status === 0) { setDryRunError('could not reach the directory: ' + transportError); return }
    setDryRunError(data?.error || `the dry run failed (HTTP ${status})`)
  }

  const confirmRun = async () => {
    if (!readyForRun || busy) return // the double-submit guard, alongside the disabled button
    setBusy('run')
    const body = buildBody(false)
    const { status, data, transportError } = await api.namespaceMove(body)
    setBusy(null)

    if (status === 200) {
      setConfirmOpen(false)
      setResult({ plan: data })
      setStep('done')
      onMoved?.()
      return
    }

    if (status === 409) {
      // I-4: a refused real run wrote nothing. The 409 body IS the plan, so
      // it replaces the one on screen and the run is out of reach again.
      setConfirmOpen(false)
      learnGrantees(data?.namespaces)
      setDryRun({ plan: data, snapshot: snapshotOf(buildBody(true)) })
      onToast('the real run was refused — nothing was written; the plan below is up to date')
      return
    }

    if (status === 400 || status === 401 || status === 403 || status === 503) {
      // Every one of these is decided BEFORE a row is locked — the
      // credential gate (authorizeConsole), the body validation
      // (moveRequestFromWire) and the nginx CSRF guard all run first — so
      // nothing ran and the plan is simply void.
      setConfirmOpen(false)
      if (!consoleRefusal(status, data)) setDryRunError(data?.error || `refused (HTTP ${status})`)
      setDryRun(null)
      return
    }

    // Everything else — a 504 from the console's nginx (proxy_read_timeout
    // 180s), a 502, a 5xx, or the connection going away (status 0) — leaves
    // the OUTCOME UNKNOWN. The transaction is the server's, not the
    // request's.
    setConfirmOpen(false)
    setUnknownOutcome({ status, detail: transportError || data?.error || '' })
    setDryRun(null)
  }

  const startAnother = () => {
    setResult(null); setDryRun(null); setDryRunError(null); setUnknownOutcome(null)
    setOwnersMap({}); setDefaultOwner(''); setNote(''); setTargetTenant(''); setSendAsAll(false)
    setKnownGrantees([])
    setStep('select')
    onReset?.() // the chosen list is the parent's: it has to survive filter and page changes
  }

  // ── step bodies ────────────────────────────────────────────────────────

  const targetStep = (
    <div className="grid gap-4 p-3">
      {disabledCode && <Banner tone="warning">{CONSOLE_ERROR_TEXT[disabledCode]}</Banner>}

      <div className="grid gap-3 md:grid-cols-2">
        <Field title="to tenancy (the source and _cluster are never offered)">
          <TerminalSelect size="small" value={targetTenant} options={targetOptions} onChange={setTargetTenant} />
        </Field>
        <Field title="grants">
          <TerminalSelect size="small" value={grantsMode} options={GRANTS_OPTIONS} onChange={setGrantsMode} />
        </Field>
      </div>

      {eligibleForAll && (
        <div className="border border-midnight-border-subtle bg-midnight-elevated p-2">
          <TerminalToggle size="small" checked={sendAsAll} onChange={setSendAsAll}
            label={`send as "all in this tenancy" instead of ${chosen.length.toLocaleString()} explicit ids`} />
          <p className={`${muted} mt-1`}>
            Off by default. With it on the server re-plans whatever is in {sourceTenant} at the instant it runs —
            which is not necessarily the list reviewed here, if anything else creates a namespace meanwhile.
          </p>
        </div>
      )}

      <OwnersMapEditor
        sourceTenant={sourceTenant}
        targetTenant={targetTenant}
        distinctOldOwners={distinctOldOwners}
        droppedGrantees={droppedGrantees}
        targetMembers={targetMembers}
        ownersMap={ownersMap}
        onOwnersMapChange={setOwnersMap}
        defaultOwner={defaultOwner}
        onDefaultOwner={setDefaultOwner}
        unownedCount={unownedCount}
        ownedCounts={ownedCounts}
        grantCounts={grantCounts}
      />

      <Field title={`note (optional, ≤${MAX_NOTE_LEN} characters) — one shared console login, so this is how "why" survives on the audit row`}>
        <TerminalInput value={note} onChange={(e) => setNote(e.target.value.slice(0, MAX_NOTE_LEN))}
          placeholder="why this move is happening, and who asked for it" />
      </Field>
    </div>
  )

  const dryRunStep = (
    <div className="flex h-full min-h-0 flex-col">
      <div className="flex flex-none flex-wrap items-center gap-2 border-b border-midnight-border bg-midnight-elevated/40 px-3 py-2">
        <TerminalButton size="small" onClick={runDryRun} disabled={!targetTenant || chosen.length === 0 || overCap || !!busy}>
          {busy === 'dry' ? `running dry run… ${elapsed}s` : plan ? 'dry run again' : 'dry run'}
        </TerminalButton>
        <TerminalButton size="small" variant="danger" onClick={() => setConfirmOpen(true)} disabled={!readyForRun}>
          {busy === 'run' ? `moving… ${elapsed}s` : 'move namespaces…'}
        </TerminalButton>
        {stale && <span className="font-mono text-[11px] text-midnight-warning-bright">inputs changed since this plan — dry run again before moving</span>}
        {!stale && plan && plan.totals.refused > 0 && (
          <span className="font-mono text-[11px] text-midnight-danger-bright">refusals block the real run — fix them and dry run again</span>
        )}
        {busy === 'dry' && <span className={muted}>a large batch takes a while; nothing here times out</span>}
      </div>

      {/* One bounded region: the banners and the plan's totals stay put and
          the plan's ROWS scroll, so the numbers being decided on are always
          on screen. */}
      <div className="flex min-h-0 flex-1 flex-col gap-3 overflow-hidden p-3">
        {unknownOutcome && (
          <div className="flex-none">
            <Banner tone="danger">
              <strong>The move's outcome is unknown{unknownOutcome.status ? ` (HTTP ${unknownOutcome.status})` : ''}.</strong>{' '}
              {OUTCOME_UNKNOWN} {unknownOutcome.detail}
            </Banner>
            <div className="mt-2">
              <TerminalButton size="small" onClick={onViewHistory}>open move history</TerminalButton>
            </div>
          </div>
        )}
        {dryRunError && <div className="flex-none"><Banner tone="danger">{dryRunError}</Banner></div>}
        {!plan && !dryRunError && !unknownOutcome && (
          <p className={`${muted} flex-none`}>
            Nothing is written by a dry run. It plans under the same locks the real run takes and answers every
            namespace, its old and new owner, each grant mapped or dropped, and any refusal.
          </p>
        )}
        {plan && <DryRunResult plan={plan} stale={stale} />}
      </div>
    </div>
  )

  const doneStep = result && (
    result.plan.totals.movable > 0
      ? <MoveSuccess plan={result.plan} onStartAnother={startAnother} onViewHistory={onViewHistory} />
      : (
        // A concurrent identical `all: true` run answers 200 with an EMPTY
        // plan — the other call already moved everything, and this one found
        // nothing left. That is not a success to celebrate; it is a fact to
        // state.
        <div className="grid gap-3 p-4">
          <Banner tone="warning">
            <strong>Nothing was moved.</strong> The directory accepted the request and answered a plan with no
            namespaces in it — batch <span className="font-mono">{result.plan.batch_id}</span> moved nothing.
            Everything chosen had already left {sourceTenant} by the time this ran, most likely because another
            move (or another operator) got there first. Check move history before doing anything else.
          </Banner>
          <div className="flex gap-2">
            <TerminalButton size="small" onClick={onViewHistory}>open move history</TerminalButton>
            <TerminalButton size="small" variant="ghost" onClick={startAnother}>start over</TerminalButton>
          </div>
        </div>
      )
  )

  const bodies = { select: selectBody, target: targetStep, dryrun: dryRunStep, done: doneStep }

  // ── footer navigation ──────────────────────────────────────────────────

  const at = STEPS.findIndex((s) => s.key === step)
  const nextBlocked =
    step === 'select' ? (chosen.length === 0 ? 'choose at least one namespace' : overCap ? 'too many to move in one batch' : null)
      : step === 'target' ? (!targetTenant ? 'choose a target tenancy' : null)
        : null

  const footer = (
    <div className="flex flex-none items-center justify-between gap-3 border-t border-midnight-border bg-midnight-elevated/70 px-3 py-2">
      <div className="flex items-center gap-2">
        <TerminalButton size="small" variant="ghost" onClick={onExit}>exit move mode</TerminalButton>
        {overCap && (
          <span className="font-mono text-[11px] text-midnight-danger-bright">
            {chosen.length.toLocaleString()} chosen — one batch refuses more than {MAX_MOVE_BATCH.toLocaleString()}.
            Narrow the filter and move in successive batches.
          </span>
        )}
        {!overCap && nextBlocked && <span className={labelClass}>{nextBlocked}</span>}
      </div>
      <div className="flex items-center gap-2">
        {at > 0 && step !== 'done' && (
          <TerminalButton size="small" variant="ghost" icon={<ChevronLeft className="h-3 w-3" />}
            onClick={() => setStep(STEPS[at - 1].key)} disabled={!!busy}>back</TerminalButton>
        )}
        {step !== 'dryrun' && step !== 'done' && (
          <TerminalButton size="small" onClick={() => setStep(STEPS[at + 1].key)} disabled={!!nextBlocked}>next</TerminalButton>
        )}
      </div>
    </div>
  )

  return (
    <section className="flex h-full min-h-0 min-w-0 flex-col overflow-hidden border border-midnight-border bg-midnight-surface">
      <header className="flex-none divide-y divide-midnight-border border-b border-midnight-border bg-midnight-elevated/70">
        <StepHeader step={step} />
        <Rail sourceTenant={sourceTenant} chosenCount={chosen.length} targetTenant={targetTenant} overCap={overCap} />
      </header>

      <div className="min-h-0 min-w-0 flex-1 overflow-hidden">
        {step === 'target' ? <div className="h-full overflow-auto">{bodies.target}</div>
          : step === 'done' ? <div className="h-full overflow-auto">{bodies.done}</div>
            : bodies[step]}
      </div>

      {footer}

      {plan && (
        <ConfirmMoveDialog open={confirmOpen} fromTenant={sourceTenant} toTenant={targetTenant} plan={plan}
          busy={busy === 'run'} onClose={() => { if (busy !== 'run') setConfirmOpen(false) }} onConfirm={confirmRun} />
      )}
    </section>
  )
}
