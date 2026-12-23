import type {
  ComputerPreparation,
  SettingsComputerPrepare,
  ExecutionCapabilities,
  ExecutionFeatures,
  ExecutionLanguages,
  SettingsApply,
  SettingsBlockingMcp,
  SettingsMcpReconnectTarget,
  SettingsMcpReconnect,
  SettingsOperation,
  SettingsPlan,
  SettingsRequest,
  SettingsRestart,
  SettingsScope,
  SettingsView,
  ModeSupportReason,
  ContainerInfo,
  CreateSecretInput,
  SecretInfo,
  SecretsPayload,
  RotateSecretInput,
  LogType,
  LogsPayload,
  MCPServersPayload,
  Overview,
  ToolsPayload,
} from './types'

const BASE = '/admin/api'

/** Thrown for any non-2xx response, carrying the server's message when it sent one. */
export class ApiError extends Error {
  constructor(
    readonly status: number,
    message: string,
    readonly errorType = '',
    /** A write may have committed. Never automatically retry it. */
    readonly outcomeUnknown = false,
  ) {
    super(message)
    this.name = 'ApiError'
  }

  /** True when the session is gone and the router should show the login view. */
  get unauthorized(): boolean {
    return this.status === 401
  }
}

/** Set by the router guard so a current-session 401 can bounce to login. */
let onUnauthorized: (() => void) | null = null
let authGeneration = 0

/** Invalidate responses started before a logout or a successful login. */
export function advanceAuthGeneration(): void {
  authGeneration++
}

export function setUnauthorizedHandler(fn: () => void): void {
  onUnauthorized = fn
}

async function request<T>(method: string, path: string, body?: unknown, signal?: AbortSignal): Promise<T> {
  const init: RequestInit = {
    method,
    signal,
    // Same-origin already sends the session cookie, but being explicit means a
    // future move to a separate origin fails loudly here rather than silently
    // dropping auth.
    credentials: 'same-origin',
    headers: {},
  }

  if (body !== undefined) {
    init.headers = { 'Content-Type': 'application/json' }
    init.body = JSON.stringify(body)
  }

  const generation = authGeneration
  const res = await fetch(BASE + path, init)

  if (res.status === 401) {
    if (generation === authGeneration) onUnauthorized?.()
    throw new ApiError(401, 'unauthorized')
  }

  if (!res.ok) {
    throw new ApiError(res.status, await errorMessage(res))
  }

  if (res.status === 204) {
    return undefined as T
  }

  return (await res.json()) as T
}

async function errorMessage(res: Response): Promise<string> {
  // Error bodies are JSON by contract, but a proxy or a panic can return
  // something else, and "Unexpected token < in JSON" would hide the real status.
  try {
    const data = (await res.json()) as { error?: string }
    if (data.error) return data.error
  } catch {
    /* fall through to the status text */
  }
  return res.statusText || `HTTP ${res.status}`
}

const modeSupportReasons = new Set<ModeSupportReason>([
  'platform_unavailable', 'docker_not_installed', 'docker_discovery_failed',
  'docker_unavailable', 'docker_platform_unavailable', 'confine_unavailable',
  'bwrap_unavailable', 'bwrap_version_unsupported', 'restricted_dependencies_unavailable', 'isolation_probe_failed',
  'mode_support_unverified',
])

/** Never retain or render backend text or unknown reason codes for mode support. */
export function safeModeSupportReason(reason: unknown): ModeSupportReason {
  return typeof reason === 'string' && modeSupportReasons.has(reason as ModeSupportReason)
    ? reason as ModeSupportReason : 'mode_support_unverified'
}

export class SettingsError extends ApiError {
  readonly reason?: ModeSupportReason
  constructor(status: number, kind = '', readonly field?: string, readonly operationID?: string, unknown = false, readonly blockingMcp?: SettingsBlockingMcp[], reason?: unknown, readonly details?: Record<string, string>) {
    super(status, kind, kind, unknown)
    if (kind === 'mode_unavailable') this.reason = safeModeSupportReason(reason)
  }
}

async function settingsRequest<T>(method: string, path = '', body?: unknown, operation = false, base = '/settings'): Promise<T> {
  const generation = authGeneration
  let res: Response
  try {
    res = await fetch(`${BASE}${base}${path}`, {
      method, credentials: 'same-origin', mode: 'same-origin', cache: 'no-store', redirect: 'error',
      headers: body === undefined ? { Accept: 'application/json' } : { Accept: 'application/json', 'Content-Type': 'application/json' },
      body: body === undefined ? undefined : JSON.stringify(body),
    })
  } catch {
    throw new SettingsError(0, 'network', undefined, undefined, operation)
  }
  if (res.status === 401) {
    if (generation === authGeneration) onUnauthorized?.()
    throw new SettingsError(401, 'unauthorized')
  }
  const data = await res.json().catch(() => undefined)
  if (!res.ok) {
    const e = typeof data?.error === 'object' ? data.error : data
    throw new SettingsError(res.status, e?.type ?? e?.error_type, e?.field, e?.operation_id, operation && res.status >= 500, e?.blocking_mcp, e?.reason, e?.details)
  }
  if (!data || (operation && typeof data.operation_id !== 'string')) {
    throw new SettingsError(502, 'invalid_response', undefined, undefined, operation)
  }
  return data as T
}

