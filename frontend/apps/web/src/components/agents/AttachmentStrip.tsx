import { File, X } from '@/components/icons'
import { Button } from '@/components/ui/button'
import { attachmentSize, type SelectedAgentAttachment } from '@/lib/agent-attachments'

export function AttachmentStrip({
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
