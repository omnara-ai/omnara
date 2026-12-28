import { mkdirSync, mkdtempSync, rmSync, symlinkSync, writeFileSync } from 'node:fs'
import { tmpdir } from 'node:os'
import { join } from 'node:path'

import { entries } from 'tar'
import { beforeEach, expect, it } from 'vitest'

import { loadSkillArchive } from './skill-archive.ts'

let root: string
beforeEach(() => {
  const parent = mkdtempSync(join(tmpdir(), 'omnara-skill-'))
  root = join(parent, '@literal')
  mkdirSync(root)
  return () => {
    rmSync(parent, { recursive: true, force: true })
  }
})

it('packs a literal @ directory and preserves nested files', async () => {
  mkdirSync(join(root, 'scripts'))
  writeFileSync(join(root, 'SKILL.md'), 'skill body')
  writeFileSync(join(root, 'scripts', 'extract.py'), 'print(42)')
  const archive = await loadSkillArchive(root)
  const bytes = new Uint8Array(await archive.arrayBuffer())
  expect(bytes.subarray(0, 2)).toEqual(Uint8Array.of(0x1f, 0x8b))
  const files = new Map<string, string>()
  for await (const entry of entries(bytes)) {
    if (entry.type === 'File') files.set(entry.path.replace(/^\.\//, ''), await entry.text())
  }
  expect(Object.fromEntries(files)).toEqual({
    '@literal/SKILL.md': 'skill body',
    '@literal/scripts/extract.py': 'print(42)',
  })
})

it('rejects symlinks at the root and inside the skill', async () => {
  const alias = root + '-alias'
  symlinkSync(root, alias, 'dir')
  await expect(loadSkillArchive(alias)).rejects.toThrow('symlinks are not allowed')
  symlinkSync(root, join(root, 'link'), 'dir')
  await expect(loadSkillArchive(root)).rejects.toThrow('symlinks are not allowed')
})
