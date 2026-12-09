import { cn } from '@/lib/utils'

import type { useFloatingWindow } from './useFloatingWindow'

const handle = 'absolute z-20 touch-none'
const corner = 'pointer-coarse:size-6 pointer-coarse:[clip-path:polygon(0_0,100%_0,0_100%)] size-4'
const horizontal = 'inset-x-4 h-1 cursor-ns-resize pointer-coarse:inset-x-6'
const vertical = 'inset-y-4 w-1 cursor-ew-resize pointer-coarse:inset-y-6 pointer-coarse:w-2'

const pointerHandles = [
  ['ne', corner, 'top-0 right-0 cursor-nesw-resize pointer-coarse:rotate-90'],
  ['sw', corner, 'bottom-0 left-0 cursor-nesw-resize pointer-coarse:-rotate-90'],
  ['se', corner, 'right-0 bottom-0 cursor-nwse-resize pointer-coarse:rotate-180'],
  ['n', horizontal, 'top-0'],
  ['s', horizontal, 'bottom-0 pointer-coarse:h-2'],
  ['w', vertical, 'left-0'],
  ['e', vertical, 'right-0'],
] as const

export function ResizeHandles({
  resize,
}: {
  resize: ReturnType<typeof useFloatingWindow>['resize']
}) {
  return (
    <>
      <button
        type="button"
        aria-label="Resize assistant"
        title="Drag an edge or corner or use the arrow keys to resize"
        className={cn(
          handle,
          corner,
          'focus-visible:ring-ring top-0 left-0 cursor-nwse-resize rounded-tl-2xl focus-visible:ring-2 focus-visible:ring-inset',
        )}
        {...resize('nw')}
      />
      {pointerHandles.map(([direction, ...classes]) => (
        <span key={direction} aria-hidden className={cn(handle, classes)} {...resize(direction)} />
      ))}
    </>
  )
}
