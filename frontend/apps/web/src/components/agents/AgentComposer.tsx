import type { UseAgentChatResult } from '@omnara/react'
import type { AgentConfigModel } from '@omnara/sdk'
import { useMessageScroller } from '@shadcn/react/message-scroller'
import {
  type ChangeEvent,
  type KeyboardEvent,
  type Ref,
  type SetStateAction,
  type SyntheticEvent,
  useImperativeHandle,
  useRef,
  useState,
} from 'react'

import { ArrowUp, File, FilePlus, SendHorizontal, Square, Upload, X } from '@/components/icons'
import { Button } from '@/components/ui/button'
import { Textarea } from '@/components/ui/textarea'
import {
  attachmentSize,
  maxAttachmentCount,
  maxTotalAttachmentBytes,
  selectAgentAttachment,
  type SelectedAgentAttachment,
} from '@/lib/agent-attachments'
import { isImeComposing } from '@/lib/ime-composition'
import { cn } from '@/lib/utils'

import { useFileDrop } from './useFileDrop'

export type Ask = (text: string, clearSource?: () => void) => boolean

const composerLayouts = {
  page: {
    rows: undefined,
    form: 'p-2 pt-3',
    notices: '',
    body: '',
    actions: 'flex items-center justify-between gap-2 pt-1',
    textarea: 'max-h-40 min-h-12 w-full resize-none px-2 py-1.5',
    stop: 'size-10 rounded-full px-0 sm:h-8 sm:w-auto sm:rounded-md sm:px-2.5 [&_[data-slot=button-label]]:hidden sm:[&_[data-slot=button-label]]:inline',
    send: <SendHorizontal className="size-4.5" />,
  },
  panel: {
    rows: 1,
    form: 'p-1',
    notices: 'px-1 pt-2 empty:hidden',
    body: 'flex items-end gap-1',
    actions: 'contents',
    textarea: 'max-h-32 min-h-10 min-w-0 flex-1 resize-none px-2.5 py-2 leading-6',
    stop: 'size-10 rounded-full px-0 [&_[data-slot=button-label]]:hidden',
    send: <ArrowUp className="size-4.5 stroke-2" />,
  },
}

function attachmentSelectionError(
  current: readonly SelectedAgentAttachment[],
  files: readonly File[],
): string | undefined {
  if (current.length + files.length > maxAttachmentCount) {
    return `You can attach up to ${String(maxAttachmentCount)} files.`
  }
  const totalBytes = [...current.map(({ file }) => file), ...files].reduce(
    (sum, file) => sum + file.size,
    0,
  )
  return totalBytes > maxTotalAttachmentBytes
    ? 'Attachments exceed the 24 MB combined limit.'
    : undefined
}

function hasMessage(text: string, attachments: readonly SelectedAgentAttachment[]) {
  return text.trim() !== '' || attachments.length > 0
}

function composerPlaceholder(
  canOperate: boolean,
  historyStatus: UseAgentChatResult['historyStatus'],
): string {
  if (!canOperate) return 'You don’t have permission to message this agent'
  return historyStatus === 'pending' ? 'Loading conversation…' : 'Message the agent…'
}

function ComposerNotice({
  error,
  role,
}: {
  error: Error | string | null | undefined
  role?: 'alert'
}) {
  const message = error instanceof Error ? error.message : error
  if (!message) return null
  return (
    <p role={role} className="text-destructive px-2 pb-2 text-xs break-words">
      {message}
    </p>
  )
}

function AttachmentStrip({
  attachments,
  disabled,
  onRemove,
}: {
  attachments: SelectedAgentAttachment[]
  disabled: boolean
  onRemove: (id: string) => void
}) {
  if (attachments.length === 0) return null
  return (
    <div className="flex gap-2 overflow-x-auto px-1 pb-2">
      {attachments.map((attachment) => (
        <SelectedAttachment
          key={attachment.id}
          attachment={attachment}
          disabled={disabled}
          onRemove={() => {
            onRemove(attachment.id)
          }}
        />
      ))}
    </div>
  )
}

