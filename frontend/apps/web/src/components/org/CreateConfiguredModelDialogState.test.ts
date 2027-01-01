import { describe, expect, it } from 'vitest'
import * as z from 'zod'

import slugCases from '../../../../../../testdata/shared-openrouter-slugs.json?raw'
import {
  configuredModelDraft,
  configuredModelDraftError,
  configuredModelDraftRequest,
  configuredModelSuggestedName,
  configuredModelTokenLimitsError,
  discoveredModelMatches,
  isRestrictedOpenRouterSlug,
  reasoningSource,
} from './CreateConfiguredModelDialogState'

const discovered = {
  slug: 'nvidia/nemotron-3.5-light',
  display_name: 'NVIDIA Nemotron 3.5 Light',
  context_window_tokens: 262_144,
  max_output_tokens: 16_384,
}

it('agrees with the server on shared OpenRouter slugs', () => {
  const cases = z
    .object({ allowed: z.array(z.string()), restricted: z.array(z.string()) })
    .parse(JSON.parse(slugCases))
  for (const slug of cases.allowed) expect(isRestrictedOpenRouterSlug(slug), slug).toBe(false)
  for (const slug of cases.restricted) expect(isRestrictedOpenRouterSlug(slug), slug).toBe(true)
})

describe('configured model drafts', () => {
  it('names a discovered model after its slug and keeps its reported limits', () => {
    const draft = configuredModelDraft(discovered)
    expect(draft).toEqual({
      id: draft.id,
      slug: discovered.slug,
      name: discovered.slug,
      contextWindowTokens: '262144',
      maxOutputTokens: '16384',
      supportsReasoning: true,
      supportedReasoningEfforts: [],
    })
    expect(configuredModelDraftError(draft)).toBe('')
    expect(configuredModelDraftRequest(draft)).toEqual({
      name: discovered.slug,
      provider_model_slug: discovered.slug,
      context_window_tokens: 262_144,
      max_output_tokens: 16_384,
      supports_tools: true,
      supports_reasoning: true,
    })
    const responses = configuredModelDraft(discovered, undefined, 'openai-responses')
    expect(responses.supportsReasoning).toBe(false)
  })

  it('keeps the reasoning support a discovered model reports', () => {
    const draft = configuredModelDraft({
      ...discovered,
      supports_reasoning: true,
      supported_reasoning_efforts: ['low', 'high'],
    })
    expect(configuredModelDraftRequest(draft)).toMatchObject({
      supports_reasoning: true,
      supported_reasoning_efforts: ['low', 'high'],
    })
  })

  it('takes reasoning from a configuration with it on, or else from the catalog', () => {
    const listed = { slug: 'model', supports_reasoning: true, supported_reasoning_efforts: ['low'] }
    const on = { supports_reasoning: true, supported_reasoning_efforts: ['high'] }
    const off = { supports_reasoning: false, supported_reasoning_efforts: [] }
    expect(reasoningSource(on, listed)).toBe(on)
    expect(reasoningSource(on, { slug: 'model' })).toBe(on)
    expect(reasoningSource(off, listed)).toBe(listed)
    expect(reasoningSource(off, undefined)).toBe(off)
  })

  it('gives each draft its own id, so a slug can be picked twice', () => {
    expect(configuredModelDraft(discovered).id).not.toBe(configuredModelDraft(discovered).id)
  })

  it('shortens names for slugs too long to be resource names', () => {
    const slug = `vendor/${'a'.repeat(80)}`
    const draft = configuredModelDraft({ slug })
    expect(draft.name).toBe(configuredModelSuggestedName(slug))
    expect(draft.name.length).toBeLessThanOrEqual(64)
  })

  it('numbers the suggested name past names already taken and rejects a taken name', () => {
    const taken = new Set([discovered.slug, `${discovered.slug}-2`])
    const draft = configuredModelDraft(discovered, taken)
    expect(draft.name).toBe(`${discovered.slug}-3`)
    expect(configuredModelDraftError(draft, taken)).toBe('')
    expect(configuredModelDraftError({ ...draft, name: discovered.slug }, taken)).toContain(
      'already uses this name',
    )
  })

  it('requires a context window for models without reported limits', () => {
    const draft = configuredModelDraft({ slug: 'custom-model' })
    expect(configuredModelDraftError(draft)).toContain('Enter the context window')
    const completed = { ...draft, contextWindowTokens: '100000' }
    expect(configuredModelDraftError(completed)).toBe('')
    expect(configuredModelDraftRequest(completed)).not.toHaveProperty('max_output_tokens')
  })

  it('rejects an empty name and out-of-range token limits', () => {
    const draft = configuredModelDraft(discovered)
    expect(configuredModelDraftError({ ...draft, name: '' })).not.toBe('')
    expect(configuredModelDraftError({ ...draft, maxOutputTokens: '262144' })).toContain(
      'Max output must be',
    )
    expect(configuredModelDraftError({ ...draft, contextWindowTokens: '1' })).toContain(
      'Context window must be',
    )
  })
})

describe('configured model token limits', () => {
  const values = { contextWindowTokens: '100000', maxOutputTokens: '', defaultMaxOutputTokens: '' }

  it.each(['0', '-1', '1.5', '100000', '100001'])('rejects invalid capacity %s', (capacity) => {
    expect(configuredModelTokenLimitsError({ ...values, maxOutputTokens: capacity })).toContain(
      'Max output must be',
    )
  })

  it.each(['0', '-1', '1.5', '100000', '100001'])(
    'rejects invalid request allowance %s',
    (allowance) => {
      expect(
        configuredModelTokenLimitsError({ ...values, defaultMaxOutputTokens: allowance }),
      ).toContain('Default output must be')
    },
  )

  it('rejects a default allowance above max output', () => {
    expect(
      configuredModelTokenLimitsError({
        ...values,
        maxOutputTokens: '1000',
        defaultMaxOutputTokens: '2000',
      }),
    ).toContain('Default output must be')
  })
})

describe('discoveredModelMatches', () => {
  it('matches slugs and display names case-insensitively', () => {
    expect(discoveredModelMatches(discovered, 'NEMOTRON')).toBe(true)
    expect(discoveredModelMatches(discovered, 'light')).toBe(true)
    expect(discoveredModelMatches(discovered, 'qwen')).toBe(false)
    expect(discoveredModelMatches(discovered, '  ')).toBe(true)
  })
})
