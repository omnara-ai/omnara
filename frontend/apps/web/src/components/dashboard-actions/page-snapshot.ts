import { isViewOnlyControl } from '@/lib/dashboard-page'

const interactive = [
  'a[href]',
  'button',
  'input:not([type=hidden])',
  'select',
  'textarea',
  'summary',
  '[contenteditable="true"]',
  '.monaco-editor',
  ...[
    'button',
    'link',
    'tab',
    'menuitem',
    'menuitemcheckbox',
    'menuitemradio',
    'option',
    'checkbox',
    'radio',
    'switch',
    'combobox',
    'textbox',
    'searchbox',
    'slider',
  ].map((role) => `[role="${role}"]`),
].join(',')
const heading = 'h1,h2,h3,h4,[role="heading"]'
const notice = '[role="alert"],[role="status"]'
const landmark =
  'nav,header,aside,main,footer,[role="navigation"],[role="banner"],[role="complementary"],[role="main"],[role="menu"],[role="listbox"],[role="tablist"]'
const landmarkNames = new Map([
  ['NAV', 'navigation'],
  ['HEADER', 'header'],
  ['ASIDE', 'sidebar'],
  ['MAIN', 'main'],
  ['FOOTER', 'footer'],
])
const skippedTags = new Set([
  'SCRIPT',
  'STYLE',
  'NOSCRIPT',
  'TEMPLATE',
  'svg',
  'SVG',
  'IMG',
  'VIDEO',
  'CANVAS',
  'IFRAME',
])
const stateAttributes = [
  ['aria-selected', 'selected', ''],
  ['aria-checked', 'checked', 'unchecked'],
  ['aria-pressed', 'pressed', ''],
  ['aria-expanded', 'expanded', 'collapsed'],
] as const

const notPage = '[data-assistant-surface],[role="tooltip"],[data-slot="tooltip-content"]'

const maxControls = 180
const maxTextLines = 140
const maxTableRows = 20
const maxName = 80
const maxCharacters = 16_000
const maxSuffix = ' (off-screen) [e18446744073709551615]'.length

function clean(text: string | null | undefined, max = 200): string {
  const single = (text ?? '').replaceAll(/\s+/g, ' ').trim()
  return single.length > max ? `${single.slice(0, max - 1)}…` : single
}

function isRendered(element: Element): boolean {
  const boxlessWrapperOfVisibleChildren = getComputedStyle(element).display === 'contents'
  return (
    boxlessWrapperOfVisibleChildren ||
    element.checkVisibility({ opacityProperty: true, visibilityProperty: true })
  )
}

function isVisible(element: Element): boolean {
  const rect = element.getBoundingClientRect()
  return (rect.width > 0 || rect.height > 0) && isRendered(element)
}

function isHiddenFromUser(element: Element): boolean {
  return element.getAttribute('aria-hidden') === 'true' || element.hasAttribute('inert')
}

const typedContent =
  'textarea,select,[contenteditable="true"],.monaco-editor,[role="textbox"],[role="searchbox"]'
const secret = '[data-secret]'
const excluded = `${notPage},${secret},[aria-hidden="true"],[inert]`
const withheld = `${typedContent},${excluded}`

function isTextEntry(element: Element): boolean {
  return element instanceof HTMLInputElement || element.matches(typedContent)
}

function isLooseClickable(element: Element): boolean {
  if (element.parentElement?.closest(interactive)) return false
  if (getComputedStyle(element).cursor !== 'pointer') return false
  if (element.parentElement && getComputedStyle(element.parentElement).cursor === 'pointer') {
    return false
  }
  const tabindex = element.getAttribute('tabindex')
  const focusable = tabindex !== null && Number(tabindex) >= 0
  return focusable || !element.querySelector(interactive)
}

function hasOwnText(element: Element): boolean {
  if (element.children.length === 0) return clean(element.textContent) !== ''
  return [...element.childNodes].some(
    (node) => node.nodeType === Node.TEXT_NODE && clean(node.textContent) !== '',
  )
}