// Secrets use fixed, safe errors, not proxy/backend text which could echo an
// input. Requests are same-origin JSON; the browser supplies Origin on writes,
// and the backend must enforce it alongside its HttpOnly session.
const secretErrorTypes = new Set([
  'invalid_argument', 'forbidden', 'secret_not_found', 'secret_already_exists',
  'secret_limit_exceeded', 'secret_version_conflict', 'request_too_large',
  'secrets_unavailable',
])

async function secretRequest(
  method: string,
  path = '',
  body?: CreateSecretInput | RotateSecretInput | { description: string },
  etag?: string,
): Promise<Response> {
  const writing = method !== 'GET'
  const headers: Record<string, string> = { Accept: 'application/json' }
  if (body !== undefined) headers['Content-Type'] = 'application/json'
  if (etag !== undefined) {
    // Never silently drop concurrency protection on console writes.
    if (!etag) throw new ApiError(412, 'secret_version_conflict', 'secret_version_conflict')
    headers['If-Match'] = etag
  }
  const init: RequestInit = {
    method, headers, credentials: 'same-origin', mode: 'same-origin',
    cache: 'no-store', redirect: 'error',
    body: body === undefined ? undefined : JSON.stringify(body),
  }
  body = undefined
  const generation = authGeneration
  let res: Response
  try {
    res = await fetch(`${BASE}/secrets${path}`, init)
  } catch {
    throw new ApiError(0, 'secret_network_error', '', writing)
  } finally {
    // Retain no serialized value after the request finishes.
    init.body = undefined
  }
  if (res.status === 401) {
    if (generation === authGeneration) onUnauthorized?.()
    throw new ApiError(401, 'unauthorized')
  }
  if (!res.ok) {
    let errorType = ''
    try {
      const data: unknown = await res.json()
      if (data && typeof data === 'object' && 'error_type' in data &&
          typeof data.error_type === 'string' && secretErrorTypes.has(data.error_type)) {
        errorType = data.error_type
      }
    } catch { /* Do not expose error bodies or parsing errors. */ }
    throw new ApiError(res.status, 'secret_request_failed', errorType, writing && res.status >= 500)
  }
  return res
}

/** Explicit projection also drops any unexpected value from a buggy server. */
function secretMetadata(data: unknown, headerETag?: string | null): SecretInfo {
  if (!data || typeof data !== 'object') throw new Error('invalid metadata')
  const d = data as Record<string, unknown>
  const etag = headerETag || d.etag
  if (typeof d.id !== 'string' || typeof d.name !== 'string' ||
      !/^[a-z][a-z0-9_-]{0,127}$/.test(d.name) ||
      typeof d.description !== 'string' || typeof d.version !== 'number' ||
      !Number.isSafeInteger(d.version) || d.version < 1 ||
      typeof d.created_at !== 'string' || typeof d.updated_at !== 'string' ||
      typeof etag !== 'string' || !etag) throw new Error('invalid metadata')
  return {
    id: d.id, name: d.name, description: d.description, version: d.version,
    created_at: d.created_at, updated_at: d.updated_at, etag,
  }
}

async function secretInfo(res: Response, writing = false): Promise<SecretInfo> {
  try {
    return secretMetadata(await res.json(), res.headers.get('ETag'))
  } catch {
    // A successful write with an unreadable response is still outcome unknown.
    throw new ApiError(502, 'secret_invalid_response', '', writing)
  }
}

const REST_PREFIX = '/api/v1/'

/**
 * Sends a request to the public REST API on this origin, as an external
 * client would. Only /api/v1 paths are accepted, so the console cannot be
 * pointed at another URL through it. A null token sends the request
 * unauthenticated, which is what the health endpoint expects.
 */
export async function restRequest(
  token: string | null,
  method: string,
  path: string,
  options: { body?: string; formData?: FormData; signal?: AbortSignal } = {},
): Promise<Response> {
  const query = path.indexOf('?')
  const route = query === -1 ? path : path.slice(0, query)
  if (!route.startsWith(REST_PREFIX) || !/^\/api\/v1\/[a-z0-9_]+(?:\/[a-z0-9_]+)*$/.test(route)) {
    throw new ApiError(0, 'invalid_rest_path')
  }
  const headers: Record<string, string> = {}
  if (token !== null) headers.Authorization = `Bearer ${token}`
  let body: BodyInit | undefined = options.formData
  if (options.body !== undefined) {
    headers['Content-Type'] = 'application/json'
    body = options.body
  }
  return fetch(path, {
    method, headers, body, signal: options.signal,
    credentials: 'same-origin', mode: 'same-origin', cache: 'no-store', redirect: 'error',
  })
}

