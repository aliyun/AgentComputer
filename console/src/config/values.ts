import type { ComputerHostPorts, ComputerServicePort, MCPServerCfg, Mode, VolumeMountConfig } from '@/api/types'
import type { Field } from './schema'

export type EditorRow = { key: string; value: string }
export const normalRows = (value: unknown): EditorRow[] => Array.isArray(value) ? value as EditorRow[]
  : Object.entries((value ?? {}) as Record<string, string>).map(([key, value]) => ({ key, value }))
export const stringList = (value: unknown): string[] => Array.isArray(value) ? value : []
export function durationSeconds(value: string): number {
  if (value === '0') return 0
  const parts = [...value.matchAll(/((?:\d+(?:\.\d*)?|\.\d+))(ns|us|µs|μs|ms|s|m|h)/g)]
  if (!parts.length || parts.map(p => p[0]).join('') !== value) return NaN
  const factors: Record<string, number> = { ns: 1e-9, us: 1e-6, 'µs': 1e-6, 'μs': 1e-6, ms: .001, s: 1, m: 60, h: 3600 }
  return parts.reduce((sum, p) => sum + Number(p[1]) * factors[p[2]], 0)
}
export const resourceUnlimited = (raw: unknown): boolean => typeof raw === 'string' && (raw === '' || /^[+-]?0+(?:\.0*)?(?:[eE][+-]?\d+|[kmgKMG])?$/.test(raw))
const decimal = /^(?:\d+(?:\.\d*)?|\.\d+)$/
export function cpuCores(raw: unknown): number | null {
  if (typeof raw !== 'string' || !/^\+?(?:\d+(?:\.\d*)?|\.\d+)(?:[eE][+-]?\d+)?$/.test(raw)) return null
  const n = Number(raw)
  return Number.isFinite(n) && n > 0 ? n : null
}
export type MemoryUnit = '%' | 'GiB' | 'MiB' | 'unlimited'
export function memoryValue(raw: unknown): { amount: number | null; unit: MemoryUnit; bytes?: number } {
  if (resourceUnlimited(raw)) return { amount: null, unit: 'unlimited' }
  if (typeof raw !== 'string') return { amount: null, unit: 'GiB' }
  if (raw.endsWith('%')) {
    const text = raw.slice(0, -1), n = Number(text)
    return { amount: decimal.test(text) && Number.isFinite(n) ? n : null, unit: '%' }
  }
  // Match the backend's whole-byte / k / m / g contract. Display only;
  // callers never write this conversion until the user edits a control.
  const match = raw.match(/^\+?(\d+)([kmg]?)$/i)
  if (!match) return { amount: null, unit: 'GiB' }
  const power = ['', 'k', 'm', 'g'].indexOf(match[2].toLowerCase())
  const bytes = Number(match[1]) * 1024 ** power
  if (!Number.isFinite(bytes)) return { amount: null, unit: 'GiB' }
  const unit = bytes >= 1024 ** 3 ? 'GiB' : 'MiB'
  return { amount: bytes / 1024 ** (unit === 'GiB' ? 3 : 2), unit, bytes }
}
export function idleChoice(raw: unknown): string {
  const seconds = typeof raw === 'string' ? durationSeconds(raw) : NaN
  return seconds === 0 ? 'never' : [180, 600, 1800].includes(seconds) ? String(seconds / 60) : 'custom'
}
export function resourceBytes(bytes: number): string {
  const unit = bytes >= 1024 ** 3 ? 'GiB' : 'MiB'
  return `${Number((bytes / 1024 ** (unit === 'GiB' ? 3 : 2)).toFixed(2))} ${unit}`
}
const hostPortServices = ['playwright_mcp', 'cdp', 'novnc'] as const satisfies (keyof ComputerHostPorts)[]
const portObject = (raw: unknown) => raw && typeof raw === 'object' && !Array.isArray(raw) ? raw as Record<string, unknown> : {}
const hostNumber = (value: unknown) => typeof value === 'number' ? value : null
export interface PortContext { addr?: string; port?: number; services?: ComputerServicePort[] }
export function servicePortRows(raw: unknown, services: ComputerServicePort[]) {
  const ports = portObject(raw)
  return services.map(service => ({ ...service, host: hostNumber(ports[service.service]) }))
}
export function editServiceHostPort(raw: unknown, service: keyof ComputerHostPorts, host: number | null) {
  const ports = portObject(raw)
  return Object.fromEntries(hostPortServices.map(key => [key, key === service ? host : hostNumber(ports[key])]))
}
function hostPortsError(raw: unknown, context?: PortContext): string | undefined {
  const ports = portObject(raw)
  const values = hostPortServices.map(service => hostNumber(ports[service]))
  if (Object.keys(ports).length !== hostPortServices.length || values.some(port => port === null || !Number.isInteger(port) || port < 1 || port > 65535)) return 'portInvalid'
  if (new Set(values).size !== values.length) return 'portDuplicate'
  if (context?.port !== undefined && values.includes(context.port)) {
    const addr = context.addr?.replace(/^\[|\]$/g, '').trim().toLowerCase() ?? ''
    const hostIPs = context.services?.map(service => service.host_ip) ?? ['127.0.0.1']
    if (!addr || ['localhost', 'localhost.', '0.0.0.0', '::'].includes(addr) || hostIPs.includes(addr)) return 'portListener'
  }
}
export function rowError(kind: Field['kind'], raw: unknown, index: number): string | undefined {
  if (kind === 'paths') return stringList(raw)[index]?.startsWith('/') ? undefined : 'pathInvalid'
  if (kind === 'list') return stringList(raw)[index]?.trim() ? undefined : 'required'
  if (kind === 'volumes') {
    const rows = raw as VolumeMountConfig[]
    const row = rows[index]
    if (!row?.host_path.startsWith('/') || !row.container_path.startsWith('/')) return 'pathInvalid'
    if (rows.some((r, i) => i !== index && r.container_path === row.container_path)) return 'duplicate'
  }
  if (kind === 'env') {
    const rows = normalRows(raw), row = rows[index]
    if (!row?.key.trim() || /[=\0]/.test(row.key)) return 'keyInvalid'
    if (rows.some((r, i) => i !== index && r.key === row.key)) return 'duplicate'
  }
}
export function updateMap(rows: EditorRow[]): unknown {
  // Invalid intermediate rows remain in the in-memory draft, not the wire format.
  return rows.some((_, i) => rowError('env', rows, i)) ? rows : Object.fromEntries(rows.map(row => [row.key, row.value]))
}
export function fieldError(field: Field, raw: unknown, context?: PortContext): string | undefined {
  if (field.kind === 'number' || field.kind === 'bytes') {
    if (typeof raw !== 'number' || !Number.isSafeInteger(raw) || raw < (field.min ?? 0) || raw > (field.max ?? Number.MAX_SAFE_INTEGER)) return 'range'
  }
  if (field.kind === 'cpu' && raw !== '') {
    const n = typeof raw === 'string' && /^[+-]?(?:\d+(?:\.\d*)?|\.\d+)(?:[eE][+-]?\d+)?$/.test(raw) ? Number(raw) : NaN
    if (!Number.isFinite(n) || n < 0 || n * 1e9 >= 9223372036854775808) return 'cpuInvalid'
  }
  if (field.kind === 'memory' && raw !== '') {
    if (typeof raw !== 'string') return 'memoryInvalid'
    const memory = memoryValue(raw)
    if (memory.unit === '%') {
      if (memory.amount === null || memory.amount <= 0 || memory.amount > 100) return 'memoryInvalid'
    } else if (!/^\+?\d+[kmgKMG]?$/.test(raw) || (!resourceUnlimited(raw) && (!Number.isSafeInteger(memory.bytes) || memory.bytes! < 0))) return 'memoryInvalid'
  }
  if (field.kind === 'duration' || field.kind === 'idle') {
    if (raw === '' && field.min === undefined) return
    const seconds = typeof raw === 'string' ? durationSeconds(raw) : NaN
    if (!Number.isFinite(seconds) || seconds >= 9223372036 || seconds < 0 || (seconds === 0 && (field.path === 'call_timeout' || field.path === 'init_timeout')) || (seconds > 0 && seconds < (field.min ?? 0))) return 'durationInvalid'
  }
  if (field.kind === 'hostPorts') return hostPortsError(raw, context)
  const rows = field.kind === 'env' ? normalRows(raw) : Array.isArray(raw) ? raw : []
  for (let i = 0; i < rows.length; i++) { const error = rowError(field.kind, raw, i); if (error) return error }
}
export type McpEditor = Omit<MCPServerCfg, 'modes' | 'env'> & { applicability: 'all' | 'some' | 'none'; modes: Mode[]; env: unknown }
export function mcpEditor(def?: MCPServerCfg): McpEditor {
  return { ...def, transport: def?.transport ?? 'stdio', applicability: def?.modes === undefined ? 'all' : def.modes.length ? 'some' : 'none', modes: def?.modes ?? [], env: def?.env ?? {} }
}
export function serverDefinition(editor: McpEditor): MCPServerCfg {
  const { transport, applicability, modes, enabled, call_timeout, init_timeout, health_interval } = editor
  const def: MCPServerCfg = { transport }
  if (applicability !== 'all') def.modes = applicability === 'none' ? [] : [...modes]
  if (enabled !== undefined) def.enabled = enabled
  if (call_timeout) def.call_timeout = call_timeout
  if (init_timeout) def.init_timeout = init_timeout
  if (health_interval) def.health_interval = health_interval
  if (transport === 'stdio') {
    def.command = editor.command ?? ''
    if (editor.args?.length) def.args = [...editor.args]
    const env = editor.env as Record<string, string> | undefined
    if (env && Object.keys(env).length) def.env = env
  } else {
    def.url = editor.url ?? ''
    if (editor.bearer_token_file) def.bearer_token_file = editor.bearer_token_file
  }
  return def
}