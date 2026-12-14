import { Minus, Plus } from '@/components/icons'
import { Button } from '@/components/ui/button'
import { Field, FieldError, FieldLabel, RequiredFieldLabel } from '@/components/ui/field'
import { Input } from '@/components/ui/input'

import { machinePoolMachineSizeLabel, machinePoolTotalLabel } from './machinePoolCreateSteps'
import { type MachinePoolFormSetValue, type MachinePoolFormValues } from './MachinePoolDialogState'
import { MachinePoolInputField } from './MachinePoolInputField'
import { beadMachineSize, machinePoolProviderDefinitions } from './machinePoolProviders'
import { type MachinePoolFieldErrors, shownFieldError } from './machinePoolValidation'

const maxPreviewMachines = 8

/**
 * Location, per-machine size, and machine count, with a preview of the machines they allow.
 * A cluster manages the location and pool-wide quotas, so cluster pools size machines only.
 */
export function MachinePoolCapacityFields({
  clusterManaged,
  values,
  setValue,
  errors,
}: {
  clusterManaged: boolean
  values: MachinePoolFormValues
  setValue: MachinePoolFormSetValue
  errors: MachinePoolFieldErrors
}) {
  const definition = machinePoolProviderDefinitions[values.provider]
  const { cpu, memoryMb } = definition.resources
  const beadSize = values.provider === 'bead' ? beadMachineSize(values.image) : undefined
  const sizeFields = [cpu !== 'unsupported', memoryMb !== 'unsupported', !clusterManaged].filter(
    Boolean,
  )
  return (
    <>
      {!clusterManaged && definition.location && (
        <MachinePoolInputField
          id="mpool-location"
          label={definition.location.label}
          required={definition.location.required}
          value={values.location}
          placeholder={definition.location.placeholder}
          autoComplete="off"
          onValueChange={(location) => {
            setValue('location', location)
          }}
          error={errors.location}
        />
      )}
      <div
        className={
          sizeFields.length === 3 ? 'grid gap-4 sm:grid-cols-3' : 'grid gap-4 sm:grid-cols-2'
        }
      >
        {cpu !== 'unsupported' && (
          <UnitInputField
            id="mpool-cpu"
            label={cpu === 'provider-resolved' ? 'Max vCPU per machine' : 'vCPU per machine'}
            unit="vCPU"
            min={beadSize?.cpu ?? '1'}
            step="1"
            placeholder={beadSize?.cpu}
            value={values.cpu}
            onValueChange={(value) => {
              setValue('cpu', value)
            }}
            error={errors.cpu}
          />
        )}
        {memoryMb !== 'unsupported' && (
          <UnitInputField
            id="mpool-memory"
            label={
              memoryMb === 'provider-resolved' ? 'Max memory per machine' : 'Memory per machine'
            }
            unit="GB"
            min={beadSize?.memoryGb ?? '0'}
            step="any"
            placeholder={beadSize?.memoryGb}
            value={values.memoryGb}
            onValueChange={(value) => {
              setValue('memoryGb', value)
            }}
            error={errors.memoryGb}
          />
        )}
        {!clusterManaged && (
          <MaxMachinesField
            value={values.maxMachines}
            onValueChange={(value) => {
              setValue('maxMachines', value)
            }}
            error={errors.maxMachines}
          />
        )}
      </div>
      {!clusterManaged && <CapacityPreview values={values} />}
    </>
  )
}

