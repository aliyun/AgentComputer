/**
 * The form of the API debug page and the JSON body it sends are two views of
 * one set of values. These functions convert in both directions and stay free
 * of Vue, so they are tested directly.
 */
import type { DebugEndpoint, DebugField, DebugValues, FieldValue } from './debugCatalog'

export function isEmpty(value: FieldValue | undefined): boolean {
  if (value === undefined || value === '' || value === 0 || value === false) return true
  if (Array.isArray(value)) return value.length === 0
  return typeof value === 'object' && Object.keys(value).length === 0
}

export function defaultValues(endpoint: DebugEndpoint): DebugValues {
  return Object.fromEntries(endpoint.fields
    .filter(field => field.kind !== 'file')
    .map(field => [field.key, initial(field)]))
}

function initial(field: DebugField): FieldValue {
  if (field.initial !== undefined) return field.initial
  switch (field.kind) {
    case 'number': return 0
    case 'boolean': return false
    case 'paths': return []
    case 'env':
    case 'secrets': return {}
    default: return ''
  }
}

/** Fields that carry no value are left out, which keeps the body equal to what a client would send.
 * `all_occurrences` is the exception among booleans: `false` means "first only", where leaving it out means "all". */
export function bodyOf(endpoint: DebugEndpoint, values: DebugValues): Record<string, unknown> {
  const body: Record<string, unknown> = {}
  for (const field of endpoint.fields) {
    const value = values[field.key]
    const empty = field.kind === 'occurrences' ? typeof value !== 'boolean' : isEmpty(value)
    if (field.kind === 'file' || empty) continue
    body[field.key] = value
  }
  return body
}

/** The path of a transfer travels in the query string, as the endpoint expects. */
export function requestPath(endpoint: DebugEndpoint, values: DebugValues): string {
  if (!endpoint.upload && !endpoint.download) return endpoint.path
  return `${endpoint.path}?path=${encodeURIComponent(String(values.path ?? ''))}`
}

export type BodyEdit =
  | { state: 'synced'; values: DebugValues }
  | { state: 'unknown'; keys: string[] }
  | { state: 'invalid' }

/** Reads an edited JSON body back into form values. */
export function readBody(endpoint: DebugEndpoint, text: string): BodyEdit {
  let data: unknown
  try {
    data = JSON.parse(text)
  } catch {
    return { state: 'invalid' }
  }
  if (!data || typeof data !== 'object' || Array.isArray(data)) return { state: 'invalid' }

  const known = new Map(endpoint.fields.map(field => [field.key, field]))
  const entries = Object.entries(data)
  const unknown = entries.filter(([key]) => !known.has(key)).map(([key]) => key)
  if (unknown.length) return { state: 'unknown', keys: unknown }

  const values = defaultValues(endpoint)
  for (const [key, raw] of entries) values[key] = coerce(known.get(key)!, raw)
  return { state: 'synced', values }
}

function coerce(field: DebugField, raw: unknown): FieldValue {
  switch (field.kind) {
    case 'number': return typeof raw === 'number' && Number.isFinite(raw) ? Math.trunc(raw) : 0
    case 'boolean': return raw === true
    case 'occurrences': return raw === true || raw === false ? raw : ''
    case 'paths': return Array.isArray(raw) ? raw.filter((item): item is string => typeof item === 'string') : []
    case 'env':
    case 'secrets': {
      if (!raw || typeof raw !== 'object' || Array.isArray(raw)) return {}
      return Object.fromEntries(Object.entries(raw).map(([name, value]) => [name, String(value)]))
    }
    case 'encoding': return raw === 'utf-8' || raw === 'base64' ? raw : ''
    default: return typeof raw === 'string' ? raw : String(raw ?? '')
  }
}
