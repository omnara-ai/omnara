import { Field, FieldDescription, FieldLabel } from '@/components/ui/field'
import { Input } from '@/components/ui/input'
import {
  Select,
  SelectContent,
  SelectItem,
  SelectTrigger,
  SelectValue,
} from '@/components/ui/select'

import {
  apiFormatOption,
  apiFormatOptions,
  awsRegionPattern,
  baseUrlPattern,
  bedrockAuthOption,
  bedrockAuthOptions,
  bedrockTarget,
  type CreateModelProviderFormValues,
  mantlePrefix,
} from './CreateModelProviderDialogState'

interface EndpointProps {
  values: CreateModelProviderFormValues
  onChange: (patch: Partial<CreateModelProviderFormValues>) => void
}

function BedrockRegionField({ values, onChange }: EndpointProps) {
  const regionValid = awsRegionPattern.test(values.region.trim())
  const sigv4 = values.bedrockAuth === 'sigv4'

  return (
    <Field>
      <FieldLabel htmlFor="mp-region">AWS region</FieldLabel>
      <Input
        id="mp-region"
        required
        autoCapitalize="none"
        autoCorrect="off"
        spellCheck={false}
        pattern={awsRegionPattern.source}
        value={values.region}
        placeholder="us-west-2"
        aria-invalid={!regionValid}
        onChange={(event) => {
          onChange({ region: event.target.value })
        }}
      />
      <FieldDescription>
        {!regionValid
          ? 'Enter an AWS region such as us-west-2.'
          : sigv4
            ? 'The AWS region used to sign model requests.'
            : 'The region where your Bedrock API key was generated.'}
      </FieldDescription>
    </Field>
  )
}

function ApiFormatField({ values, onChange }: EndpointProps) {
  const bedrock = values.provider === 'bedrock'
  const id = bedrock ? 'mp-bedrock-api' : 'mp-api-format'
  const format = bedrock ? values.bedrockAPI : values.apiFormat
  return (
    <Field>
      <FieldLabel htmlFor={id}>API format</FieldLabel>
      <Select
        value={format}
        onValueChange={(value) => {
          const option = apiFormatOption(value)
          if (!option) return
          onChange(bedrock ? { bedrockAPI: option.value } : { apiFormat: option.value })
        }}
      >
        <SelectTrigger id={id} className="w-full">
          <SelectValue placeholder="Choose an API">{apiFormatOption(format)?.label}</SelectValue>
        </SelectTrigger>
        <SelectContent>
          {apiFormatOptions.map((option) => (
            <SelectItem key={option.value} value={option.value}>
              {option.label}
            </SelectItem>
          ))}
        </SelectContent>
      </Select>
      <FieldDescription>
        {bedrock
          ? 'Check the model card before choosing. The API format can’t be changed later.'
          : 'The wire protocol the endpoint speaks.'}
      </FieldDescription>
    </Field>
  )
}

export function BedrockProviderFields({ values, onChange }: EndpointProps) {
  const runtime = values.bedrockEndpoint === 'runtime'
  const target = bedrockTarget(values)
  return (
    <div className="grid gap-4 @lg:grid-cols-2">
      <Field>
        <FieldLabel htmlFor="mp-bedrock-endpoint">Bedrock endpoint</FieldLabel>
        <Select
          value={values.bedrockEndpoint}
          onValueChange={(value) => {
            if (value === 'runtime' || value === 'mantle') onChange({ bedrockEndpoint: value })
          }}
        >
          <SelectTrigger id="mp-bedrock-endpoint" className="w-full">
            <SelectValue>{runtime ? 'Runtime (recommended)' : 'Mantle'}</SelectValue>
          </SelectTrigger>
          <SelectContent>
            <SelectItem value="runtime">Runtime (recommended)</SelectItem>
            <SelectItem value="mantle">Mantle</SelectItem>
          </SelectContent>
        </Select>
        <FieldDescription>Use Runtime for cross-region inference profiles.</FieldDescription>
      </Field>
      <BedrockRegionField values={values} onChange={onChange} />
      <ApiFormatField values={values} onChange={onChange} />
      <Field>
        <FieldLabel htmlFor="mp-bedrock-auth">Authentication</FieldLabel>
        <Select
          value={values.bedrockAuth}
          onValueChange={(value) => {
            const option = bedrockAuthOptions.find((candidate) => candidate.value === value)
            if (!option) return
            onChange({ bedrockAuth: option.value, secretId: '', fallbackKeyRows: [] })
          }}
        >
          <SelectTrigger id="mp-bedrock-auth" className="w-full">
            <SelectValue>{bedrockAuthOption(values.bedrockAuth).label}</SelectValue>
          </SelectTrigger>
          <SelectContent>
            {bedrockAuthOptions.map((option) => (
              <SelectItem key={option.value} value={option.value}>
                {option.label}
              </SelectItem>
            ))}
          </SelectContent>
        </Select>
      </Field>
      {!runtime && values.bedrockAPI && values.bedrockAPI !== 'anthropic-messages' && (
        <Field className="col-span-full">
          <FieldLabel htmlFor="mp-mantle-prefix">Mantle path prefix</FieldLabel>
          <Select
            value={mantlePrefix(values)}
            onValueChange={(value) => {
              if (value === '/v1' || value === '/openai/v1') onChange({ mantlePrefix: value })
            }}
          >
            <SelectTrigger id="mp-mantle-prefix" className="w-full">
              <SelectValue>{mantlePrefix(values)}</SelectValue>
            </SelectTrigger>
            <SelectContent>
              <SelectItem value="/v1">/v1</SelectItem>
              <SelectItem value="/openai/v1">/openai/v1</SelectItem>
            </SelectContent>
          </Select>
          <FieldDescription>Use the prefix listed on the AWS model card.</FieldDescription>
        </Field>
      )}
      {target && (
        <code className="bg-muted col-span-full min-w-0 rounded-md px-3 py-2 text-xs break-all">
          {target.baseUrl}
          {target.path}
        </code>
      )}
      {runtime && values.bedrockAPI === 'anthropic-messages' && values.bedrockAuth === 'sigv4' && (
        <FieldDescription className="text-warning col-span-full">
          Direct SigV4 signing for this Messages URL is unverified. Use a Bedrock API key for the
          documented setup.
        </FieldDescription>
      )}
    </div>
  )
}

export function CustomProviderFields({ values, onChange }: EndpointProps) {
  const baseUrlValid = baseUrlPattern.test(values.baseUrl.trim())

  return (
    <div className="grid gap-4 @lg:grid-cols-2">
      <ApiFormatField values={values} onChange={onChange} />
      <Field>
        <FieldLabel htmlFor="mp-base-url">Base URL</FieldLabel>
        <Input
          id="mp-base-url"
          required
          type="url"
          autoCapitalize="none"
          autoCorrect="off"
          spellCheck={false}
          value={values.baseUrl}
          placeholder="https://api.example.com/v1"
          aria-invalid={values.baseUrl !== '' && !baseUrlValid}
          onChange={(event) => {
            onChange({ baseUrl: event.target.value })
          }}
        />
        <FieldDescription>
          {baseUrlValid
            ? 'The request path defaults from the API format.'
            : 'Enter a URL such as https://api.example.com/v1.'}
        </FieldDescription>
      </Field>
    </div>
  )
}
