/** @vitest-environment happy-dom */

import { createElement } from 'react'
import { renderToStaticMarkup } from 'react-dom/server'
import { afterEach, beforeEach, expect, it, vi } from 'vitest'

import { SecretText } from '@/components/ui/secret-text'

import { clickBlocker } from './page-snapshot'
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
    'details: Tokens: 29.3K; Model calls: 7',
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
