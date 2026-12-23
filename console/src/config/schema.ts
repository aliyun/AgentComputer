import type { AppConfig, Mode, SettingsOperation, SettingsScope } from '@/api/types'

export const modes: Mode[] = ['docker', 'local-restricted', 'local']
export type Kind = 'text' | 'number' | 'switch' | 'select' | 'paths' | 'list' | 'env' | 'hostPorts' | 'volumes' | 'template' | 'duration' | 'bytes' | 'cpu' | 'memory' | 'idle'
export interface Field {
  path: string; labelKey: string; kind: Kind; descKey?: string; options?: string[]; min?: number; max?: number; heading?: string; hidden?: boolean
}
const field = (path: string, label: string, kind: Kind = 'text', extra: Partial<Field> = {}): Field =>
  ({ path, labelKey: `config.${label}`, descKey: `config.${label}_desc`, kind, ...extra })
const d = (key: string, label: string, kind?: Kind, extra?: Partial<Field>) => field(`docker_execution.${key}`, label, kind, extra)
const r = (key: string, label: string, kind?: Kind, extra?: Partial<Field>) => field(`restricted_execution.${key}`, label, kind, extra)
export const computerTemplatePath = 'docker_execution.template_id'
export const computerHostPortsPath = 'docker_execution.host_ports'
export const sections = [
  { scope: 'computer', title: 'settings.basics', fields: [
    field(computerTemplatePath, 'computer_template', 'template'),
    d('template_version', 'template_version', 'text', { labelKey: 'settings.templateImageTag', hidden: true }),
  ] },
  { scope: 'computer', title: 'settings.computerLocal', fields: [
    field(computerHostPortsPath, 'computer_ports', 'hostPorts', { descKey: 'settings.portsHelp' }),
    d('volumes', 'volumes', 'volumes', { labelKey: 'settings.volumes' }),
    d('cpus', 'cpu', 'cpu', { heading: 'settings.resources' }), d('memory', 'memory', 'memory'),
    d('env', 'computer_env', 'env', { descKey: undefined }),
  ] },
  { scope: 'computer', title: 'settings.computerAdvanced', advanced: true, fields: [
    d('idle_timeout', 'idle_timeout', 'idle', { min: 60, descKey: 'settings.idleHelp' }),
    d('state_dir', 'state_dir', 'text', { heading: 'settings.diagnostics' }),
  ] },
  { scope: 'restricted', title: 'settings.sharedPolicy', fields: [r('network', 'restricted_network', 'select', { options: ['unshare', 'share'] }), r('readonly_paths', 'readonly_paths', 'paths', { descKey: 'settings.pathHelp' }), r('writable_paths', 'writable_paths', 'paths', { descKey: 'settings.pathHelp' }), r('hidden_paths', 'hidden_paths', 'paths', { descKey: 'settings.pathHelp' })] },
  { scope: 'restricted', title: 'settings.advanced', advanced: true, fields: [r('binary_path', 'confine_binary'), r('bwrap_path', 'bwrap_path')] },
  { scope: 'execution_specs', title: 'settings.specs', fields: [field('execution_specs.local_restricted.enabled', 'fs_enabled', 'switch', { labelKey: 'settings.specsEnabled', descKey: undefined }), field('execution_specs.max_active_executions', 'max_active', 'number', { labelKey: 'settings.maxActive', min: 1, max: 128 }), field('execution_specs.state_dir', 'state_dir', 'text', { descKey: undefined }), field('execution_specs.runtime_dir', 'runtime_dir', 'text', { labelKey: 'settings.runtimeDir' })] },
  { scope: 'filesystem', title: 'config.filesystem', fields: [field('filesystem.enabled', 'fs_enabled', 'switch'), field('filesystem.allowed_directories', 'fs_dirs', 'paths', { descKey: 'settings.pathHelp' }), field('filesystem.max_upload_size', 'max_upload', 'bytes', { labelKey: 'settings.maxUpload', descKey: undefined })] },
  { scope: 'system', title: 'settings.listener', fields: [field('http.addr', 'listen_addr'), field('http.port', 'port', 'number', { min: 0, max: 65535 }), field('auth.admin_origin', 'admin_origin')] },
  { scope: 'system', title: 'nav.logs', advanced: true, fields: [field('log_file', 'log_file'), field('audit_log_file', 'audit_log')] },
  { scope: 'system', title: 'settings.identity', advanced: true, fields: [field('transport', 'transport'), field('auth.token_path', 'token_path')] },
]
export const fieldByPath = Object.fromEntries(sections.flatMap(section => section.fields.map(f => [f.path, f]))) as Record<string, Field>
// Older operation receipts still refer to these paths, but none is editable.
const historicalLabels: Record<string, string> = {
  'docker_execution.image': 'config.computer_image', 'docker_execution.auto_pull': 'config.auto_pull',
  'docker_execution.language_runtimes': 'config.lang_runtimes', 'docker_execution.ports': 'config.computer_ports',
}
export function fieldLabel(path: string): string {
  return fieldByPath[path]?.labelKey ?? historicalLabels[path] ?? (path === 'disabled_tools' ? 'nav.tools' : path === 'mode' ? 'config.mode' : path)
}
export const scopes: SettingsScope[] = ['computer', 'restricted', 'execution_specs', 'filesystem', 'system', 'mode', 'tools', 'mcp']
export function operationFailed(op?: SettingsOperation): boolean {
  if (!op || ['canceled', 'degraded', 'recovered_previous', 'superseded'].includes(op.status)) return false
  return ['failed', 'unavailable', 'interrupted', 'timed_out'].includes(op.status) || (op.units ?? []).some(u => !!u.error)
}
export function statusTone(status: string): 'success' | 'warning' | 'error' | 'info' | 'default' {
  if (status === 'applied') return 'success'
  if (['failed', 'unavailable', 'interrupted', 'timed_out'].includes(status)) return 'error'
  if (['pending', 'pending_restart', 'pending_cleanup', 'degraded', 'recovered_previous', 'superseded'].includes(status)) return 'warning'
  if (['preparing', 'draining', 'applying', 'switching', 'connecting', 'restarting'].includes(status)) return 'info'
  return 'default'
}
export type Values = Record<string, unknown>
export const clone = <T>(value: T): T => value === undefined ? value : JSON.parse(JSON.stringify(value)) as T
export function equal(a: unknown, b: unknown): boolean {
  if (a === b) return true
  if (!a || !b || typeof a !== 'object' || typeof b !== 'object' || Array.isArray(a) !== Array.isArray(b)) return false
  const x = a as Values, y = b as Values
  const keys = Object.keys(x)
  return keys.length === Object.keys(y).length && keys.every(k => Object.hasOwn(y, k) && equal(x[k], y[k]))
}
export function canonical(path: string, value: unknown): unknown {
  if (value != null) return value
  const kind = fieldByPath[path]?.kind
  if (path === 'disabled_tools' || ['paths', 'list', 'volumes'].includes(kind ?? '')) return []
  if (kind === 'env' || kind === 'hostPorts') return {}
  if (kind === 'switch') return false
  if (kind === 'number' || kind === 'bytes') return 0
  return ''
}
export function parseMcpUnit(key: string) {
  const split = key.lastIndexOf(':')
  if (!key.startsWith('mcp:') || split < 4) return undefined
  const part = key.slice(split + 1)
  if (['admission', 'connection', 'policy', 'reconnect'].includes(part)) return { name: key.slice(4, split), part }
}
export function serverMap(config: AppConfig | null | undefined): NonNullable<AppConfig['mcpServers']> {
  return Object.assign(Object.create(null), config?.mcpServers)
}