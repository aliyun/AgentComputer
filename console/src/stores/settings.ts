import { computed, reactive, ref, shallowRef, watch } from 'vue'
import { api, safeModeSupportReason, SettingsError } from '@/api/client'
import type { ComputerPreparation, Mode, ModeSupportReason, MCPServerCfg, SettingsBlockingMcp, SettingsComputerPrepare, SettingsMcpReconnectTarget, SettingsApplyScope, SettingsOperation, SettingsPlan, SettingsRequest, SettingsScope, SettingsView } from '@/api/types'
import { canonical, clone, equal, fieldByPath, parseMcpUnit, scopes, serverMap, type Values } from '@/config/schema'
import { getPath } from '@/config/path'
import { authed, confirmAuthSession } from './auth'

export const settings = shallowRef<SettingsView>()
const lastOperation = shallowRef<SettingsOperation>()
const cancelRequested = ref<string>()
export const operation = computed(() => {
  const op = lastOperation.value
  return op?.cancelable && op.operation_id === cancelRequested.value ? { ...op, cancelable: false } : op
})
export const pollError = ref(false)
type WriteScope = SettingsRequest['scope'] | 'restart' | 'mcp_reconnect'
export interface SettingsReceipt { scope: WriteScope; apply: boolean; operation: SettingsOperation }
export const receipts = reactive<Partial<Record<WriteScope, SettingsReceipt>>>({})
export const busy = ref<WriteScope | 'cancel'>()
type Problem = { code: string; scope: string; field?: string; status?: number; blockingMcp?: SettingsBlockingMcp[]; details?: Record<string, string> }
export const problem = ref<Problem>()
const fieldProblems = reactive<Partial<Record<SettingsScope, Problem>>>({})
export const groupProblem = (scope: SettingsScope) => fieldProblems[scope]
export const review = shallowRef<{ plan: SettingsPlan; request: SettingsRequest | (SettingsMcpReconnectTarget & { scope: 'mcp_reconnect' }); notes: string[]; comparisons?: Record<string, { before: unknown; after: unknown }>; trigger?: HTMLElement; resolve: (ok: boolean) => void }>()
const uncertain = shallowRef<{ scope: WriteScope; apply?: boolean; send: () => Promise<SettingsOperation>; done?: (op: SettingsOperation) => void }>()
export const computerPreparation = shallowRef<ComputerPreparation>()
type PreparationTarget = { id: string; revision: number; boot: string; scope?: SettingsApplyScope }
const preparationTarget = shallowRef<PreparationTarget>()
export const preparationIssue = ref<'unavailable' | 'cancelFailed' | 'startFailed'>()
export const cancelingPreparation = ref(false)
type PreparationApproval = { id: string; rebuild: boolean }
export const preparationDialog = shallowRef<{ id?: string; revision: number; boot: string; changes: SettingsPlan['changes']; trigger?: HTMLElement; resolve: (approval?: PreparationApproval) => void }>()
export const dialogPreparation = computed(() => preparationDialog.value?.id && preparationDialog.value.id === computerPreparation.value?.id ? computerPreparation.value : undefined)
export const preparationIsCurrent = computed(() => {
  const dialog = preparationDialog.value
  return !!dialog && dialog.revision === settings.value?.revision && dialog.boot === settings.value?.boot_id &&
    (!dialog.id || dialog.id === computerPreparation.value?.id) && editable.value && !active.value
})
const ignoredPreparations = new Set<string>()
const preparationStorage = 'agentcomputer.settings.computer-preparation'
export const isLivePreparation = (prep?: ComputerPreparation) => !!prep && ['checking', 'pulling', 'verifying', 'ready'].includes(prep.status)
export const retryPending = computed(() => !!uncertain.value)
export const retryScope = computed(() => uncertain.value?.scope)
export const mcpDraftDirty = ref(false)
export const mcpDefaults = shallowRef<{ revision: number; servers: Record<string, MCPServerCfg | null> }>()
export const revisionConflict = reactive(new Set<SettingsScope>())

export function discardMcpDefaults() {
  mcpDefaults.value = undefined
  revisionConflict.delete('mcp')
}

