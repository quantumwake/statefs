// Guide.jsx: the guide at the top of the overview (lib/guide.js has the
// jobs). The open job comes first and is the largest thing on the page: its
// name, one line on what it gives, its steps, and one primary button. The
// list of all jobs is beside it (under it on a narrow screen), short: a job
// that is done has a check and the word "Done". A click on a job opens it.
//
// The console cannot see some jobs (an agent on another computer). The
// person marks those as done here, so the guide moves on to the next one.
import { useState } from 'react'
import { ContentPanel, ListRow, ListRows, TerminalButton, studio } from '@quantumwake/terminal-ux-components'
import { Check } from 'lucide-react'
import { CodeLine, Link, NamespaceRow, muted } from '../../ui/bits'

// Primary: the one button of a job. A job with a place in the console opens
// it; the job that happens on the person's computer opens its instructions.
function Primary({ job, openDialog, go }) {
  if (job.go) return <TerminalButton onClick={() => (job.go.dialog ? openDialog(job.go.dialog) : go(job.go.section))}>{job.go.label}</TerminalButton>
  if (job.docs) return <a className="text-[13px] text-studio-link underline-offset-2 hover:underline" href={job.docs} target="_blank" rel="noreferrer">How to install parley</a>
  return null
}

function OpenJob({ job, n, total, channels, openDialog, go, select, onMark, log }) {
  return (
    <section aria-label={job.title} className="grid min-w-0 content-start gap-3">
      <div className="grid gap-1">
        <span className="text-xs font-medium text-studio-faint">Step {n} of {total}{job.done ? ' · Done' : ''}</span>
        <h3 className="m-0 text-lg font-semibold text-studio-text">{job.title}</h3>
        <p className="m-0 text-[13px] leading-relaxed text-studio-muted">{job.why}</p>
      </div>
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
  const [chosen, setChosen] = useState('')
  const job = jobs.find((j) => j.id === (chosen || first)) || jobs[0]
  // A job marked as done moves the guide on to the next open job.
  const mark = (id, done) => { setChosen(''); onMark(id, done) }
  return (
    <ContentPanel span={12} title="Get started" actions={<Link onClick={onHide}>Hide the guide</Link>}>
      <div className="grid gap-6 md:grid-cols-[minmax(0,3fr)_minmax(0,2fr)]">
        <OpenJob job={job} n={jobs.indexOf(job) + 1} total={jobs.length} channels={channels} openDialog={openDialog} go={go} select={select} onMark={mark} log={log} />
        <div className="grid content-start gap-1.5">
          <span className="text-xs font-medium text-studio-faint">All steps</span>
          <ListRows label="All steps">
            {jobs.map((j, i) => (
              <ListRow key={j.id} dense active={j.id === job.id} onClick={() => setChosen(j.id)} title={j.title}
                leading={j.done ? <Check className="h-4 w-4" color={studio.success} aria-hidden /> : <span className="text-xs text-studio-faint" aria-hidden>{i + 1}</span>}
                meta={j.done ? 'Done' : ''} />
            ))}
          </ListRows>
        </div>
      </div>
    </ContentPanel>
  )
}
