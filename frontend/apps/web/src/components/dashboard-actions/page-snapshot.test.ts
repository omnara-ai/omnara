/** @vitest-environment happy-dom */

import { createElement } from 'react'
import { renderToStaticMarkup } from 'react-dom/server'
import { afterEach, beforeEach, expect, it, vi } from 'vitest'

import { SecretText } from '@/components/ui/secret-text'

import { ActionRefused, capturePage } from './page-view'

beforeEach(() => {
  vi.spyOn(Element.prototype, 'getBoundingClientRect').mockReturnValue(new DOMRect(0, 0, 10, 10))
  Element.prototype.checkVisibility = function checkVisibility(this: Element) {
    return this.closest('[hidden]') == null && getComputedStyle(this).display !== 'contents'
  }
})
afterEach(() => {
  vi.restoreAllMocks()
  document.body.innerHTML = ''
})

function show(html: string) {
  document.body.innerHTML = html
  const fields = document.querySelectorAll<HTMLInputElement | HTMLTextAreaElement>('[data-typed]')
  for (const field of fields) field.value = field.dataset.typed ?? ''
  return capturePage(() => '/').outline
}

it('omits the assistant itself from the dashboard outline', () => {
  const snapshot = show(
    '<h1>Members</h1><div data-assistant-surface><dialog open>Prior reply</dialog></div>',
  )
  expect(snapshot).toContain('Members')
  expect(snapshot).not.toContain('Prior reply')
})
it('names fields and editors but never sends what was typed into them', () => {
  const snapshot = show(`
    <main>
      <label for="name">Secret name</label>
      <input id="name" data-typed="prod-key" />
      <input id="token" aria-label="API token" readonly data-typed="omn_live_secret" />
      <p>Notes <textarea data-typed="typed notes">default notes</textarea></p>
      <div>Config <div contenteditable="true" aria-label="Description">typed description</div></div>
      <div class="monaco-editor" aria-label="Agent config"><div>model: typed-yaml</div></div>
      <label><input type="checkbox" checked /> Share with project</label>
    </main>`)
  expect(snapshot).toContain('textbox "Secret name"')
  expect(snapshot).toContain('textbox "API token"')
  expect(snapshot).toContain('textbox "Description"')
  expect(snapshot).toContain('textbox "Agent config"')
  expect(snapshot).toContain('checkbox "Share with project" checked')
  expect(snapshot).not.toMatch(/prod-key|omn_live_secret|typed|default notes/)
})

it('reads only the open modal dialog, since the page behind it is blocked', () => {
  const snapshot = show(`
    <main><h1>Members</h1><button>Invite</button></main>
    <div role="dialog" aria-modal="true" aria-label="Invite member">
      <h2>Invite member</h2>
      <button>Send invite</button>
    </div>`)
  expect(snapshot).toContain('Open dialog: "Invite member"')
  expect(snapshot).toContain('button "Send invite"')
  expect(snapshot).not.toContain('Members')
})

it('leaves out a credential the page shows, wherever its text would be picked up', () => {
  const token = renderToStaticMarkup(createElement(SecretText, null, 'omn_machine_secret'))
  const snapshot = show(`
    <div role="dialog" aria-modal="true" aria-labelledby="title">
      <h2 id="title">Connect machine ${token}</h2>
      <div aria-labelledby="label">
        <div id="label">Machine token</div>
        ${token}
        <p>Shown once.</p>
      </div>
      <div>Keep ${token} somewhere safe.</div>
      <table><tbody><tr><td>prod</td><td>${token}</td></tr></tbody></table>
      <button>Copy token ${token}</button>
    </div>`)
  for (const kept of [
    'Connect machine',
    'Machine token',
    'Shown once.',
    'somewhere safe.',
    'prod',
  ]) {
    expect(snapshot).toContain(kept)
  }
  expect(snapshot).toContain('button "Copy token"')
  expect(snapshot).not.toContain('omn_machine_secret')
})

it('publishes only the visible rows, cells and controls in a table', () => {
  const outline = show(`<table>
    <tbody inert><tr><td>Archived task</td><td><button>Restore task</button></td></tr></tbody>
    <tbody><tr><td>Open task</td><td aria-hidden="true">Internal label<button>Debug</button></td>
      <td><button>Inspect</button></td></tr></tbody>
  </table>`)
  expect(outline).toContain('Open task')
  expect(outline).toMatch(/button "Inspect" \[e\d+\]/)
  expect(outline).not.toMatch(/Archived task|Restore task|Internal label|Debug/)
})