interface Draft { revision: number; boot: string; values: Values; toolBase?: string[] }
const drafts = reactive<Partial<Record<SettingsScope, Draft>>>({})
const fields = (scope: SettingsScope) => settings.value?.fields.filter(f => f.scope === scope && !f.readonly) ?? []
const saved = (path: string) => canonical(path, getPath(settings.value?.desired, path))
const toolsPath = 'disabled_tools'
export function value(scope: SettingsScope, path: string): unknown {
  const d = drafts[scope]
  if (!d || !Object.hasOwn(d.values, path)) return saved(path)
  if (path !== toolsPath || !d.toolBase) return d.values[path]
  const latest = saved(path) as string[]
  const initial = new Set(d.toolBase), draft = new Set(d.values[path] as string[]), current = new Set(latest)
  return [...latest.filter(name => !initial.has(name) || draft.has(name)), ...[...draft].filter(name => !initial.has(name) && !current.has(name))]
}
export function setValue(scope: SettingsScope, path: string, next: unknown) {
  const view = settings.value
  if (!view || !fields(scope).some(f => f.path === path)) return
  const d = drafts[scope] ?? (drafts[scope] = { revision: view.revision, boot: view.boot_id, values: {} })
  const baseline = saved(path)
  if (path === toolsPath) d.toolBase = clone(baseline as string[])
  if (equal(next, baseline)) delete d.values[path]
  else d.values[path] = next
  if (!Object.keys(d.values).length) discard(scope)
  if (fieldProblems[scope]?.field === path || !fieldProblems[scope]?.field) delete fieldProblems[scope]
  if (problem.value?.scope === scope && problem.value.status === 422 && (!problem.value.field || problem.value.field === path)) problem.value = undefined
}
export function discard(scope: SettingsScope) {
  delete drafts[scope]
  delete fieldProblems[scope]
  revisionConflict.delete(scope)
  if (problem.value?.scope === scope && !retryPending.value) problem.value = undefined
}
export function dirtyCount(scope: SettingsScope) { return Object.keys(drafts[scope]?.values ?? {}).length }
export const anyDirty = computed(() => scopes.some(s => dirtyCount(s)) || mcpDraftDirty.value || !!Object.keys(mcpDefaults.value?.servers ?? {}).length || retryPending.value)
export const stale = (scope: SettingsScope) => {
  const draft = drafts[scope]
  return revisionConflict.has(scope) || !!draft && (draft.revision !== settings.value?.revision || draft.boot !== settings.value?.boot_id)
}
export const active = computed(() => {
  const op = lastOperation.value
  return !!op && (op.cancelable || ['preparing', 'draining', 'applying', 'switching', 'connecting', 'restarting'].includes(op.status))
})
export const editable = computed(() => !!settings.value?.storage_ready && !pollError.value)
export function modeSupport(mode: Mode): { supported: boolean; reason?: ModeSupportReason } {
  const support = !pollError.value ? settings.value?.runtime?.mode_support?.[mode] : undefined
  if (support?.supported === true) return { supported: true }
  return { supported: false, reason: safeModeSupportReason(support?.supported === false ? support.reason : undefined) }
}
export const pending = computed(() => {
  const view = settings.value
  if (!view) return []
  const units = new Set<string>()
  if (view.effective) {
    for (const f of view.fields) if (!f.readonly && !equal(saved(f.path), canonical(f.path, getPath(view.effective, f.path)))) units.add(f.unit)
    const target = serverMap(view.desired), runtime = serverMap(view.effective)
    for (const key of new Set([...Object.keys(target), ...Object.keys(runtime)])) {
      if (!equal(target[key], runtime[key])) {
        const keys = view.units.filter(u => parseMcpUnit(u.unit)?.name === key && u.status !== 'applied')
        for (const u of keys) units.add(u.unit)
        if (!keys.length) units.add(`mcp:${key}:connection`)
      }
    }
  }
  for (const u of view.units) {
    // Admission can still need an explicit disable after definitions converge.
    if (u.status === 'pending' && parseMcpUnit(u.unit)?.part === 'admission') units.add(u.unit)
    if (u.unit !== 'identity' && ['pending_cleanup', 'pending_restart', 'failed', 'unavailable', 'interrupted', 'canceled', 'degraded', 'recovered_previous'].includes(u.status)) units.add(u.unit)
  }
  return [...units]
})
export const canApplySaved = computed(() => {
  const cleanup = new Set(settings.value?.units.filter(u => u.status === 'pending_cleanup').map(u => u.unit))
  return pending.value.some(unit => !cleanup.has(unit))
})
// Only the current projection can authorize a restart, not an older operation.
export const canRestart = computed(() => settings.value?.units.some(u => u.status === 'pending_restart'))
export const needsRestart = computed(() => canRestart.value || settings.value?.fields.some(f => f.strategy === 'C' && pending.value.includes(f.unit)))
export function rollbackValues(scope: SettingsScope): Values {
  const effective = settings.value?.effective
  if (!effective) return {}
  return Object.fromEntries(fields(scope).flatMap(f => {
    const next = canonical(f.path, getPath(effective, f.path))
    return equal(next, saved(f.path)) ? [] : [[f.path, next]]
  }))
}
export const computerMcpAssociations = computed(() => new Set([
  ...(settings.value?.desired_computer_mcp ?? []), ...(settings.value?.effective_computer_mcp ?? []),
]))

