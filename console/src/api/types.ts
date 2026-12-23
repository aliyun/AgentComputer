// Mirrors internal/admin/dto.go. Kept hand-written rather than generated: the
// set is small, and the comments about which fields can be absent are worth more
// here than at the Go end.

export interface Tool {
  name: string
  description: string
  /** JSON Schema for the tool's parameters. `{}` when the tool takes none. */
  schema: JSONSchema
  disabled: boolean
}

export type MCPState =
  | 'connected'
  | 'connecting'
  | 'disconnected'
  | 'disabled'
  | 'not_applicable'
  | 'suspended'

export interface MCPStatus {
  name: string
  state: MCPState
  transport: 'stdio' | 'streamable-http'
  endpoint: string
  applicable: boolean
  associated: boolean
  containerId: string
  command: string
  version: string
  toolCount: number
  registered: number
  /** Tool names dropped because the name was already taken. */
  skipped: string[]
  lastError: string
  /** Pre-formatted by the server; empty unless connected. */
  uptime: string
  /** Pre-formatted; empty unless a retry is scheduled. */
  retryIn: string
  attempts: number
  enabled: boolean
  retrying: boolean
}

export interface ToolGroup {
  kind: 'builtin' | 'mcp'
  /** i18n key for built-in groups; empty for MCP groups. */
  titleKey: string
  title: string
  /** External server name; empty for built-in groups. */
  server: string
  /** Null for built-in groups, and for a server whose state nobody tracks. */
  status: MCPStatus | null
  tools: Tool[]
}

export interface ToolsPayload {
  total: number
  enabled: number
  canToggle: boolean
  /** True while a server is mid-connection, which is the console's cue to poll. */
  settling: boolean
  groups: ToolGroup[]
}

export interface MCPServersPayload {
  canAct: boolean
  settling: boolean
  servers: MCPStatus[]
}

export interface EngineInfo {
  version: string
  api_version: string
  os: string
  arch: string
  containers: number
  images: number
  /** Docker engine capacity, not the Agent Computer service host. */
  cpu_count: number
  memory_total_bytes: number
}

export interface ResourceSample {
  cpu_percent: number | null
  memory_used_bytes: number | null
  sampled_at: string | null
  /** Stable reason codes; never render unknown backend text. */
  cpu_unavailable_reason?: string
  memory_unavailable_reason?: string
}

export interface HostResources extends ResourceSample {
  memory_total_bytes: number | null
}

export interface ContainerResources extends ResourceSample {
  /** Absent means unreported; null means unlimited when CPU sampling is available. */
  cpu_limit_cores?: number | null
  /** Null means unlimited only when memory usage is available. */
  memory_limit_bytes: number | null
}

export interface Overview {
  status: string
  uptime: string
  mode: string
  transport: string
  version: string
  addr: string
  port: number
  token: string
  /** Absent unless a container runtime answered. */
  docker?: EngineInfo
  host?: HostResources
}

export interface ContainerInfo {
  id: string
  image: string
  status: string
  created_at: string
  last_used: string
  active: number
  resources?: ContainerResources
  reclaim?: {
    status: string
    before_bytes: number
    after_bytes: number
    swap_before_bytes: number
    swap_after_bytes: number
    duration_ms: number
    error?: string
  }
}

export interface LogsPayload {
  lines: string[]
  offset: number
}

export type LogType = 'service' | 'audit'

/* ---- Secrets: metadata only, never cache a write payload ---------------- */

export interface SecretInfo {
  id: string
  name: string
  description: string
  version: number
  created_at: string
  updated_at: string
  /** Opaque server token. Send verbatim, including quotes, as If-Match. */
  etag: string
}

export interface SecretsPayload {
  items: SecretInfo[]
}

export interface CreateSecretInput {
  name: string
  value: string
  description?: string
}

/** Description edits and value rotation deliberately have separate methods. */
export interface RotateSecretInput {
  value: string
}

/* ---- Configuration ----------------------------------------------------- */

export type Mode = 'docker' | 'local-restricted' | 'local'
export type ModeSupportReason =
  | 'platform_unavailable' | 'docker_not_installed' | 'docker_discovery_failed'
  | 'docker_unavailable' | 'docker_platform_unavailable' | 'confine_unavailable'
  | 'bwrap_unavailable' | 'bwrap_version_unsupported' | 'restricted_dependencies_unavailable' | 'isolation_probe_failed'
  | 'mode_support_unverified'
