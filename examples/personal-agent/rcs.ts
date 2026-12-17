import type { AgentInteraction } from '@omnara/sdk'

export const ACTION_TYPES = [
  'quick_reply',
  'url',
  'phone_number',
  'view_location',
  'request_location',
  'calendar_event',
] as const
export type RcsActionType = (typeof ACTION_TYPES)[number]
const CAROUSEL_ACTION_TYPES: readonly RcsActionType[] = ['quick_reply', 'url', 'phone_number']

export interface RcsAction {
  type: RcsActionType
  title: string
  id?: string
  chip_list?: boolean
  url?: string
  phone?: string
  latitude?: number
  longitude?: number
  label?: string
  event_title?: string
  event_description?: string
  start_time?: string
  end_time?: string
  fallback_url?: string
}

export interface RcsCard {
  title?: string
  body?: string
  media_url?: string
  orientation?: 'VERTICAL' | 'HORIZONTAL'
  thumbnail_alignment?: 'LEFT' | 'RIGHT'
  actions?: RcsAction[]
}

export interface RcsCarouselCard {
  title?: string
  body: string
  media_url: string
  actions: RcsAction[]
}

export interface SendUserMessageInput {
  kind: 'text' | 'media' | 'card' | 'carousel'
  text?: string
  media_url?: string
  actions?: RcsAction[]
  card?: RcsCard
  carousel?: { cards: RcsCarouselCard[] }
}

export type Validation<T> = { ok: true; value: T } | { ok: false; errors: string[] }

// Action fields that only apply to particular action types.
const ACTION_FIELDS: Record<RcsActionType, readonly string[]> = {
  quick_reply: [],
  url: ['url'],
  phone_number: ['phone'],
  view_location: ['latitude', 'longitude', 'label'],
  request_location: [],
  calendar_event: ['event_title', 'event_description', 'start_time', 'end_time', 'fallback_url'],
}
const COMMON_ACTION_FIELDS = ['type', 'title', 'id', 'chip_list']
const NON_RICH_CARD_EXTENSIONS = new Set([
  'pdf',
  'mp3',
  'm4a',
  'wav',
  'aac',
  'ogg',
  'flac',
  'txt',
  'md',
  'csv',
  'tsv',
  'doc',
  'docx',
  'xls',
  'xlsx',
  'ppt',
  'pptx',
  'rtf',
  'zip',
])

/**
 * RCS rich cards (and Twilio's automatic MediaUrl+Body rich-card packaging) only support image or
 * video media. PDFs, audio, and documents must be sent as standalone media without a caption/card.
 */
export function isRichCardMedia(ref: string, contentType?: string): boolean {
  const normalizedType = contentType?.split(';')[0]?.trim().toLowerCase()
  if (normalizedType && normalizedType !== 'application/octet-stream') {
    return normalizedType.startsWith('image/') || normalizedType.startsWith('video/')
  }
  try {
    const pathname = new URL(ref).pathname
    const ext = /\.([a-z0-9]{1,8})$/i.exec(pathname)?.[1]?.toLowerCase()
    if (ext && NON_RICH_CARD_EXTENSIONS.has(ext)) return false
  } catch {}
  return true
}
const E164 = /^\+[1-9]\d{6,14}$/
const RFC3339 = /^\d{4}-\d{2}-\d{2}T\d{2}:\d{2}:\d{2}(?:\.\d+)?(?:Z|[+-]\d{2}:\d{2})$/i
const ARTIFACT_PATH = /^\/artifacts\/(art_[a-z0-9]+)$/i
const RESERVED_BUTTON_ID_PREFIX = 'omnara:'

const isReservedButtonPayload = (value: string) =>
  value.trim().toLowerCase().startsWith(RESERVED_BUTTON_ID_PREFIX)

export function parseArtifactPath(value: string): string | undefined {
  return ARTIFACT_PATH.exec(value.trim())?.[1]
}

const length = (value: string) => Array.from(value).length
const isRecord = (value: unknown): value is Record<string, unknown> =>
  typeof value === 'object' && value !== null && !Array.isArray(value)

function isURL(value: string, protocols: readonly string[]) {
  try {
    const url = new URL(value)
    return protocols.includes(url.protocol) && url.hostname !== ''
  } catch {
    return false
  }
}

