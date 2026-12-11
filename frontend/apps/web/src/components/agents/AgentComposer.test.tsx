/** @vitest-environment happy-dom */

import type { UseAgentChatResult } from '@omnara/react'
import { ApiError } from '@omnara/sdk'
import { act, Activity, useRef, useState } from 'react'
import { createRoot } from 'react-dom/client'
import { expect, it, vi } from 'vitest'

import { AssistantWelcome } from '@/components/agent-panel/AssistantWelcome'
import { MessageScrollerProvider } from '@/components/ui/message-scroller'
import { agentConfigModel } from '@/test/fixtures'
import { enableReactActEnvironment } from '@/test/react-act'

import { AgentComposer, type Ask, type ComposerDraft } from './AgentComposer'

const message =
  'This agent already has 50 pending messages. Wait for messages to be processed or cancel a pending message, then try again.'

type Send = UseAgentChatResult['sendMessage']

interface InFlightSend {
  settle?: (failure?: Error) => void
}

function Composer({ send, variant }: { send: Send; variant?: 'page' | 'panel' }) {
  const askRef = useRef<Ask | null>(null)
  const draft = useState<ComposerDraft>({ text: '', attachments: [] })
  const [error, setError] = useState<Error>()
  const chat: UseAgentChatResult = {
    events: [],
    messages: [],
    status: 'ready',
    isWorking: false,
    error,
    streamError: undefined,
    historyStatus: 'success',
    historyError: null,
    retryHistory: vi.fn(),
    reconnect: vi.fn(),
    hasOlderMessages: false,
    isLoadingOlderMessages: false,
    loadOlderMessages: vi.fn(),
    subscribeToolCallUpdates: () => () => undefined,
    sentInput: () => false,
    localTurnInputKey: () => Promise.resolve(undefined),
    inputBacklog: {
      inputs: [],
      actionPending: false,
      beginCancellation: vi.fn(),
      cancel: vi.fn(),
      promote: vi.fn(),
      move: vi.fn(),
    },
    sendMessage: async (input) => {
      setError(undefined)
      try {
        await send(input)
      } catch (cause) {
        setError(cause instanceof Error ? cause : new Error(String(cause)))
        throw cause
      }
    },
  }
  return (
    <>
      <AssistantWelcome
        canAsk
        disabled={draft[0].operation != null}
        ask={(text) => {
          askRef.current?.(text)
        }}
      />
      <AgentComposer
        chat={chat}
        model={agentConfigModel()}
        onCancel={vi.fn()}
        cancelPending={false}
        canOperate
        hidden={false}
        variant={variant}
        askRef={askRef}
        draftState={draft}
      />
    </>
  )
}

async function withComposer(
  send: Send,
  run: (
    textarea: HTMLTextAreaElement,
    form: HTMLFormElement,
    container: HTMLElement,
    setVisible: (visible: boolean) => void,
  ) => Promise<void>,
  variant?: 'page' | 'panel',
) {
  const restore = enableReactActEnvironment()
  const container = document.createElement('div')
  document.body.append(container)
  const root = createRoot(container)
  function setVisible(visible: boolean) {
    act(() => {
      root.render(
        <Activity mode={visible ? 'visible' : 'hidden'}>
          <MessageScrollerProvider>
            <Composer send={send} variant={variant} />
          </MessageScrollerProvider>
        </Activity>,
      )
    })
  }
  try {
    setVisible(true)
    const textarea = container.querySelector('textarea')
    const form = container.querySelector('form')
    if (textarea == null || form == null) throw new Error('missing composer')
    await run(textarea, form, container, setVisible)
  } finally {
    act(() => {
      root.unmount()
    })
    container.remove()
    restore()
  }
}

function type(textarea: HTMLTextAreaElement, value: string) {
  act(() => {
    Object.getOwnPropertyDescriptor(HTMLTextAreaElement.prototype, 'value')?.set?.call(
      textarea,
      value,
    )
    textarea.dispatchEvent(new Event('input', { bubbles: true }))
  })
}

