import { mkdirSync, mkdtempSync, rmSync, symlinkSync, writeFileSync } from 'node:fs'
import { tmpdir } from 'node:os'
import { join } from 'node:path'

import { entries } from 'tar'
import { afterEach, beforeEach, describe, expect, it } from 'vitest'

import { loadSkillArchive } from './skill-archive.ts'

describe('skill directory uploads', () => {
  let parent: string

  beforeEach(() => {
    parent = mkdtempSync(join(tmpdir(), 'omnara-skill-'))
  })

  afterEach(() => {
    rmSync(parent, { recursive: true, force: true })
  })

  it.each(['pdf-tools', '@literal'])(
    'packs %s as one directory in a gzip archive',
    async (name) => {
      const root = join(parent, name)
      mkdirSync(join(root, 'scripts'), { recursive: true })
      writeFileSync(join(root, 'SKILL.md'), 'skill body')
      writeFileSync(join(root, 'scripts', 'extract.py'), 'print(42)')

      const archive = await loadSkillArchive(root)
      expect(archive.name).toBe(`${name}.tar.gz`)
      const bytes = new Uint8Array(await archive.arrayBuffer())
      expect(bytes.subarray(0, 2)).toEqual(Uint8Array.of(0x1f, 0x8b))
      const files = new Map<string, string>()
      for await (const entry of entries(bytes)) {
        if (entry.type === 'Directory') continue
        expect(entry.type).toBe('File')
        files.set(entry.path.replace(/^\.\//, ''), await entry.text())
      }
      expect(files).toEqual(
        new Map([
          [`${name}/SKILL.md`, 'skill body'],
          [`${name}/scripts/extract.py`, 'print(42)'],
        ]),
      )
    },
  )

  it('rejects symlinks at the root and inside the skill', async () => {
    const root = join(parent, 'skill')
    const alias = join(parent, 'alias')
    mkdirSync(root)
    symlinkSync(root, alias, 'dir')
    await expect(loadSkillArchive(alias)).rejects.toThrow('symlinks are not allowed')
    symlinkSync(parent, join(root, 'link'), 'dir')
    await expect(loadSkillArchive(root)).rejects.toThrow('symlinks are not allowed')
  })
})