class Checker {
  readonly errors: string[] = []

  fail(path: string, message: string): undefined {
    this.errors.push(`${path}: ${message}`)
    return undefined
  }

  allowOnly(path: string, value: Record<string, unknown>, allowed: readonly string[]) {
    for (const key of Object.keys(value)) {
      if (!allowed.includes(key)) this.fail(`${path}.${key}`, 'is not allowed here')
    }
  }

  string(path: string, value: unknown, options: { required?: boolean; max?: number } = {}) {
    if (value === undefined) {
      if (options.required) this.fail(path, 'is required')
      return undefined
    }
    if (typeof value !== 'string') return this.fail(path, 'must be a string')
    if (options.required && value.trim() === '') return this.fail(path, 'must not be empty')
    if (options.max !== undefined && length(value) > options.max)
      return this.fail(path, `must be at most ${options.max} characters (got ${length(value)})`)
    return value
  }

  url(path: string, value: unknown, options: { required?: boolean; httpsOnly?: boolean } = {}) {
    const url = this.string(path, value, { required: options.required, max: 1600 })
    if (url === undefined) return undefined
    const protocols = options.httpsOnly ? ['https:'] : ['https:', 'http:']
    if (!isURL(url, protocols))
      return this.fail(path, `must be a public ${options.httpsOnly ? 'https' : 'http(s)'} URL`)
    return url
  }

  mediaRef(
    path: string,
    value: unknown,
    options: { required?: boolean; richCardOnly?: boolean } = {},
  ) {
    const ref = this.string(path, value, { required: options.required, max: 1600 })
    if (ref === undefined) return undefined
    if (parseArtifactPath(ref)) return ref
    if (isURL(ref, ['https:'])) {
      if (options.richCardOnly && !isRichCardMedia(ref)) {
        return this.fail(
          path,
          'must be an image or video URL for RCS cards/carousels (use kind "media" for PDFs or audio)',
        )
      }
      return ref
    }
    return this.fail(
      path,
      'must be a public https URL or an Omnara artifact path like /artifacts/art_...',
    )
  }

  number(path: string, value: unknown, min: number, max: number) {
    if (value === undefined) return this.fail(path, 'is required')
    if (typeof value !== 'number' || !Number.isFinite(value) || value < min || value > max)
      return this.fail(path, `must be a number from ${min} to ${max}`)
    return value
  }

  enumValue<T extends string>(path: string, value: unknown, values: readonly T[]) {
    if (value === undefined) return undefined
    if (typeof value !== 'string' || !values.includes(value as T))
      return this.fail(path, `must be one of ${values.join(', ')}`)
    return value as T
  }

  array(path: string, value: unknown, min: number, max: number) {
    if (value === undefined) {
      if (min > 0) this.fail(path, 'is required')
      return undefined
    }
    if (!Array.isArray(value)) return this.fail(path, 'must be an array')
    if (value.length < min || value.length > max)
      return this.fail(
        path,
        `must have ${min === max ? min : `${min} to ${max}`} items (got ${value.length})`,
      )
    return value as unknown[]
  }

  object(path: string, value: unknown, required = false) {
    if (value === undefined) {
      if (required) this.fail(path, 'is required')
      return undefined
    }
    if (!isRecord(value)) return this.fail(path, 'must be an object')
    return value
  }