export function rebaseMcpDefinition(initial: MCPServerCfg, draft: MCPServerCfg, latest?: MCPServerCfg) {
  type Key = keyof MCPServerCfg
  const connection: Key[] = ['transport', 'command', 'args', 'env', 'url', 'bearer_token_file']
  const keys = new Set([...Object.keys(initial), ...Object.keys(draft), ...Object.keys(latest ?? {})] as Key[])
  const changed = (key: Key) => !equal(initial[key], draft[key])
  if (!latest) return { definition: draft, conflicts: [] as Key[] }
  // Do not mix transport parameters or silently pair a new endpoint with a
  // token file the operator did not see for that endpoint.
  const keepDraftConnection = changed('transport') || (initial.transport !== latest.transport && connection.some(changed))
  const endpoint: Key[] = ['url', 'bearer_token_file']
  const keepDraftEndpoint = endpoint.some(changed)
  const conflicts: Key[] = []
  const definition = { ...latest }
  for (const key of keys) {
    if (!changed(key) && !(keepDraftConnection && connection.includes(key)) && !(keepDraftEndpoint && endpoint.includes(key))) continue
    if (!equal(initial[key], latest[key]) && !equal(draft[key], latest[key])) conflicts.push(key)
    if (Object.hasOwn(draft, key)) Object.assign(definition, { [key]: draft[key] })
    else delete definition[key]
  }
  return { definition, conflicts }
}

function recordOperation(op?: SettingsOperation) {
  for (const receipt of Object.values(receipts)) {
    if (op && receipt?.operation.operation_id === op.operation_id) receipt.operation = op
  }
  lastOperation.value = op
  if (!op?.cancelable || op.operation_id !== cancelRequested.value) cancelRequested.value = undefined
}
let epoch = 0
let refreshID = 0
watch(authed, yes => {
  if (yes) return
  epoch++
  settings.value = problem.value = uncertain.value = undefined
  for (const scope of Object.keys(receipts) as WriteScope[]) delete receipts[scope]
  recordOperation()
  busy.value = undefined
  pollError.value = false
  answerReview(false)
  answerPreparation()
  computerPreparation.value = preparationTarget.value = preparationIssue.value = undefined
  cancelingPreparation.value = false
  ignoredPreparations.clear()
  persistPreparation(undefined)
  scopes.forEach(discard)
  mcpDraftDirty.value = false
  discardMcpDefaults()
}, { flush: 'sync' })

export async function refreshSettings(pollOperation = false) {
  if (!authed.value) return false
  const session = epoch, current = ++refreshID
  try {
    const data = await api.settings()
    if (session !== epoch || current !== refreshID) return false
    if (!Array.isArray(data.fields) || !Array.isArray(data.units) || !data.desired || typeof data.revision !== 'number') throw new Error('invalid settings view')
    if (settings.value?.boot_id === data.boot_id && data.revision < settings.value.revision) return false
    confirmAuthSession()
    const previousBoot = settings.value?.boot_id
    settings.value = data
    if (previousBoot && previousBoot !== data.boot_id) {
      answerPreparation()
      computerPreparation.value = preparationTarget.value = preparationIssue.value = undefined
      persistPreparation(undefined)
    }
    const discovered = data.computer_preparation
    if (discovered && discovered.revision === data.revision && !ignoredPreparations.has(discovered.id) && discovered.id !== computerPreparation.value?.id) {
      computerPreparation.value = discovered
      restorePreparationTarget(discovered, data.boot_id)
      preparationIssue.value = undefined
    }
    if (data.operation || !busy.value) recordOperation(data.operation)
    pollError.value = false
    if (pollOperation && data.operation && (active.value || data.operation.status === 'pending_restart')) {
      const op = await api.settingsOperation(data.operation.operation_id)
      // The operation row can still hold its initial (non-cancelable) state
      // before the worker persists its first phase. Never replace a newer view.
      if (session === epoch && current === refreshID && operation.value?.operation_id === op.operation_id && Date.parse(op.updated_at) > Date.parse(data.operation.updated_at)) recordOperation(op)
    }
    return true
  } catch {
    if (session === epoch && current === refreshID) pollError.value = true
    return false
  }
}

function reviewTrigger() {
  if (typeof document === 'undefined') return undefined
  const current = document.activeElement
  return current instanceof HTMLElement && current !== document.body ? current : undefined
}

