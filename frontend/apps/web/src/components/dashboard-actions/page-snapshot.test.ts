/** @vitest-environment happy-dom */

import { createElement } from 'react'
import { renderToStaticMarkup } from 'react-dom/server'
import { afterEach, beforeEach, expect, it, vi } from 'vitest'

import { SecretText } from '@/components/ui/secret-text'

import { clickBlocker, hitBelongsToControl } from './page-snapshot'
import { capturePage, SnapshotChanged } from './page-view'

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

const withoutRefs = (text: string) => text.replaceAll(/ \[e\d+\]/g, '')

it('lists what is on the page in reading order, without the assistant itself', () => {
  const snapshot = show(`
    <aside><a href="/agents" aria-current="page">Agents</a></aside>
    <main>
      <h1>Agents</h1>
      <p>Launch and manage agents.</p>
      <button class="bg-primary" disabled>New agent</button>
      <button class="bg-destructive">Delete</button>
      <div style="display: contents"><button role="tab" aria-selected="true">Active</button></div>
      <table>
        <thead><tr><th>Name</th><th>Status</th></tr></thead>
        <tbody><tr><td>Reviewer</td><td>running</td></tr></tbody>
      </table>
      <section hidden><h2>Collapsed</h2></section>
      <dl><dt>Tokens</dt><dd>29.3K</dd><dt>Model calls</dt><dd>7</dd></dl>
      <div role="slider" aria-label="Tokens per day by model" aria-valuetext="Nov 22: 29.3K">
        <div aria-hidden="true">bars</div>
      </div>
      <p role="status">Saved</p>
    </main>
    <div role="tooltip">New agent</div>
    <div data-assistant-surface>
      <dialog open aria-label="Assistant"><p>Earlier answer</p></dialog>
      <button>Assistant</button>
    </div>`)
  expect(withoutRefs(snapshot).split('\n').slice(2)).toEqual([
    '-- sidebar',
    'link "Agents" current href=/agents',
    '-- end sidebar',
    '-- main',
    '# Agents',
    'text: Launch and manage agents.',
    'button "New agent" primary disabled',
    'button "Delete" destructive',
    'tab "Active" selected',
    'table: Name | Status (1 rows)',
    '  row: Reviewer | running',
    'text: Tokens',
    'text: Tokens: 29.3K',
    'text: Model calls',
    'text: Model calls: 7',
    'slider "Tokens per day by model" value="Nov 22: 29.3K"',
    'notice: Saved',
    '-- end main',
  ])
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
  expect(() => page.resolve(inspect, 'click')).toThrow(SnapshotChanged)
  firstCell?.replaceChildren('Task 1')
  document.querySelector('tr:last-child td')?.replaceChildren('Different task')
  expect(() => page.resolve(inspect, 'click')).toThrow(SnapshotChanged)
})

it('distinguishes a row from the controls and action-cell padding inside it', () => {
  const row = document.body.appendChild(document.createElement('table')).insertRow()
  const name = row.insertCell()
  const link = row.insertCell().appendChild(document.createElement('a'))
  link.href = '/'
  const actions = row.insertCell()
  actions.setAttribute('data-click-boundary', '')
  const button = actions.appendChild(document.createElement('button'))
  const icon = button.appendChild(document.createElement('span'))
  expect(hitBelongsToControl(name, row)).toBe(true)
  expect(hitBelongsToControl(link, row)).toBe(false)
  expect(hitBelongsToControl(actions, row)).toBe(false)
  expect(hitBelongsToControl(icon, row)).toBe(false)
  expect(hitBelongsToControl(icon, button)).toBe(true)
})

it('points to headings and plain table rows but clicks only outlined interactive targets', () => {
  document.body.innerHTML = `<h1>Members</h1><button>Invite</button><table><tbody>
    <tr><td>Alpha</td></tr><tr style="cursor:pointer"><td>Beta</td></tr>
  </tbody></table>`
  const page = capturePage(() => '/')
  for (const [name, selector, clickable] of [
    ['Members', 'h1', false],
    ['Alpha', 'tr:first-child', false],
    ['Beta', 'tr:last-child', true],
    ['Invite', 'button', true],
  ] as const) {
    const line = page.outline
      .split('\n')
      .find((line) => line.includes(name) && /\[e\d+\]$/.test(line))
    if (!line) throw new Error(`Missing outlined target: ${name}`)
    expect(page.resolve(line, 'point')).toBe(document.querySelector(selector))
    if (clickable) expect(page.resolve(line, 'click')).toBe(document.querySelector(selector))
    else expect(() => page.resolve(line, 'click')).toThrow(SnapshotChanged)
  }
})