  action(
    path: string,
    value: unknown,
    allowedTypes: readonly RcsActionType[],
  ): RcsAction | undefined {
    const raw = this.object(path, value, true)
    if (!raw) return undefined
    const type = this.enumValue(`${path}.type`, raw.type, allowedTypes)
    if (raw.type === undefined) this.fail(`${path}.type`, 'is required')
    if (!type) return undefined
    this.allowOnly(path, raw, [...COMMON_ACTION_FIELDS, ...ACTION_FIELDS[type]])
    const titleLimit = type === 'quick_reply' ? 20 : 25
    const action: RcsAction = {
      type,
      title: this.string(`${path}.title`, raw.title, { required: true, max: titleLimit }) ?? '',
    }
    const id = this.string(`${path}.id`, raw.id, { max: 1000 })
    if (id !== undefined) {
      if (isReservedButtonPayload(id)) {
        this.fail(`${path}.id`, 'cannot start with reserved prefix "omnara:"')
      } else {
        action.id = id
      }
    } else if (isReservedButtonPayload(action.title)) {
      this.fail(`${path}.title`, 'cannot start with reserved prefix "omnara:" when id is omitted')
    }
    if (raw.chip_list !== undefined) {
      if (typeof raw.chip_list === 'boolean') action.chip_list = raw.chip_list
      else this.fail(`${path}.chip_list`, 'must be a boolean')
    }
    switch (type) {
      case 'url':
        action.url = this.url(`${path}.url`, raw.url, { required: true })
        break
      case 'phone_number': {
        const phone = this.string(`${path}.phone`, raw.phone, { required: true })
        if (phone !== undefined && !E164.test(phone))
          this.fail(`${path}.phone`, 'must be an E.164 phone number such as +14155550123')
        action.phone = phone
        break
      }
      case 'view_location': {
        action.latitude = this.number(`${path}.latitude`, raw.latitude, -90, 90)
        action.longitude = this.number(`${path}.longitude`, raw.longitude, -180, 180)
        const label = this.string(`${path}.label`, raw.label, { max: 100 })
        if (label !== undefined) {
          if (id === undefined && isReservedButtonPayload(label)) {
            this.fail(
              `${path}.label`,
              'cannot start with reserved prefix "omnara:" when id is omitted',
            )
          } else {
            action.label = label
          }
        }
        break
      }
      case 'calendar_event': {
        action.event_title = this.string(`${path}.event_title`, raw.event_title, {
          required: true,
          max: 100,
        })
        const description = this.string(`${path}.event_description`, raw.event_description, {
          max: 500,
        })
        if (description !== undefined) action.event_description = description
        const start = this.timestamp(`${path}.start_time`, raw.start_time)
        const end = this.timestamp(`${path}.end_time`, raw.end_time)
        if (start && end && Date.parse(end) <= Date.parse(start))
          this.fail(`${path}.end_time`, 'must be after start_time')
        action.start_time = start
        action.end_time = end
        const fallback = this.url(`${path}.fallback_url`, raw.fallback_url)
        if (fallback !== undefined) action.fallback_url = fallback
        break
      }
      case 'quick_reply':
      case 'request_location':
        break
    }
    return action
  }

  timestamp(path: string, value: unknown) {
    const timestamp = this.string(path, value, { required: true })
    if (timestamp === undefined) return undefined
    if (!RFC3339.test(timestamp) || Number.isNaN(Date.parse(timestamp)))
      return this.fail(path, 'must be an RFC 3339 timestamp such as 2026-12-08T09:00:00-08:00')
    return timestamp
  }

  actions(path: string, value: unknown, embedded: boolean): RcsAction[] | undefined {
    const items = this.array(path, value, 0, 11)
    if (!items) return undefined
    const actions = items.flatMap(
      (item, index) => this.action(`${path}[${index}]`, item, ACTION_TYPES) ?? [],
    )
    if (embedded && actions.filter((action) => action.chip_list === false).length > 4)
      this.fail(
        path,
        'can embed at most 4 buttons in a rich card (chip_list: false); show the rest as chips',
      )
    return actions
  }
}

const TOP_LEVEL: Record<SendUserMessageInput['kind'], readonly string[]> = {
  text: ['kind', 'text', 'actions'],
  media: ['kind', 'media_url', 'text', 'actions'],
  card: ['kind', 'card'],
  carousel: ['kind', 'carousel'],
}

