import type { ModelOutputDelta, ModelStopReason } from '@omnara/sdk'

/**
 * Reports whether the seq-ordered frames carry the model call's stream in
 * full. Delta delivery is lossy at several layers — a failed publish skips a
 * frame seq, while a full producer buffer skips source seqs without skipping
 * frame seqs — so both the frame chain and the source ranges must be
 * contiguous from 1 for the preview to be trusted.
 */
export function isCompleteFrameRun(deltas: ModelOutputDelta[]): boolean {
  let seq = 0
  let sourceSeq = 0
  for (const delta of deltas) {
    if (delta.seq !== seq + 1 || delta.source_seq_start !== sourceSeq + 1) return false
    if (delta.coalesced_count !== delta.source_seq_end - delta.source_seq_start + 1) return false
    seq = delta.seq
    sourceSeq = Math.max(delta.source_seq_start, delta.source_seq_end)
  }
  return deltas.length > 0
}

const finalStopReasons: ReadonlySet<ModelStopReason> = new Set([
  'end_turn',
  'refusal',
  'content_filter',
])

export function liveReplyState(deltas: ModelOutputDelta[]): 'streaming' | 'finished' {
  const last = deltas.at(-1)?.event
  return last?.kind === 'message_stop' && finalStopReasons.has(last.stop.reason)
    ? 'finished'
    : 'streaming'
}
