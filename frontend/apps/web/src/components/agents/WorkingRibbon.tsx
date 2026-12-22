import { useLayoutEffect, useRef } from 'react'

const width = 36
const height = 16
const periodMs = 3667
const strands = [
  { phase: 2.2, scale: 0.62, className: 'stroke-primary' },
  { phase: 1.1, scale: 0.8, className: 'stroke-link' },
  { phase: 0, scale: 1, className: 'stroke-foreground' },
]

function strandPoints(time: number, { phase, scale }: (typeof strands)[number]) {
  return Array.from({ length: 61 }, (_, index) => {
    const x = index / 60
    const swing = Math.sin(Math.PI * x) ** 1.3 * scale * (height / 2 - 1.5)
    const y = height / 2 + swing * Math.sin(2 * Math.PI * (1.2 * x - time / periodMs) + phase)
    return `${(x * width).toFixed(2)},${y.toFixed(2)}`
  }).join(' ')
}

export function WorkingRibbon() {
  const ref = useRef<SVGSVGElement>(null)
  useLayoutEffect(() => {
    const still = matchMedia('(prefers-reduced-motion: reduce)').matches
    let frame = 0
    const draw = () => {
      const time = still ? 0 : performance.now()
      for (const [index, strand] of strands.entries()) {
        ref.current?.children[index]?.setAttribute('points', strandPoints(time, strand))
      }
      if (!still) frame = requestAnimationFrame(draw)
    }
    draw()
    return () => {
      cancelAnimationFrame(frame)
    }
  }, [])
  return (
    <svg
      ref={ref}
      data-slot="working-ribbon"
      aria-hidden="true"
      viewBox={`0 0 ${String(width)} ${String(height)}`}
      className="mr-0.75 h-4 w-9 shrink-0 mask-x-from-80% fill-none stroke-[1.4]"
      strokeLinecap="round"
      strokeLinejoin="round"
    >
      {strands.map(({ className }) => (
        <polyline key={className} className={className} />
      ))}
    </svg>
  )
}

export function WorkingLine() {
  return (
    <div className="box-content flex h-lh items-center py-0.5 text-xs">
      <span className="sr-only">Working</span>
      <WorkingRibbon />
    </div>
  )
}
