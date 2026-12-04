const cliLoginTokenPrefix = 'Omnara CLI'
const cliLoginTokenHostSeparator = ' on '

export function cliLoginTokenName(hostName?: string): string {
  if (hostName === undefined) return cliLoginTokenPrefix
  return `${cliLoginTokenPrefix}${cliLoginTokenHostSeparator}${hostName}`
}