/** Validate a send_user_message input against the iOS RCS limits Twilio enforces. */
export function validateSendUserMessage(input: unknown): Validation<SendUserMessageInput> {
  const check = new Checker()
  if (!isRecord(input)) return { ok: false, errors: ['input: must be an object'] }
  const kind = check.enumValue('kind', input.kind, ['text', 'media', 'card', 'carousel'] as const)
  if (input.kind === undefined) check.fail('kind', 'is required')
  if (!kind) return { ok: false, errors: check.errors }
  for (const key of Object.keys(input)) {
    if (!TOP_LEVEL[kind].includes(key)) check.fail(key, `is not used with kind "${kind}"`)
  }
  const message: SendUserMessageInput = { kind }

  if (kind === 'text' || kind === 'media') {
    const actions = check.actions('actions', input.actions, true)
    if (actions?.length) message.actions = actions
    const text = check.string('text', input.text, { required: kind === 'text', max: 1600 })
    if (text !== undefined) message.text = text
    if (kind === 'media') {
      message.media_url = check.mediaRef('media_url', input.media_url, { required: true })
      if (message.actions && !text?.trim())
        check.fail(
          'text',
          'is required when a media message has actions (it becomes the card body)',
        )
    }
  }

  if (kind === 'card') {
    const raw = check.object('card', input.card, true)
    if (raw) {
      check.allowOnly('card', raw, [
        'title',
        'body',
        'media_url',
        'orientation',
        'thumbnail_alignment',
        'actions',
      ])
      const card: RcsCard = {}
      const title = check.string('card.title', raw.title, { max: 200 })
      const body = check.string('card.body', raw.body, { max: 1600 })
      const media = check.mediaRef('card.media_url', raw.media_url, { richCardOnly: true })
      const orientation = check.enumValue('card.orientation', raw.orientation, [
        'VERTICAL',
        'HORIZONTAL',
      ] as const)
      const alignment = check.enumValue('card.thumbnail_alignment', raw.thumbnail_alignment, [
        'LEFT',
        'RIGHT',
      ] as const)
      const actions = check.actions('card.actions', raw.actions, true)
      if (title?.trim()) card.title = title
      if (body?.trim()) card.body = body
      if (media) card.media_url = media
      if (orientation) card.orientation = orientation
      if (alignment) card.thumbnail_alignment = alignment
      if (actions?.length) card.actions = actions
      if (
        card.title &&
        isReservedButtonPayload(card.title) &&
        card.actions?.some((action) => action.id === undefined)
      ) {
        check.fail(
          'card.title',
          'cannot start with reserved prefix "omnara:" when an action omits id',
        )
      }
      if (!card.title && !card.body) check.fail('card', 'needs a title or a body')
      else if ([card.title, card.body, card.media_url, card.actions].filter(Boolean).length < 2)
        check.fail(
          'card',
          'needs at least one more field besides the title or body (body, media_url, or actions)',
        )
      if (orientation === 'HORIZONTAL' && !card.media_url)
        check.fail('card.media_url', 'is required for HORIZONTAL cards')
      message.card = card
    }
  }

  if (kind === 'carousel') {
    const raw = check.object('carousel', input.carousel, true)
    if (raw) {
      check.allowOnly('carousel', raw, ['cards'])
      const items = check.array('carousel.cards', raw.cards, 2, 10) ?? []
      const cards: RcsCarouselCard[] = []
      items.forEach((item, index) => {
        const path = `carousel.cards[${index}]`
        const card = check.object(path, item, true)
        if (!card) return
        check.allowOnly(path, card, ['title', 'body', 'media_url', 'actions'])
        const title = check.string(`${path}.title`, card.title, { max: 160 })
        const body = check.string(`${path}.body`, card.body, { required: true, max: 160 })
        if (title !== undefined && body !== undefined && length(title) + length(body) > 160)
          check.fail(
            path,
            `title and body together must be at most 160 characters (got ${length(title) + length(body)})`,
          )
        const media = check.mediaRef(`${path}.media_url`, card.media_url, {
          required: true,
          richCardOnly: true,
        })
        const actionItems = check.array(`${path}.actions`, card.actions, 1, 2) ?? []
        const actions = actionItems.flatMap(
          (action, actionIndex) =>
            check.action(`${path}.actions[${actionIndex}]`, action, CAROUSEL_ACTION_TYPES) ?? [],
        )
        if (
          title?.trim() &&
          isReservedButtonPayload(title) &&
          actions.some((action) => action.id === undefined)
        ) {
          check.fail(
            `${path}.title`,
            'cannot start with reserved prefix "omnara:" when an action omits id',
          )
        }
        cards.push({
          ...(title?.trim() ? { title } : {}),
          body: body ?? '',
          media_url: media ?? '',
          actions,
        })
      })
      const order = (card: RcsCarouselCard) => card.actions.map((action) => action.type).join(', ')
      const first = cards[0]
      if (first && cards.length === items.length) {
        cards.forEach((card, index) => {
          if (index > 0 && order(card) !== order(first))
            check.fail(
              `carousel.cards[${index}].actions`,
              `must use the same action types in the same order as card 0 (${order(first)}), got (${order(card)})`,
            )
        })
      }
      message.carousel = { cards }
    }
  }

  return check.errors.length > 0
    ? { ok: false, errors: check.errors }
    : { ok: true, value: message }
}