export function answerReview(ok: boolean) {
  const current = review.value
  review.value = undefined
  current?.resolve(ok)
}
function persistPreparation(target: typeof preparationTarget.value) {
  try {
    if (target) sessionStorage.setItem(preparationStorage, JSON.stringify(target))
    else sessionStorage.removeItem(preparationStorage)
  } catch { /* Storage is not required for the preparation itself. */ }
}
function restorePreparationTarget(prep: ComputerPreparation, boot: string) {
  preparationTarget.value = undefined
  if (Object.hasOwn(prep, 'apply_scope') || prep.confirmation) {
    preparationTarget.value = { id: prep.id, revision: prep.revision, boot, scope: prep.apply_scope || undefined }
    return
  }
  try {
    const stored = JSON.parse(sessionStorage.getItem(preparationStorage) ?? 'null') as PreparationTarget | null
    if (stored?.id === prep.id && stored?.revision === prep.revision && stored?.boot === boot &&
      (stored.scope === undefined || ['computer', 'mode', 'restricted'].includes(stored.scope))) preparationTarget.value = stored
  } catch { /* A preparation without an identified scope cannot authorize apply. */ }
}
export const canResumePreparation = computed(() => preparationTarget.value?.id === computerPreparation.value?.id &&
  !!computerPreparation.value && computerPreparation.value.revision === settings.value?.revision && isLivePreparation(computerPreparation.value))
export function resumeComputerPreparation() {
  const target = preparationTarget.value
  if (!target || !canResumePreparation.value) return
  return submit('apply', { apply: true, applyScope: target.scope, base: target.revision, resumeID: target.id })
}
export async function pollComputerPreparation() {
  const prep = computerPreparation.value, session = epoch
  if (!prep || !isLivePreparation(prep) || cancelingPreparation.value || prep.revision !== settings.value?.revision || !editable.value) return
  try {
    const latest = await api.computerPreparation(prep.id)
    if (session !== epoch || computerPreparation.value !== prep || cancelingPreparation.value) return
    if (latest?.id !== prep.id || latest.revision !== prep.revision) throw new SettingsError(502, 'invalid_response')
    computerPreparation.value = latest
    preparationIssue.value = undefined
  } catch (err) {
    if (session !== epoch || computerPreparation.value !== prep || cancelingPreparation.value) return
    preparationIssue.value = 'unavailable'
    if (err instanceof SettingsError && [404, 410].includes(err.status)) {
      ignoredPreparations.add(prep.id)
      computerPreparation.value = preparationTarget.value = undefined
      persistPreparation(undefined)
    }
  }
}
export function answerPreparation(confirmRebuild?: boolean) {
  const dialog = preparationDialog.value
  const prep = dialogPreparation.value
  if (confirmRebuild !== undefined && (!dialog || !prep || prep.status !== 'ready' || !preparationIsCurrent.value || preparationIssue.value || cancelingPreparation.value || (prep.has_computer && !confirmRebuild))) return
  preparationDialog.value = undefined
  dialog?.resolve(confirmRebuild === undefined || !prep ? undefined : { id: prep.id, rebuild: confirmRebuild })
}
function forgetPreparation(id: string) {
  ignoredPreparations.add(id)
  if (computerPreparation.value?.id !== id) return
  computerPreparation.value = preparationTarget.value = preparationIssue.value = undefined
  persistPreparation(undefined)
}
async function stageComputerPreparation(body: SettingsComputerPrepare, changes: SettingsPlan['changes'], boot: string, session: number, trigger?: HTMLElement) {
  const existing = computerPreparation.value, target = preparationTarget.value
  let resolve!: (approval?: PreparationApproval) => void
  const result = new Promise<PreparationApproval | undefined>(complete => { resolve = complete })
  const dialog = { revision: body.revision, boot, changes, trigger, resolve }
  preparationIssue.value = undefined
  preparationDialog.value = dialog
  if (existing && target?.id === existing.id && target.boot === boot && target.revision === body.revision && target.scope === body.apply_scope && isLivePreparation(existing)) {
    preparationDialog.value = { ...dialog, id: existing.id }
    await pollComputerPreparation()
  } else {
    try {
      const prep = await api.prepareComputer(body)
      if (session !== epoch || settings.value?.boot_id !== boot || settings.value.revision !== body.revision) {
        if (preparationDialog.value === dialog) answerPreparation()
        return
      }
      if (!prep?.id || prep.revision !== body.revision || typeof prep.has_computer !== 'boolean') throw new SettingsError(502, 'invalid_response')
      computerPreparation.value = prep
      preparationTarget.value = { id: prep.id, revision: prep.revision, boot, scope: body.apply_scope }
      persistPreparation(preparationTarget.value)
      if (preparationDialog.value === dialog) preparationDialog.value = { ...dialog, id: prep.id }
    } catch (err) {
      if (session === epoch && preparationDialog.value === dialog) {
        preparationIssue.value = 'startFailed'
        if (err instanceof SettingsError && err.status === 409) await refreshSettings()
      }
    }
  }
  return result
}
export async function cancelComputerPreparation() {
  const prep = computerPreparation.value, session = epoch
  if (!prep || !isLivePreparation(prep) || cancelingPreparation.value || !editable.value || active.value || (!preparationDialog.value && busy.value)) return
  preparationIssue.value = undefined
  cancelingPreparation.value = true
  try {
    const result = await api.cancelComputerPreparation(prep.id)
    if (session !== epoch || computerPreparation.value?.id !== prep.id) return
    if (result?.id !== prep.id || result.revision !== prep.revision || result.status !== 'canceled') throw new SettingsError(502, 'invalid_response')
    computerPreparation.value = result
    preparationTarget.value = undefined
    persistPreparation(undefined)
  } catch {
    if (session === epoch && computerPreparation.value?.id === prep.id) preparationIssue.value = 'cancelFailed'
  } finally { if (session === epoch) cancelingPreparation.value = false }
}
export function captureError(err: unknown, scope: string) {
  if (err instanceof SettingsError && err.unauthorized) return
  const e = err instanceof SettingsError ? err : undefined
  const code = e?.outcomeUnknown && scope !== 'cancel' ? 'uncertain'
    : e?.errorType === 'mode_unavailable' ? `reason.${safeModeSupportReason(e.reason)}`
    : e?.errorType || (e?.status === 409 ? 'conflict' : 'requestFailed')
  const issue = { code, scope, field: e?.field, status: e?.status, blockingMcp: e?.blockingMcp, ...(e?.details ? { details: e.details } : {}) }
  problem.value = issue
  if (e?.status === 422 && scopes.includes(scope as SettingsScope)) fieldProblems[scope as SettingsScope] = issue
  if (e?.operationID) {
    const session = epoch, view = settings.value
    void api.settingsOperation(e.operationID).then(op => {
      if (epoch === session && settings.value === view) recordOperation(op)
    }, () => {})
  }
}
function idempotencyKey(): string {
  return Array.from(crypto.getRandomValues(new Uint8Array(16)), b => b.toString(16).padStart(2, '0')).join('')
}