export interface ModeSupport { supported: boolean; reason?: string }
export type SettingsScope = 'computer' | 'restricted' | 'execution_specs' | 'filesystem' | 'system' | 'mode' | 'tools' | 'mcp'
export type Strategy = 'H' | 'R' | 'C' | 'M'
export interface SettingsField { path: string; scope: SettingsScope; strategy: Strategy; unit: string; sensitive?: boolean; readonly?: boolean }
export interface SettingsUnit {
  unit: string; source_revision: number; status: string; error?: string
  /** Stable code translated by the console instead of the server's English error text. */
  reason?: 'invalid_defaults'
  /** The rejected input; for mounts: rule, path and the path it collided with. */
  details?: { rule?: string; path?: string; conflicts?: string }
}
export interface SettingsBlockingMcp { server: string; reason: 'enabled' | 'pending_cleanup' | 'pending_disable' }
export interface SettingsPlan {
  base_revision: number
  source_revision?: number
  requires_confirmation?: boolean
  prepare_computer?: boolean
  changes: Array<Pick<SettingsField, 'path' | 'strategy' | 'unit' | 'sensitive'>>
  groups: Array<{
    key: string; units: string[]; strategy: Strategy; warnings: string[]; active: number; requires_confirmation: boolean
    required_dependencies?: string[]; affected_mcp?: string[]; blocking_mcp?: SettingsBlockingMcp[]; current_mode?: Mode; target_mode?: Mode; computer_state?: string
  }>
  confirmation: string
}
export type SettingsOperation = {
  operation_id: string; base_revision: number; target_revision: number
  status: string; created_at: string; updated_at: string
} & (
  | { details_archived: true; archived_kind: 'settings' | 'restart' | 'mcp_reconnect'; cancelable: false; plan?: never; units?: never; restart?: never; mcp_reconnect?: never }
  | { details_archived?: false; cancelable: boolean; plan: SettingsPlan; units: SettingsUnit[]
      restart?: { boot_id: string; result_boot_id?: string; listener_changed: boolean; admin_origin_changed: boolean; error_type?: string; message?: string }
      mcp_reconnect?: { server: string; error_type?: string } }
)
export interface ComputerHostPorts { playwright_mcp: number; cdp: number; novnc: number }
export interface ComputerServicePort {
  service: keyof ComputerHostPorts; name: string; protocol: string; container_port: number; default_host_port: number; host_ip: string
}
export interface ComputerTemplate {
  id: string; name: string; image: string; platform: string; ports: ComputerServicePort[]
  /** The image tag, not an immutable template version. */
  version: string
}
export interface LanguageInventory { status: 'pending' | 'verified' | 'stale' | 'failed'; languages: string[] }
export interface ComputerPreparationLayer {
  id: string; status: 'waiting' | 'downloading' | 'downloaded' | 'extracting' | 'complete' | 'cached'; current?: number; total?: number
}
export interface ComputerPreparation {
  id: string; revision: number; status: 'checking' | 'pulling' | 'verifying' | 'ready' | 'failed' | 'canceled'
  has_computer: boolean; error?: string; error_code?: 'inspectFailed' | 'pullFailed' | 'inspectTimeout' | 'pullTimeout'
  progress?: { completed_layers: number; observed_layers: number; layers?: ComputerPreparationLayer[] }
  apply_scope?: SettingsApplyScope
  confirmation?: string
}
export interface SettingsView {
  revision: number; boot_id: string; generation: number; desired: AppConfig; effective: AppConfig | null
  computer_templates?: ComputerTemplate[]; language_inventory?: LanguageInventory; computer_preparation?: ComputerPreparation
  desired_computer_mcp?: string[]; effective_computer_mcp?: string[]
  fields: SettingsField[]; units: SettingsUnit[]; operation?: SettingsOperation; drain_remaining?: number; storage_ready: boolean; schema_version: number
  restart_available?: boolean; recovery?: boolean; runtime?: ExecutionRuntime
}
export type SettingsApplyScope = 'computer' | 'restricted' | 'mode'
export type SettingsRequest = { base_revision: number; idempotency_key?: string; confirmation?: string } & (
  | { scope: SettingsScope; changes?: Record<string, unknown>; servers?: Record<string, MCPServerCfg | null>; default_servers?: string[]; apply: boolean; source_revision?: never; apply_scope?: never }
  | { scope: 'apply'; apply: true; apply_scope?: SettingsApplyScope; changes?: never; servers?: never; source_revision?: never }
  | { scope: 'restore'; source_revision: number; apply: false; changes?: never; servers?: never; apply_scope?: never }
)
export interface SettingsComputerPrepare { revision: number; idempotency_key: string; confirmation: string; apply_scope?: SettingsApplyScope }
export interface SettingsApply extends SettingsComputerPrepare { preparation_id?: string; confirm_rebuild?: boolean }
export interface SettingsRestart { revision: number; boot_id: string; idempotency_key: string }
export interface SettingsMcpReconnectTarget { base_revision: number; server: string }
export interface SettingsMcpReconnect extends SettingsMcpReconnectTarget { idempotency_key: string; confirmation: string }
export interface ExecutionRuntime {
  /** Mode selection support, independent of current runtime readiness. Absent means unverified. */
  mode_support?: Record<Mode, ModeSupport>
  host_identity?: string; interpreters?: Record<string, string>; confine_available?: boolean; bwrap_available?: boolean
  computer_available?: boolean; computer_exists?: boolean; computer_unavailable_reason?: string
  restricted_available?: boolean; restricted_unavailable_reason?: string
  execution_specs_enabled?: boolean; execution_specs_available?: boolean; execution_specs_unavailable_reason?: string
  execution_specs_active?: number; execution_specs_residue?: number; execution_specs_occupied?: number
  execution_specs_maximum?: number; execution_specs_filtered_paths?: number
}
export interface ExecutionCapabilities {
  specTypes: Record<string, {
    enabled: boolean; available: boolean; unavailableReason: string | null; languages: string[]; limits: Record<string, number>
    diagnostics?: Record<string, unknown>
    defaults?: { filesystem: { readOnly: string[]; readWrite: string[]; hidden: string[] }; network: { mode: string } }
  }>
}
export interface ExecutionFeatures {
  mode: Mode
  features: Record<string, { supported: boolean; enabled: boolean }>
  limits?: {
    shell?: { default_timeout_seconds: number; max_timeout_seconds: number }
    code?: { default_timeout_seconds: number; max_timeout_seconds: number }
  }
}
export interface ExecutionLanguages { mode: Mode; languages: string[] | null }