it.each([
  ['above the window', '', (row: number) => (row < 29 ? -2000 : 0)],
  ['clipped by a scroll area', 'overflow-y: auto', (row: number) => 730 - (29 - row) * 30],
])('addresses the visible last row when earlier rows are %s', (_, overflow, top) => {
  vi.spyOn(Element.prototype, 'getBoundingClientRect').mockImplementation(function (this: Element) {
    const row = this.closest('tr')?.rowIndex
    if (row != null) return new DOMRect(0, top(row), 10, 30)
    return new DOMRect(0, this.id === 'events' ? 160 : 0, 10, 600)
  })
  document.body.innerHTML = `<main><div id="events" style="${overflow}"><table><tbody>${Array.from(
    { length: 30 },
    (_, index) =>
      `<tr><td>Task ${String(index + 1)}</td><td><button aria-label="Inspect"></button></td></tr>`,
  ).join('')}</tbody></table></div></main>`
  const page = capturePage(() => '/')
  const lastRow = (outline: string) => {
    const last = outline.split('\n').find((line) => line.startsWith('  row: Task 30 ['))
    if (!last) throw new Error('Missing the row in view')
    return page.resolve(last, 'point')
  }
  expect(lastRow(page.outline)).toBe(document.querySelector('tr:last-child'))
  expect(lastRow(page.refresh())).toBe(document.querySelector('tr:last-child'))
  const inspect = page.outline
    .split('\n')
    .filter((line) => line.includes('button "Inspect" ['))
    .at(-1)
  if (!inspect) throw new Error('Missing the control in the last row')
  expect(page.resolve(inspect, 'click')).toBe(document.querySelector('tr:last-child button'))
  const firstCell = document.querySelector('tr:first-child td')
  firstCell?.replaceChildren('Different first task')
  expect(() => page.resolve(inspect, 'click')).toThrow(ActionRefused)
  firstCell?.replaceChildren('Task 1')
  document.querySelector('tr:last-child td')?.replaceChildren('Different task')
  expect(() => page.resolve(inspect, 'click')).toThrow(ActionRefused)
})

it('lists every row in view of a long table', () => {
  vi.spyOn(Element.prototype, 'getBoundingClientRect').mockImplementation(function (this: Element) {
    const row = this.closest('tr')?.rowIndex
    return new DOMRect(0, row == null || row >= 70 ? 0 : -2000, 10, 10)
  })
  document.body.innerHTML = `<main><table><tbody>${Array.from(
    { length: 100 },
    (_, index) => `<tr><td>Event ${String(index + 1)}</td></tr>`,
  ).join('')}</tbody></table></main>`
  const page = capturePage(() => '/')
  const listed = page.outline.split('\n').filter((line) => line.startsWith('  row: Event '))
  expect(listed).toHaveLength(30)
  expect(page.outline).toContain('(70 more rows not shown)')
  expect(page.resolve(listed.at(-1) ?? '', 'point')).toBe(document.querySelector('tr:last-child'))
})

it('points to a sidebar label and its empty state independently of a similarly named link', () => {
  document.body.innerHTML = `<nav><a href="/machines">Machines</a></nav>
    <aside aria-label="Agent details"><div>Machines</div><span>No machines</span>
      </aside>`
  const page = capturePage(() => '/')
  const lines = page.outline.split('\n')
  const label = lines.find((line) => line.startsWith('text: Machines ['))
  const empty = lines.find((line) => line.startsWith('text: No machines ['))
  const message = document.querySelector('aside span')
  if (!label || !empty || !message) throw new Error('Missing sidebar text')
  expect(page.resolve(label, 'point')).toBe(document.querySelector('aside div'))
  expect(page.resolve(empty, 'point')).toBe(message)
  expect(() => page.resolve(label, 'click')).toThrow(ActionRefused)
  message.textContent = 'Loading machines'
  expect(() => page.resolve(empty, 'point')).toThrow(ActionRefused)
})

it('keeps a point through an unrelated update until its row changes', () => {
  document.body.innerHTML =
    '<table><tbody><tr><td>Alpha</td><td><button>Remove</button></td></tr></tbody></table>'
  const page = capturePage(() => '/')
  const action = page.outline.split('\n').find((line) => line.startsWith('button "Remove"'))
  const name = document.querySelector('td')
  if (!action || !name) throw new Error('Missing row action')
  document.body.insertAdjacentHTML('afterbegin', '<p>Agent replied</p>')
  expect(page.resolve(action, 'point')).toBe(document.querySelector('button'))
  name.textContent = 'Beta'
  expect(() => page.resolve(action, 'point')).toThrow(ActionRefused)
})

