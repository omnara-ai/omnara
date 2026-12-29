import stringWidth from 'string-width'
import { afterEach, expect, test, vi } from 'vitest'

import { renderResult, type RenderValue } from './output.ts'

const { columns, isTTY } = process.stdout

afterEach(() => {
  process.stdout.columns = columns
  process.stdout.isTTY = isTTY
  vi.restoreAllMocks()
})

function tableLines(data: RenderValue[], asJson = false): string[] {
  const log = vi.spyOn(console, 'log').mockImplementation(() => undefined)
  renderResult({ data, next_cursor: null }, asJson)
  return log.mock.calls.map(([line]) => String(line))
}

test('keeps a row with a multi-line value on one line', () => {
  expect(
    tableLines([{ id: 'skl_1', description: 'Reads PDFs.\r\n\r\n  Use for forms.', size: 3 }]),
  ).toEqual(['ID     DESCRIPTION                 SIZE', 'skl_1  Reads PDFs. Use for forms.  3'])
})

test('aligns columns after wide characters', () => {
  const lines = tableLines([
    { id: 'skl_1', name: '日本語スキル', size: 3 },
    { id: 'skl_2', name: 'deploy 👩‍💻', size: 3 },
    { id: 'skl_3', name: 'pdf', size: 3 },
  ])
  expect(lines[1]).toBe('skl_1  日本語スキル  3')
  expect(new Set(lines.slice(1).map((line) => stringWidth(line))).size).toBe(1)
})

test('fits wide characters in the terminal without cutting one in half', () => {
  process.stdout.isTTY = true
  process.stdout.columns = 20
  const lines = tableLines([
    { id: 'skl_1', name: '日本語スキルの説明', size: 3 },
    { id: 'skl_2', name: '👩‍💻👩‍💻👩‍💻👩‍💻👩‍💻👩‍💻', size: 3 },
  ])
  expect(lines.slice(1)).toEqual(['skl_1  日本語…  3', 'skl_2  👩‍💻👩‍💻👩‍💻…  3'])
  for (const line of lines.slice(1)) expect(stringWidth(line)).toBeLessThanOrEqual(20)
})

test('leaves JSON output unchanged', () => {
  const data = [{ id: 'skl_1', description: 'one\ntwo' }]
  expect(tableLines(data, true)).toEqual([JSON.stringify({ data, next_cursor: null }, null, 2)])
})
