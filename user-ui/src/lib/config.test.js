import { describe, expect, it } from 'vitest'
import { normalize, DEFAULTS } from './config'

describe('normalize: clusters', () => {
  it('is off by default', () => {
    expect(DEFAULTS.clusters).toBe('off')
    expect(normalize(null).clusters).toBe('off')
    expect(normalize({}).clusters).toBe('off')
    expect(normalize({ clusters: '' }).clusters).toBe('off')
  })

  it('takes "soon"', () => {
    expect(normalize({ clusters: 'soon' }).clusters).toBe('soon')
  })

  it('reads any other value as off', () => {
    for (const v of ['on', 'SOON', 'yes', true, 1, {}, 'soon ']) {
      expect(normalize({ clusters: v }).clusters).toBe('off')
    }
  })
})
