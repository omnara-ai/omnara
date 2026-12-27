import { act } from 'react'

import { button } from '@/test/secret-editor'

export async function interact(action: () => void) {
  await act(async () => {
    action()
    await new Promise((resolve) => setTimeout(resolve, 0))
  })
}

export function element(selector: string): HTMLElement {
  const match = document.querySelector(selector)
  if (!(match instanceof HTMLElement)) throw new Error(`Missing test element: ${selector}`)
  return match
}

export function labeledControl(text: string): HTMLElement {
  const label = [...document.querySelectorAll('label')].find(
    (candidate) => candidate.textContent === text,
  )
  const control = label?.control
  if (!(control instanceof HTMLElement)) throw new Error(`Missing labeled control: ${text}`)
  return control
}

export async function clickButton(label: string) {
  await interact(() => {
    button(label).click()
  })
}

export async function type(selector: string, value: string) {
  await interact(() => {
    const input = element(selector)
    if (!(input instanceof HTMLInputElement)) throw new Error(`Not an input: ${selector}`)
    Object.getOwnPropertyDescriptor(HTMLInputElement.prototype, 'value')?.set?.call(input, value)
    input.dispatchEvent(new Event('input', { bubbles: true }))
  })
}

export async function toggleModel(slug: string) {
  await interact(() => {
    const row = [...document.querySelectorAll('[aria-label="Models"] > li')].find(
      (candidate) => candidate.querySelector('.font-mono')?.textContent === slug,
    )
    const checkbox = row?.querySelector('input[type="checkbox"]')
    if (!(checkbox instanceof HTMLInputElement)) throw new Error(`Missing model row: ${slug}`)
    checkbox.click()
  })
}

export function modelRows() {
  return [...document.querySelectorAll('[aria-label="Models"] > li')].map((row) =>
    row.textContent.trim(),
  )
}

export async function selectOption(control: HTMLElement, label: string) {
  await interact(() => {
    control.dispatchEvent(new KeyboardEvent('keydown', { key: 'ArrowDown', bubbles: true }))
  })
  await interact(() => {
    const option = [...document.querySelectorAll<HTMLElement>('[role="option"]')].find(
      (candidate) => candidate.textContent === label,
    )
    if (!option) throw new Error(`Missing option: ${label}`)
    option.click()
  })
}

export async function press(key: string, init: KeyboardEventInit = {}) {
  await interact(() => {
    const target = document.activeElement ?? document.body
    target.dispatchEvent(new KeyboardEvent('keydown', { key, bubbles: true, ...init }))
  })
}

export function focusedLabel() {
  return document.activeElement?.getAttribute('aria-label')
}

export function focusedRow() {
  return document.activeElement?.closest('label')?.querySelector('.font-mono')?.textContent
}
