import { describe, expect, it } from 'vitest'

import { parseAuthLink } from '@/lib/auth-link'

describe('parseAuthLink', () => {
  it.each(['#', '?'])('decodes a %s link exactly once', (separator) => {
    const returnTo = '/oauth/authorize?client_id=demo&state=a%2Bb&scope=openid+email'
    const token = 'example+value/='
    const fields = new URLSearchParams({ return_to: returnTo, token })
    const url = new URL(`https://app.example.com/verify-email${separator}${fields}`)
    expect(parseAuthLink(url)).toEqual({ token, returnTo })
  })

  it.each(['', '#token=', '?token=', '#token=a&token=b', '?token=a&token=b', '?token=a#token=b'])(
    'rejects missing or ambiguous tokens in "%s"',
    (suffix) => {
      expect(
        parseAuthLink(new URL(`https://app.example.com/reset-password${suffix}`)),
      ).toBeUndefined()
    },
  )

  it('only takes a return destination from the same source as the token', () => {
    expect(parseAuthLink({ search: '?return_to=/device', hash: '#token=a' })).toEqual({
      token: 'a',
      returnTo: null,
    })
  })
})
