// pictures.jsx: the small pictures of the limit screens (RFC-0035 §4.7).
// The two consoles have the same copy of this file (lib/allowedKinds.js).
//
// Each picture is an inline SVG that takes its colours from the theme, so
// there is no light file and dark file. It is 340 units wide and is never
// drawn much larger, so its text stays readable on a phone. "Yes" and "no"
// are words on the arrows: the colour is never the only signal. A screen
// reader gets the title and the description.
import { useId } from 'react'
import { studio } from '@quantumwake/terminal-ux-components'
import { capital, labelOf } from '../lib/allowedKinds'

const WIDTH = 340
const LINE = 15

function Picture({ title, desc, height, children }) {
  const id = useId()
  return (
    <div className="bg-studio-ground p-3">
      <svg role="img" aria-labelledby={`${id}-t ${id}-d`} viewBox={`0 0 ${WIDTH} ${height}`} className="mx-auto block w-full max-w-[26rem]" fontSize="12">
        <title id={`${id}-t`}>{title}</title>
        <desc id={`${id}-d`}>{desc}</desc>
        {children}
      </svg>
    </div>
  )
}

// Box: a filled shape with its words in the middle, one entry for each line.
function Box({ x, y, w, h, lines, strong = false }) {
  const top = y + h / 2 - ((lines.length - 1) * LINE) / 2
  return (
    <g>
      <rect x={x} y={y} width={w} height={h} fill={strong ? studio.selected : studio.card} />
      {lines.map((t, i) => (
        <text key={i} x={x + w / 2} y={top + i * LINE} textAnchor="middle" dominantBaseline="central" fill={studio.text} fontWeight={strong ? 600 : 400}>{t}</text>
      ))}
    </g>
  )
}

const TONE = { yes: studio.success, no: studio.danger, plain: studio.textFaint }

// Arrow: a line with a head, and its word above the middle.
function Arrow({ from, to, tone = 'plain', word = '' }) {
  const [x1, y1] = from
  const [x2, y2] = to
  const a = Math.atan2(y2 - y1, x2 - x1)
  const back = (turn) => `${x2 - 7 * Math.cos(a + turn)},${y2 - 7 * Math.sin(a + turn)}`
  return (
    <g>
      <line x1={x1} y1={y1} x2={x2} y2={y2} stroke={TONE[tone]} strokeWidth="1.5" />
      <polygon points={`${x2},${y2} ${back(0.45)} ${back(-0.45)}`} fill={TONE[tone]} />
      {word && <text x={(x1 + x2) / 2} y={(y1 + y2) / 2 - 8} textAnchor="middle" fill={TONE[tone]} fontWeight="600">{word}</text>}
    </g>
  )
}

const cut = (s, n) => (s.length > n ? s.slice(0, n - 1) + '…' : s)

// AllowedPicture: what happens when somebody posts.
export function AllowedPicture({ place }) {
  return (
    <Picture title="What happens when somebody posts" height={112}
      desc={`Somebody posts. If this type of post is allowed here, it is in the ${place}. If it is not allowed, it is refused.`}>
      <Box x={0} y={34} w={76} h={44} lines={['Somebody', 'posts']} />
      <Arrow from={[76, 56]} to={[98, 56]} />
      <Box x={100} y={26} w={94} h={60} strong lines={['Is this type', 'of post', 'allowed here?']} />
      <Arrow from={[194, 46]} to={[234, 24]} tone="yes" word="yes" />
      <Arrow from={[194, 66]} to={[234, 90]} tone="no" />
      <text x="206" y="96" textAnchor="middle" fill={studio.danger} fontWeight="600">no</text>
      <Box x={236} y={2} w={104} h={44} lines={['It is in', `the ${place}`]} />
      <Box x={236} y={68} w={104} h={44} lines={['It is refused']} />
    </Picture>
  )
}

// RolesPicture: "How it works": who sets the limits, and an example.
export function RolesPicture({ place, you }) {
  const row = (y, lines, word) => (
    <g>
      <Box x={0} y={y} w={104} h={40} lines={lines} />
      <Arrow from={[104, y + 20]} to={[254, y + 20]} tone={word[1]} word={word[0]} />
    </g>
  )
  const admin = you ? 'You' : 'An administrator'
  return (
    <Picture title="How it works" height={144}
      desc={`${admin} can set the limits. In this example, all agents can write comments in the ${place}. Only the agents that ${you ? 'you choose' : 'the administrator chooses'} can ask to merge.`}>
      {row(0, you ? ['You'] : ['Administrator'], ['set the limits', 'plain'])}
      {row(52, ['All agents'], ['comments: yes', 'yes'])}
      {row(104, you ? ['Agents that', 'you choose'] : ['Chosen agents'], ['ask to merge: yes', 'yes'])}
      <Box x={256} y={0} w={84} h={144} strong lines={[capital(place)]} />
    </Picture>
  )
}

// exampleRows: at most two things that the account can post and one that it
// cannot. The sentence below the picture has the full list.
export function exampleRows({ access, rules, can, cannot, always }) {
  if (access !== 'write' && !always) return [['yes', 'Read'], ['no', 'Post']]
  if (!rules) return [['yes', 'Read'], ['yes', 'Post anything']]
  const name = (k) => labelOf(k) || k
  // The last ones first: these are the ones that the administrator adds.
  const yes = can.length > 1 ? [can[0], can[can.length - 1]] : can
  return [...yes.map((k) => ['yes', name(k)]), ...cannot.slice(0, 1).map((k) => ['no', name(k)]), ...(can.length || cannot.length ? [] : [['no', 'Post']])]
}

// AccountPicture: what one account can do here.
export function AccountPicture({ who, place, rows }) {
  const height = Math.max(rows.length * 38 - 6, 32)
  return (
    <Picture title={`What ${who} can do in this ${place}`} height={height} desc={rows.map(([tone, what]) => `${what}: ${tone}.`).join(' ')}>
      <Box x={0} y={height / 2 - 16} w={92} h={32} strong lines={[cut(who, 12)]} />
      {rows.map(([tone, what], i) => (
        <g key={what}>
          <Arrow from={[92, height / 2]} to={[136, i * 38 + 16]} tone={tone} />
          <text x={151} y={i * 38 + 16} dominantBaseline="central" textAnchor="middle" fill={TONE[tone]} fontWeight="600">{tone}</text>
          <Box x={168} y={i * 38} w={172} h={32} lines={[cut(what, 27)]} />
        </g>
      ))}
    </Picture>
  )
}
