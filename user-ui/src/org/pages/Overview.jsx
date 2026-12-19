// Overview — the first page of an organization. First what to do next (the
// guide), then the newest namespaces (a click opens one under its row) and what
// happened in this session, and
// last the numbers: members, namespaces, credentials, live sessions, how the
// seats and keys break down, and who you are here.
import { useState } from 'react'
import { PanelGrid, ContentPanel, StatTile, TerminalButton, ListRows, studio } from '@quantumwake/terminal-ux-components'
// The view's own subpath: the overview pulls in the bar chart only, not
// the whole dashboard package (pivot tables, every nivo chart).
import { BarView } from '@quantumwake/terminal-ux-dashboard-components/views/BarView'
import { Plus, UserPlus, MailPlus, KeyRound } from 'lucide-react'
import { api, session } from '../../api'
import { useResource } from '../../lib/cache'
import { Page, Prop, Empty, Link, NamespaceRow, fmtDate, muted } from '../../ui/bits'
import { guideFor, firstOpen, guideHidden, hideGuide } from '../../lib/guide'
import { GROUP_SHARED, groupParams } from '../../lib/groups'
import { kindOf, KIND_CHANNEL } from '../../lib/kinds'
import { visibleSections } from '../sections'
import Guide from './Guide'
import { NamespaceDetailsOf } from '../inspect/inspect'
import { useOpenRows } from '../../lib/openRows'

// BAR: the overview's bar charts — counts, so whole-number ticks only, no
// axis legends (the panel title says what is counted), the theme's first
// series colour and text colours (docs/STYLE-GUIDE.md, data visualisation).
const BAR = {
  showXLegend: false, showYLegend: false, maxXTicks: 4, margin: { top: 8, right: 16, bottom: 28, left: 84 },
  seriesColors: [studio.series[0]], textColor: studio.textFaint, gridColor: studio.line, background: 'transparent',
  tooltipBg: studio.card, tooltipColor: studio.text,
}
// ROW_TOP / ROW_BOTTOM: each row of blocks has one fixed height, so the
// blocks line up however many members, namespaces or events there are; what
// does not fit scrolls inside its block (ContentPanel's height does this).
// Below 720px the grid is one column, the same heights stack.
const ROW_TOP = 360
const ROW_BOTTOM = 340
const whole = (v) => (Number.isInteger(Number(v)) ? String(v) : '')

// countBy: [{group, value}] for a bar chart, in a fixed order.
export function countBy(list, key, order) {
  const by = {}
  for (const x of list) by[x[key]] = (by[x[key]] || 0) + 1
  const keys = [...order, ...Object.keys(by).filter((k) => !order.includes(k))]
  return keys.map((k) => ({ group: k.replace('_', ' '), value: by[k] || 0 }))
}

