import {
  type ConfigSourceFormat,
  parseConfigDocument,
  serializeConfigDocument,
} from '@omnara/sdk/config-source'
import { isMap, isNode, isScalar } from 'yaml'
import { z } from 'zod'

import { type ConfigValue, deepEqual } from '@/components/agents/agentConfigDocument'
import { configJson } from '@/components/agents/agentConfigValidation'

/** One saved config's text, as stored with an agent or profile version. */
export interface VersionSource {
  source: string
  format: ConfigSourceFormat
}

export type DiffLineKind = 'same' | 'added' | 'removed'

export interface DiffLine {
  kind: DiffLineKind
  text: string
  /** 1-based line in the older text; absent for added lines. */
  oldLine?: number
  /** 1-based line in the newer text; absent for removed lines. */
  newLine?: number
}

/** Beyond this many line pairs the diff falls back to replacing the whole text. */
const maxDiffCells = 4_000_000

function splitLines(text: string) {
  if (text === '') return []
  const lines = text.split(/\r?\n/)
  if (lines.at(-1) === '') lines.pop()
  return lines
}

/**
 * Line diff of two texts using a longest-common-subsequence table. Configs
 * are small, so the quadratic table is cheap; very large inputs degrade to a
 * full replacement instead of freezing the page.
 */
export function diffLines(before: string, after: string): DiffLine[] {
  const a = splitLines(before)
  const b = splitLines(after)
  if (a.length * b.length > maxDiffCells) {
    return [
      ...a.map((text, index): DiffLine => ({ kind: 'removed', text, oldLine: index + 1 })),
      ...b.map((text, index): DiffLine => ({ kind: 'added', text, newLine: index + 1 })),
    ]
  }
  const width = b.length + 1
  const lcs = new Uint32Array((a.length + 1) * width)
  for (let i = a.length - 1; i >= 0; i--) {
    for (let j = b.length - 1; j >= 0; j--) {
      lcs[i * width + j] =
        a[i] === b[j]
          ? (lcs[(i + 1) * width + j + 1] ?? 0) + 1
          : Math.max(lcs[(i + 1) * width + j] ?? 0, lcs[i * width + j + 1] ?? 0)
    }
  }
  const lines: DiffLine[] = []
  let i = 0
  let j = 0
  while (i < a.length && j < b.length) {
    const left = a[i] ?? ''
    const right = b[j] ?? ''
    if (left === right) {
      lines.push({ kind: 'same', text: left, oldLine: i + 1, newLine: j + 1 })
      i++
      j++
    } else if ((lcs[(i + 1) * width + j] ?? 0) >= (lcs[i * width + j + 1] ?? 0)) {
      lines.push({ kind: 'removed', text: left, oldLine: i + 1 })
      i++
    } else {
      lines.push({ kind: 'added', text: right, newLine: j + 1 })
      j++
    }
  }
  for (; i < a.length; i++) lines.push({ kind: 'removed', text: a[i] ?? '', oldLine: i + 1 })
  for (; j < b.length; j++) lines.push({ kind: 'added', text: b[j] ?? '', newLine: j + 1 })
  return lines
}

export type DiffHunk = { kind: 'lines'; lines: DiffLine[] } | { kind: 'skipped'; count: number }

/** Keeps `context` unchanged lines around each change and folds the rest. */
export function diffHunks(lines: DiffLine[], context = 3): DiffHunk[] {
  const keep = lines.map(() => false)
  lines.forEach((line, index) => {
    if (line.kind === 'same') return
    for (
      let k = Math.max(0, index - context);
      k <= Math.min(lines.length - 1, index + context);
      k++
    ) {
      keep[k] = true
    }
  })
  const hunks: DiffHunk[] = []
  lines.forEach((line, index) => {
    const last = hunks.at(-1)
    if (keep[index]) {
      if (last?.kind === 'lines') last.lines.push(line)
      else hunks.push({ kind: 'lines', lines: [line] })
    } else if (last?.kind === 'skipped') {
      last.count++
    } else {
      hunks.push({ kind: 'skipped', count: 1 })
    }
  })
  return hunks
}

export function diffStats(lines: DiffLine[]) {
  return {
    added: lines.filter((line) => line.kind === 'added').length,
    removed: lines.filter((line) => line.kind === 'removed').length,
  }
}

const sectionLabels = new Map([
  ['agents', 'Agents'],
  ['code_mode', 'Code mode'],
  ['git_credentials', 'Git credentials'],
  ['instruction', 'Instructions'],
  ['interaction_handlers', 'Interaction handlers'],
  ['machine_sources', 'Machines'],
  ['max_depth', 'Max subagent depth'],
  ['max_subagents', 'Max subagents'],
  ['mcp', 'MCP servers'],
  ['memory_stores', 'Memory'],
  ['model', 'Model'],
  ['skills', 'Skills'],
  ['subagents', 'Subagents'],
  ['tools', 'Tools'],
  ['version', 'Config version'],
])

