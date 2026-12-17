// Properties.jsx: the page, and beside it the properties of the one thing
// that is selected (a member, a credential, a namespace…).
//
//   beside     (the default) a fixed panel at the right edge. Its edge drags
//              to resize it, and it collapses to a strip.
//   floating   the library's Window, for a person who prefers it.
//   phone      a Window over the whole page: there is no room beside it.
//
// A new selection always shows: it opens a collapsed panel and brings back a
// minimized window. The page stays mounted in each form, so a change of the
// form loses no scroll position and no filter.
import { useCallback, useEffect, useRef, useState } from 'react'
import { TerminalSplit, Window, WindowManager, useAppShell, useWindowManager } from '@quantumwake/terminal-ux-components'
import { ArrowLeft, PanelRight, PanelRightClose, PanelRightOpen, PictureInPicture2, X } from 'lucide-react'
import { MIN_WIDTH, panelSizes, readPanel, writePanel, MIN_SPACE, widthOf } from '../lib/panel'

const DIVIDER = 7

function IconButton({ label, icon: Icon, onClick }) {
  return (
    <button type="button" aria-label={label} title={label} onClick={onClick} className="tux-icon-btn tux-focus inline-flex h-6 w-6 flex-none items-center justify-center rounded border-0 bg-transparent text-studio-faint hover:text-studio-text">
      <Icon className="h-4 w-4" aria-hidden />
    </button>
  )
}

// useWidth measures an element, again each time it changes.
function useWidth(ref) {
  const [width, setWidth] = useState(0)
  useEffect(() => {
    const el = ref.current
    if (!el || typeof ResizeObserver === 'undefined') return undefined
    const seen = new ResizeObserver(() => setWidth(el.getBoundingClientRect().width))
    seen.observe(el)
    return () => seen.disconnect()
  }, [ref])
  return width
}

// Floating: the window form. It is a child of the WindowManager, so it can
// bring itself back when the selection changes.
function Floating({ sel, title, back, narrow, phone, onDock, onClose, children }) {
  const manager = useWindowManager()
  const restore = useRef(manager?.restore)
  restore.current = manager?.restore
  useEffect(() => { restore.current?.('inspector') }, [sel])
  return (
    <Window id="inspector" title={title} titleText={title} onClose={onClose}
      defaultAnchor="end" defaultRect={{ x: 12, y: 12, width: 440, height: '94%' }}
      defaultMaximized={phone} minimizable maximizable padding={0}
      actions={<>{back}{!narrow && <IconButton label="Show beside the page" icon={PanelRight} onClick={onDock} />}</>}>
      {children}
    </Window>
  )
}

// WithProperties draws the page (`children`) and the properties (`view`) of
// `sel`. With no selection, the page has all the space. `backTo` names the
// thing that onBack returns to.
export function WithProperties({ sel, title, view, backTo, onBack, onClose, children }) {
  const phone = !!useAppShell()?.narrow
  const [panel, setPanel] = useState(readPanel)
  const [collapsed, setCollapsed] = useState(false)
  // The measure is of the whole space, with the strip of a collapsed panel.
  // Without the strip, a collapse could take the space under MIN_SPACE: the
  // panel became a window, the strip went away, and the two changed for ever.
  const box = useRef(null)
  const total = Math.max(useWidth(box) - DIVIDER, 0)
  // Before the first measure (0) only the phone counts.
  const narrow = phone || (total > 0 && total < MIN_SPACE)
  const change = useCallback((more) => setPanel((p) => { const next = { ...p, ...more }; writePanel(next); return next }), [])
  useEffect(() => { setCollapsed(false) }, [sel])

  const floating = narrow || panel.floating
  const beside = !!sel && !floating
  const back = backTo ? <IconButton label={`Back to ${backTo.toLowerCase()}`} icon={ArrowLeft} onClick={onBack} /> : null
  return (
    <WindowManager>
      <div ref={box} className="flex h-full min-h-0">
        <div className="flex min-w-0 flex-1">
          <TerminalSplit className="min-w-0 flex-1" look="studio" dividerSize={DIVIDER} minSize={MIN_WIDTH} dividerLabels={['Resize the properties']}
            sizes={panelSizes(panel.width, total)} onSizesChange={([, share]) => total > 0 && change({ width: widthOf(share, total) })}
            collapsed={[false, !beside || collapsed]}>
            <div key="page" className="h-full min-w-0 flex-1 overflow-auto">{children}</div>
            <section key="properties" aria-label="Properties" className="h-full min-w-0 flex-1">
              {beside && (
                <div className="flex h-full min-w-0 flex-col bg-studio-panel">
                  <header className="flex h-10 flex-none items-center gap-1 border-b border-studio-rule px-3">
                    {back}
                    <h2 className="m-0 min-w-0 flex-1 truncate text-[13px] font-semibold text-studio-text">{title}</h2>
                    <IconButton label="Show as a window" icon={PictureInPicture2} onClick={() => change({ floating: true })} />
                    <IconButton label="Collapse" icon={PanelRightClose} onClick={() => setCollapsed(true)} />
                    <IconButton label="Close" icon={X} onClick={onClose} />
                  </header>
                  <div className="tux-scroll min-h-0 flex-1 overflow-auto">{view}</div>
                </div>
              )}
            </section>
          </TerminalSplit>
        </div>
        {beside && collapsed && (
          <button type="button" aria-label={`Show the properties: ${title}`} title="Show the properties" onClick={() => setCollapsed(false)}
            className="tux-focus flex w-9 flex-none flex-col items-center gap-3 border-0 border-l border-studio-rule bg-studio-panel py-3 text-studio-faint hover:text-studio-text">
            <PanelRightOpen className="h-4 w-4" aria-hidden />
            <span className="text-xs" style={{ writingMode: 'vertical-rl' }}>{title}</span>
          </button>
        )}
      </div>
      {sel && floating && (
        <Floating sel={sel} title={title} back={back} narrow={narrow} phone={phone} onClose={onClose} onDock={() => change({ floating: false })}>{view}</Floating>
      )}
    </WindowManager>
  )
}
