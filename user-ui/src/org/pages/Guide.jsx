// Guide.jsx: the guide at the top of the overview (lib/guide.js has the
// jobs). The screen has one focal point: the next job that is not done,
// drawn large and open, with its steps and its one primary button. The other
// jobs are short rows under it, each a number (a check when done) and a
// name; a click opens one in place under its row, a second click closes it.
// Marking the focal job done makes the next one the focal point.
//
// The console cannot see some jobs (an agent on another computer). The
// person marks those as done here, so the guide moves on to the next one.
import { ContentPanel, ListRow, ListRows, TerminalButton, studio } from '@quantumwake/terminal-ux-components'
import { useEffect, useRef } from 'react'
import { Check } from 'lucide-react'
import { CodeLine, Link, NamespaceRow, muted } from '../../ui/bits'
import { useOpenRows } from '../../lib/openRows'
import { firstOpen } from '../../lib/guide'

// Primary: the one button of a job. A job with a place in the console opens
// it; the job that happens on the person's computer opens its instructions.
function Primary({ job, openDialog, go }) {
  if (job.go) return <TerminalButton size="small" onClick={() => (job.go.dialog ? openDialog(job.go.dialog) : go(job.go.section))}>{job.go.label}</TerminalButton>
  if (job.docs) return <a className="text-[13px] text-studio-link underline-offset-2 hover:underline" href={job.docs} target="_blank" rel="noreferrer">How to install parley</a>
  return null
}

// Steps: what a job shows when it is open.
function Steps({ job, n, total, channels, openDialog, go, select, onMark, log }) {
  return (
    <section aria-label={job.title} className="grid min-w-0 content-start gap-3">
      <span className="text-xs font-medium text-studio-faint">Step {n} of {total}{job.done ? ' · Done' : ''}</span>
      <p className="m-0 text-[13px] leading-relaxed text-studio-muted">{job.why}</p>
      <ol className="m-0 grid gap-1.5 pl-5 text-[13px] leading-relaxed text-studio-text" style={{ listStyle: 'decimal' }}>
        {job.steps.map((s) => <li key={s}>{s}</li>)}
      </ol>
      {job.code && <div className="bg-studio-ground"><CodeLine code={job.code} onCopied={() => log('command copied')} /></div>}
      {job.note && <p className={`m-0 ${muted}`}>{job.note}</p>}
      {job.pick && channels?.length > 0 && (
        <div className="grid gap-1.5">
          <span className="text-xs font-medium text-studio-faint">Open a channel</span>
          <ListRows>{channels.map((c) => <NamespaceRow key={c.namespace} n={c} onClick={() => select({ type: 'namespace', id: c.namespace })} />)}</ListRows>
        </div>
      )}
      <div className="flex flex-wrap items-center gap-4">
        <Primary job={job} openDialog={openDialog} go={go} />
        {job.pick && <Link onClick={() => go('namespaces')}>All channels</Link>}
        {job.done === undefined && <Link onClick={() => onMark(job.id, true)}>Mark as done</Link>}
        {job.marked && <Link onClick={() => onMark(job.id, false)}>Mark as not done</Link>}
      </div>
    </section>
  )
}

// Focal: the next job, large. Its left edge is the accent; its title is the
// largest text of the guide.
// The title takes focus (tabIndex -1) when the job before it is marked done: the button that
// was pressed is gone, and a second Enter must not mark the next job.
function Focal({ job, n, total, headingRef, ...rest }) {
  return (
    <section aria-label={`Next: ${job.title}`} className="grid gap-3 bg-studio-card p-4"
      style={{ boxShadow: `inset 3px 0 0 ${studio.accent}, inset 0 0 0 1px ${studio.line}` }}>
      <h3 ref={headingRef} tabIndex={-1} className="m-0 w-fit rounded text-[17px] font-semibold text-studio-text outline-none focus:ring-2 focus:ring-studio-link">{job.title}</h3>
      <Steps job={job} n={n} total={total} {...rest} />
    </section>
  )
}

export default function Guide({ jobs, channels, openDialog, go, select, onHide, onMark = () => {}, log }) {
  const { open, toggle } = useOpenRows()
  // The focal job: the one the page names first, else the first not done.
  // It follows the jobs, so marking it done moves the focus on by itself.
  const first = jobs.length ? firstOpen(jobs) : ''
  const focal = jobs.find((j) => j.id === first && !j.done) || jobs.find((j) => !j.done)
  // After "Mark as done" in the focal block, focus moves to the new focal title (or to the
  // closing line). The title is a heading with focus: a screen reader reads it out.
  const target = useRef(null)
  const moveFocus = useRef(false)
  useEffect(() => {
    if (!moveFocus.current) return
    moveFocus.current = false
    target.current?.focus()
  }, [focal?.id])
  const mark = (id, done) => { moveFocus.current = !!focal && id === focal.id && done; onMark(id, done) }
  const shared = { total: jobs.length, channels, openDialog, go, select, onMark: mark, log }
  return (
    <ContentPanel span={12} title="Get started" actions={<Link onClick={onHide}>Hide the guide</Link>}>
      <div className="grid gap-3">
        {focal ? <Focal key={focal.id} job={focal} n={jobs.indexOf(focal) + 1} headingRef={target} {...shared} /> : <p ref={target} tabIndex={-1} className={`m-0 outline-none ${muted}`}>Every step is done.</p>}
        <ListRows label="All steps">
          {jobs.map((j, i) => (j === focal ? null : (
            <ListRow key={j.id} dense title={j.title} expanded={open.has(j.id)} onClick={() => toggle(j.id)}
              leading={j.done ? <Check className="h-4 w-4" color={studio.success} aria-hidden /> : <span className="text-xs text-studio-faint" aria-hidden>{i + 1}</span>}
              meta={j.done ? 'Done' : ''}
              details={<Steps job={j} n={i + 1} {...shared} />} />
          )))}
        </ListRows>
      </div>
    </ContentPanel>
  )
}