export function configSectionLabel(key: string) {
  const known = sectionLabels.get(key)
  if (known) return known
  const words = key.replaceAll('_', ' ')
  return words.charAt(0).toUpperCase() + words.slice(1)
}

export type SectionChangeKind = 'added' | 'removed' | 'changed'

export interface SectionChange {
  key: string
  label: string
  change: SectionChangeKind
}

function topLevelSections(version: VersionSource): Map<string, ConfigValue> | null {
  if (version.source.trim() === '') return new Map()
  const { doc, diagnostics } = parseConfigDocument(version.source, version.format)
  if (diagnostics.some((issue) => issue.error) || doc.errors.length > 0) return null
  if (doc.contents == null) return new Map()
  if (!isMap(doc.contents)) return null
  const sections = new Map<string, ConfigValue>()
  for (const pair of doc.contents.items) {
    const key = z.string().safeParse(isScalar(pair.key) ? pair.key.value : null)
    if (!key.success) return null
    const value = configJson.safeParse(isNode(pair.value) ? pair.value.toJSON() : null)
    if (!value.success) return null
    sections.set(key.data, value.data)
  }
  return sections
}

/**
 * Top-level config sections that differ between two versions, in the newer
 * version's order followed by sections only the older one has. Returns null
 * when either source cannot be parsed as a config mapping.
 */
export function diffSections(before: VersionSource, after: VersionSource): SectionChange[] | null {
  const left = topLevelSections(before)
  const right = topLevelSections(after)
  if (!left || !right) return null
  const changes: SectionChange[] = []
  for (const [key, value] of right) {
    if (!left.has(key)) changes.push({ key, label: configSectionLabel(key), change: 'added' })
    else if (!deepEqual(left.get(key), value))
      changes.push({ key, label: configSectionLabel(key), change: 'changed' })
  }
  for (const key of left.keys()) {
    if (!right.has(key)) changes.push({ key, label: configSectionLabel(key), change: 'removed' })
  }
  return changes
}

/** Every top-level section present in either version, newest order first. */
export function configSectionKeys(...versions: VersionSource[]): string[] {
  const keys = new Set<string>()
  for (const version of versions) {
    for (const key of topLevelSections(version)?.keys() ?? []) keys.add(key)
  }
  return [...keys]
}

export class ConfigMergeError extends Error {}

/**
 * Copies one top-level section from `from` into `into`, replacing it (or
 * deleting it when `from` lacks the section) while preserving the rest of
 * `into`, including its comments and formatting. The result keeps `into`'s
 * source format.
 */
export function mergeConfigSection(into: VersionSource, from: VersionSource, key: string): string {
  const target = parseConfigDocument(into.source, into.format)
  if (target.diagnostics.some((issue) => issue.error) || target.doc.errors.length > 0) {
    throw new ConfigMergeError('Fix the errors in the draft configuration before copying sections.')
  }
  if (target.doc.contents != null && !isMap(target.doc.contents)) {
    throw new ConfigMergeError(
      'The draft configuration must be a mapping to copy sections into it.',
    )
  }
  const source = parseConfigDocument(from.source, from.format)
  if (source.diagnostics.some((issue) => issue.error) || source.doc.errors.length > 0) {
    throw new ConfigMergeError('This version’s configuration could not be read.')
  }
  const next = target.doc.clone()
  const node: unknown = source.doc.get(key, true)
  if (node === undefined) {
    next.delete(key)
  } else if (into.format === 'json') {
    // JSON has no comments, so copy the plain value rather than the YAML node.
    next.set(key, next.createNode(isNode(node) ? node.toJSON() : node))
  } else {
    next.set(key, isNode(node) ? node.clone() : node)
  }
  return serializeConfigDocument(next, into.format)
}

/**
 * Returns a version's source in the editor's format so it can be loaded as a
 * draft. YAML is a superset of JSON, so JSON loads into a YAML editor as is.
 */
export function sourceForFormat(version: VersionSource, format: ConfigSourceFormat): string {
  if (version.format === format || format === 'yaml') return version.source
  const { doc, diagnostics } = parseConfigDocument(version.source, version.format)
  if (diagnostics.some((issue) => issue.error) || doc.errors.length > 0) {
    throw new ConfigMergeError('This version’s configuration could not be read.')
  }
  return `${JSON.stringify(doc.toJS(), null, 2)}\n`
}