async function sendWrite(write: NonNullable<typeof uncertain.value>, session: number): Promise<boolean> {
  try {
    const op = await write.send()
    if (session !== epoch) return false
    uncertain.value = undefined
    receipts[write.scope === 'mcp_reconnect' ? 'mcp' : write.scope] = { scope: write.scope, apply: write.apply ?? write.scope !== 'restore', operation: op }
    recordOperation(op)
    write.done?.(op)
    await refreshSettings()
    return session === epoch
  } catch (err) {
    if (session !== epoch) return false
    if (err instanceof SettingsError && err.outcomeUnknown) uncertain.value = write
    else uncertain.value = undefined
    captureError(err, write.scope)
    await reconcileError(err, write.scope)
    return false
  }
}
async function reconcileError(err: unknown, scope: WriteScope) {
  if (err instanceof SettingsError && err.status === 409) {
    if (scope !== 'apply' && scope !== 'restart' && scope !== 'restore' && scope !== 'mcp_reconnect' && (err.errorType === 'revision_conflict' || !err.errorType)) revisionConflict.add(scope)
    await refreshSettings()
  }
}
export async function retryWrite() {
  if (!uncertain.value || busy.value) return
  busy.value = uncertain.value.scope
  problem.value = undefined
  const session = epoch
  try { await sendWrite(uncertain.value, session) } finally { if (session === epoch) busy.value = undefined }
}