function SelectedAttachment({
  attachment,
  disabled,
  onRemove,
}: {
  attachment: SelectedAgentAttachment
  disabled: boolean
  onRemove: () => void
}) {
  const previewURL =
    attachment.kind === 'image'
      ? `data:${attachment.mediaType};base64,${attachment.data}`
      : undefined

  return (
    <div className="bg-muted/40 flex w-56 max-w-full shrink-0 items-center gap-2 rounded-lg border p-1 pr-1.5">
      {previewURL == null ? (
        <span className="bg-background flex size-9 shrink-0 items-center justify-center rounded-md border">
          <File className="text-muted-foreground size-4.5" />
        </span>
      ) : (
        <img src={previewURL} alt="" className="size-9 shrink-0 rounded-md border object-cover" />
      )}
      <span className="min-w-0 flex-1">
        <span className="block truncate text-xs font-medium">{attachment.file.name}</span>
        <span className="text-muted-foreground block text-xs">
          {attachmentSize(attachment.file.size)}
        </span>
      </span>
      <Button
        type="button"
        variant="ghost"
        size="icon"
        className="shrink-0 rounded-full sm:size-6"
        aria-label={`Remove ${attachment.file.name}`}
        disabled={disabled}
        onClick={onRemove}
      >
        <X className="size-3.5" />
      </Button>
    </div>
  )
}

export interface ComposerDraft {
  operation?: 'attach' | 'send'
  text: string
  attachments: SelectedAgentAttachment[]
}