function UnitInputField({
  id,
  label,
  unit,
  value,
  placeholder,
  onValueChange,
  error,
  ...inputProps
}: {
  id: string
  label: string
  unit: string
  value: string
  min: string
  step: string
  placeholder?: string
  onValueChange: (value: string) => void
  error: string | undefined
}) {
  const shownError = shownFieldError(value === '' ? (placeholder ?? '') : value, error)
  return (
    <Field>
      {placeholder === undefined ? (
        <RequiredFieldLabel htmlFor={id}>{label}</RequiredFieldLabel>
      ) : (
        <FieldLabel htmlFor={id}>{label}</FieldLabel>
      )}
      <div className="relative">
        <Input
          {...inputProps}
          id={id}
          type="number"
          required={placeholder === undefined}
          value={value}
          placeholder={placeholder}
          aria-invalid={shownError !== undefined || undefined}
          className="[appearance:textfield] pr-14 [&::-webkit-inner-spin-button]:appearance-none [&::-webkit-outer-spin-button]:appearance-none"
          onChange={(event) => {
            onValueChange(event.target.value)
          }}
        />
        <span
          aria-hidden="true"
          className="text-muted-foreground pointer-events-none absolute inset-y-0 right-3 flex items-center text-sm"
        >
          {unit}
        </span>
      </div>
      {shownError && <FieldError>{shownError}</FieldError>}
    </Field>
  )
}

function MaxMachinesField({
  value,
  onValueChange,
  error,
}: {
  value: string
  onValueChange: (value: string) => void
  error: string | undefined
}) {
  const shownError = shownFieldError(value, error)
  const current = Number(value)
  const count = Number.isInteger(current) && current >= 0 ? current : undefined
  return (
    <Field>
      <RequiredFieldLabel htmlFor="mpool-max">Max machines</RequiredFieldLabel>
      <div className="relative">
        <Input
          id="mpool-max"
          type="number"
          min="0"
          step="1"
          required
          value={value}
          aria-invalid={shownError !== undefined || undefined}
          className="[appearance:textfield] pr-20 [&::-webkit-inner-spin-button]:appearance-none [&::-webkit-outer-spin-button]:appearance-none"
          onChange={(event) => {
            onValueChange(event.target.value)
          }}
        />
        <div className="absolute inset-y-0 right-1 flex items-center">
          <Button
            type="button"
            variant="ghost"
            size="icon"
            className="size-8"
            aria-label="Fewer machines"
            disabled={count === undefined || count === 0}
            onClick={() => {
              if (count !== undefined) onValueChange(String(Math.max(0, count - 1)))
            }}
          >
            <Minus className="size-3.5" />
          </Button>
          <Button
            type="button"
            variant="ghost"
            size="icon"
            className="size-8"
            aria-label="More machines"
            onClick={() => {
              onValueChange(String((count ?? 0) + 1))
            }}
          >
            <Plus className="size-3.5" />
          </Button>
        </div>
      </div>
      {shownError && <FieldError>{shownError}</FieldError>}
    </Field>
  )
}

function CapacityPreview({ values }: { values: MachinePoolFormValues }) {
  const count = Number(values.maxMachines)
  const size = machinePoolMachineSizeLabel(values)
  if (!Number.isInteger(count) || count < 0 || values.maxMachines.trim() === '' || !size) {
    return null
  }
  const shown = Math.min(count, maxPreviewMachines)
  const hidden = count - shown
  const location = values.location.trim()
  const total = machinePoolTotalLabel(values)
  return (
    <div className="bg-muted/40 flex flex-col gap-3 rounded-lg border p-4">
      {count === 0 ? (
        <p className="text-muted-foreground text-sm">
          The pool is paused: no machines start until max machines is above 0.
        </p>
      ) : (
        <>
          <ul
            aria-label="Machine preview"
            className="grid gap-2"
            style={{ gridTemplateColumns: `repeat(${Math.min(shown, 4)}, minmax(0, 1fr))` }}
          >
            {Array.from({ length: shown }, (_, index) => (
              <li
                key={index}
                className="border-primary/40 bg-primary/10 text-primary truncate rounded-md border px-2 py-3 text-center font-mono text-xs"
              >
                {index === shown - 1 && hidden > 0 ? `+${hidden + 1} more` : size}
              </li>
            ))}
          </ul>
          <p className="text-muted-foreground text-sm">
            Up to {count} {count === 1 ? 'machine' : 'machines'}
            {location && ` in ${location}`}
            {total && ` · ${total}`}
          </p>
        </>
      )}
    </div>
  )
}
