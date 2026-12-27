import { useRouter } from '@tanstack/react-router'
import { useEffect, useState } from 'react'

export function parseAuthLink({ search, hash }: Pick<Location, 'search' | 'hash'>) {
  const query = new URLSearchParams(search)
  const fragment = new URLSearchParams(hash.slice(1))
  const tokens = [...fragment.getAll('token'), ...query.getAll('token')]
  if (tokens.length !== 1 || !tokens[0]) return undefined

  const fields = fragment.has('token') ? fragment : query
  return { token: tokens[0], returnTo: fields.get('return_to') }
}

export function reloadIfAuthLinkChanged() {
  if (!window.location.href.includes('#')) return false
  window.location.reload()
  return true
}

export function useAuthLink() {
  const { history } = useRouter()
  const [link] = useState(() => parseAuthLink(window.location))

  useEffect(() => {
    history.replace(history.location.pathname, history.location.state)
    function openReplacementLink() {
      window.location.reload()
    }
    window.addEventListener('hashchange', openReplacementLink)
    return () => {
      window.removeEventListener('hashchange', openReplacementLink)
    }
  }, [history])

  return link
}
