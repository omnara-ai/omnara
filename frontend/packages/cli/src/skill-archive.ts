import { readFileSync, statSync } from 'node:fs'
import { basename, resolve } from 'node:path'
import { arrayBuffer } from 'node:stream/consumers'
import { pipeline } from 'node:stream/promises'
import { createGzip } from 'node:zlib'

import { zSkillOwnerInput } from '@omnara/sdk/zod'
import { packTar } from 'modern-tar/fs'
import * as z from 'zod'

import { CliInputError } from './output.ts'

export const zCreateSkillCliBody = z.object({
  owner: zSkillOwnerInput,
  archive: z
    .string()
    .min(1)
    .describe('path to a skill directory (packed automatically) or a .zip/.tar.gz archive'),
})

const ARCHIVE_SUFFIXES = ['.zip', '.tar.gz', '.tgz']

async function packDirectory(dir: string): Promise<File> {
  const root = resolve(dir)
  const name = basename(root)
  const archive = packTar([{ type: 'directory', source: root, target: name, uid: 0, gid: 0 }], {
    filter(path, stat) {
      if (stat.isSymbolicLink()) {
        throw new CliInputError(`cannot pack ${path}: symlinks are not allowed in skill archives`)
      }
      if (!stat.isFile() && !stat.isDirectory()) {
        throw new CliInputError(`cannot pack ${path}: not a regular file`)
      }
      return true
    },
  })
  const compressed = await pipeline(archive, createGzip(), arrayBuffer)
  return new File([compressed], `${name}.tar.gz`)
}

export async function loadSkillArchive(archivePath: string): Promise<File> {
  let isDirectory: boolean
  try {
    isDirectory = statSync(archivePath).isDirectory()
  } catch {
    throw new CliInputError(`archive path not found: ${archivePath}`)
  }
  if (isDirectory) return packDirectory(archivePath)
  const filename = basename(archivePath)
  if (!ARCHIVE_SUFFIXES.some((suffix) => filename.toLowerCase().endsWith(suffix))) {
    throw new CliInputError(
      `archive must be a directory or a ${ARCHIVE_SUFFIXES.join('/')} file: ${archivePath}`,
    )
  }
  return new File([new Uint8Array(readFileSync(archivePath))], filename)
}