function shownText(element: Element | null | undefined): string {
  if (element == null || element.closest(withheld) != null) return ''
  if (element.querySelector(withheld) == null) {
    return element instanceof HTMLElement ? element.innerText : element.textContent
  }
  return [...element.childNodes]
    .map((node) => {
      if (node instanceof Element) return isRendered(node) ? shownText(node) : ''
      return node.nodeType === Node.TEXT_NODE ? (node.textContent ?? '') : ''
    })
    .join(' ')
}

function labelText(element: Element): string {
  const label =
    (element.id === '' ? null : document.querySelector(`label[for="${CSS.escape(element.id)}"]`)) ??
    element.closest('label')
  return clean(shownText(label), maxName)
}

function accessibleName(element: Element): string {
  const labelledBy = element.getAttribute('aria-labelledby')
  if (labelledBy != null) {
    const text = clean(
      labelledBy
        .split(/\s+/)
        .map((id) => shownText(document.getElementById(id)))
        .join(' '),
      maxName,
    )
    if (text !== '') return text
  }
  const aria = clean(element.getAttribute('aria-label'), maxName)
  if (aria !== '') return aria
  const label = labelText(element)
  if (label !== '') return label
  if (isTextEntry(element)) {
    return clean(
      element.getAttribute('placeholder') ??
        element.getAttribute('title') ??
        element.getAttribute('name'),
      maxName,
    )
  }
  const text = clean(shownText(element), maxName)
  if (text !== '') return text
  return clean(
    element.getAttribute('title') ??
      element.querySelector('img[alt]')?.getAttribute('alt') ??
      element.querySelector('svg title')?.textContent,
    maxName,
  )
}

function roleOf(element: Element): string {
  const explicit = element.getAttribute('role')
  if (explicit != null) return explicit
  if (element instanceof HTMLAnchorElement) return 'link'
  if (element instanceof HTMLSelectElement) return 'select'
  if (element instanceof HTMLInputElement) {
    if (['checkbox', 'radio', 'range', 'file', 'date', 'number'].includes(element.type)) {
      return element.type
    }
    if (element.type === 'search') return 'searchbox'
    return ['button', 'submit', 'reset'].includes(element.type) ? 'button' : 'textbox'
  }
  if (element.tagName === 'SUMMARY' || element.tagName === 'BUTTON') return 'button'
  return isTextEntry(element) ? 'textbox' : 'clickable'
}

function rowCells(row: Element): string {
  return [...row.querySelectorAll('td,th')]
    .filter(isShown)
    .map((cell) => clean(shownText(cell), 60))
    .filter((cell) => cell !== '')
    .join(' | ')
}

function isDropdown(element: Element): boolean {
  return roleOf(element) === 'combobox' && !(element instanceof HTMLInputElement)
}

function controlName(element: Element): string {
  return isDropdown(element)
    ? clean(element.getAttribute('aria-label'), maxName) || labelText(element)
    : accessibleName(element)
}

function isControl(element: Element): boolean {
  return isViewOnlyControl(element) || element.matches(interactive) || isLooseClickable(element)
}

function controlLabel(element: Element): string {
  if (element.tagName === 'TR') return `row "${clean(rowCells(element), 160)}" (clickable)`
  const name = controlName(element)
  const role = roleOf(element)
  return name === '' ? role : `${role} "${name}"`
}

