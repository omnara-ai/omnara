import { GripVertical } from 'lucide-react'
import {
  type CSSProperties,
  type KeyboardEvent,
  type PointerEvent,
  type ReactNode,
  useId,
  useRef,
  useState,
} from 'react'

const DEFAULT_FILE_WIDTH = 40
const MIN_FILE_WIDTH = 30
const MAX_FILE_WIDTH = 65
const KEY_STEP = 5

function clampWidth(width: number) {
  return Math.max(MIN_FILE_WIDTH, Math.min(MAX_FILE_WIDTH, Math.round(width)))
}

export function MemoryFileLayout({ files, preview }: { files: ReactNode; preview: ReactNode }) {
  const filesId = useId()
  const [width, setWidth] = useState(DEFAULT_FILE_WIDTH)
  const gridStyle: CSSProperties & { '--file-list-width': string } = {
    '--file-list-width': `${width}%`,
  }
  const drag = useRef<{
    pointerId: number
    startX: number
    startWidth: number
    totalWidth: number
  } | null>(null)

  function beginDrag(event: PointerEvent<HTMLDivElement>) {
    if (event.button !== 0 || !event.isPrimary) return
    const totalWidth = event.currentTarget.parentElement?.getBoundingClientRect().width
    if (!totalWidth) return
    event.preventDefault()
    event.currentTarget.focus()
    event.currentTarget.setPointerCapture(event.pointerId)
    drag.current = {
      pointerId: event.pointerId,
      startX: event.clientX,
      startWidth: width,
      totalWidth,
    }
  }

  function moveDrag(event: PointerEvent<HTMLDivElement>) {
    const current = drag.current
    if (!current || current.pointerId !== event.pointerId) return
    setWidth(
      clampWidth(
        current.startWidth + (100 * (event.clientX - current.startX)) / current.totalWidth,
      ),
    )
  }

  function endDrag(event: PointerEvent<HTMLDivElement>) {
    if (drag.current?.pointerId === event.pointerId) drag.current = null
  }

  function resizeWithKeyboard(event: KeyboardEvent<HTMLDivElement>) {
    switch (event.key) {
      case 'ArrowLeft':
        setWidth((current) => clampWidth(current - KEY_STEP))
        break
      case 'ArrowRight':
        setWidth((current) => clampWidth(current + KEY_STEP))
        break
      case 'Home':
        setWidth(MIN_FILE_WIDTH)
        break
      case 'End':
        setWidth(MAX_FILE_WIDTH)
        break
      default:
        return
    }
    event.preventDefault()
  }

  return (
    <div className="bg-card @container min-w-0 overflow-hidden rounded-lg border">
      <div
        className="grid min-h-[32rem] min-w-0 grid-cols-[minmax(0,1fr)] grid-rows-[auto_1fr] @3xl:grid-cols-[var(--file-list-width)_0.75rem_minmax(0,1fr)] @3xl:grid-rows-[1fr]"
        style={gridStyle}
      >
        <div
          id={filesId}
          className="bg-muted/20 max-h-[35vh] min-w-0 overflow-y-auto border-b @3xl:max-h-[75vh] @3xl:border-b-0"
        >
          {files}
        </div>
        <div
          role="separator"
          // oxlint-disable-next-line jsx-a11y/no-noninteractive-tabindex -- a focusable separator is the ARIA window splitter pattern.
          tabIndex={0}
          aria-label="Resize file list"
          aria-orientation="vertical"
          aria-controls={filesId}
          aria-valuemin={MIN_FILE_WIDTH}
          aria-valuemax={MAX_FILE_WIDTH}
          aria-valuenow={width}
          title="Drag or use arrow keys to resize the file list. Double-click to reset."
          className="after:bg-border hover:after:bg-ring focus-visible:after:bg-ring active:after:bg-ring focus-visible:ring-ring relative hidden cursor-col-resize touch-none items-center justify-center outline-none select-none after:absolute after:inset-y-0 after:left-1/2 after:w-px after:transition-colors focus-visible:ring-2 focus-visible:ring-inset @3xl:flex"
          onPointerDown={beginDrag}
          onPointerMove={moveDrag}
          onPointerUp={endDrag}
          onPointerCancel={endDrag}
          onLostPointerCapture={endDrag}
          onKeyDown={resizeWithKeyboard}
          onDoubleClick={() => {
            setWidth(DEFAULT_FILE_WIDTH)
          }}
        >
          <GripVertical
            aria-hidden
            className="bg-card text-muted-foreground relative z-1 size-3 shrink-0"
          />
        </div>
        <div className="min-w-0">{preview}</div>
      </div>
    </div>
  )
}
