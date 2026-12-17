// Guide.jsx: the guide at the top of the overview (lib/guide.js has the
// jobs). The jobs are at the left; the one that is open shows its steps and
// the button that opens the right place. On a narrow screen they stack.
import { useState } from 'react'
import { ContentPanel, ListRow, ListRows, TerminalButton, studio } from '@quantumwake/terminal-ux-components'
import { Check } from 'lucide-react'
import { CodeLine, Link, NamespaceRow, muted } from '../../ui/bits'

export default function Guide({ jobs, first, channels, openDialog, go, select, onHide, log }) {
  const [chosen, setChosen] = useState('')
  const job = jobs.find((j) => j.id === (chosen || first)) || jobs[0]
  const act = () => (job.go.dialog ? openDialog(job.go.dialog) : go(job.go.section))
  return (
    <ContentPanel span={12} title="What do you want to do?" actions={<Link onClick={onHide}>Hide the guide</Link>}>
      <div className="grid gap-5 md:grid-cols-[minmax(0,2fr)_minmax(0,3fr)]">
        <ListRows>
          {jobs.map((j, i) => (
            <ListRow key={j.id} dense active={j.id === job.id} onClick={() => setChosen(j.id)} title={j.title}
              leading={j.done ? <Check className="h-4 w-4" color={studio.success} aria-hidden /> : <span className="text-xs text-studio-faint" aria-hidden>{i + 1}</span>}
              meta={j.done ? 'Done' : ''} />
          ))}
        </ListRows>
        <section aria-label={job.title} className="grid min-w-0 content-start gap-3">
          <p className="m-0 text-[13px] leading-relaxed text-studio-text">{job.why}</p>
          <ol className="m-0 grid gap-1.5 pl-5 text-[13px] leading-relaxed text-studio-text" style={{ listStyle: 'decimal' }}>
            {job.steps.map((s) => <li key={s}>{s}</li>)}
          </ol>
          {job.code && <div className="bg-studio-ground"><CodeLine code={job.code} onCopied={() => log('command copied')} /></div>}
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
      </div>
    </ContentPanel>
  )
}