type SubmissionResult = { notes?: string[]; done?: (op: SettingsOperation) => void; guard?: () => boolean }
type DraftSubmission = SubmissionResult & { changes?: Values; servers?: Record<string, MCPServerCfg | null>; defaultServers?: string[]; base?: number; apply: boolean }
export async function submit(...[scope, input]: [SettingsScope, DraftSubmission] | ['apply', SubmissionResult & { apply: true; applyScope?: SettingsApplyScope; base?: number; resumeID?: string }] | ['restore', { sourceRevision: number }]): Promise<boolean> {
  if (!settings.value || !editable.value || busy.value || active.value || retryPending.value) return false
  const session = epoch, boot = settings.value.boot_id
  const isGroup = scope !== 'apply' && scope !== 'restore'
  function currentBase(revision: number) {
    const code = settings.value?.boot_id !== boot ? 'boot_conflict' : settings.value?.revision !== revision ? 'revision_conflict' : undefined
    if (!code) return true
    if (isGroup) revisionConflict.add(scope)
    problem.value = { scope, code }
    return false
  }
  let request: SettingsRequest
  if (scope === 'restore') {
    if (!Number.isSafeInteger(input.sourceRevision) || input.sourceRevision < 1 || input.sourceRevision >= settings.value.revision) {
      problem.value = { scope, code: 'invalid_source_revision' }
      return false
    }
    request = { scope, source_revision: input.sourceRevision, base_revision: settings.value.revision, apply: false }
  } else if (scope === 'apply') {
    request = { scope, base_revision: input.base ?? settings.value.revision, apply: true, apply_scope: input.applyScope }
  } else {
    const changes = Object.fromEntries(fields(scope).flatMap(f => {
      const source = input.changes ?? drafts[scope]?.values ?? {}
      return Object.hasOwn(source, f.path) ? [[f.path, input.changes ? source[f.path] : value(scope, f.path)]] : []
    }))
    const servers = scope === 'mcp' ? input.servers : undefined
    request = clone({ base_revision: input.base ?? settings.value.revision, scope, changes, servers, default_servers: scope === 'mcp' ? input.defaultServers : undefined, apply: input.apply })
    if (!Object.keys(changes).length && !Object.keys(servers ?? {}).length) return false
  }
  const guarded = () => scope === 'restore' || !input.guard || input.guard()
  if (!currentBase(request.base_revision) || !guarded()) return false
  const trigger = reviewTrigger()
  busy.value = scope
  problem.value = undefined
  if (isGroup) delete fieldProblems[scope]
  const valid = (req: SettingsRequest) => session === epoch && currentBase(req.base_revision) && guarded()
  const done = scope === 'restore' ? undefined : input.done
  async function reviewPlan(req: SettingsRequest, plan: SettingsPlan, extra: string[] = []) {
    const blockingMcp = plan.groups.flatMap(group => group.blocking_mcp ?? [])
    const notes = [...(scope === 'restore' ? [] : input.notes ?? []), ...extra]
    if (blockingMcp.length && !req.apply) notes.push('mcpModeSaveOnly')
    if (isGroup && stale(scope)) notes.push('rebase')
    const includesComputer = req.scope === 'computer' || req.apply_scope === 'computer' || plan.groups.some(group => group.units.includes('computer_creation'))
    if (includesComputer && plan.changes.some(change => change.path.startsWith('mcpServers.'))) notes.push('linked')
    if (blockingMcp.length || ['restore', 'apply', 'mode'].includes(req.scope) || plan.requires_confirmation || notes.length || (req.apply && (plan.prepare_computer || plan.groups.some(g => g.requires_confirmation)))) {
      const comparisons = Object.fromEntries(plan.changes.flatMap(change => {
        const view = settings.value
        const mcp = typeof change.unit === 'string' ? parseMcpUnit(change.unit) : undefined
        if (req.scope === 'apply' && mcp?.part === 'connection' && view?.desired_computer_mcp?.includes(mcp.name) && view.effective_computer_mcp?.includes(mcp.name)) {
          // Only show the public loopback URL of a verified Computer association.
          // The linked definition, token path and unrelated endpoints stay masked.
          const before = view.effective?.mcpServers?.[mcp.name]?.url, after = view.desired.mcpServers?.[mcp.name]?.url
          const localEndpoint = /^http:\/\/127\.0\.0\.1:\d{1,5}\/mcp$/
          if (before && after && before !== after && localEndpoint.test(before) && localEndpoint.test(after)) return [[change.path, { before, after }]]
        }
        const meta = view?.fields.find(f => f.path === change.path)
        if (req.scope === 'restore' || change.sensitive || !meta || meta.sensitive || change.path.startsWith('mcpServers.')) return []
        const before = getPath(req.scope === 'apply' ? settings.value?.effective : settings.value?.desired, change.path)
        const after = req.scope === 'apply' ? getPath(settings.value?.desired, change.path) : req.changes?.[change.path]
        return after === undefined ? [] : [[change.path, { before: clone(before), after: clone(after) }]]
      }))
      if (!await new Promise<boolean>(resolve => { review.value = { plan, request: req, notes: [...new Set(notes)], comparisons, trigger, resolve } })) return false
    }
    if (!valid(req)) return false
    if (req.apply && blockingMcp.length) throw new SettingsError(409, 'mcp_mode_blocked', 'mode', undefined, false, blockingMcp)
    return true
  }
  try {
    let plan = await api.previewSettings(request)
    // Support can change without a settings revision while preview/review awaits.
    if (!valid(request)) return false
    if (request.scope === 'restore' && (plan.base_revision !== request.base_revision || plan.source_revision !== request.source_revision || !plan.requires_confirmation || !plan.confirmation)) {
      throw new SettingsError(502, 'invalid_response')
    }
    const stagedDraft = request.apply && plan.prepare_computer && request.scope !== 'apply'
    if (stagedDraft) {
      if (scope !== 'computer' && scope !== 'mode' && scope !== 'restricted') throw new SettingsError(422, 'invalid_scope')
      const saveOnly = { ...request, apply: false } as SettingsRequest
      const savePlan = await api.previewSettings(saveOnly)
      if (!valid(saveOnly) || !await reviewPlan(saveOnly, savePlan, ['computerSaveBeforePrepare'])) return false
      let savedResult: SettingsOperation | undefined
      const confirmed = { ...saveOnly, idempotency_key: idempotencyKey(), confirmation: savePlan.confirmation }
      const saved = await sendWrite({ scope, apply: false, send: () => api.saveSettings(confirmed), done: op => { savedResult = op; done?.(op) } }, session)
      if (!saved || !savedResult) return false
      request = { scope: 'apply', base_revision: savedResult.target_revision, apply: true, apply_scope: scope }
      if (!valid(request)) return false
      plan = await api.previewSettings(request)
      if (!valid(request)) return false
    }
    const resumeID = scope === 'apply' ? input.resumeID : undefined
    if (resumeID && (!plan.prepare_computer || resumeID !== computerPreparation.value?.id || !canResumePreparation.value)) throw new SettingsError(409, 'preparation_changed')
    if (!await reviewPlan(request, plan)) return false
    if (resumeID && (resumeID !== computerPreparation.value?.id || !canResumePreparation.value)) throw new SettingsError(409, 'preparation_changed')
    const key = idempotencyKey()
    if (request.scope === 'apply') {
      const apply = { revision: request.base_revision, idempotency_key: key, confirmation: plan.confirmation, apply_scope: request.apply_scope }
      if (!plan.prepare_computer) return await sendWrite({ scope: 'apply', apply: true, send: () => api.applySettings(apply), done: stagedDraft ? undefined : done }, session)
      if (!apply.confirmation || plan.base_revision !== apply.revision) throw new SettingsError(502, 'invalid_response')
      const approval = await stageComputerPreparation(apply, plan.changes, boot, session, trigger)
      if (approval === undefined || !valid(request)) return false
      const prep = computerPreparation.value
      if (!prep || prep.id !== approval.id || prep.id !== preparationTarget.value?.id || prep.status !== 'ready' || prep.revision !== apply.revision || (prep.has_computer && !approval.rebuild)) return false
      const prepared = { ...apply, confirmation: prep.confirmation ?? apply.confirmation, idempotency_key: idempotencyKey(), preparation_id: prep.id, confirm_rebuild: prep.has_computer && approval.rebuild }
      const result = await sendWrite({ scope: 'apply', apply: true, send: () => api.applySettings(prepared), done: op => { forgetPreparation(prep.id); if (!stagedDraft) done?.(op) } }, session)
      if (!result && (problem.value as Problem | undefined)?.status === 409) forgetPreparation(prep.id)
      return result
    }
    const confirmed = { ...request, idempotency_key: key, confirmation: plan.confirmation }
    const saved = await sendWrite({ scope, apply: request.apply, send: () => api.saveSettings(confirmed), done }, session)
    const blockingMcp = plan.groups.flatMap(group => group.blocking_mcp ?? [])
    if (saved && blockingMcp.length && !request.apply) problem.value = { scope, code: 'mcpModeSaveOnly', blockingMcp }
    return saved
  } catch (err) {
    if (session !== epoch) return false
    captureError(err, scope)
    await reconcileError(err, scope)
    return false
  } finally {
    if (session === epoch) busy.value = undefined
  }
}

