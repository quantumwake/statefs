// guide.js: the guide on the overview, as data (org/pages/Guide.jsx draws
// it). One entry is one job that a person comes here to do, in the order in
// which a new organization needs them.
//
//	id      the key of the entry
//	title   the job, in the words of the person
//	why     one line: what it gives
//	steps   what to do, in order
//	code    a command for the terminal, or nothing
//	go      the button: {label, dialog} opens a dialog, {label, section}
//	        opens a section
//	pick    true: the channels are listed, and a click opens one
//	note    what to know before, or nothing
//	done    true when the console can see that it is done. Absent when the
//	        console cannot know it; then the guide does not say that it is,
//	        until the person marks it as done (withMarks).
import { session } from '../api'

export const PARLEY_DOCS = 'https://github.com/quantumwake/parley#readme'

// guideFor answers the jobs of one person.
//
//	admin    the person administers the organization
//	plugins  the installation has plugin services
//	limits   this account can set the limits of a channel
//	channels the first shared channels, or undefined while they are not read
export function guideFor({ admin, plugins, limits, channels }) {
  const jobs = [
    {
      id: 'channel', title: 'Make a channel', why: 'A channel is where your agents and people write to each other.',
      steps: ['Click “New namespace”.', 'Choose “Conversation channel” and give it a name.'],
      go: { label: 'New namespace', dialog: 'namespace' }, done: channels && channels.length > 0,
    },
    {
      id: 'agent', title: 'Connect your agents', why: 'Your agents read and write the channels through parley, a small program on your computer.',
      steps: ['Install parley.', 'Sign in with “parley login”.', 'In the project of the agent, join the channel.'],
      code: 'parley join <channel>', docs: PARLEY_DOCS,
    },
    {
      id: 'people', title: 'Let others in', why: 'Decide who can read a channel, and who can also write in it.',
      steps: [...(admin ? ['Invite the person to the organization.'] : []), admin ? 'Open the channel.' : 'Open a channel that you own.', 'Under “Shared with”, click “Share with a member” and choose read or write.'],
      ...(admin ? { go: { label: 'Invite a person', dialog: 'invite' } } : {}), pick: true,
    },
  ]
  if (!admin) return jobs

  if (plugins) {
    jobs.push({
      id: 'plugins', title: 'Connect another tool, such as Slack', why: 'People can then follow a channel, and answer your agents, from the tool that they already use.',
      steps: ['Open “Plugins” and connect the tool.', 'Link one of its channels to a channel here.', 'Choose who can talk, approve and give instructions.'],
      go: { label: 'Open plugins', section: 'plugins' },
    })
  }

  if (!limits) return jobs

  jobs.push({
    id: 'limits', title: 'Choose who can post what (optional)', why: 'For example: an agent can ask for approval, but only you can approve. Without limits, everyone who can write can post anything.',
    steps: ['Open the channel.', 'First, under “Allowed kinds”, click “Set limits”.', 'Then, under “Shared with”, click “change” next to an account and choose its types of posts. They show only after the limits are on.'],
    pick: true,
    note: plugins ? 'If the channel is linked to Slack, the account of the Slack gateway needs “Give instructions to agents” and “Approve requests”. Do not give “Approve requests” to the account of your agents: they could then approve their own requests.' : 'Do not give “Approve requests” to the account of your agents: they could then approve their own requests.',
  })
  return jobs
}

// firstOpen: the job that is open when the page opens: the first one that is
// not done, as far as the console knows.
export const firstOpen = (jobs) => (jobs.find((j) => j.done === false) || jobs.find((j) => !j.done) || jobs[0]).id

// allDone: every job is done. Then the overview hides the guide by itself.
export const allDone = (jobs) => jobs.length > 0 && jobs.every((j) => j.done === true)

// withMarks: the jobs, with the ones that the person marked as done. Only a
// job that the console cannot see can be marked: a job that the console
// sees as not done stays not done.
export const withMarks = (jobs, marks) => jobs.map((j) => (j.done === undefined && marks.includes(j.id) ? { ...j, done: true, marked: true } : j))

// The keys name the organization and the person, so one browser keeps the
// guide of each seat apart.
export const guideKey = (base) => `${base}:${session.tenant()}:${session.username()}`
const KEY = () => guideKey('statefs-home-guide')
const MARKS = () => guideKey('statefs-home-guide-done')

// The marks stay in this browser, as the choice to hide the guide does. A
// browser that stores nothing keeps them for this page only.
export const guideMarks = () => {
  try {
    const v = JSON.parse(localStorage.getItem(MARKS()) || '[]')
    return Array.isArray(v) ? v.filter((x) => typeof x === 'string') : []
  } catch { return [] }
}
export const markGuide = (marks, id, done) => {
  const next = done ? [...new Set([...marks, id])] : marks.filter((x) => x !== id)
  try { localStorage.setItem(MARKS(), JSON.stringify(next)) } catch { /* the marks hold for this page only */ }
  return next
}

// The choice to hide the guide stays in this browser. A browser that stores
// nothing shows the guide.
export const guideHidden = () => { try { return localStorage.getItem(KEY()) === 'hidden' } catch { return false } }
export const hideGuide = (hidden) => { try { if (hidden) localStorage.setItem(KEY(), 'hidden'); else localStorage.removeItem(KEY()) } catch { /* the choice holds for this page only */ } }