/**
 * Validate a send_user_message tool input: either `{ messages: [...] }` (1–5 messages sent
 * sequentially in order) or a single message object `{ kind, ... }` for backwards compatibility.
 */
export function validateSendUserMessages(input: unknown): Validation<SendUserMessageInput[]> {
  if (!isRecord(input)) return { ok: false, errors: ['input: must be an object'] }
  if ('messages' in input) {
    const errors: string[] = []
    for (const key of Object.keys(input)) {
      if (key !== 'messages') errors.push(`${key}: is not allowed alongside messages`)
    }
    if (!Array.isArray(input.messages)) {
      errors.push('messages: must be an array')
      return { ok: false, errors }
    }
    if (input.messages.length < 1 || input.messages.length > 5) {
      errors.push(`messages: must have 1 to 5 items (got ${input.messages.length})`)
      return { ok: false, errors }
    }
    const messages: SendUserMessageInput[] = []
    input.messages.forEach((item, index) => {
      const parsed = validateSendUserMessage(item)
      if (parsed.ok) messages.push(parsed.value)
      else errors.push(...parsed.errors.map((err) => `messages[${index}].${err}`))
    })
    return errors.length > 0 ? { ok: false, errors } : { ok: true, value: messages }
  }
  const single = validateSendUserMessage(input)
  return single.ok ? { ok: true, value: [single.value] } : single
}

export type TwilioContentAction = Record<string, string | boolean>
export interface TwilioContent {
  friendly_name: string
  language: string
  types: Record<string, Record<string, unknown>>
}
export type TwilioSendPlan =
  | { kind: 'message'; body?: string; mediaUrl?: string[] }
  | { kind: 'content'; content: TwilioContent }

function optional<T extends string | boolean>(key: string, value: T | undefined) {
  return value === undefined ? {} : { [key]: value }
}

export function toTwilioAction(action: RcsAction): TwilioContentAction {
  if (action.id !== undefined && isReservedButtonPayload(action.id)) {
    throw new Error('action id cannot start with reserved prefix "omnara:"')
  }
  if (action.id === undefined) {
    if (isReservedButtonPayload(action.title)) {
      throw new Error('action title cannot start with reserved prefix "omnara:" when id is omitted')
    }
    if (action.label !== undefined && isReservedButtonPayload(action.label)) {
      throw new Error('action label cannot start with reserved prefix "omnara:" when id is omitted')
    }
  }
  const { title } = action
  const id = optional('id', action.id)
  const chip = optional('chip_list', action.chip_list)
  switch (action.type) {
    case 'quick_reply':
      return { type: 'QUICK_REPLY', title, ...id, ...chip }
    case 'url':
      return { type: 'URL', title, url: action.url ?? '', ...id, webview_size: 'NONE', ...chip }
    case 'phone_number':
      return { type: 'PHONE_NUMBER', title, phone: action.phone ?? '', ...chip }
    case 'view_location':
      return {
        type: 'VIEW_LOCATION',
        title,
        latitude: String(action.latitude),
        longitude: String(action.longitude),
        ...optional('label', action.label),
        ...id,
        ...chip,
      }
    case 'request_location':
      return { type: 'REQUEST_LOCATION', title, ...id, ...chip }
    case 'calendar_event':
      return {
        type: 'CALENDAR_EVENT',
        title,
        startTime: action.start_time ?? '',
        endTime: action.end_time ?? '',
        eventTitle: action.event_title ?? '',
        ...optional('eventDescription', action.event_description),
        ...optional('fallbackURL', action.fallback_url),
        ...id,
        ...chip,
      }
  }
}

function truncate(value: string, max: number) {
  const chars = Array.from(value)
  return chars.length <= max
    ? value
    : `${chars
        .slice(0, max - 1)
        .join('')
        .trimEnd()}…`
}

const contentName = () => `omnara_personal_agent_${crypto.randomUUID().replaceAll('-', '')}`

function content(types: TwilioContent['types']): TwilioSendPlan {
  return { kind: 'content', content: { friendly_name: contentName(), language: 'en', types } }
}