it('points to a sidebar label and its empty state independently of a similarly named link', () => {
  document.body.innerHTML = `<nav><a href="/machines">Machines</a></nav>
    <aside aria-label="Agent details"><div>Machines</div><span>No machines</span>
      <svg role="img" aria-label="Worker diagram"><text>Layers</text></svg></aside>`
  const page = capturePage(() => '/')
  const lines = page.outline.split('\n')
  const label = lines.find((line) => line.startsWith('text: Machines ['))
  const empty = lines.find((line) => line.startsWith('text: No machines ['))
  for (const [descriptor, selector] of [
    ['-- sidebar "Agent details" [', 'aside'],
    ['image: Worker diagram [', 'svg'],
  ] as const) {
    const target = lines.find((line) => line.startsWith(descriptor))
    if (!target) throw new Error('Missing named item')
    expect(page.resolve(target, 'point')).toBe(document.querySelector(selector))
    expect(() => page.resolve(target, 'click')).toThrow(SnapshotChanged)
  }
  const message = document.querySelector('aside span')
  if (!label || !empty || !message) throw new Error('Missing sidebar text')
  expect(page.resolve(label, 'point')).toBe(document.querySelector('aside div'))
  expect(page.resolve(empty, 'point')).toBe(message)
  expect(() => page.resolve(label, 'click')).toThrow(SnapshotChanged)
  message.textContent = 'Loading machines'
  expect(() => page.resolve(empty, 'point')).toThrow(SnapshotChanged)
})

it('preserves an unrelated click when the same static text is rendered in a new element', () => {
  document.body.innerHTML = '<p>Machines</p><button>Invite</button>'
  const page = capturePage(() => '/')
  const text = document.querySelector('p')
  const click = page.outline.split('\n').find((line) => line.startsWith('button "Invite"'))
  const mark = page.outline.split('\n').find((line) => line.startsWith('text: Machines'))
  if (!text || !click || !mark) throw new Error('Missing page content')
  text.replaceWith(text.cloneNode(true))
  expect(page.resolve(click, 'click')).toBe(document.querySelector('button'))
  expect(() => page.resolve(mark, 'point')).toThrow(SnapshotChanged)
})

it('expires a summary ref when the user opens the native disclosure', () => {
  document.body.innerHTML = '<details><summary>Details</summary>Activity</details>'
  const page = capturePage(() => '/')
  const summary = document.querySelector('summary')
  const line = page.outline
    .split('\n')
    .find((line) => line.startsWith('button "Details" collapsed ['))
  if (!summary || !line) throw new Error('Missing collapsed disclosure')
  expect(page.resolve(line, 'point')).toBe(summary)
  const details = document.querySelector('details')
  if (!details) throw new Error('Missing details')
  details.open = true
  expect(() => page.resolve(line, 'point')).toThrow(SnapshotChanged)
})

it('withdraws a point at a row action when its record label changes', () => {
  document.body.innerHTML =
    '<table><tbody><tr><td>Alpha</td><td><button>Remove</button></td></tr></tbody></table>'
  const page = capturePage(() => '/')
  const action = page.outline.split('\n').find((line) => line.startsWith('button "Remove"'))
  const name = document.querySelector('td')
  if (!action || !name) throw new Error('Missing row action')
  name.textContent = 'Beta'
  expect(() => page.resolve(action, 'point')).toThrow(SnapshotChanged)
})

