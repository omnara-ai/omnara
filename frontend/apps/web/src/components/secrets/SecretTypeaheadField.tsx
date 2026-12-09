import {
  useProjectAvailableSecret,
  useProjectAvailableSecrets,
  useSecret,
  useSecrets,
} from '@omnara/react'
import type { Secret, SecretKind } from '@omnara/sdk'
import { type ReactNode, useId } from 'react'

import { PlusIcon } from '@/components/icons'
import { Button } from '@/components/ui/button'
import { Field, FieldDescription, FieldLabel } from '@/components/ui/field'
import { createResourceCombobox } from '@/components/ui/resource-combobox'
import { useInfiniteQueryItems } from '@/hooks/use-infinite-query-items'
import { useTypeaheadSearch } from '@/hooks/use-resource-list'

const SecretCombobox = createResourceCombobox<Secret>({
  itemKey: (secret) => secret.id,
  itemLabel: (secret) => secret.name,
  placeholder: 'Search secrets…',
  emptyMessage: 'No matching secrets found.',
})

/** Secrets machines and providers can reference at runtime. */
function referencableSecret(secret: Secret, kind: SecretKind) {
  return secret.management_kind === 'tenant' && secret.kind === kind
}

function listedSecrets(
  orgSecrets: Secret[],
  projectSecrets: Secret[],
  projectId: string | undefined,
  kind: SecretKind,
) {
  return (projectId === undefined ? orgSecrets : projectSecrets).filter((secret) =>
    referencableSecret(secret, kind),
  )
}

function includeKnownSecret(secrets: Secret[], knownSecret: Secret | undefined, kind: SecretKind) {
  if (!knownSecret || !referencableSecret(knownSecret, kind)) return secrets
  if (secrets.some((secret) => secret.id === knownSecret.id)) return secrets
  return [knownSecret, ...secrets]
}

function selectedSecret(
  secrets: Secret[],
  resolvedSecret: Secret | undefined,
  value: string,
  kind: SecretKind,
) {
  const listed = secrets.find((secret) => secret.id === value)
  if (listed) return listed
  if (resolvedSecret?.id === value && referencableSecret(resolvedSecret, kind)) {
    return resolvedSecret
  }
  return null
}

interface SecretSelectProps {
  inputId?: string
  orgId: string
  /** When set, offers project-available secrets instead of org-owned ones. */
  projectId?: string
  enabled: boolean
  value: string
  onChange: (value: string) => void
  placeholder?: string
  onCreateSecret?: () => void
  knownSecret?: Secret
  emptyDescription?: string
  createWhenEmpty?: boolean
  kind?: SecretKind
}

function useSecretOptions({
  orgId,
  projectId,
  enabled,
  kind = 'generic',
  value,
  knownSecret,
}: SecretSelectProps) {
  const search = useTypeaheadSearch()
  const options = { filters: { ...search.filters, kind }, sort: 'name' as const, pageSize: 25 }
  const orgEnabled = enabled && projectId === undefined
  const projectEnabled = enabled && projectId !== undefined
  const orgQuery = useSecrets(orgId, { kind: 'org' }, { ...options, enabled: orgEnabled })
  const projectQuery = useProjectAvailableSecrets(orgId, projectId ?? '', {
    ...options,
    enabled: projectEnabled,
  })
  const query = projectId === undefined ? orgQuery : projectQuery
  const orgSecrets = useInfiniteQueryItems(orgQuery)
  const projectSecrets = useInfiniteQueryItems(projectQuery).map((access) => access.secret)
  const secrets = includeKnownSecret(
    listedSecrets(orgSecrets, projectSecrets, projectId, kind),
    knownSecret,
    kind,
  )
  const selectedOrgSecret = useSecret(orgId, value, {
    enabled: orgEnabled,
  })
  const selectedProjectSecret = useProjectAvailableSecret(orgId, projectId ?? '', value, {
    enabled: projectEnabled,
  })
  const resolvedSecret =
    projectId === undefined ? selectedOrgSecret.data : selectedProjectSecret.data?.secret
  const selected = selectedSecret(secrets, resolvedSecret, value, kind)
  return { search, query, secrets, selected }
}

export function SecretSelect(props: SecretSelectProps) {
  const {
    inputId,
    value,
    onChange,
    placeholder = 'Search secrets…',
    onCreateSecret,
    emptyDescription,
    createWhenEmpty,
  } = props
  const { search, query, secrets, selected } = useSecretOptions(props)
  const empty = query.isSuccess && secrets.length === 0

  if (
    createWhenEmpty &&
    empty &&
    !query.hasNextPage &&
    !search.search &&
    !search.name &&
    !value &&
    onCreateSecret
  )
    return (
      <Button
        id={inputId}
        aria-label="New secret"
        type="button"
        variant="outline"
        onClick={onCreateSecret}
      >
        <PlusIcon className="size-4" />
        New secret
      </Button>
    )
  return (
    <>
      <SecretCombobox
        id={inputId}
        items={secrets}
        value={selected}
        onValueChange={(secret) => {
          onChange(secret?.id ?? '')
        }}
        search={search}
        query={query}
        placeholder={placeholder}
        action={
          onCreateSecret && (
            <button
              type="button"
              className="hover:bg-accent hover:text-accent-foreground flex w-full cursor-default items-center gap-2 rounded-sm py-2 pr-8 pl-2 text-sm outline-none"
              onClick={onCreateSecret}
            >
              <PlusIcon className="size-4" />
              New secret
            </button>
          )
        }
      />
      {empty && emptyDescription && <FieldDescription>{emptyDescription}</FieldDescription>}
    </>
  )
}

export function SecretTypeaheadField({
  orgId,
  projectId,
  enabled,
  value,
  onChange,
  label,
  placeholder = 'Search secrets…',
  emptyDescription,
  onCreateSecret,
  knownSecret,
  kind = 'generic',
  status,
}: {
  orgId: string
  projectId?: string
  enabled: boolean
  value: string
  onChange: (value: string) => void
  label: string
  placeholder?: string
  emptyDescription?: string
  onCreateSecret?: () => void
  knownSecret?: Secret
  kind?: SecretKind
  status?: ReactNode
}) {
  const inputId = useId()
  return (
    <Field>
      <FieldLabel htmlFor={inputId}>{label}</FieldLabel>
      <SecretSelect
        inputId={inputId}
        orgId={orgId}
        projectId={projectId}
        enabled={enabled}
        value={value}
        onChange={onChange}
        placeholder={placeholder}
        onCreateSecret={onCreateSecret}
        knownSecret={knownSecret}
        emptyDescription={emptyDescription}
        createWhenEmpty={emptyDescription == null}
        kind={kind}
      />
      {status}
    </Field>
  )
}