export interface VolumeMountConfig {
  host_path: string
  container_path: string
  readonly: boolean
}

export interface MCPServerCfg {
  transport: 'stdio' | 'streamable-http'
  url?: string
  bearer_token_file?: string
  modes?: Array<'docker' | 'local' | 'local-restricted'>
  command?: string
  args?: string[]
  env?: Record<string, string>
  /** Unset means enabled; see the Go comment on the pointer. */
  enabled?: boolean
  call_timeout?: string
  init_timeout?: string
  health_interval?: string
}

export interface AppConfig {
  transport?: string
  mode?: string
  log_file?: string
  audit_log_file?: string
  http?: { port?: number; addr?: string }
  auth?: { token_path?: string; admin_origin?: string }
  docker_execution?: {
    image?: string
    volumes?: VolumeMountConfig[]
    memory?: string
    cpus?: string
    network?: string
    idle_timeout?: string
    state_dir?: string
    template_id?: string
    /** The saved official image tag. */
    template_version?: string
    host_ports?: ComputerHostPorts
    env?: Record<string, string>
  }
  restricted_execution?: {
    binary_path?: string
    bwrap_path?: string
    network?: string
    readonly_paths?: string[]
    writable_paths?: string[]
    hidden_paths?: string[]
  }
  filesystem?: {
    enabled?: boolean
    allowed_directories?: string[]
    max_upload_size?: number
  }
  execution_specs?: { local_restricted?: { enabled?: boolean }; max_active_executions?: number; state_dir?: string; runtime_dir?: string }
  mcpServers?: Record<string, MCPServerCfg>
  disabled_tools?: string[]
  [key: string]: unknown
}

/* ---- Public REST API, as the API debug page sends and receives it ------- */

export interface ExecResponse {
  stdout: string
  stderr: string
  /** The command's own status. It arrives with HTTP 200, so a non-zero value is not a failed call. */
  exit_code: number
}

export interface FileResponse<T = unknown> {
  success: boolean
  message?: string
  data?: T
}

/* ---- JSON Schema ------------------------------------------------------- */

export interface JSONSchema {
  type?: string | string[]
  description?: string
  properties?: Record<string, JSONSchema>
  required?: string[]
  items?: JSONSchema
  enum?: unknown[]
  default?: unknown
  [key: string]: unknown
}