it('requires a fresh outline to submit a form whose fields were replaced', () => {
  document.body.innerHTML = '<form><input aria-label="Name"><button>Save</button></form>'
  const page = capturePage(() => '/')
  const save = page.outline.split('\n').find((line) => line.startsWith('button "Save"'))
  const field = document.querySelector('input')
  if (!save || !field) throw new Error('Missing form')
  field.replaceWith(field.cloneNode())
  expect(() => page.resolve(save, 'click')).toThrow(SnapshotChanged)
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

it.each([
  [
    'after the fields of a long form',
    `<form>${visible}${choices(200)}<button>Save config</button></form>`,
  ],
  [
    'before the fields of a long form',
    `<form><button type="button">Save config</button>${visible}${choices(200)}</form>`,
  ],
  [
    'in a long dialog',
    `<dialog open>${visible}${choices(200)}<button type="button">Save config</button></dialog>`,
  ],
  [
    'that submits a form behind its dialog',
    `<form id="behind">${choices(1)}</form><dialog open>${visible}<button form="behind">Save config</button></dialog>`,
  ],
])('points to a visible save %s but leaves pressing it to the user', (_, html) => {
  const { page, save, line, button } = longPage(html)
  const choice = document.querySelector('[name="visible"]')
  expect(page.resolve(line('radio "Strict" unchecked ['), 'click')).toBe(choice)
  const lastChoice = [...document.querySelectorAll<HTMLInputElement>('[name^="tool-"]')].at(-1)
  if (!lastChoice) throw new Error('Missing choice')
  lastChoice.checked = true
  expect(() => page.resolve(save, 'click')).toThrow('ask the user to press it')
  expect(page.resolve(save, 'point')).toBe(button)
})

const shortForm = `<form id="short">${choices(1)}<button>Save config</button></form>`

it.each([
  ['before a long list', `${shortForm}${choices(200)}`],
  ['after a long list', `${choices(200)}${shortForm}`],
  ['in a long dialog', `<dialog open>${choices(200)}${shortForm}</dialog>`],
  [
    'linked from a long dialog',
    `<dialog open><form id="short">${choices(1)}</form>${choices(200)}<button form="short">Save config</button></dialog>`,
  ],
])('presses a visible save for a short form %s only while that form is unchanged', (_, html) => {
  const { page, save, button } = longPage(html)
  expect(page.resolve(save, 'click')).toBe(button)
  const choice = document.querySelector<HTMLInputElement>('#short input')
  if (!choice) throw new Error('Missing choice')
  choice.checked = true
  expect(() => page.resolve(save, 'click')).toThrow(SnapshotChanged)
  choice.checked = false
  button.setAttribute('type', 'button')
  expect(() => page.resolve(save, 'click')).toThrow(SnapshotChanged)
})

it.each([
  ['the page', ''],
  ['its form on a long page', choices(200)],
])(
  'stops pressing once %s outgrows the outline with the same lines, but still points',
  (_, rest) => {
    const { page, save, button } = longPage(
      `<form>${'<p>Rule</p>'.repeat(140)}<button>Save config</button></form>${rest}`,
    )
    expect(page.resolve(save, 'click')).toBe(button)
    button.insertAdjacentHTML('beforebegin', '<p>Rule</p>')
    expect(() => page.resolve(save, 'click')).toThrow(SnapshotChanged)
    expect(page.resolve(save, 'point')).toBe(button)
  },
)

it('validates a point against its inline form while the event log updates', () => {
  document.body.innerHTML =
    '<p id="log">Starting</p><form><p>Sharing with Alpha</p><button>Share</button></form>'
  const page = capturePage(() => '/')
  const share = page.outline.split('\n').find((line) => line.startsWith('button "Share"'))
  const log = document.querySelector('#log')
  const selection = document.querySelector('form p')
  if (!share || !log || !selection) throw new Error('Missing share form or event log')
  log.textContent = 'Finished'
  expect(page.resolve(share, 'point')).toBe(document.querySelector('button'))
  selection.textContent = 'Sharing with Beta'
  expect(() => page.resolve(share, 'point')).toThrow(SnapshotChanged)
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
  expect(() => first.resolve(b, 'click')).toThrow(SnapshotChanged)
  const refreshed = buttonRef(first.refresh())
  expect(() => first.resolve(a, 'point')).toThrow(SnapshotChanged)
  expect(first.resolve(refreshed, 'click')).toBe(button)
  expect(second.resolve(b, 'click')).toBe(button)
  expect(() => second.resolve(refreshed, 'click')).toThrow(SnapshotChanged)
})

it.each(['heading role is removed', 'target moves out of its modal'])(
  'expires a point ref when the %s',
  (change) => {
    document.body.innerHTML =
      '<dialog open><div role="heading" aria-level="2">Recent activity</div></dialog>'
    const page = capturePage(() => '/')
    const heading = document.querySelector('[role="heading"]')
    const line = page.outline.split('\n').find((line) => line.startsWith('## Recent activity ['))
    if (!line || !heading) throw new Error('Missing heading ref')
    expect(page.resolve(line, 'point')).toBe(heading)
    if (change === 'heading role is removed') heading.removeAttribute('role')
    else {
      document.body.append(heading)
      document.querySelector('dialog')?.close()
    }
    expect(() => page.resolve(line, 'point')).toThrow(SnapshotChanged)
  },
)

it.each([
  ['character', `<p role="status">${'Log update '.repeat(17)}</p>`.repeat(110)],
  ['control', '<button>Earlier control</button>'.repeat(200)],
])('keeps a control beyond the outline’s %s limit unavailable', (_, before) => {
  document.body.innerHTML = '<button>Final control</button>'
  const page = capturePage(() => '/')
  const original = page.outline
    .split('\n')
    .find((line) => line.startsWith('button "Final control"'))
  if (!original) throw new Error('Missing original button ref')
  document.body.insertAdjacentHTML('afterbegin', before)
  expect(page.refresh()).not.toContain('Final control')
  expect(() => page.resolve(original, 'click')).toThrow(SnapshotChanged)
})

it('keeps the visible sidebar and latest messages addressable on a long scrolled conversation', () => {
  const history = '<article><p>A previous message</p><button>Copy</button></article>'.repeat(220)
  document.body.innerHTML = `<main><div id="history"><p id="prior">Original settings</p>${history}</div><p>Latest message</p></main>
    <aside aria-label="Agent details"><div>Machines</div><div>No machines</div><p id="timezone">UTC</p>
      <section><h2>Schedules</h2><button>Add</button></section><p role="alert">Needs attention</p></aside>`
  let historyY = -2000
  vi.spyOn(Element.prototype, 'getBoundingClientRect').mockImplementation(function (this: Element) {
    const y = this.id === 'timezone' ? -2000 : this.closest('#history') ? historyY : 20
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
  const latest = document.querySelector('main > p')
  if (!latest) throw new Error('Missing latest message')
  latest.textContent = 'Edited message'
  expect(() => page.resolve(add, 'click')).toThrow(SnapshotChanged)
  latest.textContent = 'Latest message'
  expect(page.resolve(add, 'click')).toBe(document.querySelector('aside button'))
  const prior = document.querySelector('#prior')
  if (!prior) throw new Error('Missing original context')
  prior.textContent = 'Changed settings'
  expect(() => page.resolve(add, 'click')).toThrow(SnapshotChanged)
  prior.textContent = 'Original settings'
  const timezone = document.querySelector('#timezone')
  if (!timezone) throw new Error('Missing timezone')
  expect(page.outline).not.toContain('UTC')
  timezone.textContent = 'Pacific'
  expect(() => page.resolve(add, 'click')).toThrow(SnapshotChanged)
  timezone.textContent = 'UTC'
  document
    .querySelector('aside')
    ?.insertAdjacentHTML('afterbegin', '<input aria-label="New field">')
  expect(() => page.resolve(add, 'click')).toThrow(SnapshotChanged)
})

it('keeps a visible alert after ordinary text reaches its limit', () => {
  const outline = show('<p>Information</p>'.repeat(150) + '<p role="alert">Action required</p>')
  expect(outline).toMatch(/notice: Action required \[e\d+\]/)
})

it('says what stands in the way of a click as the page is now', () => {
  document.body.innerHTML = `
    <main>
      <button id="ready">Save</button>
      <button id="off" disabled>Delete</button>
      <button id="soft" aria-disabled="true">Archive</button>
      <button id="hidden" hidden>Rename</button>
    </main>`
  const at = (id: string) => {
    const element = document.getElementById(id)
    if (element == null) throw new Error(`no #${id}`)
    return element
  }
  const ready = at('ready')
  expect(clickBlocker(ready)).toBeNull()
  expect(clickBlocker(at('off'))).toBe('disabled')
  expect(clickBlocker(at('soft'))).toBe('disabled')
  expect(clickBlocker(at('hidden'))).toBe('gone')
  document.body.insertAdjacentHTML(
    'beforeend',
    '<div id="dialog" role="dialog" aria-modal="true"><button>Confirm</button></div>',
  )
  expect(clickBlocker(ready)).toBe('gone')
  at('dialog').remove()
  expect(clickBlocker(ready)).toBeNull()
  ready.remove()
  expect(clickBlocker(ready)).toBe('gone')
})