async function submit(form: HTMLFormElement) {
  await act(() => {
    form.dispatchEvent(new Event('submit', { bubbles: true, cancelable: true }))
    return Promise.resolve()
  })
}

async function pressEnter(textarea: HTMLTextAreaElement, keyCode: number) {
  const event = new KeyboardEvent('keydown', { key: 'Enter', bubbles: true, cancelable: true })
  Object.defineProperty(event, 'keyCode', { value: keyCode })
  await act(() => {
    textarea.dispatchEvent(event)
    return Promise.resolve()
  })
}

function starter(container: HTMLElement, label = 'What is Omnara?') {
  const button = [...container.querySelectorAll('button')].find(
    (item) => item.textContent.trim() === label,
  )
  if (button == null) throw new Error(`Missing starter prompt ${label}`)
  return button
}

it('restores a failed starter prompt in an empty composer', async () => {
  const send = vi.fn<Send>().mockRejectedValueOnce(new Error('offline'))
  await withComposer(send, async (textarea, _form, container) => {
    await act(async () => {
      starter(container).click()
      await Promise.resolve()
    })
    expect(textarea.value).toBe('What is Omnara?')
    expect(container.querySelector('[role="alert"]')?.textContent).toBe('offline')
  })
})

it('shares the send lock with starter prompts and leaves a separate draft intact on failure', async () => {
  let fail!: (error: Error) => void
  const send = vi.fn<Send>(
    () =>
      new Promise((_resolve, reject) => {
        fail = reject
      }),
  )
  await withComposer(send, async (textarea, form, container) => {
    type(textarea, 'My draft')
    act(() => {
      starter(container).click()
      starter(container, 'Help me build an agent').click()
      form.requestSubmit()
    })
    expect(send.mock.calls.map(([input]) => input.text)).toEqual(['What is Omnara?'])
    expect(starter(container).disabled).toBe(true)
    expect(textarea.value).toBe('My draft')
    await act(async () => {
      fail(new Error('offline'))
      await Promise.resolve()
    })
    expect(textarea.value).toBe('My draft')
    expect(starter(container).disabled).toBe(false)
  })
})

it('blocks starter sends while a file is being prepared and preserves the attachment on failure', async () => {
  let finish!: (bytes: ArrayBuffer) => void
  const send = vi.fn<Send>().mockRejectedValueOnce(new Error('offline'))
  await withComposer(send, async (textarea, form, container) => {
    const file = new File(['note'], 'note.txt', { type: 'text/plain' })
    vi.spyOn(file, 'arrayBuffer').mockImplementation(
      () =>
        new Promise((resolve) => {
          finish = resolve
        }),
    )
    const picker = form.querySelector('input[type="file"]')
    if (picker == null) throw new Error('Missing file picker')
    act(() => {
      Object.defineProperty(picker, 'files', { value: [file] })
      picker.dispatchEvent(new Event('change', { bubbles: true }))
      starter(container).click()
    })
    expect(send).not.toHaveBeenCalled()
    expect(starter(container).disabled).toBe(true)
    await act(async () => {
      finish(new TextEncoder().encode('note').buffer)
      await Promise.resolve()
    })
    await act(async () => {
      starter(container).click()
      await Promise.resolve()
    })
    expect(send).toHaveBeenCalledExactlyOnceWith({ text: 'What is Omnara?', attachments: [] })
    expect(textarea.value).toBe('')
    expect(container.querySelector('[aria-label="Remove note.txt"]')).not.toBeNull()
  })
})