async function executionRead<T>(path: string, token: string): Promise<T> {
  const res = await fetch(path, {
    credentials: 'same-origin', mode: 'same-origin', cache: 'no-store', redirect: 'error',
    headers: { Authorization: `Bearer ${token}` },
  })
  if (!res.ok) throw new ApiError(res.status, 'capabilities_unavailable')
  return res.json()
}

export const api = {
  login: (token: string) => request<void>('POST', '/login', { token }),
  logout: () => request<void>('POST', '/logout'),

  overview: (signal?: AbortSignal) => request<Overview>('GET', '/overview', undefined, signal),

  secrets: async (): Promise<SecretsPayload> => {
    const res = await secretRequest('GET')
    try {
      const data: unknown = await res.json()
      if (!data || typeof data !== 'object' || !('items' in data) || !Array.isArray(data.items)) {
        throw new Error('invalid list')
      }
      return { items: data.items.map((item: unknown) => secretMetadata(item)) }
    } catch {
      throw new ApiError(502, 'secret_invalid_response')
    }
  },
  secret: async (name: string) =>
    secretInfo(await secretRequest('GET', `/${encodeURIComponent(name)}`)),
  createSecret: async (input: CreateSecretInput) =>
    secretInfo(await secretRequest('POST', '', input), true),
  describeSecret: async (name: string, description: string, etag: string) =>
    secretInfo(await secretRequest('PATCH', `/${encodeURIComponent(name)}`, { description }, etag), true),
  rotateSecret: async (name: string, input: RotateSecretInput, etag: string) =>
    secretInfo(await secretRequest('PATCH', `/${encodeURIComponent(name)}`, input, etag), true),
  deleteSecret: async (name: string, etag: string): Promise<void> => {
    const res = await secretRequest('DELETE', `/${encodeURIComponent(name)}`, undefined, etag)
    if (res.status !== 204) throw new ApiError(502, 'secret_invalid_response', '', true)
  },

  tools: () => request<ToolsPayload>('GET', '/tools'),
  mcpServers: (signal?: AbortSignal) => request<MCPServersPayload>('GET', '/mcp', undefined, signal),
  previewMcpReconnect: (body: SettingsMcpReconnectTarget) => settingsRequest<SettingsPlan>('POST', '/mcp/reconnect/preview', body),
  reconnectMcp: (body: SettingsMcpReconnect) => settingsRequest<SettingsOperation>('POST', '/mcp/reconnect', body, true),
  logs: (type: LogType) => request<LogsPayload>('GET', `/logs?type=${type}`),

  settings: () => settingsRequest<SettingsView>('GET'),
  previewSettings: (body: SettingsRequest) => settingsRequest<SettingsPlan>('POST', '/preview', body),
  saveSettings: (body: SettingsRequest) => settingsRequest<SettingsOperation>('PATCH', '', body, true),
  applySettings: (body: SettingsApply) => settingsRequest<SettingsOperation>('POST', '/apply', body, true),
  prepareComputer: (body: SettingsComputerPrepare) => settingsRequest<ComputerPreparation>('POST', '/computer/prepare', body),
  computerPreparation: (id: string) => settingsRequest<ComputerPreparation>('GET', `/computer/prepare/${encodeURIComponent(id)}`),
  cancelComputerPreparation: (id: string) => settingsRequest<ComputerPreparation>('POST', `/computer/prepare/${encodeURIComponent(id)}/cancel`, {}),
  settingsOperation: (id: string) => settingsRequest<SettingsOperation>('GET', `/operations/${encodeURIComponent(id)}`),
  cancelSettings: (id: string) => settingsRequest<SettingsOperation>('POST', `/operations/${encodeURIComponent(id)}/cancel`, {}, true),
  settingsDefaults: (scope: SettingsScope) => settingsRequest<Record<string, unknown>>('GET', `/defaults?scope=${scope}`),
  executionCapabilities: (token: string) => executionRead<ExecutionCapabilities>('/api/v2/exec/capabilities', token),
  executionFeatures: (token: string) => executionRead<ExecutionFeatures>('/api/v1/capabilities', token),
  executionLanguages: (token: string) => executionRead<ExecutionLanguages>('/api/v1/languages', token),

  containers: (signal?: AbortSignal) => request<ContainerInfo[]>('GET', '/containers', undefined, signal),
  wakeContainer: (id: string) =>
    request<void>('POST', `/containers/${encodeURIComponent(id)}/wake`),
  stopContainer: (id: string) =>
    request<void>('DELETE', `/containers/${encodeURIComponent(id)}`),

  restart: (body: SettingsRestart) => settingsRequest<SettingsOperation>('POST', '/restart', body, true, ''),
}