export async function reconnectMcp(server: string, done?: () => void) {
  const view = settings.value
  if (!view || view.recovery || !editable.value || busy.value || active.value || retryPending.value) return false
  const session = epoch, scope = 'mcp_reconnect', boot = view.boot_id
  const target: SettingsMcpReconnectTarget = { base_revision: view.revision, server }
  function currentBase() {
    const code = settings.value?.boot_id !== boot ? 'boot_conflict' : settings.value?.revision !== target.base_revision ? 'revision_conflict' : undefined
    if (!code) return true
    problem.value = { scope, code }
    return false
  }
  const trigger = reviewTrigger()
  busy.value = scope
  problem.value = undefined
  try {
    const plan = await api.previewMcpReconnect(target)
    if (session !== epoch || !currentBase()) return false
    if (plan.base_revision !== target.base_revision || !plan.requires_confirmation || !plan.confirmation || plan.changes?.length !== 0 ||
      plan.groups?.length !== 1 || plan.groups[0].units?.length !== 1 || plan.groups[0].units[0] !== `mcp:${server}:reconnect`) {
      throw new SettingsError(502, 'invalid_response')
    }
    if (!await new Promise<boolean>(resolve => { review.value = { plan, request: { ...target, scope }, notes: [], trigger, resolve } })) return false
    if (session !== epoch || !currentBase()) return false
    const body = { ...target, confirmation: plan.confirmation, idempotency_key: idempotencyKey() }
    return await sendWrite({ scope, send: () => api.reconnectMcp(body), done }, session)
  } catch (err) {
    if (session !== epoch) return false
    captureError(err, scope)
    await reconcileError(err, scope)
    return false
  } finally {
    if (session === epoch) busy.value = undefined
  }
}

