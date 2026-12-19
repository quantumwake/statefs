// Overview: the first page of an organization. It guides; it does not
// count. The side menu already shows each count (members, namespaces, keys,
// sessions), so this page does not repeat them.
//
//   1. the title, one sentence, and one action: New namespace
//   2. the guide: the next step, with its one button (Guide.jsx)
//   3. the newest namespaces, five rows, and a link to all of them
//
// When every job of the guide is done, or the person hides the guide, the
// page shows the namespaces and a link that shows the guide again.
import { useState } from 'react'
import { PanelGrid, ContentPanel, TerminalButton, ListRows } from '@quantumwake/terminal-ux-components'
import { Plus } from 'lucide-react'
import { api, session } from '../../api'
import { useResource } from '../../lib/cache'
import { Page, Empty, Link, NamespaceRow } from '../../ui/bits'
import { guideFor, firstOpen, guideHidden, hideGuide, allDone, withMarks, guideMarks, markGuide } from '../../lib/guide'
import { GROUP_SHARED, groupParams } from '../../lib/groups'
import { kindOf, KIND_CHANNEL } from '../../lib/kinds'
import { visibleSections } from '../sections'
import Guide from './Guide'

// Namespaces: the five newest, each opens in the inspector.
function Namespaces({ recent, go, select }) {
  const list = recent.data?.namespaces || []
  return (
    <ContentPanel span={12} title="Newest namespaces" actions={<Link onClick={() => go('namespaces')}>All namespaces</Link>}>
      {list.length === 0
        ? <Empty title={recent.loading ? 'Loading…' : 'No namespaces yet'}>{recent.loading ? null : 'Create one to start writing data.'}</Empty>
        : <ListRows label="Newest namespaces">{list.map((n) => <NamespaceRow key={n.namespace} n={n} onClick={() => select({ type: 'namespace', id: n.namespace })} />)}</ListRows>}
    </ContentPanel>
  )
}

export default function Overview({ ctx, config }) {
  const { g, go, select, openDialog, loaded, log } = ctx
  const isAdmin = session.isAdmin()
  const recent = useResource('ns-recent', () => api.namespaces('', 5))
  const shared = useResource('ns-guide', () => api.namespaces('', 5, 0, '', groupParams(GROUP_SHARED)))
  const channels = shared.data && (shared.data.namespaces || []).filter((n) => kindOf(n.scope) === KIND_CHANNEL)
  const [hidden, setHidden] = useState(guideHidden)
  const [marks, setMarks] = useState(guideMarks)
  // asked: the person clicked "Show the guide" after every job was done.
  const [asked, setAsked] = useState(false)
  const show = (on) => { hideGuide(!on); setHidden(!on); setAsked(on) }
  // The guide waits for the first answers, so the open job does not jump.
  const ready = loaded && (shared.data || shared.error)
  const jobs = withMarks(guideFor({ admin: isAdmin, plugins: visibleSections(isAdmin, config).some((x) => x.id === 'plugins'), limits: session.canSetKinds(), channels }), marks)
  const guiding = ready && !hidden && (asked || !allDone(jobs))
  const t = g.tenant || {}

  return (
    <Page title={t.display_name || session.orgName(session.tenant())}
      description={isAdmin ? 'You administer this organization: its members, keys and namespaces.' : 'Your seat in this organization: your namespaces and what is shared with you.'}
      actions={<TerminalButton icon={<Plus className="h-4 w-4" />} onClick={() => openDialog('namespace')}>New namespace</TerminalButton>}>
      <PanelGrid padding={0}>
        {guiding && <Guide jobs={jobs} first={firstOpen(jobs)} channels={channels} openDialog={openDialog} go={go} select={select} log={log}
          onHide={() => show(false)} onMark={(id, done) => setMarks((m) => markGuide(m, id, done))} />}
        <Namespaces recent={recent} go={go} select={select} />
      </PanelGrid>
      {ready && !guiding && <div><Link onClick={() => show(true)}>Show the guide</Link></div>}
    </Page>
  )
}