it('attaches pasted files and sends them with Enter from the panel composer', async () => {
  const send = vi.fn<Send>().mockResolvedValue(undefined)
  await withComposer(
    send,
    async (textarea, form) => {
      expect(form.querySelector('[aria-label="Add files"]')).toBeNull()
      const file = new File(['note'], 'note.txt', { type: 'text/plain' })
      vi.spyOn(file, 'arrayBuffer').mockResolvedValue(new TextEncoder().encode('note').buffer)
      const paste = new Event('paste', { bubbles: true, cancelable: true })
      Object.defineProperty(paste, 'clipboardData', { value: { files: [file] } })
      await act(async () => {
        textarea.dispatchEvent(paste)
        await new Promise((resolve) => setTimeout(resolve, 0))
      })
      expect(form.querySelector('[aria-label="Remove note.txt"]')).not.toBeNull()
      type(textarea, 'Summarize this')
      await pressEnter(textarea, 13)
      expect(send).toHaveBeenCalledExactlyOnceWith({
        text: 'Summarize this',
        attachments: [expect.objectContaining({ filename: 'note.txt', sizeBytes: 4 })],
      })
    },
    'panel',
  )
})

it('shows the backlog error and restores the exact draft', async () => {
  const send = vi.fn<Send>().mockRejectedValueOnce(new ApiError(409, message, 'agent_backlog_full'))
  send.mockResolvedValueOnce(undefined)
  await withComposer(send, async (textarea, form, container) => {
    const draft = '  Please review this.\n\n'
    type(textarea, draft)
    await submit(form)
    expect(send).toHaveBeenCalledTimes(1)
    expect(textarea.value).toBe(draft)
    expect(container.querySelector('[role="alert"]')?.textContent).toBe(message)
    await submit(form)
    expect(send).toHaveBeenCalledTimes(2)
    expect(textarea.value).toBe('')
    expect(container.querySelector('[role="alert"]')).toBeNull()
  })
})

it.each(['success', 'failure'] as const)(
  'preserves the result of an in-flight %s while the composer is hidden',
  async (outcome) => {
    let settle!: (failure?: Error) => void
    const send = vi.fn<Send>(
      () =>
        new Promise<void>((resolve, reject) => {
          settle = (failure) => {
            if (failure == null) resolve()
            else reject(failure)
          }
        }),
    )
    await withComposer(send, async (textarea, form, container, setVisible) => {
      const draft = '  Keep my draft.\n'
      type(textarea, draft)
      await submit(form)
      setVisible(false)
      await act(async () => {
        settle(outcome === 'success' ? undefined : new Error('Response lost'))
        await Promise.resolve()
      })
      setVisible(true)
      expect(container.querySelector('textarea')).toBe(textarea)
      expect(textarea.value).toBe(outcome === 'success' ? '' : draft)
      expect(container.querySelector('[role="alert"]')?.textContent).toBe(
        outcome === 'success' ? undefined : 'Response lost',
      )
      expect(send).toHaveBeenCalledOnce()
    })
  },
)

it('keeps text typed while a send is in flight', async () => {
  const pending: InFlightSend = {}
  const send = vi.fn<Send>(
    () =>
      new Promise<void>((resolve, reject) => {
        pending.settle = (failure) => {
          if (failure == null) {
            resolve()
          } else {
            reject(failure)
          }
        }
      }),
  )
  await withComposer(send, async (textarea, form) => {
    type(textarea, 'first')
    await submit(form)
    expect(textarea.value).toBe('')
    type(textarea, 'second')
    await act(async () => {
      pending.settle?.()
      await Promise.resolve()
    })
    expect(textarea.value).toBe('second')
    await submit(form)
    type(textarea, 'third')
    await act(async () => {
      pending.settle?.(new ApiError(409, message, 'agent_backlog_full'))
      await Promise.resolve()
    })
    expect(textarea.value).toBe('second\nthird')
  })
})

it('sends on Enter, but not on the Enter that confirms an IME candidate', async () => {
  const send = vi.fn<Send>().mockResolvedValue(undefined)
  await withComposer(send, async (textarea) => {
    type(textarea, '日本語')
    await pressEnter(textarea, 229)
    expect(send).not.toHaveBeenCalled()
    expect(textarea.value).toBe('日本語')
    await pressEnter(textarea, 13)
    expect(send).toHaveBeenCalledExactlyOnceWith(expect.objectContaining({ text: '日本語' }))
    expect(textarea.value).toBe('')
  })
})