export default function Overview({ ctx, config }) {
  const { g, people, go, select, openDialog, activity, loaded, log } = ctx
  const everyone = people || g.members
  const isAdmin = session.isAdmin()
  const live = Object.values(g.session_counts || {}).reduce((a, b) => a + b, 0)
  const rows = useOpenRows()
  const recent = useResource('ns-recent', () => api.namespaces('', 5))
  const shared = useResource('ns-guide', () => api.namespaces('', 5, 0, '', groupParams(GROUP_SHARED)))
  const channels = shared.data && (shared.data.namespaces || []).filter((n) => kindOf(n.scope) === KIND_CHANNEL)
  const [hidden, setHidden] = useState(guideHidden)
  const show = (on) => { hideGuide(!on); setHidden(!on) }
  // The guide waits for the first answers, so the open job does not jump.
  const ready = loaded && (shared.data || shared.error)
  const jobs = guideFor({ admin: isAdmin, plugins: visibleSections(isAdmin, config).some((x) => x.id === 'plugins'), limits: session.canSetKinds(), channels })
  const t = g.tenant || {}

  return (
    <Page title={t.display_name || session.orgName(session.tenant())}
      description={isAdmin ? 'You administer this organization: seat members, invite people, issue keys and share namespaces.' : 'Your seat in this organization: your namespaces, what is shared with you, and your keys.'}
      actions={(
        <>
          <TerminalButton icon={<Plus className="h-4 w-4" />} onClick={() => openDialog('namespace')}>New namespace</TerminalButton>
          {hidden && <TerminalButton variant="ghost" onClick={() => show(true)}>Show the guide</TerminalButton>}
          {isAdmin && <TerminalButton variant="secondary" icon={<MailPlus className="h-4 w-4" />} onClick={() => openDialog('invite')}>Invite a person</TerminalButton>}
        </>
      )}>
      <PanelGrid padding={0}>
        {!hidden && ready && <Guide jobs={jobs} first={firstOpen(jobs)} channels={channels} openDialog={openDialog} go={go} select={select} log={log} onHide={() => show(false)} />}

        <ContentPanel span={6} height={ROW_TOP} title="Newest namespaces" actions={<Link onClick={() => go('namespaces')}>All namespaces</Link>}>
          {(recent.data?.namespaces || []).length === 0
            ? <Empty title={recent.loading ? 'Loading…' : 'No namespaces yet'}>{recent.loading ? null : 'Create one to start writing data.'}</Empty>
            : <ListRows>{recent.data.namespaces.map((n) => (
              <NamespaceRow key={n.namespace} n={n} expanded={rows.open.has(n.namespace)} onClick={() => rows.toggle(n.namespace)}
                details={<NamespaceDetailsOf id={n.namespace} graph={ctx.gi} grantsTick={ctx.grantsTick} onQuery={() => ctx.queryNamespace(n.namespace)} onSelect={select} onRefresh={ctx.refresh} onShare={ctx.share} onChangeGrant={ctx.changeGrant} log={log} />} />
            ))}</ListRows>}
        </ContentPanel>
        <ContentPanel span={6} height={ROW_TOP} title="This session" padding={0}>
          {activity.events.length === 0
            ? <p className={`m-0 px-4 py-3 ${muted}`}>Nothing yet — what you do here (seat, invite, grant, query) is listed, newest first.</p>
            : activity.events.slice(0, 8).map((e, i) => (
              <div key={i} className="flex gap-3 border-b border-studio-rule px-4 py-2 text-[13px] last:border-b-0"><span className="flex-none font-mono text-xs text-studio-faint">{e.at.toLocaleTimeString()}</span><span className="text-studio-text">{e.m}</span></div>
            ))}
        </ContentPanel>

        <StatTile span={3} label="Members" value={loaded ? everyone.length : '…'} note="Seated here" onClick={() => go('members')} title="Open members" />
        <StatTile span={3} label="Namespaces" value={loaded ? (g.namespace_count || 0).toLocaleString() : '…'} note={isAdmin ? 'In this organization' : 'Yours and shared with you'} onClick={() => go('namespaces')} title="Open namespaces" />
        <StatTile span={3} label="Credentials" value={loaded ? g.authenticators.length : '…'} note={isAdmin ? 'Keys and passwords' : 'Yours'} onClick={() => go('credentials')} title="Open credentials" />
        <StatTile span={3} label="Live sessions" value={loaded ? live : '…'} note="Unexpired tokens" onClick={() => go('sessions')} title="Open sessions" />

        <ContentPanel span={4} height={ROW_BOTTOM} title="Members by kind" padding={0} actions={<Link onClick={() => go('members')}>All members</Link>}>
          <div className="h-48">{everyone.length ? <BarView groupColumn="group" valueColumn="value" layout="horizontal" style={BAR} yFormat={whole} data={countBy(everyone, 'kind', ['person', 'service', 'agent'])} /> : <Empty>No members visible</Empty>}</div>
        </ContentPanel>
        <ContentPanel span={4} height={ROW_BOTTOM} title="Credentials by kind" padding={0} actions={<Link onClick={() => go('credentials')}>All credentials</Link>}>
          <div className="h-48">{g.authenticators.length ? <BarView groupColumn="group" valueColumn="value" layout="horizontal" style={BAR} yFormat={whole} data={countBy(g.authenticators, 'kind', ['password', 'api_key', 'public_key'])} /> : <Empty>No credentials yet</Empty>}</div>
        </ContentPanel>
        <ContentPanel span={4} height={ROW_BOTTOM} title="You here" padding={0}>
          <Prop k="Signed in as" v={session.displayName()} />
          {session.displayName() !== session.username() && <Prop k="Seat" v={session.username()} mono />}
          <Prop k="Role" v={isAdmin ? 'Admin' : 'Member'} />
          <Prop k="Capabilities" v={(session.claims().caps || []).join(' · ') || 'full'} />
          <Prop k="Organization" v={session.tenant()} mono />
          <Prop k="Created" v={fmtDate(t.created_at)} />
          <div className="flex flex-wrap gap-2 px-4 py-3">
            <TerminalButton size="small" variant="secondary" icon={<KeyRound className="h-4 w-4" />} onClick={() => go('credentials')}>My keys</TerminalButton>
            {isAdmin && <TerminalButton size="small" variant="secondary" icon={<UserPlus className="h-4 w-4" />} onClick={() => openDialog('seat')}>Seat a member</TerminalButton>}
          </div>
        </ContentPanel>
      </PanelGrid>
    </Page>
  )
}
