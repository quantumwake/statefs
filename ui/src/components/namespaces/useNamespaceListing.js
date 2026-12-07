import { useEffect, useRef, useState } from 'react'
import { api } from '../../api'

const DEBOUNCE_MS = 300

// useNamespaceListing drives GET /api/v1/cluster/namespaces (the operator's
// combined tenant+group viewer, findNamespacesOperator) for a filter/page
// pair. Two things a "type in a filter box" list must get right:
//
//  1. debounce — a filter object changing on every keystroke should not
//     fire one request per keystroke.
//  2. stale-response protection — a slow page's answer must never land
//     after a newer one already has and overwrite it with old rows. An
//     AbortController per request covers both the "user typed again" and
//     the "user changed page again before this landed" cases identically:
//     the previous in-flight request is aborted the moment a new one is
//     about to start, and an aborted fetch's `catch` is told to do nothing
//     rather than surface "AbortError" as a real failure.
//
// `rows` keeps the LAST GOOD page while a new one loads (`loading` is the
// signal the caller dims them with) rather than clearing to empty, so the
// table never flashes blank on every filter change.
export function useNamespaceListing(filter, { debounce = DEBOUNCE_MS } = {}) {
  const [rows, setRows] = useState([])
  const [total, setTotal] = useState(0)
  const [loading, setLoading] = useState(false)
  const [error, setError] = useState(null)
  const abortRef = useRef(null)
  const debounceRef = useRef(null)
  const requestSeq = useRef(0)

  // Only the tenant+group+q+scope+owner+order+limit+offset fields matter
  // for "did the request shape change" — object identity on `filter`
  // itself is not stable across renders, so this stringifies the parts
  // that are actually sent.
  const key = JSON.stringify(filter)

  useEffect(() => {
    clearTimeout(debounceRef.current)
    // No tenancy AND no group named means this would fall through to the
    // directory's unscoped, unbounded search path (the one the cluster
    // tab's own single-state ResolveState warns holds "up to millions" of
    // rows and is "never listed") — the operator combined viewer
    // (findNamespacesOperator) is only reachable with one of the two set,
    // so the UI never fires a request without either.
    if (!filter || (!filter.tenant && !filter.group)) {
      abortRef.current?.abort()
      requestSeq.current++
      setRows([]); setTotal(0); setLoading(false); setError(null)
      return
    }
    debounceRef.current = setTimeout(() => {
      abortRef.current?.abort()
      const controller = new AbortController()
      abortRef.current = controller
      const seq = ++requestSeq.current
      setLoading(true)
      api.namespacesFind(filter, controller.signal)
        .then((out) => {
          if (seq !== requestSeq.current) return // superseded — a newer request already owns the screen
          setRows(out.namespaces || [])
          setTotal(out.total ?? (out.namespaces || []).length)
          setError(null)
        })
        .catch((e) => {
          if (e.name === 'AbortError') return
          if (seq !== requestSeq.current) return
          setError(String(e.message || e))
        })
        .finally(() => { if (seq === requestSeq.current) setLoading(false) })
    }, debounce)
    return () => clearTimeout(debounceRef.current)
    // eslint-disable-next-line react-hooks/exhaustive-deps
  }, [key, debounce])

  useEffect(() => () => abortRef.current?.abort(), [])

  return { rows, total, loading, error }
}
