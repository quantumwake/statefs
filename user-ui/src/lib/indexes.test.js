import { describe, expect, it } from 'vitest'
import { columnOptions, definitionError, definitionOf, indexStatus, memberProgress, needsPolling, rowsWord } from './indexes'

describe('definitionError', () => {
  it('asks for a name, a valid name, a new name and a field', () => {
    expect(definitionError({ name: '', column: 'a', type: 'hash' })).toMatch(/name is required/)
    expect(definitionError({ name: '_x', column: 'a', type: 'hash' })).toMatch(/may not/)
    expect(definitionError({ name: 'a/b', column: 'a', type: 'hash' })).toMatch(/may not/)
    expect(definitionError({ name: 'by_user', column: 'a', type: 'hash' }, [{ name: 'by_user' }])).toMatch(/already exists/)
    expect(definitionError({ name: 'by_user', column: '', type: 'hash' })).toMatch(/field/)
    expect(definitionError({ name: 'by_user', column: 'user', type: 'hash' })).toBe('')
  })

  it('asks a vector index for its dimensions and model', () => {
    expect(definitionError({ name: 'v', column: 'e', type: 'vector', dimensions: '', model: 'm' })).toMatch(/dimensions/)
    expect(definitionError({ name: 'v', column: 'e', type: 'vector', dimensions: '3', model: '' })).toMatch(/model/)
    expect(definitionError({ name: 'v', column: 'e', type: 'vector', dimensions: '3', model: 'm' })).toBe('')
  })
})

describe('definitionOf', () => {
  it('sends the vector fields only for a vector index', () => {
    expect(definitionOf({ name: ' by_user ', type: 'hash', column: 'user', dimensions: '3', model: 'm' })).toEqual({ name: 'by_user', type: 'hash', column: 'user' })
    expect(definitionOf({ name: 'v', type: 'vector', column: 'e', dimensions: '3', metric: '', model: 'm' })).toEqual({ name: 'v', type: 'vector', column: 'e', dimensions: 3, metric: 'cosine', model: 'm' })
  })
})

describe('memberProgress', () => {
  it('counts rows from the 0-based mark and never shows unknown as zero', () => {
    expect(memberProgress({ state: 'building', built_through: 499999 }, 1000000)).toMatchObject({ indexed: 500000, ratio: 0.5 })
    expect(memberProgress({ state: 'unreported', reason: 'index_not_open' }, 1000000)).toMatchObject({ indexed: undefined, ratio: undefined, reason: 'not open on it now (idle)' })
    expect(memberProgress({ state: 'unreported', reason: 'older_declaration' }, 10).reason).toBe('has not taken the change yet')
    expect(memberProgress({ state: 'ready', built_through: 9 }, undefined).ratio).toBeUndefined()
  })
})

describe('indexStatus and needsPolling', () => {
  const row = (...members) => ({ members })
  it('ignores dead members and waits for silent live ones', () => {
    expect(indexStatus(row({ status: 'ACTIVE', state: 'ready' }, { status: 'DEAD', state: 'unreported' }))).toBe('ready')
    expect(indexStatus(row({ status: 'ACTIVE', state: 'ready' }, { status: 'ACTIVE', state: 'building' }))).toBe('building')
    expect(indexStatus(row({ status: 'ACTIVE', state: 'ready' }, { status: 'ACTIVE', state: 'unreported' }))).toBe('waiting')
    expect(needsPolling({ indexes: [row({ status: 'ACTIVE', state: 'ready' })] })).toBe(false)
    expect(needsPolling({ indexes: [row({ status: 'ACTIVE', state: 'building' })] })).toBe(true)
  })
})

describe('rowsWord', () => {
  it('reads like the CLI', () => {
    expect(rowsWord(500000, 1000000)).toBe('500,000 / 1,000,000 rows')
    expect(rowsWord(undefined, 10)).toBe('— / 10 rows')
    expect(rowsWord(12, undefined)).toBe('12 rows')
  })
})

describe('columnOptions', () => {
  it('lists the columns a kind can index first', () => {
    const columns = [{ name: 'embedding', type: 'vector' }, { name: 'user', type: 'string' }, { name: 'seq', type: 'int64' }]
    expect(columnOptions(columns, 'hash').map((o) => o.value)).toEqual(['seq', 'user', 'embedding'])
    expect(columnOptions(columns, 'vector')[0].value).toBe('embedding')
  })
})