function longPage(html: string) {
  vi.spyOn(Element.prototype, 'getBoundingClientRect').mockImplementation(function (this: Element) {
    return new DOMRect(0, this.matches('button,[name="visible"]') ? 20 : 2000, 80, 15)
  })
  document.body.innerHTML = html
  const page = capturePage(() => '/')
  const line = (start: string) => {
    const found = page.outline.split('\n').find((text) => text.startsWith(start))
    if (!found) throw new Error(`Missing ${start}`)
    return found
  }
  const button = document.querySelector('button')
  if (!button) throw new Error('Missing save')
  return { page, save: line('button "Save config" ['), line, button }
}

const choices = (count: number) =>
  Array.from(
    { length: count },
    (_, index) => `<label><input type="radio" name="tool-${String(index)}"> Allow</label>`,
  ).join('')
const visible = '<label><input type="radio" name="visible"> Strict</label>'

it('allows pointing but refuses to submit an incompletely outlined form', () => {
  const html = `<form>${visible}${choices(200)}<button>Save config</button></form>`
  const { page, save, line, button } = longPage(html)
  const choice = document.querySelector('[name="visible"]')
  expect(page.resolve(line('radio "Strict" unchecked ['), 'click')).toBe(choice)
  expect(() => page.resolve(save, 'click')).toThrow('ask the user to press it')
  expect(page.resolve(save, 'point')).toBe(button)
})

const shortForm = `<form id="short">${choices(1)}<button>Save config</button></form>`

it('submits a complete short form on a long page only until a value changes', () => {
  const html = `${choices(200)}${shortForm}`
  const { page, save, button } = longPage(html)
  expect(page.resolve(save, 'click')).toBe(button)
  const choice = document.querySelector<HTMLInputElement>('#short input')
  if (!choice) throw new Error('Missing choice')
  choice.checked = true
  expect(() => page.resolve(save, 'click')).toThrow(ActionRefused)
})

it('keeps two input captures independent when one publishes a new outline', () => {
  document.body.innerHTML = '<button>Save</button>'
  const first = capturePage(() => '/')
  const second = capturePage(() => '/')
  function buttonRef(outline: string) {
    const ref = /button "Save" \[(e\d+)\]/.exec(outline)?.[1]
    if (!ref) throw new Error('Missing Save ref')
    return ref
  }
  const a = buttonRef(first.outline)
  const b = buttonRef(second.outline)
  const button = document.querySelector('button')
  expect(first.resolve(a, 'click')).toBe(button)
  expect(() => first.resolve('button "Delete" [' + a + ']', 'click')).toThrow(ActionRefused)
  expect(() => first.resolve(b, 'click')).toThrow(ActionRefused)
  const refreshed = buttonRef(first.refresh())
  expect(() => first.resolve(a, 'point')).toThrow(ActionRefused)
  expect(first.resolve(refreshed, 'click')).toBe(button)
  expect(second.resolve(b, 'click')).toBe(button)
  expect(() => second.resolve(refreshed, 'click')).toThrow(ActionRefused)
})

it('keeps the visible sidebar and latest messages addressable on a long scrolled conversation', () => {
  const history = '<article><p>A previous message</p><button>Copy</button></article>'.repeat(220)
  document.body.innerHTML = `<main><div id="history"><p id="prior">Original settings</p>${history}</div><p>Latest message</p></main>
    <aside aria-label="Agent details"><div>Machines</div><div>No machines</div>
      <section><h2>Schedules</h2><button>Add</button></section><p role="alert">Needs attention</p></aside>`
  let historyY = -2000
  vi.spyOn(Element.prototype, 'getBoundingClientRect').mockImplementation(function (this: Element) {
    const y = this.closest('#history') ? historyY : 20
    return new DOMRect(10, y, 80, 15)
  })
  const page = capturePage(() => '/')
  for (const text of [
    'text: Latest message',
    'text: Machines',
    'text: No machines',
    'notice: Needs attention',
  ]) {
    const line = page.outline.split('\n').find((line) => line.startsWith(`${text} [`))
    if (!line) throw new Error(`Missing outlined item: ${text}`)
    expect(page.resolve(line, 'point').isConnected).toBe(true)
  }
  expect(page.outline).not.toContain('previous message')
  const add = page.outline.split('\n').find((line) => line.startsWith('button "Add" ['))
  if (!add) throw new Error('Missing sidebar action')
  historyY = 20
  expect(page.resolve(add, 'click')).toBe(document.querySelector('aside button'))
  const prior = document.querySelector('#prior')
  if (!prior) throw new Error('Missing original context')
  prior.textContent = 'Changed settings'
  expect(() => page.resolve(add, 'click')).toThrow(ActionRefused)
})