export async function restartSettings(expected: { revision: number; boot_id: string }) {
  const view = settings.value
  if (!view?.restart_available || !canRestart.value || !editable.value || busy.value || active.value || retryPending.value) return false
  if (expected.revision !== view.revision || expected.boot_id !== view.boot_id) {
    problem.value = { code: expected.boot_id === view.boot_id ? 'revision_conflict' : 'boot_conflict', scope: 'restart' }
    return false
  }
  const session = epoch
  const body = { ...expected, idempotency_key: idempotencyKey() }
  busy.value = 'restart'
  problem.value = undefined
  try { return await sendWrite({ scope: 'restart', send: () => api.restart(body) }, session) }
  finally { if (session === epoch) busy.value = undefined }
}

function retainMcpTokenPath(next: MCPServerCfg, saved?: MCPServerCfg): MCPServerCfg {
  if (next.transport === 'streamable-http' && saved?.transport === next.transport && next.url === saved.url && saved.bearer_token_file) {
    return { ...next, bearer_token_file: saved.bearer_token_file }
  }
  return next
}

export function saveMcpDefaults(apply: boolean) {
  const draft = mcpDefaults.value
  if (!draft || !settings.value) return
  const current = serverMap(settings.value.desired)
  const servers = Object.fromEntries(Object.entries(draft.servers).map(([name, def]) => [name, def && retainMcpTokenPath(def, current[name])]))
  const notes = ['mcpDefaultsReview', ...(draft.revision !== settings.value.revision ? ['rebase'] : [])]
  const defaultServers = Object.entries(servers).flatMap(([name, def]) => def && !def.bearer_token_file ? [name] : [])
  return submit('mcp', { servers, defaultServers, apply, notes, done: discardMcpDefaults })
}

export async function loadDefaults(scope: SettingsScope) {
  if (busy.value || !editable.value || !settings.value) return
  const session = epoch, revision = settings.value.revision
  const current = serverMap(settings.value.desired)
  busy.value = scope
  problem.value = undefined
  try {
    const data = await api.settingsDefaults(scope)
    if (session !== epoch) return
    if (scope === 'mcp') {
      const entries: Array<[string, MCPServerCfg | null]> = []
      for (const [name, val] of Object.entries(data)) {
        if (!val || typeof val !== 'object' || !['stdio', 'streamable-http'].includes((val as MCPServerCfg).transport)) throw new Error('invalid MCP default')
        const def = { ...(val as MCPServerCfg) }
        delete def.bearer_token_file
        if (!equal(current[name], retainMcpTokenPath(def, current[name]))) entries.push([name, def])
      }
      for (const name of Object.keys(current)) if (!Object.hasOwn(data, name)) entries.push([name, null])
      mcpDefaults.value = { revision, servers: Object.fromEntries(entries) }
      return
    }
    for (const f of fields(scope)) {
      // Read-only presentation fields retain their original saved value, even
      // when the user fills editor defaults. They remain registered for history.
      if (fieldByPath[f.path]?.hidden) continue
      const next = Object.hasOwn(data, f.path) ? data[f.path] : getPath(data, f.path)
      if (next !== undefined) setValue(scope, f.path, canonical(f.path, next))
    }
  } catch (err) { if (session === epoch) captureError(err, scope) }
  finally { if (session === epoch) busy.value = undefined }
}
export async function cancelOperation() {
  const op = operation.value
  if (!op?.cancelable || busy.value) return
  const session = epoch
  busy.value = 'cancel'
  problem.value = undefined
  try {
    const result = await api.cancelSettings(op.operation_id)
    if (session === epoch && lastOperation.value?.operation_id === result.operation_id && active.value) {
      cancelRequested.value = op.operation_id
      recordOperation(result)
    }
  } catch (err) { if (session === epoch) captureError(err, 'cancel') }
  finally {
    if (session === epoch) {
      await refreshSettings()
      if (session === epoch) busy.value = undefined
    }
  }
}