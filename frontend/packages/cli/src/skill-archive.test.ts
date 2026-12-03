import { mkdirSync, mkdtempSync, rmSync, symlinkSync, writeFileSync } from 'node:fs'
import { tmpdir } from 'node:os'
import { join } from 'node:path'

import { unpackTar } from 'modern-tar'
import { afterEach, beforeEach, expect, it } from 'vitest'

import { loadSkillArchive } from './skill-archive.ts'

let temp: string
let skill: string

beforeEach(() => {
  temp = mkdtempSync(join(tmpdir(), 'omnara-skill-archive-'))
  skill = join(temp, 'sample')
  mkdirSync(skill)
})

afterEach(() => {
  rmSync(temp, { recursive: true, force: true })
})

it('packs nested files under the skill directory name in a gzip-compressed tar', async () => {
  mkdirSync(join(skill, 'assets'))
  writeFileSync(join(skill, 'SKILL.md'), '# Sample')
  writeFileSync(join(skill, 'assets', 'logo.bin'), Uint8Array.of(0, 255))

  const archive = await loadSkillArchive(skill)
  expect(archive.name).toBe('sample.tar.gz')
  const entries = await unpackTar(archive.stream().pipeThrough(new DecompressionStream('gzip')))
  const files = Object.fromEntries(
    entries
      .filter(({ header }) => header.type === 'file')
      .map(({ header, data }) => [header.name, data]),
  )
  expect(files).toEqual({
    'sample/SKILL.md': new TextEncoder().encode('# Sample'),
    'sample/assets/logo.bin': Uint8Array.of(0, 255),
  })
})

it('rejects a symlink inside a skill directory', async () => {
  mkdirSync(join(skill, 'assets'))
  symlinkSync(join(skill, 'assets'), join(skill, 'linked-assets'), 'junction')

  await expect(loadSkillArchive(skill)).rejects.toThrow(
    'symlinks are not allowed in skill archives',
  )
})