/**
 * Expand one validated message into one or more Twilio send plans.
 * Non-image/video media (such as PDFs or audio) cannot be combined with a caption or buttons in
 * an RCS Rich Card, so they automatically split into bare media followed by a text/chip message.
 */
export function toTwilioPlans(
  message: SendUserMessageInput,
  mediaContentType?: string,
): TwilioSendPlan[] {
  if (
    message.kind === 'media' &&
    message.media_url &&
    !isRichCardMedia(message.media_url, mediaContentType) &&
    (message.text?.trim() || message.actions?.length)
  ) {
    const plans: TwilioSendPlan[] = [{ kind: 'message', mediaUrl: [message.media_url] }]
    if (message.text?.trim()) {
      plans.push(
        toTwilioPlan({
          kind: 'text',
          text: message.text,
          ...(message.actions?.length ? { actions: message.actions } : {}),
        }),
      )
    }
    return plans
  }
  return [toTwilioPlan(message)]
}

/**
 * Plain text and media without buttons use the Messages API directly. Anything with buttons,
 * cards, or carousels uses a Content API template.
 */
export function toTwilioPlan(message: SendUserMessageInput): TwilioSendPlan {
  switch (message.kind) {
    case 'text':
      if (!message.actions) return { kind: 'message', body: message.text }
      return content({
        'twilio/card': { body: message.text, actions: message.actions.map(toTwilioAction) },
      })
    case 'media': {
      const media = message.media_url ?? ''
      if (!message.actions)
        return {
          kind: 'message',
          mediaUrl: [media],
          ...(message.text ? { body: message.text } : {}),
        }
      return content({
        'twilio/card': {
          body: message.text,
          media: [media],
          actions: message.actions.map(toTwilioAction),
        },
      })
    }
    case 'card': {
      const card = message.card ?? {}
      if (
        card.title &&
        isReservedButtonPayload(card.title) &&
        card.actions?.some((action) => action.id === undefined)
      ) {
        throw new Error('card title cannot start with reserved prefix "omnara:" when an action omits id')
      }
      return content({
        'twilio/card': {
          ...optional('title', card.title),
          ...optional('body', card.body),
          ...(card.media_url ? { media: [card.media_url] } : {}),
          ...optional('orientation', card.orientation),
          ...optional('thumbnailImageAlignment', card.thumbnail_alignment),
          ...(card.actions ? { actions: card.actions.map(toTwilioAction) } : {}),
        },
      })
    }
    case 'carousel': {
      const cards = message.carousel?.cards ?? []
      return content({
        'twilio/carousel': {
          // RCS drops the carousel body, but Twilio requires a non-empty string.
          body: truncate(cards.map((card) => card.title ?? card.body).join(' · ') || 'Options', 1024),
          cards: cards.map((card) => ({
            ...optional('title', card.title),
            body: card.body,
            media: card.media_url,
            actions: card.actions.map(({ chip_list: _, ...action }) => toTwilioAction(action)),
          })),
        },
      })
    }
  }
}

const BUTTON_PAYLOAD = /^omnara:int:([^:\s]+):q(\d+):o(\d+)$/
const MAX_BUTTONS = 11

export function interactionButtonID(interactionID: string, question: number, option: number) {
  return `omnara:int:${interactionID}:q${question}:o${option}`
}

export function parseInteractionButtonID(payload: string | null | undefined) {
  const match = payload ? BUTTON_PAYLOAD.exec(payload.trim()) : null
  if (!match?.[1] || !match[2] || !match[3]) return undefined
  return { interactionID: match[1], question: Number(match[2]), option: Number(match[3]) }
}

