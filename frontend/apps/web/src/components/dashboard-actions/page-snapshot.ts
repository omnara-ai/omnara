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
const busy = '[aria-busy="true"]'
const spinner = '[data-slot="spinner"]'
const graphic = 'img,[role="img"]'
const landmark =
  'nav,header,aside,main,footer,section[aria-label],section[aria-labelledby],[role="region"],[role="navigation"],[role="banner"],[role="complementary"],[role="main"],[role="menu"],[role="listbox"],[role="tablist"]'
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
const maxRef = ' [e18446744073709551615]'.length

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

function hasBox(element: Element): boolean {
  const rect = element.getBoundingClientRect()
  return rect.width > 0 || rect.height > 0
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
  if (element.matches(graphic) || element.parentElement?.closest(interactive)) return false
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

function ariaName(element: Element): string {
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
  return clean(element.getAttribute('aria-label'), maxName)
}

function accessibleName(element: Element): string {
  const aria = ariaName(element)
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

function isControl(element: Element): boolean {
  return isViewOnlyControl(element) || element.matches(interactive) || isLooseClickable(element)
}

export function hitBelongsToControl(hit: Element, control: Element): boolean {
  for (let node: Element | null = hit; node != null; node = node.parentElement) {
    if (node === control) return true
    if (node.hasAttribute('data-click-boundary') || isControl(node)) return false
  }
  return false
}

function controlLabel(element: Element, role: string, dropdown: boolean): string {
  if (element.tagName === 'TR') return `row "${clean(rowCells(element), 160)}" (clickable)`
  const name = dropdown
    ? clean(element.getAttribute('aria-label'), maxName) || labelText(element)
    : accessibleName(element)
  return name === '' ? role : `${role} "${name}"`
}

function describeControl(element: Element): string {
  const role = roleOf(element)
  const dropdown = role === 'combobox' && !(element instanceof HTMLInputElement)
  const parts = [controlLabel(element, role, dropdown)]
  if (dropdown) parts.push(`value="${clean(shownText(element), 60)}"`)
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

function landmarkRole(element: Element) {
  return element.getAttribute('role') ?? landmarkNames.get(element.tagName) ?? 'region'
}

function describeLandmark(element: Element, name: string) {
  return `-- ${landmarkRole(element)}${name === '' ? '' : ` "${name}"`}`
}

export function describeOnPage(element: Element): string {
  if (isControl(element)) return describeControl(element)
  if (element.tagName === 'TR') return describeRow(element)
  if (element.matches(heading)) return describeHeading(element)
  if (element.matches(landmark)) return describeLandmark(element, ariaName(element))
  return describeText(element)
}

function describeText(element: Element) {
  if (element.matches(graphic)) {
    const name = ariaName(element) || clean(element.getAttribute('alt'), maxName)
    return name === '' ? '' : `image: ${name}`
  }
  const text = clean(shownText(element))
  if (text && element.tagName === 'DD') {
    let term = element.previousElementSibling
    while (term?.tagName === 'DD') term = term.previousElementSibling
    const label = term?.tagName === 'DT' && isShown(term) ? clean(shownText(term), maxName) : ''
    if (label) return `text: ${label}: ${text}`
  }
  return text === '' ? '' : `${element.matches(notice) ? 'notice' : 'text'}: ${text}`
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

export function isPageLoading(root = pageRoot()): boolean {
  if (root.matches(busy)) return true
  const indicators = root.querySelectorAll(`${busy},${spinner},[data-slot="skeleton"]`)
  return [...indicators].some((element) => {
    const region = element.matches(spinner) ? element.parentElement : element
    return region?.closest(excluded) == null && isRendered(element)
  })
}

function isShown(element: Element): boolean {
  return element.closest(excluded) == null && hasBox(element) && isRendered(element)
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

export function lineIdentity(target: PageLine['target']) {
  return target?.clickable || target?.element.matches(`tr,${heading}`) ? target.element : undefined
}

export function guidanceScope(element: Element) {
  return element.closest('dialog,[role="dialog"],[role="alertdialog"]') ?? element.closest('form')
}

interface Area {
  left: number
  top: number
  right: number
  bottom: number
}

function windowArea(): Area {
  return { left: 0, top: 0, right: window.innerWidth, bottom: window.innerHeight }
}

function outsideViewport(element: Element, area = windowArea()) {
  const { left, right, top, bottom } = element.getBoundingClientRect()
  return right <= area.left || bottom <= area.top || left >= area.right || top >= area.bottom
}

const clipping = new Set(['auto', 'clip', 'hidden', 'scroll'])

function areaShowing(element: Element): Area {
  const area = windowArea()
  let node = element.parentElement
  while (node && node !== document.body) {
    const { overflowX, overflowY } = getComputedStyle(node)
    const clipsX = clipping.has(overflowX)
    const clipsY = clipping.has(overflowY)
    if (clipsX || clipsY) {
      const box = node.getBoundingClientRect()
      if (clipsX) {
        area.left = Math.max(area.left, box.left)
        area.right = Math.min(area.right, box.right)
      }
      if (clipsY) {
        area.top = Math.max(area.top, box.top)
        area.bottom = Math.min(area.bottom, box.bottom)
      }
    }
    node = node.parentElement
  }
  return area
}

export function outsideViewportWhenFirstRead() {
  const outside = new WeakMap<Element, boolean>()
  return (element: Element, area?: Area) => {
    const known = outside.get(element)
    if (known != null) return known
    const now = outsideViewport(element, area)
    outside.set(element, now)
    return now
  }
}

export function readPage(root: Element, skip?: (element: Element, area?: Area) => boolean) {
  const lines: PageLine[] = []
  let room = maxCharacters
  let offScreenCharacters = 0
  let controls = 0
  let textLines = 0
  let rowsLeftOut = false

  function add(text: string, origin?: Element | null, target?: PageLine['target']) {
    if (room < 0) return
    room -= text.length + 1
    if (target) room -= maxRef
    if (target?.offScreen) offScreenCharacters += ' (off-screen)'.length
    const scope = origin == null ? undefined : (guidanceScope(origin) ?? undefined)
    lines.push(room < 0 ? { text: '(truncated)', scope } : { text, target, scope })
  }
  function addPointable(element: Element, text: string) {
    add(
      text,
      element,
      hasBox(element) ? { element, clickable: false, offScreen: false } : undefined,
    )
  }
  function addControl(element: Element) {
    if (!hasBox(element) || skip?.(element)) return
    controls++
    if (controls > maxControls) return
    add(describeControl(element), element, {
      element,
      clickable: true,
      offScreen: skip == null && outsideViewport(element),
    })
  }
  function table(element: HTMLTableElement) {
    const heads = [...element.querySelectorAll('thead th')]
      .filter(isShown)
      .map((cell) => clean(shownText(cell), 30))
    const rows = [...element.querySelectorAll('tbody tr')].filter(isShown)
    const columns = heads.some((head) => head !== '') ? `: ${heads.join(' | ')}` : ''
    const summary = element.matches(busy) ? 'loading' : `${String(rows.length)} rows`
    add(`table${columns} (${summary})`, element)
    const area = skip ? areaShowing(element) : undefined
    const shown = skip ? rows.filter((row) => !skip(row, area)) : rows
    const listed = shown.slice(0, maxTableRows)
    if (shown.length > listed.length) rowsLeftOut = true
    listed.forEach((row) => {
      if (isControl(row)) {
        addControl(row)
      } else {
        const text = describeRow(row)
        if (text !== '') addPointable(row, `  ${text}`)
      }
      walk(row, 'written')
    })
    if (rows.length > listed.length) {
      add(`  (${String(rows.length - listed.length)} more rows not shown)`, element)
    }
  }
  function walk(node: Element, text: 'unwritten' | 'written') {
    for (const child of node.children) {
      if (room < 0) return
      if (skippedTags.has(child.tagName) || child.matches(excluded)) {
        continue
      }
      if (child instanceof SVGElement && !child.matches('svg[role="img"]')) continue
      if (!isRendered(child)) continue
      if (child.matches(interactive)) {
        addControl(child)
      } else if (isLooseClickable(child)) {
        addControl(child)
        walk(child, 'written')
      } else if (text === 'written') {
        walk(child, 'written')
      } else if (child.matches(landmark)) {
        const name = ariaName(child)
        const line = describeLandmark(child, name)
        if (name && !skip?.(child)) addPointable(child, line)
        else add(line, child)
        walk(child, 'unwritten')
        add(`-- end ${landmarkRole(child)}`, child)
      } else if (child.matches(heading)) {
        const text = describeHeading(child)
        if (text !== '' && !skip?.(child)) addPointable(child, text)
        walk(child, 'written')
      } else if (child instanceof HTMLTableElement) {
        table(child)
      } else if (
        child.matches(graphic) ||
        child.matches(notice) ||
        child.tagName === 'DD' ||
        hasOwnText(child)
      ) {
        if (!skip?.(child)) {
          const description = describeText(child)
          if (description && (child.matches(notice) || ++textLines <= maxTextLines))
            addPointable(child, description)
        }
        walk(child, 'written')
      } else {
        walk(child, 'unwritten')
      }
    }
  }

  add(`URL: ${window.location.pathname}`)
  add(`Title: ${document.title}`)
  if (skip) add('(large page: showing items in the viewport)')
  if (root.matches('dialog,[role="dialog"],[role="alertdialog"]')) {
    add(
      `Open dialog: "${accessibleName(root) || 'untitled'}" (the page behind it is blocked until it closes)`,
      root,
    )
  }
  walk(root, 'unwritten')
  if (controls > maxControls) add('(more controls than fit are not listed)')
  return {
    lines,
    truncated:
      room < offScreenCharacters ||
      controls > maxControls ||
      textLines > maxTextLines ||
      rowsLeftOut,
  }
}

export function actionRegion(element: Element) {
  return element.closest(landmark) ?? element.parentElement
}