function describeControl(element: Element): string {
  const parts = [controlLabel(element)]
  if (isDropdown(element)) parts.push(`value="${clean(shownText(element), 60)}"`)
  if (element instanceof HTMLSelectElement) {
    parts.push(`selected="${clean(element.selectedOptions[0]?.label, 40)}"`)
  }
  const valueText = clean(element.getAttribute('aria-valuetext'), 80)
  if (valueText !== '') parts.push(`value="${valueText}"`)
  if (element instanceof HTMLInputElement && ['checkbox', 'radio'].includes(element.type)) {
    parts.push(element.checked ? 'checked' : 'unchecked')
  }
  for (const [attribute, on, off] of stateAttributes) {
    const value =
      attribute === 'aria-expanded' &&
      element.tagName === 'SUMMARY' &&
      element.parentElement instanceof HTMLDetailsElement
        ? String(element.parentElement.open)
        : element.getAttribute(attribute)
    if (value === 'true') parts.push(on)
    else if (value === 'false' && off !== '') parts.push(off)
  }
  const current = element.getAttribute('aria-current')
  if (current != null && current !== 'false') parts.push('current')
  if (element.classList.contains('bg-primary')) parts.push('primary')
  if (element.classList.contains('bg-destructive')) parts.push('destructive')
  if (element.matches(':disabled,[aria-disabled="true"]')) parts.push('disabled')
  const href = element instanceof HTMLAnchorElement ? element.getAttribute('href') : null
  if (href?.startsWith('/') === true) parts.push(`href=${href.split(/[?#]/, 1)[0]}`)
  return parts.join(' ')
}

function describeHeading(element: Element): string {
  const text = clean(shownText(element), 140)
  if (text === '') return ''
  const level = /^H(\d)$/.exec(element.tagName)?.[1] ?? element.getAttribute('aria-level') ?? '2'
  return `${'#'.repeat(Number(level))} ${text}`
}

function describeRow(row: Element): string {
  const cells = rowCells(row)
  return cells === '' ? '' : `row: ${cells}`
}

export function describeOnPage(element: Element): string {
  if (isControl(element)) return describeControl(element)
  if (element.tagName === 'TR') return describeRow(element)
  return element.matches(heading) ? describeHeading(element) : ''
}

export function rowContext(element: Element): string {
  const row = element.closest('tr')
  return row == null ? '' : rowCells(row)
}

export function pageRoot(): Element {
  const dialogs = [
    ...document.querySelectorAll('dialog[open],[role="dialog"],[role="alertdialog"]'),
  ].filter(
    (dialog) =>
      isShown(dialog) &&
      (dialog.matches('dialog[open]') || dialog.getAttribute('aria-modal') === 'true'),
  )
  return dialogs.at(-1) ?? document.body
}

function isShown(element: Element): boolean {
  return element.closest(excluded) == null && isVisible(element)
}

export function isOnPage(element: Element, root = pageRoot()): boolean {
  return root.contains(element) && isShown(element)
}

export function clickBlocker(element: Element): 'gone' | 'disabled' | null {
  if (!isOnPage(element)) return 'gone'
  return element.matches(':disabled,[aria-disabled="true"]') ? 'disabled' : null
}

export interface PageLine {
  text: string
  scope?: Element
  target?: { element: Element; clickable: boolean; offScreen: boolean }
}

export function guidanceScope(element: Element) {
  return element.closest('dialog,[role="dialog"],[role="alertdialog"]') ?? element.closest('form')
}

