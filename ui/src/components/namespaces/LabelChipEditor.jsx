import { useState } from 'react'
import { TerminalInput, TerminalButton } from '@quantumwake/terminal-ux-components'
import { Plus, X } from 'lucide-react'
import { Chip, label as labelClass } from '../TenantsPanel'

// LabelChipEditor — a key=value chip editor for the scope containment
// filter (?scope=). There is no library primitive for a STRUCTURED
// key/value chip list (TerminalTagField is a flat list of plain-string
// tags), so this composes TerminalInput + TerminalButton + the tenants
// panel's own Chip, the same way every other small filter control in this
// console is wired rather than pulled from the library whole.
export default function LabelChipEditor({ pairs, onChange }) {
  const [key, setKey] = useState('')
  const [value, setValue] = useState('')

  const add = () => {
    const k = key.trim()
    if (!k) return
    // Replacing a same-key chip rather than appending a duplicate: a scope
    // containment filter can only mean one value per key at a time.
    onChange([...pairs.filter((p) => p.key !== k), { key: k, value }])
    setKey(''); setValue('')
  }
  const remove = (k) => onChange(pairs.filter((p) => p.key !== k))

  return (
    <div className="flex flex-col gap-1.5">
      <span className={labelClass}>labels (scope)</span>
      <div className="flex flex-wrap items-center gap-1.5">
        {pairs.map((p) => (
          <Chip key={p.key} color="#60a5fa">
            <span>{p.key}={p.value}</span>
            <button onClick={() => remove(p.key)} className="ml-0.5 opacity-70 hover:opacity-100" title={`remove ${p.key}`}><X size={10} /></button>
          </Chip>
        ))}
        {pairs.length === 0 && <span className="text-[10px] italic text-midnight-text-subdued">no label filter</span>}
      </div>
      <div className="flex items-center gap-1.5">
        <TerminalInput size="small" placeholder="key" value={key} onChange={(e) => setKey(e.target.value)}
          onKeyDown={(e) => e.key === 'Enter' && add()} className="w-28" />
        <span className="text-midnight-text-subdued">=</span>
        <TerminalInput size="small" placeholder="value" value={value} onChange={(e) => setValue(e.target.value)}
          onKeyDown={(e) => e.key === 'Enter' && add()} className="w-32" />
        <TerminalButton size="small" variant="ghost" icon={<Plus className="h-3 w-3" />} onClick={add} disabled={!key.trim()} title="add label" />
      </div>
    </div>
  )
}