export function AgentComposer({
  chat,
  draftState,
  model,
  onCancel,
  cancelPending,
  cancelError,
  canOperate,
  disabled = false,
  hidden,
  variant = 'page',
  askRef,
  textareaRef,
  onSent,
}: {
  chat: UseAgentChatResult
  draftState?: readonly [ComposerDraft, (update: SetStateAction<ComposerDraft>) => void]
  model?: AgentConfigModel
  onCancel: () => Promise<void>
  cancelPending: boolean
  cancelError?: Error | null
  canOperate: boolean
  disabled?: boolean
  hidden: boolean
  variant?: keyof typeof composerLayouts
  askRef?: Ref<Ask>
  textareaRef?: Ref<HTMLTextAreaElement>
  onSent?: () => void
}) {
  const { scrollToEnd } = useMessageScroller()
  const localDraft = useState<ComposerDraft>({ text: '', attachments: [] })
  const [{ text, attachments, operation }, setDraft] = draftState ?? localDraft
  const [attachmentError, setAttachmentError] = useState<string>()
  const busyRef = useRef(false)
  const inputRef = useRef<HTMLInputElement>(null)
  const formRef = useRef<HTMLFormElement>(null)
  const working = chat.isWorking
  const canControl = !disabled && canOperate
  const ready = canControl && chat.historyStatus === 'success'
  const busy = operation != null
  const submitting = operation === 'send'
  const canCompose = ready && !busy
  const acceptsFiles = canCompose && !hidden && model != null
  const canSend = canCompose && hasMessage(text, attachments)
  const panel = variant === 'panel'
  const layout = composerLayouts[variant]
  const dragging = useFileDrop(
    acceptsFiles,
    (files) => {
      void addFiles(files)
    },
    panel ? formRef : undefined,
  )

  function setBusy(next: typeof operation) {
    busyRef.current = next != null
    setDraft((current) => ({ ...current, operation: next }))
  }

  function send(question?: string, clearSource?: () => void) {
    const draft = question ?? text
    const selected = question == null ? attachments : []
    if (!canCompose || busyRef.current || !hasMessage(draft, selected)) return false
    void submit(draft, selected, question == null, clearSource)
    return true
  }

  async function submit(
    draft: string,
    selected: SelectedAgentAttachment[],
    fromComposer: boolean,
    clearSource?: () => void,
  ) {
    setBusy('send')
    if (fromComposer) {
      setAttachmentError(undefined)
      setDraft((current) => ({ ...current, text: '', attachments: [] }))
    }
    try {
      scrollToEnd()
      await chat.sendMessage({
        text: draft.trim(),
        attachments: selected.map((attachment) => ({
          data: attachment.data,
          mediaType: attachment.mediaType,
          filename: attachment.file.name,
          sizeBytes: attachment.file.size,
        })),
      })
      clearSource?.()
    } catch {
      if (fromComposer) {
        setDraft((current) => ({
          text: current.text === '' ? draft : `${draft}\n${current.text}`,
          attachments: selected,
        }))
      } else if (clearSource == null && attachments.length === 0) {
        setDraft((current) => ({ ...current, text: current.text || draft }))
      }
      return
    } finally {
      setBusy(undefined)
    }
    onSent?.()
  }

  useImperativeHandle(askRef, () => send)

  async function addFiles(files: FileList | readonly File[] | null) {
    if (!acceptsFiles || files == null || files.length === 0 || busyRef.current) return
    const selectedFiles = Array.from(files)
    const selectionError = attachmentSelectionError(attachments, selectedFiles)
    if (selectionError !== undefined) {
      setAttachmentError(selectionError)
      return
    }

    setBusy('attach')
    setAttachmentError(undefined)
    try {
      const selected = await Promise.all(
        selectedFiles.map((file) => selectAgentAttachment(file, model)),
      )
      setDraft((current) => ({ ...current, attachments: [...current.attachments, ...selected] }))
    } catch (error) {
      setAttachmentError(error instanceof Error ? error.message : 'Could not attach the file.')
    }
    setBusy(undefined)
  }

  function removeAttachment(id: string) {
    if (busy || busyRef.current) return
    setDraft((current) => ({
      ...current,
      attachments: current.attachments.filter((attachment) => attachment.id !== id),
    }))
  }

  function onFileChange(event: ChangeEvent<HTMLInputElement>) {
    void addFiles(event.target.files)
    event.target.value = ''
  }

  function onSubmit(event: SyntheticEvent<HTMLFormElement>) {
    event.preventDefault()
    send()
  }

  function onKeyDown(event: KeyboardEvent<HTMLTextAreaElement>) {
    if (event.key === 'Enter' && !event.shiftKey && !isImeComposing(event.nativeEvent)) {
      event.preventDefault()
      send()
    }
  }

  return (
    <form
      ref={formRef}
      onSubmit={onSubmit}
      className={cn('bg-background relative rounded-3xl border shadow-sm', layout.form)}
    >
      {dragging && (
        <div className="bg-background/95 border-primary pointer-events-none absolute inset-0 z-10 flex items-center justify-center gap-2 rounded-3xl border-2 text-sm font-medium shadow-sm">
          <Upload className="size-5" /> Drop files to attach
        </div>
      )}
      <div className={layout.notices}>
        <AttachmentStrip attachments={attachments} disabled={busy} onRemove={removeAttachment} />
        <ComposerNotice error={chat.error} role="alert" />
        <ComposerNotice error={cancelError} />
        <ComposerNotice error={attachmentError} role="alert" />
      </div>
      <div className={layout.body}>
        <Textarea
          ref={textareaRef}
          variant="embedded"
          rows={layout.rows}
          value={text}
          placeholder={composerPlaceholder(canOperate, chat.historyStatus)}
          className={layout.textarea}
          disabled={!ready}
          readOnly={submitting}
          onChange={(event) => {
            const text = event.target.value
            setDraft((current) => ({ ...current, text }))
          }}
          onKeyDown={onKeyDown}
          onPaste={(event) => {
            const files = event.clipboardData.files
            if (files.length === 0 || !acceptsFiles) return
            event.preventDefault()
            void addFiles(files)
          }}
        />
        <div className={layout.actions}>
          {!panel && (
            <>
              <input
                ref={inputRef}
                type="file"
                multiple
                hidden
                disabled={!acceptsFiles}
                onChange={onFileChange}
              />
              <Button
                type="button"
                variant="ghost"
                size="icon"
                className="rounded-full"
                aria-label="Add files"
                title="Add files"
                disabled={!acceptsFiles}
                loading={operation === 'attach'}
                icon={<FilePlus className="size-4.5" />}
                onClick={() => inputRef.current?.click()}
              />
            </>
          )}
          <div className="flex min-w-0 items-center gap-1">
            {working && (
              <Button
                type="button"
                variant="outline"
                size="sm"
                className={layout.stop}
                aria-label="Stop agent"
                disabled={!canControl || cancelPending}
                loading={cancelPending}
                icon={<Square className="size-3 fill-current" />}
                onClick={() => void onCancel().catch(() => undefined)}
              >
                Stop
              </Button>
            )}
            <Button
              type="submit"
              size="icon"
              className="rounded-full"
              aria-label="Send message"
              title="Send message"
              disabled={!canSend}
              loading={panel ? busy : submitting}
              icon={layout.send}
            />
          </div>
        </div>
      </div>
    </form>
  )
}
