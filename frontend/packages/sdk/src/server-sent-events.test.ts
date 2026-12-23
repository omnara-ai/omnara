import { describe, expect, it } from 'vitest'

import { createServerSentEventParser } from './server-sent-events'

const message = (data: string) => ({ kind: 'message', data })

describe('createServerSentEventParser', () => {
  it('keeps retry delays in order and ignores malformed retry fields', () => {
    const parser = createServerSentEventParser()

    expect(
      parser.push(
        ': heartbeat\n\nretry: 5000\n\nid: 7\nretry: 0.5\nretry: -3\ndata: x\n\nretry:0\n\n',
      ),
    ).toEqual([{ kind: 'retry', delayMs: 5000 }, message('x'), { kind: 'retry', delayMs: 0 }])
  })

  it('joins data lines with LF and strips one leading space per value', () => {
    const parser = createServerSentEventParser()

    expect(parser.push('data: first\ndata:second\ndata:  third\ndata\n\n')).toEqual([
      message('first\nsecond\n third\n'),
    ])
  })

  it('assembles a message from many chunks and returns several from one', () => {
    const parser = createServerSentEventParser()

    expect(parser.push('data: {"a"')).toEqual([])
    expect(parser.push(':1,"b"')).toEqual([])
    expect(parser.push(':2}\n')).toEqual([])
    expect(parser.push('\ndata: 3\n\ndata: 4\n\ndata: 5')).toEqual([
      message('{"a":1,"b":2}'),
      message('3'),
      message('4'),
    ])
    expect(parser.push('\n\n')).toEqual([message('5')])
  })

  it('treats CRLF and bare CR as line endings, including a CRLF split across chunks', () => {
    const parser = createServerSentEventParser()

    expect(parser.push('data: 1\r')).toEqual([])
    expect(parser.push('\n\r\ndata: 2\r\rdata: 3\r\n')).toEqual([message('1'), message('2')])
    expect(parser.push('\r\n')).toEqual([message('3')])
  })

  it('does not dispatch a message without data', () => {
    const parser = createServerSentEventParser()

    expect(parser.push('event: ping\nid: 3\n\n: keepalive\n\n')).toEqual([])
  })

  it('ignores empty chunks without losing a pending line ending', () => {
    const parser = createServerSentEventParser()

    expect(parser.push('data: x\r')).toEqual([])
    expect(parser.push('')).toEqual([])
    expect(parser.push('\n\n')).toEqual([message('x')])
  })
})
