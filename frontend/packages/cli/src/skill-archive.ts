import { readFileSync, statSync } from 'node:fs'
import { basename, dirname, resolve } from 'node:path'

import { zSkillOwnerInput } from '@omnara/sdk/zod'
import * as tar from 'tar'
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
  // tar treats a leading @ as an instruction to splice another archive.
  const stream = tar.create(
    {
      cwd: dirname(root),
      gzip: true,
      portable: true,
      strict: true,
      filter(path, entry) {
        // Validate what tar actually reads, including the root directory.
        if (!('isFile' in entry)) throw new CliInputError(`unexpected archive entry: ${path}`)
        if (entry.isSymbolicLink()) {
          throw new CliInputError(`cannot pack ${path}: symlinks are not allowed in skill archives`)
        }
        if (!entry.isDirectory() && !entry.isFile()) {
          throw new CliInputError(`cannot pack ${path}: not a regular file`)
        }
        return true
      },
    },
    [`./${name}`],
  )
  const archive = await new Response(stream).blob()
  return new File([archive], `${name}.tar.gz`)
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
