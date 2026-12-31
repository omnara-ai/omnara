import { describe, expect, it } from 'vitest'

import {
  ConfigMergeError,
  configSectionKeys,
  diffHunks,
  diffLines,
  diffSections,
  diffStats,
  mergeConfigSection,
  sourceForFormat,
} from '@/components/agents/agentConfigVersionDiff'

const v1 = `# Support agent
instruction: Be brief.
model:
  provider_config: openai-prod
  name: gpt-small
tools:
  shell: deny
`

const v2 = `# Support agent
instruction: Be thorough.
model:
  provider_config: openai-prod
  name: gpt-large
skills:
  - triage
`

describe('diffLines', () => {
  it('marks added, removed, and unchanged lines with their line numbers', () => {
    const lines = diffLines('a\nb\nc\n', 'a\nx\nc\nd\n')
    expect(lines).toEqual([
      { kind: 'same', text: 'a', oldLine: 1, newLine: 1 },
      { kind: 'removed', text: 'b', oldLine: 2 },
      { kind: 'added', text: 'x', newLine: 2 },
      { kind: 'same', text: 'c', oldLine: 3, newLine: 3 },
      { kind: 'added', text: 'd', newLine: 4 },
    ])
    expect(diffStats(lines)).toEqual({ added: 2, removed: 1 })
  })

  it('treats identical texts as unchanged and empty texts as fully added or removed', () => {
    expect(diffLines(v1, v1).every((line) => line.kind === 'same')).toBe(true)
    expect(diffLines('', 'a\nb')).toEqual([
      { kind: 'added', text: 'a', newLine: 1 },
      { kind: 'added', text: 'b', newLine: 2 },
    ])
    expect(diffStats(diffLines('a\nb', ''))).toEqual({ added: 0, removed: 2 })
  })

  it('ignores the difference between CRLF and LF line endings', () => {
    expect(diffStats(diffLines('a\r\nb\r\n', 'a\nb\n'))).toEqual({ added: 0, removed: 0 })
  })
})

describe('diffHunks', () => {
  it('folds unchanged lines outside the context window', () => {
    const before = Array.from({ length: 20 }, (_, index) => `line ${String(index)}`).join('\n')
    const after = before.replace('line 10', 'line ten')
    const hunks = diffHunks(diffLines(before, after), 2)
    expect(hunks.map((hunk) => (hunk.kind === 'skipped' ? hunk.count : hunk.lines.length))).toEqual(
      [8, 6, 7],
    )
  })

  it('returns no hunks of changed lines for identical texts', () => {
    const hunks = diffHunks(diffLines('a\nb', 'a\nb'))
    expect(hunks).toEqual([{ kind: 'skipped', count: 2 }])
  })
})

describe('diffSections', () => {
  it('reports sections that were added, removed, or changed', () => {
    expect(diffSections({ source: v1, format: 'yaml' }, { source: v2, format: 'yaml' })).toEqual([
      { key: 'instruction', label: 'Instructions', change: 'changed' },
      { key: 'model', label: 'Model', change: 'changed' },
      { key: 'skills', label: 'Skills', change: 'added' },
      { key: 'tools', label: 'Tools', change: 'removed' },
    ])
  })

  it('ignores formatting and comments that do not change a section', () => {
    const reformatted = `instruction: "Be brief."
model: { provider_config: openai-prod, name: gpt-small }
tools:
  shell: deny # unchanged
`
    expect(
      diffSections({ source: v1, format: 'yaml' }, { source: reformatted, format: 'yaml' }),
    ).toEqual([])
  })

  it('compares YAML against JSON by value', () => {
    const json = JSON.stringify({
      instruction: 'Be brief.',
      model: { provider_config: 'openai-prod', name: 'gpt-small' },
      tools: { shell: 'deny' },
    })
    expect(diffSections({ source: v1, format: 'yaml' }, { source: json, format: 'json' })).toEqual(
      [],
    )
  })

  it('returns null when a source cannot be parsed', () => {
    expect(
      diffSections({ source: v1, format: 'yaml' }, { source: 'model: [', format: 'yaml' }),
    ).toBeNull()
    expect(
      diffSections({ source: v1, format: 'yaml' }, { source: '- a list', format: 'yaml' }),
    ).toBeNull()
  })
})

describe('configSectionKeys', () => {
  it('lists every section across versions without duplicates', () => {
    expect(
      configSectionKeys({ source: v2, format: 'yaml' }, { source: v1, format: 'yaml' }),
    ).toEqual(['instruction', 'model', 'skills', 'tools'])
  })
})

describe('mergeConfigSection', () => {
  it('replaces one section and preserves the rest of the draft, including comments', () => {
    const merged = mergeConfigSection(
      { source: v2, format: 'yaml' },
      { source: v1, format: 'yaml' },
      'model',
    )
    expect(merged).toBe(`# Support agent
instruction: Be thorough.
model:
  provider_config: openai-prod
  name: gpt-small
skills:
  - triage
`)
  })

  it('adds a section the draft lacks and removes one the version lacks', () => {
    const added = mergeConfigSection(
      { source: v2, format: 'yaml' },
      { source: v1, format: 'yaml' },
      'tools',
    )
    expect(added).toContain('tools:\n  shell: deny')
    const removed = mergeConfigSection(
      { source: v2, format: 'yaml' },
      { source: v1, format: 'yaml' },
      'skills',
    )
    expect(removed).not.toContain('skills')
    expect(removed).toContain('instruction: Be thorough.')
  })

  it('keeps the draft source format and drops YAML comments from JSON drafts', () => {
    const draft = JSON.stringify({ instruction: 'Be thorough.', model: { name: 'gpt-large' } })
    const merged = mergeConfigSection(
      { source: draft, format: 'json' },
      { source: v1, format: 'yaml' },
      'instruction',
    )
    expect(JSON.parse(merged)).toEqual({ instruction: 'Be brief.', model: { name: 'gpt-large' } })
    const commented = mergeConfigSection(
      { source: draft, format: 'json' },
      { source: 'tools:\n  shell: deny # keep it locked\n', format: 'yaml' },
      'tools',
    )
    expect(JSON.parse(commented)).toMatchObject({ tools: { shell: 'deny' } })
  })

  it('fills an empty draft', () => {
    expect(
      mergeConfigSection({ source: '', format: 'yaml' }, { source: v1, format: 'yaml' }, 'model'),
    ).toBe('model:\n  provider_config: openai-prod\n  name: gpt-small\n')
  })

  it('refuses to merge into a draft with syntax errors', () => {
    expect(() =>
      mergeConfigSection(
        { source: 'model: [', format: 'yaml' },
        { source: v1, format: 'yaml' },
        'model',
      ),
    ).toThrow(ConfigMergeError)
  })
})

describe('sourceForFormat', () => {
  it('keeps YAML as is and converts YAML to JSON for JSON editors', () => {
    expect(sourceForFormat({ source: v1, format: 'yaml' }, 'yaml')).toBe(v1)
    expect(JSON.parse(sourceForFormat({ source: v1, format: 'yaml' }, 'json'))).toEqual({
      instruction: 'Be brief.',
      model: { provider_config: 'openai-prod', name: 'gpt-small' },
      tools: { shell: 'deny' },
    })
    const json = '{"instruction": "Hi"}'
    expect(sourceForFormat({ source: json, format: 'json' }, 'yaml')).toBe(json)
  })
})
