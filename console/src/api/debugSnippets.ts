/**
 * curl, agc and Python SDK examples for the API debug page.
 *
 * Every generator is a pure function of the form: the server address and the
 * token are passed in rather than read from `window`, so they run under
 * `node --test` as they are.
 */
import {
  LOCAL, findEndpoint,
  type DebugEndpoint, type DebugField, type DebugValues, type FieldValue,
} from './debugCatalog'
import { bodyOf, isEmpty, requestPath } from './debugForm'

export interface DebugForm {
  endpoint: string
  values: DebugValues
  /** Whether a file is selected, for the one upload endpoint. */
  hasFile?: boolean
}

export interface SnippetOptions {
  origin: string
  token: string
  maskToken: boolean
}

export interface CurlOptions extends SnippetOptions {
  /** The JSON body as typed, shown as-is while it does not parse. */
  rawBody?: string
}

export type ClientSnippet =
  | { exports: string[]; text: string }
  | { exports: string[]; unavailable: string; field?: string }

/** POSIX single quotes: nothing inside is expanded, not even a newline. Flag
 * values are quoted as well, so a value that starts with `-` stays a value. */
export function shellQuote(value: string): string {
  return `'${value.replace(/'/g, `'\\''`)}'`
}

/**
 * JSON.stringify produces a valid Python string literal: its escapes are a
 * subset of Python's. Two adjustments keep the output readable and exact.
 */
export function pyString(value: string): string {
  const json = JSON.stringify(value).replace(
    /\\u([dD][89abAB][0-9a-fA-F]{2})\\u([dD][c-fC-F][0-9a-fA-F]{2})/g,
    (_, high: string, low: string) => String.fromCharCode(parseInt(high, 16), parseInt(low, 16)),
  )
  return json.includes('\\"') && !value.includes("'")
    ? `'${json.slice(1, -1).replace(/\\"/g, '"')}'`
    : json
}

function localName(endpoint: DebugEndpoint, values: DebugValues): string {
  if (endpoint.upload) return '<local-path>'
  return values.path?.toString().split('/').filter(Boolean).pop() || 'download'
}

function valueOf(endpoint: DebugEndpoint, values: DebugValues, key: string): FieldValue | undefined {
  return key === LOCAL ? localName(endpoint, values) : values[key]
}

function missingField(endpoint: DebugEndpoint, form: DebugForm): DebugField | undefined {
  return endpoint.fields.find(field => {
    if (!field.required) return false
    return field.kind === 'file' ? !form.hasFile : isEmpty(form.values[field.key])
  })
}

export function toCurl(form: DebugForm, options: CurlOptions): string {
  const endpoint = findEndpoint(form.endpoint)
  const token = options.maskToken ? '<your-token>' : options.token
  const lines = [`curl -X ${endpoint.method} ${shellQuote(options.origin + requestPath(endpoint, form.values))}`]
  if (!endpoint.anonymous) lines.push(`-H ${shellQuote(`Authorization: Bearer ${token}`)}`)
  if (endpoint.upload) {
    lines.push(`-F ${shellQuote('file=@<local-path>')}`)
  } else if (endpoint.method === 'POST') {
    lines.push(`-H 'Content-Type: application/json'`, `-d ${shellQuote(options.rawBody ?? JSON.stringify(bodyOf(endpoint, form.values)))}`)
  }
  if (endpoint.download) lines.push(`-o ${shellQuote(localName(endpoint, form.values))}`)
  return lines.join(' \\\n  ')
}

export function toAgc(form: DebugForm, options: SnippetOptions): ClientSnippet {
  const endpoint = findEndpoint(form.endpoint)
  const token = options.maskToken ? '<your-token>' : options.token
  const exports = [
    `export AGENT_COMPUTER_URL=${shellQuote(options.origin)}`,
    `export AGENT_COMPUTER_TOKEN=${shellQuote(token)}`,
  ]
  if ('unavailable' in endpoint.agc) return { exports, unavailable: endpoint.agc.unavailable }
  const missing = missingField(endpoint, form)
  if (missing) return { exports, unavailable: 'debug.incomplete', field: missing.key }

  const parts = [...endpoint.agc.verbs]
  for (const arg of endpoint.agc.args) {
    const value = valueOf(endpoint, form.values, arg.field) as FieldValue
    switch (arg.kind) {
      case 'pos': parts.push(shellQuote(String(value ?? ''))); break
      case 'flag':
        if (!isEmpty(value)) parts.push(arg.flag, shellQuote(arg.format ? arg.format(value) : String(value)))
        break
      case 'bool':
        if (value === (arg.when ?? true)) parts.push(arg.flag)
        break
      case 'pairs':
        for (const [name, entry] of Object.entries(value as Record<string, string> ?? {})) {
          parts.push(arg.flag, shellQuote(`${name}=${entry}`))
        }
        break
      case 'unsupported':
        if (arg.active(value)) return { exports, unavailable: arg.note }
        break
    }
  }
  return { exports, text: `agc ${parts.join(' ')}` }
}

function literal(value: FieldValue | string): string {
  if (typeof value === 'number') return String(value)
  if (typeof value === 'boolean') return value ? 'True' : 'False'
  return pyString(String(value))
}

export function toPython(form: DebugForm): ClientSnippet {
  const endpoint = findEndpoint(form.endpoint)
  const missing = missingField(endpoint, form)
  if (missing) return { exports: [], unavailable: 'debug.incomplete', field: missing.key }

  const args: string[] = []
  for (const arg of endpoint.python.args) {
    const value = valueOf(endpoint, form.values, arg.field) as FieldValue
    if (arg.kind === 'pos') {
      args.push(literal(String(value ?? '')))
    } else if (arg.kind === 'kw') {
      if (typeof value === 'boolean' || (!isEmpty(value) && value !== arg.omit)) args.push(`${arg.name}=${literal(value)}`)
    } else if (arg.kind === 'bool') {
      if (value === true) args.push(`${arg.name}=True`)
    } else if (arg.kind === 'map') {
      const entries = Object.entries(value as Record<string, string> ?? {})
      if (entries.length) args.push(`${arg.name}={${entries.map(([name, entry]) => `${pyString(name)}: ${pyString(entry)}`).join(', ')}}`)
    } else if (arg.kind === 'list') {
      const items = Array.isArray(value) ? value : []
      if (items.length) args.push(`[${items.map(item => pyString(item)).join(', ')}]`)
    }
  }

  const call = args.length ? `${endpoint.python.method}(\n${args.map(arg => `        ${arg},`).join('\n')}\n    )` : `${endpoint.python.method}()`
  const text = [
    'from agentcomputer import AgentComputer',
    '',
    'with AgentComputer.from_env() as computer:',
    `    result = ${call}`,
    ...(endpoint.python.exec ? ['    print(result.stdout, end="")', '    print(result.exit_code)'] : ['    print(result)']),
  ].join('\n')
  return { exports: [], text }
}
