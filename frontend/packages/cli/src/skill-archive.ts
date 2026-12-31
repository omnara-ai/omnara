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

// The dashboard skips the same directories when it zips a folder.
function isIgnoredDir(name: string): boolean {
  return name.startsWith('.') || name === 'node_modules'
}

async function packDirectory(dir: string): Promise<File> {
  const root = resolve(dir)
  const name = basename(root)
  const rootEntry = `./${name}`
  const stream = tar.create(
    {
      cwd: dirname(root),
      gzip: true,
      portable: true,
      strict: true,
      filter(path, entry) {
        if (!('isFile' in entry)) throw new CliInputError(`unexpected archive entry: ${path}`)
        if (entry.isSymbolicLink()) {
          throw new CliInputError(`cannot pack ${path}: symlinks are not allowed in skill archives`)
        }
        if (!entry.isDirectory() && !entry.isFile()) {
          throw new CliInputError(`cannot pack ${path}: not a regular file`)
        }
        return path === rootEntry || !entry.isDirectory() || !isIgnoredDir(basename(path))
      },
    },
    [rootEntry],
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