export function readPage(root: Element): PageLine[] {
  const lines: PageLine[] = []
  let room = maxCharacters
  let controls = 0
  let textLines = 0
  let textOrigin: Element | null = null
  let textParts: string[] = []

  function add(text: string, origin?: Element | null, target?: PageLine['target']) {
    if (room < 0) return
    room -= text.length + 1 + (target == null ? 0 : maxSuffix)
    const scope = origin == null ? undefined : (guidanceScope(origin) ?? undefined)
    lines.push(room < 0 ? { text: '(truncated)', scope } : { text, target, scope })
  }
  function flush() {
    if (textParts.length > 0) {
      add(`text: ${clean(textParts.join(' · '), 200)}`, textOrigin)
      textLines++
    }
    textOrigin = null
    textParts = []
  }
  function push(origin: Element, text: string, target?: PageLine['target']) {
    flush()
    add(text, origin, target)
  }
  function addText(origin: Element, text: string) {
    if (text === '' || textLines >= maxTextLines) return
    if (
      textOrigin &&
      (textOrigin.parentElement !== origin.parentElement ||
        guidanceScope(textOrigin) !== guidanceScope(origin))
    )
      flush()
    textOrigin = origin
    textParts.push(text)
  }
  function addPointable(element: Element, text: string) {
    push(
      element,
      text,
      isVisible(element) ? { element, clickable: false, offScreen: false } : undefined,
    )
  }
  function addControl(element: Element) {
    if (!isVisible(element)) return
    controls++
    if (controls > maxControls) return
    const rect = element.getBoundingClientRect()
    const offScreen = rect.bottom < 0 || rect.top > window.innerHeight
    push(element, describeControl(element), { element, clickable: true, offScreen })
  }
  function table(element: HTMLTableElement) {
    const heads = [...element.querySelectorAll('thead th')]
      .filter(isShown)
      .map((cell) => clean(shownText(cell), 30))
    const rows = [...element.querySelectorAll('tbody tr')].filter(isShown)
    const columns = heads.some((head) => head !== '') ? `: ${heads.join(' | ')}` : ''
    push(element, `table${columns} (${String(rows.length)} rows)`)
    rows.slice(0, maxTableRows).forEach((row) => {
      if (isControl(row)) {
        addControl(row)
      } else {
        const text = describeRow(row)
        if (text !== '') addPointable(row, `  ${text}`)
      }
      walk(row, 'written')
    })
    if (rows.length > maxTableRows) {
      push(element, `  (${String(rows.length - maxTableRows)} more rows not shown)`)
    }
  }
  function walk(node: Element, text: 'unwritten' | 'written') {
    for (const child of node.children) {
      if (room < 0) return
      if (skippedTags.has(child.tagName) || child.matches(notPage) || child.matches(secret)) {
        continue
      }
      if (!isRendered(child) || isHiddenFromUser(child)) continue
      if (child.matches(interactive)) {
        addControl(child)
      } else if (isLooseClickable(child)) {
        addControl(child)
        walk(child, 'written')
      } else if (text === 'written') {
        walk(child, 'written')
      } else if (child.matches(landmark)) {
        const role = child.getAttribute('role') ?? landmarkNames.get(child.tagName) ?? 'region'
        const name = child.getAttribute('aria-label')
        push(child, `-- ${role}${name == null ? '' : ` "${name}"`}`)
        walk(child, 'unwritten')
        push(child, `-- end ${role}`)
      } else if (child.matches(heading)) {
        const text = describeHeading(child)
        if (text !== '') addPointable(child, text)
        walk(child, 'written')
      } else if (child.matches(notice)) {
        const text = clean(shownText(child), 200)
        if (text !== '') push(child, `notice: ${text}`)
        walk(child, 'written')
      } else if (child instanceof HTMLTableElement) {
        table(child)
      } else if (child.tagName === 'DL') {
        const pairs = [...child.querySelectorAll('dt')].map(
          (term) =>
            `${clean(shownText(term), 40)}: ${clean(shownText(term.nextElementSibling), 80)}`,
        )
        if (pairs.length > 0) push(child, `details: ${pairs.join('; ')}`)
        walk(child, 'written')
      } else if (hasOwnText(child)) {
        addText(child, clean(shownText(child), 200))
        walk(child, 'written')
      } else {
        walk(child, 'unwritten')
      }
    }
  }

  add(`URL: ${window.location.pathname}`)
  add(`Title: ${document.title}`)
  if (root !== document.body) {
    add(
      `Open dialog: "${accessibleName(root) || 'untitled'}" (the page behind it is blocked until it closes)`,
      root,
    )
  }
  walk(root, 'unwritten')
  flush()
  if (controls > maxControls) add('(more controls than fit are not listed)')
  return lines
}
