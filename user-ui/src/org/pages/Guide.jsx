// Guide.jsx: the guide at the top of the overview (lib/guide.js has the
// jobs). Each job is a row: its number (a check when it is done) and its name.
// A click opens the job under its row: what it gives, its steps, and one
// primary button. A second click closes it, and several can be open. The first
// job that is not done starts open.
//
// The console cannot see some jobs (an agent on another computer). The
// person marks those as done here, so the guide moves on to the next one.
import { ContentPanel, ListRow, ListRows, TerminalButton, studio } from '@quantumwake/terminal-ux-components'
import { Check } from 'lucide-react'
import { CodeLine, Link, NamespaceRow, muted } from '../../ui/bits'
import { useOpenRows } from '../../lib/openRows'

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

export default function Guide({ jobs, first, channels, openDialog, go, select, onHide, onMark = () => {}, log }) {
  const { open, toggle, move } = useOpenRows(first)
  // A job marked as done moves the guide on: the next job that is not done opens.
  const mark = (id, done) => {
    onMark(id, done)
    if (!done) return
    const next = jobs.find((j) => j.id !== id && !j.done)
    if (next) move(id, next.id)
  }
  return (
    <ContentPanel span={12} title="Get started" actions={<Link onClick={onHide}>Hide the guide</Link>}>
      <ListRows label="All steps">
        {jobs.map((j, i) => (
          <ListRow key={j.id} dense title={j.title} expanded={open.has(j.id)} onClick={() => toggle(j.id)}
            leading={j.done ? <Check className="h-4 w-4" color={studio.success} aria-hidden /> : <span className="text-xs text-studio-faint" aria-hidden>{i + 1}</span>}
            meta={j.done ? 'Done' : ''}
            details={<Steps job={j} n={i + 1} total={jobs.length} channels={channels} openDialog={openDialog} go={go} select={select} onMark={mark} log={log} />} />
        ))}
      </ListRows>
    </ContentPanel>
  )
}
