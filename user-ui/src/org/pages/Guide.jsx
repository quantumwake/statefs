// Guide.jsx: the guide at the top of the overview (lib/guide.js has the
// jobs). Each job is a row; a click opens its steps and the button that opens
// the right place under it, a second click closes it, and several can be open.
// The first job that is not done starts open.
import { ContentPanel, ListRow, ListRows, TerminalButton, studio } from '@quantumwake/terminal-ux-components'
import { Check } from 'lucide-react'
import { CodeLine, Link, NamespaceRow, muted } from '../../ui/bits'
import { useOpenRows } from '../../lib/openRows'

// Steps: what a job shows when it is open.
function Steps({ job, channels, openDialog, go, select, log }) {
  const act = () => (job.go.dialog ? openDialog(job.go.dialog) : go(job.go.section))
  return (
    <section aria-label={job.title} className="grid min-w-0 content-start gap-3">
      <p className="m-0 text-[13px] leading-relaxed text-studio-text">{job.why}</p>
      <ol className="m-0 grid gap-1.5 pl-5 text-[13px] leading-relaxed text-studio-text" style={{ listStyle: 'decimal' }}>
        {job.steps.map((s) => <li key={s}>{s}</li>)}
      </ol>
      {job.code && <div className="bg-studio-card"><CodeLine code={job.code} onCopied={() => log('command copied')} /></div>}
      {job.note && <p className={`m-0 ${muted}`}>{job.note}</p>}
      {job.pick && channels?.length > 0 && (
        <div className="grid gap-1.5">
          <span className="text-xs font-medium text-studio-faint">Open a channel</span>
          <ListRows>{channels.map((n) => <NamespaceRow key={n.namespace} n={n} onClick={() => select({ type: 'namespace', id: n.namespace })} />)}</ListRows>
        </div>
      )}
      <div className="flex flex-wrap items-center gap-4">
        {job.go && <TerminalButton size="small" variant="secondary" onClick={act}>{job.go.label}</TerminalButton>}
        {job.docs && <a className="text-[13px] text-studio-link underline-offset-2 hover:underline" href={job.docs} target="_blank" rel="noreferrer">How to install parley</a>}
        {job.pick && <Link onClick={() => go('namespaces')}>All channels</Link>}
      </div>
    </section>
  )
}

export default function Guide({ jobs, first, channels, openDialog, go, select, onHide, log }) {
  const { open, toggle } = useOpenRows(first)
  return (
    <ContentPanel span={12} title="What do you want to do?" actions={<Link onClick={onHide}>Hide the guide</Link>}>
      <ListRows label="Jobs">
        {jobs.map((j, i) => (
          <ListRow key={j.id} dense title={j.title} expanded={open.has(j.id)} onClick={() => toggle(j.id)}
            leading={j.done ? <Check className="h-4 w-4" color={studio.success} aria-hidden /> : <span className="text-xs text-studio-faint" aria-hidden>{i + 1}</span>}
            meta={j.done ? 'Done' : ''}
            details={<Steps job={j} channels={channels} openDialog={openDialog} go={go} select={select} log={log} />} />
        ))}
      </ListRows>
    </ContentPanel>
  )
}