const BUILTIN_PERMISSION_PHRASES: Record<string, string> = {
  run_command: 'run a command',
  write_process: 'send input to a running command',
  read_process: 'read output from a command',
  stop_process: 'stop a running command',
  watch_process: 'watch a command',
  list_processes: 'list running commands',
  create_machine: 'create a machine',
  delete_machine: 'delete a machine',
  list_machines: 'list available machines',
  inspect_machine: 'check a machine',
  storage_list: 'list files',
  storage_read: 'read a file',
  storage_search: 'search files',
  storage_write: 'write a file',
  storage_upload: 'save a file from a machine',
  storage_download: 'copy a file to a machine',
  web_search: 'search the web',
  web_fetch: 'open a page',
  ask_question: 'ask you a question',
  get_current_time: 'check the current time',
  create_scheduled_message: 'schedule a message',
  list_scheduled_messages: 'list scheduled messages',
  delete_scheduled_message: 'delete a scheduled message',
  skill: 'load a skill',
  spawn_agent: 'start a subagent',
  read_agent: 'check on an agent',
  send_agent_message: 'message an agent',
  stop_agent: 'stop a subagent',
  list_agents: 'list agents',
  tool_search: 'search tools',
}

const humanizeToolName = (name: string) => name.replaceAll(/[_-]+/g, ' ').trim()

/** Plain-English verb + target phrase for a permission title, matching Omnara's web UI (toolLabels.ts). */
export function describeToolForPermission(name: string): { phrase: string; target: string } {
  const builtin = BUILTIN_PERMISSION_PHRASES[name]
  if (builtin) return { phrase: builtin, target: builtin }
  const namespaced = /^(?:mcp|int)__([A-Za-z][A-Za-z0-9-]*)__(.+)$/.exec(name)
  if (namespaced?.[1] && namespaced[2]) {
    const target = `${humanizeToolName(namespaced[2])} on ${namespaced[1]}`
    return { phrase: `use ${target}`, target }
  }
  const target = humanizeToolName(name)
  return { phrase: `use ${target}`, target }
}

/** Render an open question or permission interaction as a twilio/card with quick-reply buttons. */
export function interactionToTwilioPlan(interaction: AgentInteraction): TwilioSendPlan {
  const { request } = interaction
  const permission =
    interaction.interaction_kind === 'permission' && interaction.tool_name
      ? describeToolForPermission(interaction.tool_name)
      : undefined
  const cardTitle = permission ? `Permission to ${permission.phrase}` : request.title
  const multipleQuestions = request.questions.length > 1
  const buttons: { action: TwilioContentAction; label: string }[] = []
  let truncated = false
  let overflow = false
  request.questions.forEach((question, q) => {
    question.options.forEach((option, o) => {
      if (buttons.length >= MAX_BUTTONS) {
        overflow = true
        return
      }
      const label = multipleQuestions ? `${q + 1}. ${option.label}` : option.label
      const title = truncate(label, 20)
      if (title !== label) truncated = true
      buttons.push({
        label: option.label,
        action: { type: 'QUICK_REPLY', title, id: interactionButtonID(interaction.id, q, o) },
      })
    })
  })
  const context = (request.context ?? []).map((item) => `${item.label}: ${item.value}`)
  const listOptions = truncated || overflow || multipleQuestions || context.length > 0
  const questionText = (numbered: boolean) =>
    request.questions.map((question, q) => {
      const cleanPrompt =
        permission && interaction.tool_name
          ? question.prompt.replaceAll(interaction.tool_name, permission.target)
          : question.prompt
      const prompt = multipleQuestions ? `${q + 1}. ${cleanPrompt}` : cleanPrompt
      const note = question.multiple ? ' (choose any; reply with text to pick several)' : ''
      const options = question.options.map((option, o) => `  ${o + 1}) ${option.label}`)
      return [prompt + note, ...(numbered ? options : [])].join('\n')
    })

  const body = [context.join('\n'), ...questionText(listOptions)]
  if (overflow) body.push('Reply with text for options without a button.')
  const fullBody = body.filter(Boolean).join('\n\n')
  const truncatedPermission =
    interaction.interaction_kind === 'permission' && length(fullBody) > 1600
  const finalButtons = (
    truncatedPermission
      ? buttons.filter((button) => !/^allow\b/i.test(button.label.trim()))
      : buttons
  ).map((button) => button.action)
  const consoleNotice =
    'Details were truncated for RCS. Inspect and approve this request in the Omnara console.'
  const finalBody = truncatedPermission
    ? `${truncate(fullBody, 1600 - length(consoleNotice) - 2)}\n\n${consoleNotice}`
    : truncate(fullBody, 1600)
  return content({
    'twilio/card': {
      title: truncate(cardTitle, 200),
      body: finalBody,
      ...(finalButtons.length > 0 ? { actions: finalButtons } : {}),
    },
  })
}
