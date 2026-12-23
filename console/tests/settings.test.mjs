import assert from 'node:assert/strict'
import { readFileSync } from 'node:fs'
import { createRequire } from 'node:module'
import path from 'node:path'
import { fileURLToPath } from 'node:url'
import { afterEach, test } from 'node:test'

const require = createRequire(import.meta.url)
const ts = require('typescript')
const vue = require('vue')
const { parse, compileScript } = require('@vue/compiler-sfc')
const { baseParse, NodeTypes } = require('@vue/compiler-dom')
const src = fileURLToPath(new URL('../src/', import.meta.url))
const originalFetch = globalThis.fetch
const compiled = new Map()
const cleanups = []
afterEach(() => {
  for (const cleanup of cleanups.splice(0).reverse()) cleanup()
  globalThis.fetch = originalFetch
})

function harness({ locale } = {}) {
  const modules = new Map()
  const messages = []
  const message = Object.fromEntries(['error', 'warning', 'success', 'info'].map(kind => [kind, (...args) => { messages.push([kind, ...args]) }]))
  const route = vue.reactive({ query: {} })
  const router = { replace: async target => { route.query = target.query ?? {} } }
  function load(name) {
    const filename = path.join(src, name.endsWith('.vue') ? name : `${name}.ts`)
    if (modules.has(filename)) return modules.get(filename).exports
    if (!compiled.has(filename)) {
      let source = readFileSync(filename, 'utf8')
      if (name.endsWith('.vue')) {
        const { descriptor, errors } = parse(source, { filename })
        assert.deepEqual(errors, [])
        source = compileScript(descriptor, { id: 'settings-regression' }).content
      }
      compiled.set(filename, ts.transpileModule(source, {
        fileName: `${filename}.ts`, compilerOptions: { target: ts.ScriptTarget.ES2022, module: ts.ModuleKind.CommonJS },
      }).outputText)
    }
    const module = { exports: {} }
    modules.set(filename, module)
    const localRequire = id => {
      if (id === 'vue-router') return { useRoute: () => route, useRouter: () => router }
      if (id === 'vue-i18n') {
        const text = (key, params) => {
          const value = key.split('.').reduce((value, segment) => value?.[segment], load(`i18n/${locale}`).default)
          return typeof value === 'string' && params ? value.replace(/\{(\w+)\}/g, (_, name) => params[name] ?? `{${name}}`) : value
        }
        return { useI18n: () => ({ locale: vue.ref(locale ?? 'en'), t: (key, params) => locale ? text(key, params) ?? key : key, te: key => locale ? typeof text(key) === 'string' : true }) }
      }
      if (id === 'naive-ui') return { useMessage: () => message }
      if (id.endsWith('.vue')) return {}
      return id.startsWith('@/') ? load(id.slice(2)) : id.startsWith('.') ? load(path.join(path.dirname(name), id)) : require(id)
    }
    new Function('require', 'module', 'exports', 'window', compiled.get(filename))(localRequire, module, module.exports, globalThis)
    return module.exports
  }
  function mount(name, props = {}) {
    const renderer = vue.createRenderer({
      createComment: () => ({}), insert: () => {}, remove: () => {}, parentNode: () => null,
      nextSibling: () => null, createElement: () => ({}), createText: () => ({}),
      setText: () => {}, setElementText: () => {}, patchProp: () => {},
    })
    const component = load(`${name}.vue`).default
    let state, exposed
    const app = renderer.createApp({
      ...component,
      setup(props, context) {
        state = component.setup(props, { ...context, expose: value => { exposed = value; context.expose(value) } })
        return () => null
      },
    }, props)
    app.mount({})
    let mounted = true
    const unmount = () => {
      if (!mounted) return
      mounted = false
      app.unmount()
    }
    cleanups.push(unmount)
    return { state, exposed, unmount, props: app._instance.props }
  }
  return { state: load('stores/settings'), client: load('api/client'), values: load('config/values'), auth: load('stores/auth'), schema: load('config/schema'), messages: () => Object.fromEntries(['en', 'zh'].map(locale => [locale, load(`i18n/${locale}`).default])), mount, toasts: messages }
}
const reply = (data, status = 200) => new Response(JSON.stringify(data), { status, headers: { 'Content-Type': 'application/json' } })
const defaultHostPorts = { playwright_mcp: 8931, cdp: 9222, novnc: 6080 }
const cfg = (image = 'base', port = 8080) => ({ mode: 'docker', docker_execution: { image, host_ports: { ...defaultHostPorts }, state_dir: '/state' }, http: { port }, disabled_tools: ['sample'] })
const fields = [
  { scope: 'computer', path: 'docker_execution.image', strategy: 'R', unit: 'computer_creation' },
  { scope: 'computer', path: 'docker_execution.host_ports', strategy: 'R', unit: 'computer_creation' },
  { scope: 'computer', path: 'docker_execution.state_dir', strategy: 'M', unit: 'identity', readonly: true },
  { scope: 'system', path: 'http.port', strategy: 'C', unit: 'listener' },
  { scope: 'tools', path: 'disabled_tools', strategy: 'H', unit: 'tools' },
  { scope: 'mode', path: 'mode', strategy: 'R', unit: 'mode' },
]
const view = (revision, desired = cfg(), effective = desired, operation) => ({ revision, desired, effective, fields, boot_id: 'boot', generation: 1, units: [], storage_ready: true, schema_version: 3, operation })
const supportedModes = () => Object.fromEntries(['docker', 'local-restricted', 'local'].map(mode => [mode, { supported: true }]))
// Only execution-switch fixtures authorize mode choices; readiness remains absent.
const executionView = (...args) => ({ ...view(...args), runtime: { mode_support: supportedModes() } })
const plan = (rev, path = 'docker_execution.image') => ({ base_revision: rev, groups: [], changes: [{ path, strategy: 'H', unit: 'test' }], confirmation: `confirm-${rev}` })
const op = (rev, status = 'applied', units = []) => ({ operation_id: 'a'.repeat(32), base_revision: rev - 1, target_revision: rev, plan: plan(rev - 1), units, status, cancelable: false, created_at: 'start', updated_at: 'end' })
async function nextReview(state) {
  for (let i = 0; i < 12 && !state.review.value; i++) await new Promise(resolve => setImmediate(resolve))
  assert.ok(state.review.value, 'expected explicit impact review')
}

const templatePorts = [
  { service: 'playwright_mcp', name: 'Playwright MCP', container_port: 8931, protocol: 'http' },
  { service: 'cdp', name: 'CDP', container_port: 9222, protocol: 'https' },
  { service: 'novnc', name: 'noVNC', container_port: 6080, protocol: 'https' },
].map(port => ({ ...port, host_ip: '127.0.0.1', default_host_port: defaultHostPorts[port.service] }))
const officialRegistry = 'ecs-guestos-registry.cn-hangzhou.cr.aliyuncs.com/agent-computer'
const officialTemplates = [
  { id: 'alibaba', name: 'Alibaba Cloud Linux 4 Desktop', image: `${officialRegistry}/alibaba_cloud_linux_4_desktop:latest`, version: 'latest', platform: 'linux/amd64', ports: templatePorts },
  { id: 'debian', name: 'Debian 13 Desktop', image: `${officialRegistry}/debian_13_desktop:latest`, version: 'latest', platform: 'linux/amd64', ports: templatePorts },
]
const officialConfig = template_id => ({ ...cfg(), docker_execution: { template_id, template_version: 'latest', host_ports: { ...defaultHostPorts } } })
const officialView = (rev, desired, effective = desired, extra = {}) => ({
  ...executionView(rev, officialConfig(desired), officialConfig(effective)), computer_templates: officialTemplates,
  fields: [...fields.map(f => f.path === 'docker_execution.image' ? { ...f, path: 'docker_execution.template_id' } : f),
    { scope: 'computer', path: 'docker_execution.template_version', strategy: 'R', unit: 'computer_creation', readonly: true }],
  ...extra,
})
const templatePlan = (rev, prepare = true) => ({ ...plan(rev, 'docker_execution.template_id'), prepare_computer: prepare })
async function nextPreparation(state) {
  for (let i = 0; i < 12 && !state.dialogPreparation.value; i++) await new Promise(resolve => setImmediate(resolve))
  assert.ok(state.dialogPreparation.value, 'expected a preparation in the second confirmation stage')
}

test('Computer draft uses a save-only confirmation and scoped saved preview before a separately authorized rebuild', async () => {
  const { state } = harness()
  const events = []
  let baseline = officialView(4, 'alibaba'), preparationStatus = 'pulling'
  const makePrep = () => ({ id: 'prep', revision: 5, status: preparationStatus, has_computer: true, progress: { completed_layers: 2, observed_layers: 4 } })
  globalThis.fetch = async (url, opts) => {
    const body = opts.body && JSON.parse(opts.body)
    if (url.endsWith('/preview')) {
      events.push([body.scope, body.apply, body.apply_scope, body.base_revision])
      return reply({ ...templatePlan(body.base_revision, body.apply), confirmation: `${body.scope}-${body.apply}` })
    }
    if (url.endsWith('/computer/prepare')) { events.push(['prepare', body]); return reply(makePrep()) }
    if (url.endsWith('/computer/prepare/prep')) return reply(makePrep())
    if (url.endsWith('/apply')) { events.push(['apply', body]); return reply(op(5)) }
    if (opts.method === 'PATCH') {
      events.push(['save', body]); baseline = officialView(5, 'debian', 'alibaba', { operation: op(5, 'pending') })
      return reply(baseline.operation)
    }
    return reply(baseline)
  }
  await state.refreshSettings()
  state.setValue('computer', 'docker_execution.template_id', 'debian')
  state.setValue('computer', 'docker_execution.template_version', 'not-editable')
  assert.equal(state.value('computer', 'docker_execution.template_version'), 'latest')
  const flow = state.submit('computer', { apply: true, done: () => state.discard('computer') })
  await nextReview(state)
  assert.deepEqual(events, [['computer', true, undefined, 4], ['computer', false, undefined, 4]])
  assert.equal(state.review.value.request.apply, false)
  state.answerReview(true)
  await nextReview(state)
  assert.equal(events[2][1].confirmation, 'computer-false')
  assert.deepEqual(events[2][1].changes, { 'docker_execution.template_id': 'debian' })
  assert.deepEqual(events[3], ['apply', true, 'computer', 5])
  assert.deepEqual(state.review.value.comparisons['docker_execution.template_id'], { before: 'alibaba', after: 'debian' })
  state.answerReview(true)
  await nextPreparation(state)
  assert.equal(events[4][0], 'prepare')
  assert.equal(events[4][1].confirmation, 'apply-true')
  assert.equal(events[4][1].apply_scope, 'computer')
  state.answerPreparation(true)
  assert.equal(events.length, 5, 'pulling does not allow application')
  preparationStatus = 'ready'
  await state.pollComputerPreparation()
  state.answerPreparation(false)
  assert.equal(events.length, 5, 'ready replacement still requires explicit deletion consent')
  state.answerPreparation(true)
  assert.equal(await flow, true)
  assert.equal(events[5][1].preparation_id, 'prep')
  assert.equal(events[5][1].confirm_rebuild, true)
  assert.equal(events[5][1].apply_scope, 'computer')
  assert.notEqual(events[4][1].idempotency_key, events[5][1].idempotency_key)
})

test('closing during a pull and reopening refreshes the same preparation without canceling, re-pulling or applying', async () => {
  const { state, mount } = harness({ locale: 'en' })
  const baseline = officialView(6, 'debian', 'alibaba')
  const actions = []
  let prep = { id: 'same-prep', revision: 6, status: 'pulling', has_computer: false, confirmation: 'prepared-token', progress: { completed_layers: 0, observed_layers: 1 } }
  globalThis.fetch = async (url, opts) => {
    if (url.endsWith('/preview')) return reply(templatePlan(6))
    if (url.endsWith('/computer/prepare/same-prep')) { actions.push(['refresh', opts.method]); return reply(prep) }
    if (url.endsWith('/computer/prepare')) { actions.push(['prepare', opts.method]); return reply(prep) }
    if (url.endsWith('/apply')) { actions.push(['apply', JSON.parse(opts.body)]); return reply(op(6)) }
    assert.equal(opts.method, 'GET', `unexpected write to ${url}`)
    return reply(baseline)
  }
  await state.refreshSettings()
  const { state: status } = mount('components/SettingsStatus')
  const initial = state.submit('apply', { apply: true })
  await nextReview(state)
  state.answerReview(true)
  await nextPreparation(state)
  assert.equal(state.dialogPreparation.value.id, 'same-prep')
  assert.equal(status.canConfirmPreparation.value, false)
  status.closeReview()
  assert.equal(await initial, false)
  assert.equal(state.preparationDialog.value, undefined)
  assert.deepEqual(actions, [['prepare', 'POST']])

  prep = { ...prep, progress: { completed_layers: 1, observed_layers: 2, layers: [{ id: 'layer-2', status: 'extracting' }] } }
  assert.equal(state.computerPreparation.value.progress.completed_layers, 0, 'the local snapshot is still the old one')
  const reopened = state.resumeComputerPreparation()
  await nextReview(state)
  state.answerReview(true)
  await nextPreparation(state)
  assert.equal(state.dialogPreparation.value.id, 'same-prep')
  assert.equal(status.preparationStatus(state.dialogPreparation.value), 'Extracting image layers')
  assert.equal(status.layerCount(state.dialogPreparation.value), 'Completed layers: 1 · Reported so far: 2')
  assert.deepEqual(status.measuredLayers.value, [], 'missing byte totals do not create progress bars')
  state.answerPreparation(false)
  assert.deepEqual(actions, [['prepare', 'POST'], ['refresh', 'GET']])

  prep = { ...prep, status: 'verifying' }
  await state.pollComputerPreparation()
  assert.equal(status.preparationStatus(state.dialogPreparation.value), 'Verifying the image')
  assert.equal(status.canConfirmPreparation.value, false)
  state.answerPreparation(false)
  status.closeReview()
  assert.equal(await reopened, false)
  assert.equal(state.canResumePreparation.value, true, 'verifying is still resumable')

  const verifying = state.resumeComputerPreparation()
  await nextReview(state)
  state.answerReview(true)
  await nextPreparation(state)
  assert.equal(state.dialogPreparation.value.status, 'verifying')
  assert.deepEqual(actions, [['prepare', 'POST'], ['refresh', 'GET'], ['refresh', 'GET'], ['refresh', 'GET']])
  prep = { ...prep, status: 'ready' }
  await state.pollComputerPreparation()
  assert.equal(status.canConfirmPreparation.value, true)
  assert.equal(actions.some(([action]) => action === 'apply'), false, 'ready does not apply automatically')
  state.answerPreparation(false)
  assert.equal(await verifying, true)
  assert.equal(actions.at(-1)[1].preparation_id, 'same-prep')
})

test('identical ready polls preserve rebuild consent, but closing and reopening requires fresh consent', async () => {
  const { state, mount } = harness()
  const prep = { id: 'rebuild', revision: 6, status: 'ready', has_computer: true, confirmation: 'prepared-token' }
  const baseline = officialView(6, 'debian', 'alibaba', { computer_preparation: prep })
  globalThis.fetch = async (url, opts) => {
    if (url.endsWith('/preview')) return reply(templatePlan(6))
    assert.equal(opts.method, 'GET', `unexpected write to ${url}`)
    return reply(url.endsWith('/computer/prepare/rebuild') ? prep : baseline)
  }
  await state.refreshSettings()
  const { state: status } = mount('components/SettingsStatus')
  const open = async () => {
    const flow = state.resumeComputerPreparation()
    await nextReview(state)
    state.answerReview(true)
    await nextPreparation(state)
    await vue.nextTick()
    return { flow }
  }
  const { flow } = await open()
  assert.equal(status.canConfirmPreparation.value, false)
  status.rebuildConfirmed.value = true
  assert.equal(status.canConfirmPreparation.value, true)
  for (let i = 0; i < 2; i++) {
    const before = state.dialogPreparation.value
    await state.refreshSettings()
    await state.pollComputerPreparation()
    await vue.nextTick()
    assert.notEqual(state.dialogPreparation.value, before)
    assert.equal(status.rebuildConfirmed.value, true)
    assert.equal(status.canConfirmPreparation.value, true)
  }
  status.closeReview()
  assert.equal(await flow, false)
  const { flow: reopened } = await open()
  assert.equal(status.rebuildConfirmed.value, false)
  assert.equal(status.canConfirmPreparation.value, false)
  status.closeReview()
  assert.equal(await reopened, false)
})

for (const locale of ['en', 'zh']) {
  test(`Computer pull progress shows localized phases and only real byte totals (${locale})`, () => {
    const { state, mount, messages } = harness({ locale })
    const labels = messages()[locale].settings
    const { state: status } = mount('components/SettingsStatus')
    const pull = (layers, completed_layers = 0, extra = {}) => ({
      id: 'progress', revision: 6, status: 'pulling', has_computer: false,
      progress: { completed_layers, observed_layers: layers?.length ?? 3, layers }, ...extra,
    })
    const downloading = { id: 'a', status: 'downloading', current: 512 * 1024, total: 2 * 1024 ** 2 }
    const extracting = { id: 'b', status: 'extracting', current: 0, total: 1024 ** 2 }
    const unknownTotal = { id: 'c', status: 'extracting', current: 42 }
    const zeroTotal = { id: 'd', status: 'extracting', current: 0, total: 0 }
    const done = { id: 'e', status: 'complete', current: 42, total: 42 }
    const cached = { id: 'f', status: 'cached' }
    state.preparationDialog.value = { id: 'progress', revision: 6, boot: 'boot', changes: [], resolve() {} }
    state.computerPreparation.value = pull([downloading, extracting, unknownTotal, zeroTotal, done, cached], 2)
    assert.equal(status.preparationStatus(state.dialogPreparation.value), labels.preparation.downloadAndExtract)
    assert.equal(status.layerCount(state.dialogPreparation.value), labels.preparationLayerCount.replace('{done}', '2').replace('{observed}', '6'))
    assert.deepEqual(status.measuredLayers.value, [
      { id: 'a', percentage: 25, label: labels.preparationLayerProgress.downloading.replace('{id}', 'a'), amount: '512 KiB / 2 MiB' },
      { id: 'b', percentage: 0, label: labels.preparationLayerProgress.extracting.replace('{id}', 'b'), amount: '0 B / 1 MiB' },
    ])
    assert.equal(status.preparationStatus(pull([downloading])), labels.preparation.downloading)
    assert.equal(status.preparationStatus(pull([unknownTotal])), labels.preparation.extracting)
    state.computerPreparation.value = pull(undefined)
    assert.equal(status.preparationStatus(state.dialogPreparation.value), labels.preparation.pulling)
    assert.equal(status.layerCount(state.dialogPreparation.value), labels.preparationLayerCount.replace('{done}', '0').replace('{observed}', '3'))
    assert.deepEqual(status.measuredLayers.value, [])
    assert.equal(status.layerCount(pull(undefined, 0, { progress: undefined })), '')
    state.computerPreparation.value = pull([cached], 1)
    assert.equal(status.preparationStatus(state.dialogPreparation.value), labels.preparation.pulling, 'cached layers do not signal that the image is ready')
    assert.equal(status.layerCount(state.dialogPreparation.value), labels.preparationLayerCount.replace('{done}', '1').replace('{observed}', '1'))
    assert.deepEqual(status.measuredLayers.value, [])
    assert.equal(status.preparationStatus(), labels.preparation.checking)
    state.computerPreparation.value = pull([extracting], 0, { status: 'verifying' })
    assert.equal(status.preparationStatus(state.dialogPreparation.value), labels.preparation.verifying)
    assert.deepEqual(status.measuredLayers.value, [], 'verification does not display stale byte progress')
    state.computerPreparation.value = { ...state.computerPreparation.value, status: 'ready' }
    assert.equal(status.preparationStatus(state.dialogPreparation.value), labels.preparation.ready)
  })
}

for (const finish of ['create', 'cancel', 'cancel-verifying', 'close', 'failed', 'revision-change']) {
  const stage = finish === 'cancel-verifying' ? 'verifying' : finish === 'failed' ? 'pulling' : 'ready'
  const action = finish === 'cancel-verifying' ? 'cancel' : finish === 'failed' ? 'fail and leave the existing Computer unchanged' : finish
  test(`a recovered ${stage} preparation can ${action} without silently applying`, async () => {
    const { state, mount } = harness({ locale: 'zh' })
    let prep = { id: 'resumed', revision: 6, apply_scope: 'mode', confirmation: 'prepared-token', status: stage, has_computer: finish === 'failed' }
    let baseline = officialView(6, 'debian', 'alibaba', { computer_preparation: prep })
    const writes = []
    globalThis.fetch = async (url, opts) => {
      if (url.endsWith('/preview')) {
        assert.equal(JSON.parse(opts.body).apply_scope, 'mode')
        return reply(templatePlan(6))
      }
      if (url.endsWith('/resumed/cancel')) { prep = { ...prep, status: 'canceled' }; return reply(prep) }
      if (url.endsWith('/resumed')) return reply(prep)
      if (opts.method !== 'GET') { writes.push([url, JSON.parse(opts.body)]); return reply(op(6)) }
      return reply(baseline)
    }
    await state.refreshSettings()
    assert.equal(state.canResumePreparation.value, true)
    const flow = state.resumeComputerPreparation()
    await nextReview(state)
    state.answerReview(true)
    await nextPreparation(state)
    assert.deepEqual(writes, [])
    if (action === 'cancel') {
      await state.cancelComputerPreparation()
      assert.equal(state.dialogPreparation.value.status, 'canceled')
      state.answerPreparation(false)
    } else if (finish === 'failed') {
      const { state: status } = mount('components/SettingsStatus')
      prep = { ...prep, status: 'failed', error_code: 'pullTimeout', error: 'Pull timed out' }
      await state.pollComputerPreparation()
      await vue.nextTick()
      assert.equal(status.preparationStatus(state.dialogPreparation.value), '镜像准备失败')
      assert.equal(status.preparationError(state.dialogPreparation.value), '拉取官方镜像超时。')
      assert.equal(status.preparationHint(state.dialogPreparation.value), '原有 Computer 未被改动，已保存的配置也未应用。')
      assert.equal(status.canConfirmPreparation.value, false)
      state.answerPreparation(true)
      assert.ok(state.preparationDialog.value, 'even explicit consent cannot apply a failed preparation')
      assert.equal(state.settings.value.effective.docker_execution.template_id, 'alibaba')
    } else if (finish === 'revision-change') {
      baseline = officialView(7, 'alibaba')
      await state.refreshSettings()
      state.answerPreparation(false)
    } else if (finish === 'create') {
      state.answerPreparation(false)
    }
    state.answerPreparation()
    assert.equal(await flow, finish === 'create')
    if (finish === 'create') {
      assert.equal(writes.length, 1)
      assert.deepEqual({ ...writes[0][1], idempotency_key: undefined }, {
        revision: 6, confirmation: 'prepared-token', apply_scope: 'mode', preparation_id: 'resumed', confirm_rebuild: false, idempotency_key: undefined,
      })
    } else assert.deepEqual(writes, [])
  })
}

test('official template details use the API image and show version as an image tag', async () => {
  const { schema, mount, messages } = harness()
  const field = schema.fieldByPath['docker_execution.template_id']
  const editor = mount('components/ConfigField', { field, value: 'alibaba', templates: officialTemplates })
  for (const [id, repository] of [['alibaba', 'alibaba_cloud_linux_4_desktop'], ['debian', 'debian_13_desktop']]) {
    editor.props.value = id
    await vue.nextTick()
    assert.equal(editor.state.selectedTemplate.value.image, `${officialRegistry}/${repository}:latest`)
    assert.equal(editor.state.selectedTemplate.value.version, 'latest')
  }
  assert.equal(schema.fieldLabel('docker_execution.template_version'), 'settings.templateImageTag')
  assert.equal(messages().en.settings.templateImageTag, 'Image tag')
  assert.equal(messages().zh.settings.templateImageTag, '镜像标签')
})

test('official service controls display fixed ports from metadata and emit only numeric host ports by service', () => {
  const { schema, values, mount } = harness()
  const services = officialTemplates[0].ports.map(service => ({ ...service, container_port: service.container_port + 1 }))
  const initial = { ...defaultHostPorts, cdp: 19922 }
  const field = schema.fieldByPath['docker_execution.host_ports']
  const writes = []
  const editor = mount('components/ConfigField', { field, value: initial, context: { services }, 'onUpdate:value': next => writes.push(next) }).state
  assert.deepEqual(editor.fixedPorts.value.map(port => [port.name, port.host, port.container_port]), [['Playwright MCP', 8931, 8932], ['CDP', 19922, 9223], ['noVNC', 6080, 6081]])
  assert.deepEqual(writes, [])
  editor.changeHostPort('playwright_mcp', 18931)
  const edited = { playwright_mcp: 18931, cdp: 19922, novnc: 6080 }
  assert.deepEqual(writes, [edited])
  assert.equal(values.fieldError(field, edited, { services }), undefined)
  for (const invalid of [{ cdp: 19922, novnc: 6080 }, { ...edited, extra: 80 }, ['127.0.0.1:18931:8931'], ...[0, 65536, 12.5, '18931', null].map(port => ({ ...edited, playwright_mcp: port }))]) {
    assert.equal(values.fieldError(field, invalid, { services }), 'portInvalid')
  }
  assert.equal(values.fieldError(field, { ...edited, cdp: 18931 }, { services }), 'portDuplicate')
  assert.equal(values.fieldError(field, edited, { services, port: 18931, addr: 'localhost' }), 'portListener')
  assert.equal(values.fieldError(field, edited, { services, port: 18931, addr: '192.0.2.1' }), undefined)
})

test('language inventory follows the actual mode, not the browsed tab or draft template', async () => {
  const { state, mount } = harness({ locale: 'en' })
  globalThis.fetch = async () => reply({})
  const baseline = officialView(4, 'alibaba', 'alibaba', { language_inventory: { status: 'stale', languages: ['python', 'javascript', 'golang'] } })
  state.settings.value = baseline
  const screen = mount('views/ExecutionView').state
  screen.choose('local')
  state.setValue('computer', 'docker_execution.template_id', 'debian')
  assert.equal(screen.actual.value, 'docker')
  assert.equal(screen.languageList.value, 'Python · JavaScript · Go')
  assert.equal(screen.languageStatus.value, 'Last detected')
  state.settings.value = { ...baseline, language_inventory: { status: 'verified', languages: [] } }
  assert.equal(screen.languageList.value, 'No available languages detected')
  state.settings.value = { ...baseline, language_inventory: { status: 'failed', languages: ['python'] } }
  assert.equal(screen.languageList.value, '')
  assert.equal(screen.languageStatus.value, 'Detection failed')
})

const blockingMcp = [
  { server: '<img src=x onerror=alert(1)>', reason: 'enabled' },
  { server: 'provider:region.v1', reason: 'pending_cleanup' },
  { server: 'provider', reason: 'pending_disable' },
]
const mcpModePlan = rev => ({ ...plan(rev, 'mode'), groups: [
  { key: 'unrelated', units: ['tools'], strategy: 'H', warnings: [], active: 0, requires_confirmation: false },
  { key: 'mode', units: ['mode'], strategy: 'R', warnings: [], active: 0, requires_confirmation: false,
    current_mode: 'docker', target_mode: 'local', blocking_mcp: blockingMcp },
] })

for (const [scope, input] of [
  ['mode', { apply: true }],
  ['computer', { apply: true }],
  ['mcp', { apply: true, servers: { sample: { transport: 'stdio', command: '/bin/sample' } } }],
  ['apply', { apply: true }],
  ['apply', { apply: true, applyScope: 'mode' }],
]) {
  test(`MCP blockers prevent ${scope}${input.applyScope ? `:${input.applyScope}` : ''} writes even after programmatic approval`, async () => {
    const { state, mount } = harness()
    let writes = 0, completed = 0
    globalThis.fetch = async (url, opts) => {
      if (opts.method === 'GET') return reply(view(4))
      if (url.endsWith('/preview')) return reply(mcpModePlan(4))
      writes++
      return reply(op(5))
    }
    await state.refreshSettings()
    state.setValue('mode', 'mode', 'local')
    state.setValue('computer', 'docker_execution.image', 'unsaved')
    state.mcpDraftDirty.value = true
    const status = mount('components/SettingsStatus').state
    const submitting = state.submit(scope, { ...input, done: () => { completed++; if (scope !== 'apply') state.discard(scope) } })
    await nextReview(state)
    assert.equal(state.review.value.request.apply, true)
    assert.deepEqual(status.reviewBlockers.value, blockingMcp)
    assert.equal(status.reviewBlocked.value, true)
    assert.equal(writes, 0)
    state.answerReview(true)
    assert.equal(await submitting, false)
    assert.equal(writes, 0)
    assert.equal(completed, 0)
    assert.equal(state.problem.value.code, 'mcp_mode_blocked')
    assert.equal(state.problem.value.field, 'mode')
    assert.deepEqual(state.problem.value.blockingMcp, blockingMcp)
    assert.equal(state.dirtyCount('mode'), 1)
    assert.equal(state.value('computer', 'docker_execution.image'), 'unsaved')
    assert.equal(state.mcpDraftDirty.value, true)
    assert.equal(state.retryPending.value, false)
    assert.equal(state.busy.value, undefined)
  })
}

for (const scope of ['mode', 'computer', 'restore']) {
  test(`MCP blockers allow ${scope} save-only after review and warn that application is blocked`, async () => {
    const { state, mount } = harness()
    let baseline = view(4), writes = 0
    globalThis.fetch = async (url, opts) => {
      if (opts.method === 'GET') return reply(baseline)
      const body = JSON.parse(opts.body)
      assert.equal(body.apply, false)
      if (url.endsWith('/preview')) return reply({ ...mcpModePlan(4), ...(scope === 'restore' ? { source_revision: 2, requires_confirmation: true } : {}) })
      assert.equal(opts.method, 'PATCH')
      writes++
      baseline = view(5, { ...cfg(), mode: 'local' }, cfg(), op(5, 'pending'))
      return reply(baseline.operation)
    }
    await state.refreshSettings()
    state.setValue('mode', 'mode', 'local')
    state.setValue('computer', 'docker_execution.image', 'unsaved')
    const status = mount('components/SettingsStatus').state
    const save = () => state.submit(scope, scope === 'restore' ? { sourceRevision: 2 } : { apply: false, done: () => state.discard(scope) })
    let saving = save()
    await nextReview(state)
    assert.deepEqual(state.review.value.notes, ['mcpModeSaveOnly'])
    assert.equal(status.reviewBlocked.value, false)
    assert.deepEqual(status.reviewBlockers.value, blockingMcp)
    state.answerReview(false)
    assert.equal(await saving, false)
    assert.equal(writes, 0)
    assert.equal(state.value('computer', 'docker_execution.image'), 'unsaved')
    saving = save()
    await nextReview(state)
    state.answerReview(true)
    assert.equal(await saving, true)
    assert.equal(writes, 1)
    assert.equal(state.settings.value.effective.mode, 'docker')
    assert.equal(state.problem.value.code, 'mcpModeSaveOnly')
    assert.deepEqual(state.problem.value.blockingMcp, blockingMcp)
    assert.equal(state.dirtyCount(scope === 'mode' ? 'computer' : 'mode'), 1)
  })
}

for (const errorAt of ['preview', 'write']) {
  test(`MCP mode 409 from ${errorAt} retains server names, reasons and the original draft`, async () => {
    const { state, client } = harness()
    const dto = { error: { type: 'mcp_mode_blocked', field: 'mode', blocking_mcp: blockingMcp, message: 'never render this URL or raw value' } }
    let writes = 0
    globalThis.fetch = async (url, opts) => {
      if (opts.method === 'GET') return reply(view(4))
      if (url.endsWith('/preview') && errorAt === 'write') return reply(plan(4, 'mode'))
      if (!url.endsWith('/preview')) writes++
      return reply(dto, 409)
    }
    if (errorAt === 'preview') {
      await assert.rejects(client.api.previewSettings({ scope: 'apply', base_revision: 4, apply: true }), err => {
        assert.ok(err instanceof client.SettingsError)
        assert.equal(err.status, 409)
        assert.equal(err.field, 'mode')
        assert.deepEqual(err.blockingMcp, blockingMcp)
        assert.equal(err.outcomeUnknown, false)
        return true
      })
    }
    await state.refreshSettings()
    state.setValue('mode', 'mode', 'local')
    const submitting = state.submit('mode', { apply: true, done: () => state.discard('mode') })
    if (errorAt === 'write') { await nextReview(state); state.answerReview(true) }
    assert.equal(await submitting, false)
    assert.equal(writes, errorAt === 'write' ? 1 : 0)
    assert.deepEqual(state.problem.value, { code: 'mcp_mode_blocked', scope: 'mode', field: 'mode', status: 409, blockingMcp })
    assert.equal(state.value('mode', 'mode'), 'local')
    assert.equal(state.revisionConflict.has('mode'), false)
    assert.equal(state.retryPending.value, false)
  })
}

test('applying a restored target handles a backend MCP blocker even when neither preview exposed it', async () => {
  const { state } = harness()
  let baseline = view(4), patches = 0, applies = 0
  globalThis.fetch = async (url, opts) => {
    if (opts.method === 'GET') return reply(baseline)
    const body = JSON.parse(opts.body)
    if (url.endsWith('/preview')) return reply({ ...plan(body.base_revision), ...(body.scope === 'restore' ? { source_revision: 2, requires_confirmation: true } : {}) })
    if (url.endsWith('/apply')) {
      applies++
      return reply({ error: { type: 'mcp_mode_blocked', field: 'mode', blocking_mcp: blockingMcp } }, 409)
    }
    patches++
    baseline = view(5, { ...cfg(), mode: 'local' }, cfg(), op(5, 'pending'))
    return reply(baseline.operation)
  }
  await state.refreshSettings()
  state.setValue('computer', 'docker_execution.image', 'unsaved')
  const restoring = state.submit('restore', { sourceRevision: 2 })
  await nextReview(state)
  state.answerReview(true)
  assert.equal(await restoring, true)
  const applying = state.submit('apply', { apply: true })
  await nextReview(state)
  state.answerReview(true)
  assert.equal(await applying, false)
  assert.equal(patches, 1)
  assert.equal(applies, 1)
  assert.equal(state.problem.value.scope, 'apply')
  assert.deepEqual(state.problem.value.blockingMcp, blockingMcp)
  assert.equal(state.settings.value.effective.mode, 'docker')
  assert.equal(state.value('computer', 'docker_execution.image'), 'unsaved')
})

test('empty MCP blockers allow a normal mode switch and switching back sends no MCP enable changes', async () => {
  const { state, mount } = harness()
  const servers = { sample: { transport: 'stdio', command: '/bin/sample', enabled: false, modes: ['docker'] } }
  let baseline = view(4, { ...cfg(), mode: 'local', mcpServers: servers }), writes = 0
  globalThis.fetch = async (url, opts) => {
    if (opts.method === 'GET') return reply(baseline)
    const body = JSON.parse(opts.body)
    if (url.endsWith('/preview')) return reply({ ...mcpModePlan(4), groups: mcpModePlan(4).groups.map(group => ({ ...group, blocking_mcp: [] })) })
    assert.deepEqual(body.changes, { mode: 'docker' })
    assert.equal(Object.hasOwn(body, 'servers'), false)
    writes++
    baseline = view(5, { ...baseline.desired, mode: 'docker' }, undefined, op(5))
    return reply(baseline.operation)
  }
  await state.refreshSettings()
  const status = mount('components/SettingsStatus').state
  const switching = state.submit('mode', { changes: { mode: 'docker' }, apply: true })
  await nextReview(state)
  assert.equal(status.reviewBlocked.value, false)
  assert.deepEqual(status.reviewBlockers.value, [])
  state.answerReview(true)
  assert.equal(await switching, true)
  assert.equal(writes, 1)
  assert.deepEqual(state.settings.value.desired.mcpServers, servers)
})

test('MCP blocker UI uses safe name text, disables apply confirmation and links to the real MCP route', () => {
  const { messages } = harness()
  const component = readFileSync(new URL('../src/components/SettingsStatus.vue', import.meta.url), 'utf8')
  const routes = readFileSync(new URL('../src/router/index.ts', import.meta.url), 'utf8')
  assert.match(routes, /path: 'mcp', name: 'mcp'/)
  assert.match(component, /:disabled="reviewBlocked" @click="answerReview\(true\)"/)
  assert.match(component, /:to="\{ name: 'mcp' \}" @click="answerReview\(false\)"/)
  assert.equal((component.match(/\{\{ blocker\.server \}\}/g) ?? []).length, 2, 'preview and 409 must render server names as text')
  for (const [locale, translations] of Object.entries(messages())) {
    for (const key of ['mcp_mode_blocked', 'mcpModeSaveOnly', 'mcpModeHelp', 'openMcp']) assert.ok(translations.settings[key]?.trim(), `${locale}: ${key}`)
    for (const { reason } of blockingMcp) assert.ok(translations.settings.blockingMcpReason[reason]?.trim(), `${locale}: ${reason}`)
  }
})

test('Settings save bars remain bottom-sticky in every viewport rule', () => {
  const css = readFileSync(new URL('../src/styles/theme.css', import.meta.url), 'utf8')
  const rules = [...css.matchAll(/\.settings-bar\s*\{([^}]+)\}/g)].map(match => match[1])
  assert.ok(rules.length, 'missing Settings save bar styles')
  assert.ok(rules.some(rule => /position:\s*sticky\s*;/.test(rule) && /bottom:\s*0\s*;/.test(rule)))
  for (const rule of rules) {
    const position = rule.match(/position:\s*([^;]+);/)?.[1].trim()
    if (position) assert.equal(position, 'sticky', 'a viewport override must not unpin the save bar')
  }
})

test('every registered Settings field has exactly one console page', () => {
  const { schema } = harness()
  const source = readFileSync(new URL('../../internal/settings/fields.go', import.meta.url), 'utf8')
  const registry = source.match(/^var fields = \[\]Field\{\n([\s\S]+?)^\}/m)?.[1]
  assert.ok(registry, 'expected the server field registry')
  const server = registry.trim().split('\n').map(row => {
    const path = row.match(/\bPath: "([^"]+)"/)?.[1]
    const scope = row.match(/\bScope: "([^"]+)"/)?.[1]
    assert.ok(path && scope, `unrecognized server registry row: ${row}`)
    return `${scope}:${path}`
  })
  const console = schema.sections.flatMap(section => section.fields.map(field => `${section.scope}:${field.path}`))
  console.push('mode:mode', 'tools:disabled_tools')
  assert.equal(new Set(console).size, console.length, 'a field is rendered by more than one console section')
  assert.deepEqual(console.sort(), server.sort())
})

test('Settings field labels and application units have text in both console languages', () => {
  const { schema, messages } = harness()
  const source = readFileSync(new URL('../../internal/settings/fields.go', import.meta.url), 'utf8')
  const keys = new Set([
    ...schema.sections.flatMap(section => [section.title, ...section.fields.map(field => field.labelKey)]),
    ...['mode', 'disabled_tools'].map(schema.fieldLabel),
    ...schema.modes.map(mode => `settings.mode.${mode}`),
    ...[...source.matchAll(/\b(Unit|Strategy): "([^"]+)"/g)].map(([, kind, value]) => `settings.${kind === 'Unit' ? 'units' : 'strategy'}.${value}`),
    ...['admission', 'connection', 'policy', 'reconnect'].map(unit => `settings.units.${unit}`),
    ...['rebuild', 'reinitialize'].map(strategy => `settings.strategy.${strategy}`),
  ])
  for (const [locale, translations] of Object.entries(messages())) {
    for (const key of keys) {
      const text = key.split('.').reduce((value, segment) => value?.[segment], translations)
      assert.equal(typeof text, 'string', `${locale} is missing ${key}`)
      assert.ok(text.trim(), `${locale} has an empty label for ${key}`)
    }
  }
})

test('console translations do not retain the retired file editor', () => {
  const { messages } = harness()
  for (const [locale, translations] of Object.entries(messages())) {
    for (const key of ['title', 'desc', 'tab_form', 'tab_json', 'save', 'reset', 'raw_json', 'save_json', 'json_desc', 'json_invalid', 'saved', 'restart_title', 'restart_desc', 'restart', 'restarting', 'reconnecting', 'lang_image', 'computer_ports_desc', 'computer_env_desc', 'readonly_paths_desc', 'writable_paths_desc', 'hidden_paths_desc', 'fs_dirs_desc']) {
      assert.equal(Object.hasOwn(translations.config, key), false, `${locale} retains config.${key}`)
    }
  }
})

test('every Settings impact warning has matching text in both console languages', () => {
  const { mount, messages } = harness()
  globalThis.fetch = async () => reply(view(1))
  const { state } = mount('components/SettingsStatus')
  const source = readFileSync(new URL('../../internal/settings/planner.go', import.meta.url), 'utf8')
  const warnings = [...source.matchAll(/(?:g\.Warnings = append\(g\.Warnings, |g\.warnPortConflict\([^,]+, )"([^"]+)"/g)].map(([, text]) => text)
  assert.ok(warnings.length >= 15, 'expected the complete current planner warning set')
  for (const warning of warnings) {
    const key = state.warning(warning)
    assert.match(key, /^settings\./, `unmapped warning: ${warning}`)
    for (const [locale, translations] of Object.entries(messages())) {
      const text = key.split('.').reduce((value, segment) => value?.[segment], translations)
      assert.equal(typeof text, 'string', `${locale} is missing ${key}`)
      assert.ok(text.trim(), `${locale} has an empty warning for ${key}`)
    }
  }
})

test('the System form saves a dynamic HTTP port without applying or forwarding other drafts', async () => {
  const { state, mount, values, schema } = harness()
  const field = schema.fieldByPath['http.port']
  for (const port of [0, 1, 65535]) assert.equal(values.fieldError(field, port), undefined)
  for (const port of [-1, 65536, 1.5, '0']) assert.equal(values.fieldError(field, port), 'range')
  let baseline = view(1), writes = 0
  globalThis.fetch = async (url, opts) => {
    if (opts.method === 'GET') return reply(baseline)
    const request = JSON.parse(opts.body)
    assert.equal(request.scope, 'system')
    assert.deepEqual(request.changes, { 'http.port': 0 })
    assert.equal(request.apply, false)
    if (url.endsWith('/preview')) return reply(plan(1, 'http.port'))
    writes++
    baseline = view(2, cfg('base', 0), cfg(), op(2, 'pending'))
    return reply(baseline.operation)
  }
  await state.refreshSettings()
  state.setValue('system', 'http.port', 0)
  state.setValue('computer', 'docker_execution.image', 'unrelated-draft')
  const system = mount('components/SettingsGroup', { scope: 'system' })
  assert.equal(await system.exposed.save(false), true)
  assert.deepEqual(system.state.errors.value, {})
  assert.equal(state.review.value, undefined)
  assert.equal(writes, 1)
  assert.equal(state.settings.value.desired.http.port, 0)
  assert.equal(state.settings.value.effective.http.port, 8080)
  assert.equal(state.dirtyCount('system'), 0)
  assert.equal(state.value('computer', 'docker_execution.image'), 'unrelated-draft')
  const status = mount('components/SettingsStatus').state
  assert.equal(status.oldAddr.value, '*:8080')
  assert.equal(status.savedAddr.value, '*:0')
  assert.equal(status.listener({ addr: '127.0.0.1', port: 0 }), '127.0.0.1:0')
  assert.equal(status.listener(undefined), '—')
})

test('pending MCP settings distinguish a legacy name from its prefix', async () => {
  const { state, schema } = harness()
  const pending = 'mcp:provider:region.v1:connection'
  const running = { ...cfg(), mcpServers: { provider: { transport: 'stdio', command: 'before' } } }
  const saved = { ...running, mcpServers: { provider: { transport: 'stdio', command: 'after' } } }
  globalThis.fetch = async () => reply({ ...view(2, saved, running), units: [{ unit: pending, status: 'pending' }] })
  await state.refreshSettings()
  assert.deepEqual(schema.parseMcpUnit(pending), { name: 'provider:region.v1', part: 'connection' })
  assert.deepEqual(state.pending.value, ['mcp:provider:connection'])
})

test('pending admission is actionable even when MCP definitions match, without generalizing other pending units', async () => {
  const { state } = harness()
  const name = 'provider:region.v1'
  const config = { ...cfg(), mcpServers: { [name]: { transport: 'stdio', command: '/bin/demo', enabled: false } } }
  const admission = `mcp:${name}:admission`
  let baseline = { ...view(4, config), units: [
    { unit: admission, status: 'pending' },
    ...['identity', 'listener', 'computer_creation', 'mode', 'tools', `mcp:${name}:connection`, `mcp:${name}:policy`, `mcp:${name}:reconnect`, `mcp:${name}:unknown`].map(unit => ({ unit, status: 'pending' })),
  ] }
  globalThis.fetch = async () => reply(baseline)
  await state.refreshSettings()
  assert.deepEqual(state.pending.value, [admission])
  assert.equal(state.canApplySaved.value, true)
  assert.equal(state.needsRestart.value, false)
  baseline = { ...baseline, effective: null }
  await state.refreshSettings()
  assert.deepEqual(state.pending.value, [admission])
  baseline = { ...baseline, effective: config, units: baseline.units.map(unit => unit.unit === admission ? { ...unit, status: 'applied' } : unit) }
  await state.refreshSettings()
  assert.deepEqual(state.pending.value, [])
  assert.equal(state.canApplySaved.value, false)
})

for (const [name, runtimeEnabled, lostResponse] of [
  ['sample', true, false],
  ['provider:region.v1', false, false],
  ['sample', true, true],
]) {
  test(`mounted MCP Apply disable scopes the saved ${name} definition (${runtimeEnabled ? 'effective enabled' : 'legacy admission pending'}${lostResponse ? ', retry' : ''})`, async () => {
    const { state, mount } = harness()
    const definition = { transport: 'streamable-http', url: 'https://saved.example.test/mcp', bearer_token_file: '/saved/token', enabled: false, modes: ['docker'], init_timeout: '120s', call_timeout: '45s', health_interval: '30s' }
    const other = { transport: 'stdio', command: '/bin/other', args: ['one two', ''], env: { KEY: 'saved' }, enabled: false }
    const desired = { ...cfg('saved image', 9000), mode: 'local', mcpServers: { [name]: definition, other } }
    const effective = { ...cfg(), mcpServers: { [name]: { ...definition, enabled: runtimeEnabled }, other: { ...other, enabled: true } } }
    const unit = `mcp:${name}:admission`
    let baseline = { ...view(4, desired, effective), units: [{ unit, status: 'pending' }, { unit: 'mode', status: 'pending' }, { unit: 'mcp:other:admission', status: 'pending' }] }
    let previews = 0, mcpGets = 0
    const writes = []
    globalThis.fetch = async (url, opts) => {
      if (url.endsWith('/mcp')) {
        assert.equal(opts.method, 'GET')
        mcpGets++
        return reply({ canAct: true, servers: [{ name, enabled: baseline.effective.mcpServers[name].enabled, applicable: true, state: 'ready' }] })
      }
      if (opts.method === 'GET') { assert.ok(url.endsWith('/settings')); return reply(baseline) }
      const body = JSON.parse(opts.body)
      const request = { scope: 'mcp', base_revision: 4, changes: {}, servers: { [name]: definition }, apply: true }
      if (url.endsWith('/preview')) {
        previews++
        assert.deepEqual(body, request)
        return reply({ ...plan(4, `mcpServers.${name}.admission`), groups: [{ key: unit, units: [unit], strategy: 'H', active: 2, requires_confirmation: true, warnings: [] }] })
      }
      assert.equal(opts.method, 'PATCH')
      assert.ok(url.endsWith('/settings'))
      assert.match(body.idempotency_key, /^[a-f0-9]{32}$/)
      assert.deepEqual(body, { ...request, confirmation: 'confirm-4', idempotency_key: body.idempotency_key })
      writes.push(opts.body)
      if (lostResponse && writes.length === 1) throw new TypeError('disable response lost')
      baseline = { ...baseline, effective: { ...effective, mcpServers: { ...effective.mcpServers, [name]: definition } }, operation: op(4), units: baseline.units.map(item => item.unit === unit ? { ...item, status: 'applied' } : item) }
      return reply(baseline.operation)
    }
    await state.refreshSettings()
    state.setValue('mode', 'mode', 'restricted')
    state.setValue('computer', 'docker_execution.image', 'unsaved image')
    state.setValue('system', 'http.port', 9090)
    state.mcpDefaults.value = { revision: 4, servers: { factory: { transport: 'stdio', command: '/bin/factory' } } }
    const editor = mount('views/McpServersView').state
    await vue.nextTick()
    assert.equal(mcpGets, 1, 'mounted page loads MCP state')
    editor.open(name)
    const cleanDraft = editor.draft.value
    assert.equal(editor.dirty(cleanDraft), false, 'saved disable must not depend on drawer dirtiness')
    editor.open('other')
    const otherDraft = editor.draft.value
    otherDraft.editor.command = '/bin/unsaved-other'
    editor.open(name)
    assert.equal(editor.canApplyDisable(name), true)
    assert.ok(state.pending.value.includes(unit))
    let applying = editor.applyDisable(name)
    await nextReview(state)
    assert.equal(state.review.value.request.scope, 'mcp')
    assert.deepEqual(state.review.value.request.servers, { [name]: definition })
    assert.equal(writes.length, 0)
    state.answerReview(false)
    assert.equal(await applying, false)
    assert.equal(writes.length, 0)
    applying = editor.applyDisable(name)
    await nextReview(state)
    assert.equal(editor.locked.value, true)
    assert.equal(await editor.applyDisable(name), false, 'review lock prevents a duplicate submission')
    state.answerReview(true)
    assert.equal(await applying, !lostResponse)
    if (lostResponse) {
      assert.equal(state.retryScope.value, 'mcp')
      assert.equal(editor.locked.value, true)
      assert.equal(await editor.applyDisable(name), false)
      await state.retryWrite()
      assert.equal(state.retryPending.value, false)
      assert.equal(writes.length, 2)
      assert.equal(writes[0], writes[1], 'retry preserves the complete payload and idempotency key')
    } else assert.equal(writes.length, 1)
    assert.equal(previews, 2, 'retry must not re-preview')
    assert.equal(mcpGets, 2, 'successful application reloads MCP state')
    assert.equal(editor.status.value.servers[0].enabled, false)
    assert.equal(editor.canApplyDisable(name), false)
    assert.equal(state.settings.value.desired.mode, 'local')
    assert.equal(state.settings.value.effective.mode, 'docker')
    assert.equal(state.value('mode', 'mode'), 'restricted')
    assert.equal(state.value('computer', 'docker_execution.image'), 'unsaved image')
    assert.equal(state.value('system', 'http.port'), 9090)
    assert.deepEqual(state.settings.value.desired.mcpServers.other, other)
    assert.equal(otherDraft.editor.command, '/bin/unsaved-other')
    assert.equal(editor.draft.value, cleanDraft, 'applying saved disable does not discard or close an editor')
    assert.equal(editor.dirty(cleanDraft), false)
    assert.equal(state.mcpDraftDirty.value, true)
    assert.ok(state.mcpDefaults.value.servers.factory)
  })
}

for (const [name, desiredEnabled, runtimeEnabled, admissionStatus] of [
  ['provider', false, false, 'applied'],
  ['provider', false, true, 'pending_cleanup'],
  ['provider:region.v1', false, false, 'pending_cleanup'],
  ['provider:region.v1', false, true, 'pending_cleanup'],
  ['provider', true, true, 'pending'],
  ['provider', undefined, true, 'pending'],
]) {
  test(`mounted MCP Apply disable is unavailable for ${name}, desired=${desiredEnabled}, effective=${runtimeEnabled}, admission=${admissionStatus}`, async () => {
    const { state, mount } = harness()
    const definition = { transport: 'stdio', command: '/bin/demo', enabled: desiredEnabled }
    const otherName = name === 'provider' ? 'provider:region.v1' : 'provider'
    const desired = { ...cfg(), mcpServers: { [name]: definition, [otherName]: { ...definition, enabled: false } } }
    const effective = { ...desired, mcpServers: { ...desired.mcpServers, [name]: { ...definition, enabled: runtimeEnabled } } }
    let writes = 0
    globalThis.fetch = async (url, opts) => {
      if (url.endsWith('/mcp')) return reply({ canAct: true, servers: [] })
      if (opts.method === 'GET') return reply({ ...view(4, desired, effective), units: [
        { unit: `mcp:${name}:admission`, status: admissionStatus },
        { unit: `mcp:${name}:connection`, status: 'pending' },
        { unit: `mcp:${otherName}:admission`, status: 'pending' },
      ] })
      writes++
      return reply(op(4))
    }
    await state.refreshSettings()
    const editor = mount('views/McpServersView').state
    assert.equal(editor.canApplyDisable(name), false)
    assert.equal(editor.canApplyDisable(otherName), true, 'legacy names and their prefixes have independent admission state')
    assert.equal(editor.canApplyDisable('missing'), false)
    assert.equal(await editor.applyDisable(name), false)
    assert.equal(writes, 0, 'no preview or write when applied, enabled, or cleanup is already pending')
    assert.equal(state.review.value, undefined)
  })
}

test('MCP Apply disable button uses the mounted eligibility guard and both language labels', () => {
  const { messages } = harness()
  const component = readFileSync(new URL('../src/views/McpServersView.vue', import.meta.url), 'utf8')
  assert.match(component, /<NButton v-if="canApplyDisable\(name\)"[^>]*:disabled="locked" @click="applyDisable\(name\)">\{\{ t\('settings\.applyDisable'\) \}\}<\/NButton>/)
  assert.equal(messages().en.settings.applyDisable, 'Apply disable')
  assert.equal(messages().zh.settings.applyDisable, '应用禁用')
})

test('save scopes fields, polls without overwriting other drafts, and never injects mode', async () => {
  const { state } = harness()
  let baseline = view(1), writes = 0
  globalThis.fetch = async (url, opts) => {
    if (opts.method === 'GET') return reply(baseline)
    const request = JSON.parse(opts.body)
    assert.deepEqual(request.changes, { 'docker_execution.image': 'next' })
    assert.equal(request.scope, 'computer')
    assert.equal(request.base_revision, 1)
    assert.equal(opts.cache, 'no-store')
    if (url.endsWith('/preview')) return reply(plan(1))
    assert.equal(opts.method, 'PATCH')
    assert.match(request.idempotency_key, /^[a-f0-9]{32}$/)
    baseline = view(2, cfg('next'), cfg(), op(2, 'pending'))
    writes++
    return reply(baseline.operation)
  }
  await state.refreshSettings()
  state.setValue('computer', 'docker_execution.image', 'next')
  state.setValue('computer', 'docker_execution.state_dir', '/not-editable')
  state.setValue('system', 'http.port', 9090)
  assert.equal(await state.submit('computer', { apply: false, done: () => state.discard('computer') }), true)
  assert.equal(writes, 1)
  assert.equal(state.value('system', 'http.port'), 9090)
  assert.equal(state.stale('system'), true)
  assert.deepEqual(state.rollbackValues('computer'), { 'docker_execution.image': 'base' })
  assert.deepEqual(state.pending.value, ['computer_creation'])
})

test('rebasing tool toggles preserves unrelated concurrent additions and removals', async () => {
  const { state } = harness()
  let baseline = view(1, { ...cfg(), disabled_tools: ['sample', 'other'] })
  const writes = []
  globalThis.fetch = async (url, opts) => {
    if (opts.method === 'GET') return reply(baseline)
    const body = JSON.parse(opts.body)
    assert.equal(body.base_revision, 3)
    assert.deepEqual(body.changes.disabled_tools, ['newer', 'my-choice'])
    if (url.endsWith('/preview')) return reply(plan(3, 'disabled_tools'))
    writes.push(body)
    baseline = view(4, { ...cfg(), disabled_tools: body.changes.disabled_tools }, undefined, op(4))
    return reply(baseline.operation)
  }
  await state.refreshSettings()
  state.setValue('tools', 'disabled_tools', ['other', 'my-choice'])
  baseline = view(2, { ...cfg(), disabled_tools: ['sample', 'another-tab'] })
  await state.refreshSettings()
  assert.deepEqual(state.value('tools', 'disabled_tools'), ['another-tab', 'my-choice'])
  state.setValue('tools', 'disabled_tools', ['my-choice'])
  baseline = view(3, { ...cfg(), disabled_tools: ['sample', 'another-tab', 'newer'] })
  await state.refreshSettings()
  assert.deepEqual(state.value('tools', 'disabled_tools'), ['newer', 'my-choice'])
  const saving = state.submit('tools', { apply: false })
  await nextReview(state)
  assert.deepEqual(state.review.value.notes, ['rebase'])
  state.answerReview(true)
  assert.equal(await saving, true)
  assert.equal(writes.length, 1)
})

test('the initial unauthenticated settings request does not show an expired session', async () => {
  const { state, auth } = harness()
  auth.installAuthInterceptor()
  globalThis.fetch = async () => reply({}, 401)
  assert.equal(await state.refreshSettings(), false)
  assert.equal(auth.authed.value, false)
  assert.equal(auth.sessionEnded.value, false)
})

test('Computer host-port drafts survive revision polling and clear on discard or session end', async () => {
  const { state, auth } = harness()
  auth.installAuthInterceptor()
  const path = 'docker_execution.host_ports'
  const draft = { ...defaultHostPorts, playwright_mcp: 51234 }
  let baseline = officialView(1, 'alibaba'), failSession = false
  globalThis.fetch = async () => failSession ? reply({}, 401) : reply(baseline)
  await state.refreshSettings()
  state.setValue('computer', path, draft)
  baseline = { ...officialView(2, 'alibaba'), boot_id: 'next-boot' }
  await state.refreshSettings()
  assert.deepEqual(state.value('computer', path), draft)
  assert.equal(state.stale('computer'), true)
  state.discard('computer')
  assert.deepEqual(state.value('computer', path), defaultHostPorts)
  state.setValue('computer', path, draft)
  failSession = true
  assert.equal(await state.refreshSettings(), false)
  assert.equal(auth.sessionEnded.value, true)
  assert.equal(auth.authed.value, false)
  assert.equal(state.dirtyCount('computer'), 0)
  assert.equal(await state.refreshSettings(), false)
  assert.equal(auth.sessionEnded.value, true)
  failSession = false
  await auth.useAuth().login('test-token')
  assert.equal(auth.sessionEnded.value, false)
  assert.equal(auth.authed.value, true)
})

test('unknown write outcome retries identical payload and idempotency key without re-previewing', async () => {
  const { state } = harness()
  let baseline = view(1), bodies = [], previews = 0
  globalThis.fetch = async (url, opts) => {
    if (opts.method === 'GET') return reply(baseline)
    if (url.endsWith('/preview')) { previews++; return reply(plan(1, 'disabled_tools')) }
    bodies.push(opts.body)
    if (bodies.length === 1) {
      baseline = view(2, { ...cfg(), disabled_tools: [] }, cfg(), op(2))
      throw new TypeError('disconnected after write')
    }
    return reply(baseline.operation)
  }
  await state.refreshSettings()
  state.setValue('tools', 'disabled_tools', [])
  const save = () => state.submit('tools', { apply: true, done: () => state.discard('tools') })
  assert.equal(await save(), false)
  assert.equal(state.retryPending.value, true)
  await state.refreshSettings()
  assert.equal(state.dirtyCount('tools'), 1)
  assert.equal(await save(), false)
  await state.retryWrite()
  assert.equal(state.retryPending.value, false)
  assert.equal(state.dirtyCount('tools'), 0)
  assert.equal(previews, 1)
  assert.equal(bodies.length, 2)
  assert.equal(bodies[0], bodies[1])
})

test('an archived receipt resolves an uncertain write without reapplying old settings or clearing other drafts', async () => {
  const { state, mount } = harness()
  let baseline = view(1), previews = 0, completed
  const bodies = []
  const { plan: _plan, units: _units, ...metadata } = op(2)
  const receipt = { ...metadata, details_archived: true, archived_kind: 'settings' }
  globalThis.fetch = async (url, opts) => {
    if (opts.method === 'GET') return reply(baseline)
    if (url.endsWith('/preview')) { previews++; return reply(plan(1, 'disabled_tools')) }
    bodies.push(opts.body)
    if (bodies.length === 1) {
      baseline = view(100, { ...cfg('current'), disabled_tools: [] }, undefined, { ...op(100), operation_id: 'b'.repeat(32) })
      throw new TypeError('write response lost')
    }
    return reply(receipt)
  }
  await state.refreshSettings()
  state.setValue('tools', 'disabled_tools', [])
  state.setValue('system', 'http.port', 9090)
  assert.equal(await state.submit('tools', { apply: false, done: result => { completed = result; state.discard('tools') } }), false)
  await state.refreshSettings()
  await state.retryWrite()
  const status = mount('components/SettingsStatus').state
  assert.equal(state.retryPending.value, false)
  assert.equal(completed.details_archived, true)
  assert.equal(completed.operation_id, receipt.operation_id)
  assert.equal(state.operation.value.operation_id, baseline.operation.operation_id)
  assert.equal(state.operation.value.cancelable, false)
  assert.equal(status.failure.value, false)
  baseline = view(100, baseline.desired, baseline.effective, receipt)
  await state.refreshSettings()
  assert.deepEqual(status.operationUnits.value, [])
  assert.equal(status.failure.value, false)
  assert.equal(state.settings.value.revision, 100)
  assert.equal(state.value('computer', 'docker_execution.image'), 'current')
  assert.equal(state.value('system', 'http.port'), 9090)
  assert.equal(state.dirtyCount('tools'), 0)
  assert.equal(previews, 1)
  assert.equal(bodies.length, 2)
  assert.equal(bodies[0], bodies[1])
})

test('session expiry discards an uncertain Settings write instead of replaying it after login', async () => {
  const { state, auth } = harness()
  auth.installAuthInterceptor()
  let expired = false, writes = 0
  globalThis.fetch = async (url, opts) => {
    if (url.endsWith('/login')) return new Response(null, { status: 204 })
    if (opts.method === 'GET') return expired ? reply({}, 401) : reply(view(1))
    if (url.endsWith('/preview')) return reply(plan(1, 'disabled_tools'))
    writes++
    throw new TypeError('lost the write response')
  }
  await state.refreshSettings()
  state.setValue('tools', 'disabled_tools', [])
  state.setValue('system', 'http.port', 9090)
  assert.equal(await state.submit('tools', { apply: false }), false)
  assert.equal(state.retryPending.value, true)
  expired = true
  assert.equal(await state.refreshSettings(), false)
  assert.equal(auth.sessionEnded.value, true)
  assert.equal(state.settings.value, undefined)
  assert.equal(state.retryPending.value, false)
  assert.equal(state.problem.value, undefined)
  assert.equal(state.dirtyCount('tools'), 0)
  assert.equal(state.dirtyCount('system'), 0)
  await state.retryWrite()
  expired = false
  await auth.useAuth().login('new-session')
  await state.refreshSettings()
  await state.retryWrite()
  assert.equal(writes, 1)
  assert.equal(state.operation.value, undefined)
})

test('session expiry cancels an open impact review without sending its Settings write', async () => {
  const { state, auth } = harness()
  auth.installAuthInterceptor()
  let expired = false, writes = 0
  globalThis.fetch = async (url, opts) => {
    if (opts.method === 'GET') return expired ? reply({}, 401) : reply(view(1))
    if (url.endsWith('/preview')) return reply({ ...plan(1), requires_confirmation: true })
    writes++
    return reply(op(2))
  }
  await state.refreshSettings()
  state.setValue('computer', 'docker_execution.image', 'next')
  const saving = state.submit('computer', { apply: true })
  await nextReview(state)
  expired = true
  assert.equal(await state.refreshSettings(), false)
  assert.equal(await saving, false)
  assert.equal(state.review.value, undefined)
  assert.equal(state.busy.value, undefined)
  assert.equal(state.dirtyCount('computer'), 0)
  state.answerReview(true)
  assert.equal(writes, 0)
})

for (const lostResponse of [false, true]) {
  test(`a delayed Settings write ${lostResponse ? 'network failure' : 'success'} cannot revive state after session expiry`, async () => {
    const { state, auth } = harness()
    auth.installAuthInterceptor()
    let completeWrite, expired = false, writes = 0, callbacks = 0
    const pendingWrite = new Promise(resolve => { completeWrite = resolve })
    globalThis.fetch = async (url, opts) => {
      if (url.endsWith('/login')) return new Response(null, { status: 204 })
      if (opts.method === 'GET') return expired ? reply({}, 401) : reply(view(4))
      if (url.endsWith('/preview')) return reply(plan(4, 'disabled_tools'))
      writes++
      await pendingWrite
      if (lostResponse) throw new TypeError('late connection loss')
      return reply(op(5))
    }
    await state.refreshSettings()
    state.setValue('tools', 'disabled_tools', [])
    const saving = state.submit('tools', { apply: false, done: () => { callbacks++ } })
    for (let i = 0; i < 12 && !writes; i++) await new Promise(resolve => setImmediate(resolve))
    assert.equal(writes, 1)
    expired = true
    assert.equal(await state.refreshSettings(), false)
    expired = false
    await auth.useAuth().login('new-session')
    await state.refreshSettings()
    state.setValue('system', 'http.port', 9090)
    completeWrite()
    assert.equal(await saving, false)
    assert.equal(state.settings.value.revision, 4)
    assert.equal(state.value('system', 'http.port'), 9090)
    assert.equal(state.operation.value, undefined)
    assert.equal(state.retryPending.value, false)
    assert.equal(state.problem.value, undefined)
    assert.equal(callbacks, 0)
    assert.equal(writes, 1)
  })
}

test('MCP reconnect reviews only the installed service and retries the identical write', async () => {
  const { state } = harness()
  const unit = 'mcp:sample:reconnect'
  const reviewed = { base_revision: 3, changes: [], requires_confirmation: true, confirmation: 'mcp-confirm', groups: [{ key: unit, units: [unit], strategy: 'R', active: 2, requires_confirmation: true, warnings: [] }] }
  const result = { ...op(3, 'timed_out', [{ unit, status: 'timed_out' }]), base_revision: 3, plan: reviewed, mcp_reconnect: { server: 'sample', error_type: 'drain_timeout' } }
  let baseline = view(3, cfg('saved-pending'), cfg()), previews = 0
  const writes = []
  globalThis.fetch = async (url, opts) => {
    if (opts.method === 'GET') return reply(baseline)
    const body = JSON.parse(opts.body)
    assert.equal(opts.cache, 'no-store')
    if (url.endsWith('/settings/mcp/reconnect/preview')) {
      previews++
      assert.deepEqual(body, { base_revision: 3, server: 'sample' })
      return reply(reviewed)
    }
    assert.ok(url.endsWith('/settings/mcp/reconnect'))
    assert.equal(body.confirmation, reviewed.confirmation)
    assert.match(body.idempotency_key, /^[a-f0-9]{32}$/)
    assert.deepEqual(Object.keys(body).sort(), ['base_revision', 'confirmation', 'idempotency_key', 'server'])
    writes.push(opts.body)
    if (writes.length === 1) throw new TypeError('lost the write response')
    baseline = { ...baseline, operation: result }
    return reply(result, 202)
  }
  await state.refreshSettings()
  state.setValue('computer', 'docker_execution.image', 'unsaved-draft')
  const first = state.reconnectMcp('sample')
  await nextReview(state)
  assert.equal(state.review.value.request.scope, 'mcp_reconnect')
  assert.equal(writes.length, 0)
  state.answerReview(false)
  assert.equal(await first, false)
  assert.equal(writes.length, 0)
  const confirmed = state.reconnectMcp('sample')
  await nextReview(state)
  state.answerReview(true)
  assert.equal(await confirmed, false)
  assert.equal(state.retryScope.value, 'mcp_reconnect')
  assert.equal(await state.reconnectMcp('sample'), false)
  await state.retryWrite()
  assert.deepEqual(writes, [writes[0], writes[0]])
  assert.equal(previews, 2)
  assert.equal(state.operation.value.status, 'timed_out')
  assert.equal(state.active.value, false)
  assert.equal(state.settings.value.revision, 3)
  assert.equal(state.value('computer', 'docker_execution.image'), 'unsaved-draft')
  assert.deepEqual(state.pending.value, ['computer_creation'])
})

test('409 rebases without erasing the draft and requires a fresh explicit confirmation', async () => {
  const { state } = harness()
  let baseline = view(1), attempts = 0
  globalThis.fetch = async (url, opts) => {
    if (opts.method === 'GET') return reply(baseline)
    const body = JSON.parse(opts.body)
    if (url.endsWith('/preview')) return reply(plan(body.base_revision))
    if (++attempts === 1) {
      baseline = view(2, cfg('another operator'))
      return reply({ error: { type: 'revision_conflict', message: 'do not expose raw input' } }, 409)
    }
    assert.equal(body.base_revision, 2)
    assert.equal(body.confirmation, 'confirm-2')
    assert.deepEqual(body.changes, { 'docker_execution.image': 'my draft' })
    baseline = view(3, cfg('my draft'), cfg('another operator'), op(3, 'pending'))
    return reply(baseline.operation)
  }
  await state.refreshSettings()
  state.setValue('computer', 'docker_execution.image', 'my draft')
  assert.equal(await state.submit('computer', { apply: false }), false)
  assert.equal(state.settings.value.revision, 2)
  assert.equal(state.value('computer', 'docker_execution.image'), 'my draft')
  const second = state.submit('computer', { apply: false })
  await nextReview(state)
  assert.equal(attempts, 1)
  assert.deepEqual(state.review.value.notes, ['rebase'])
  state.answerReview(true)
  assert.equal(await second, true)
})

test('a visible stale draft requires review even before any 409; a new revision invalidates the open review', async () => {
  const { state } = harness()
  let baseline = view(1), writes = 0
  const bases = []
  globalThis.fetch = async (url, opts) => {
    if (opts.method === 'GET') return reply(baseline)
    const request = JSON.parse(opts.body)
    assert.deepEqual(request.changes, { 'docker_execution.image': 'my draft' })
    assert.equal(request.base_revision, baseline.revision)
    if (url.endsWith('/preview')) { bases.push(request.base_revision); return reply(plan(request.base_revision)) }
    writes++
    return reply(op(4, 'pending'))
  }
  await state.refreshSettings()
  state.setValue('computer', 'docker_execution.image', 'my draft')
  baseline = view(2, cfg('other operator'))
  await state.refreshSettings()
  assert.equal(state.revisionConflict.has('computer'), false)
  assert.equal(state.stale('computer'), true)
  let save = state.submit('computer', { apply: false })
  await nextReview(state)
  assert.deepEqual(state.review.value.notes, ['rebase'])
  baseline = view(3, cfg('newest saved value'))
  await state.refreshSettings()
  state.answerReview(true)
  assert.equal(await save, false)
  assert.equal(writes, 0)
  assert.equal(state.value('computer', 'docker_execution.image'), 'my draft')
  save = state.submit('computer', { apply: false })
  await nextReview(state)
  state.answerReview(true)
  assert.equal(await save, true)
  assert.deepEqual(bases, [2, 3])
  assert.equal(writes, 1)
})

test('derived MCP changes appear in review but Computer saves send only the host-port object', async () => {
  const { state, mount } = harness()
  const ports = 'docker_execution.host_ports'
  const current = officialConfig('alibaba')
  current.mcpServers = {
    browser: { transport: 'streamable-http', url: 'http://127.0.0.1:8931/mcp', bearer_token_file: '/alias/browser-token', enabled: false, modes: [] },
    other: { transport: 'streamable-http', url: 'http://127.0.0.1:8931/mcp', bearer_token_file: '/independent/token' },
  }
  const previous = { ...current, mcpServers: { retired: current.mcpServers.browser, other: current.mcpServers.other } }
  const patch = []
  const edited = { ...defaultHostPorts, playwright_mcp: 18931 }
  globalThis.fetch = async (url, opts) => {
    if (opts.method === 'GET') return reply(officialView(1, 'alibaba', 'alibaba', { desired: current, effective: previous, desired_computer_mcp: ['browser'], effective_computer_mcp: ['retired'] }))
    const request = JSON.parse(opts.body)
    assert.deepEqual(request.changes, { [ports]: edited })
    assert.equal(Object.hasOwn(request, 'servers'), false)
    if (url.endsWith('/preview')) return reply({ ...plan(1, ports), changes: [{ path: ports }, { path: 'mcpServers.browser.connection', sensitive: true }] })
    patch.push(request)
    if (patch.length === 1) return reply({ error: { type: 'preview_expired' } }, 409)
    return reply(op(2, 'pending'))
  }
  await state.refreshSettings()
  assert.deepEqual([...state.computerMcpAssociations.value], ['browser', 'retired'])
  state.setValue('system', 'http.port', 9090)
  state.setValue('computer', ports, edited)
  const group = mount('components/SettingsGroup', { scope: 'computer' })
  let save = group.exposed.save(false)
  await nextReview(state)
  assert.deepEqual(state.review.value.notes, ['linked'])
  assert.deepEqual(state.review.value.comparisons[ports], { before: defaultHostPorts, after: edited })
  state.answerReview(false)
  assert.equal(await save, false)
  assert.equal(patch.length, 0)
  save = group.exposed.save(false)
  await nextReview(state)
  state.answerReview(true)
  assert.equal(await save, false)
  assert.equal(state.problem.value.code, 'preview_expired')
  assert.deepEqual(state.value('computer', ports), edited)
  // Even a programmatic Computer submission cannot send MCP edits.
  save = state.submit('computer', { apply: false, servers: { browser: null } })
  await nextReview(state)
  state.answerReview(true)
  assert.equal(await save, true)
  assert.equal(patch.length, 2)
  assert.notEqual(patch[0].idempotency_key, patch[1].idempotency_key)
  assert.equal(state.value('system', 'http.port'), 9090)
})

test('rebasing an open MCP draft preserves linked changes to untouched fields and identifies overlaps', () => {
  const { state } = harness()
  const original = { transport: 'streamable-http', url: 'http://127.0.0.1:8931/mcp', enabled: true, modes: [] }
  const latest = { ...original, url: 'http://127.0.0.1:18931/mcp' }
  assert.deepEqual(state.rebaseMcpDefinition(original, { ...original, enabled: false }, latest), {
    definition: { ...latest, enabled: false }, conflicts: [],
  })
  const customized = { ...original, url: 'https://replacement.invalid/mcp' }
  assert.deepEqual(state.rebaseMcpDefinition(original, customized, latest), { definition: customized, conflicts: ['url'] })
  assert.deepEqual(state.rebaseMcpDefinition(original, customized, { ...original, bearer_token_file: '/other/token' }), {
    definition: customized, conflicts: ['bearer_token_file'],
  })
  assert.deepEqual(state.rebaseMcpDefinition(original, customized, { transport: 'stdio', command: '/bin/custom', args: ['one two', ''], modes: [] }), {
    definition: { transport: 'streamable-http', url: customized.url, modes: [] }, conflicts: ['transport', 'url', 'command', 'args'],
  })
})

test('validation problems are retained with their own group when another group saves', async () => {
  const { state } = harness()
  globalThis.fetch = async (url, opts) => {
    if (opts.method === 'GET') return reply(view(1))
    const { scope } = JSON.parse(opts.body)
    if (scope === 'computer') return reply({ error: { type: 'invalid_settings', field: 'docker_execution.image' } }, 422)
    if (url.endsWith('/preview')) return reply(plan(1, 'disabled_tools'))
    return reply(op(2))
  }
  await state.refreshSettings()
  state.setValue('computer', 'docker_execution.image', 'bad')
  assert.equal(await state.submit('computer', { apply: false }), false)
  state.setValue('tools', 'disabled_tools', [])
  assert.equal(await state.submit('tools', { apply: true }), true)
  assert.equal(state.groupProblem('computer').field, 'docker_execution.image')
  state.setValue('computer', 'docker_execution.image', 'updated')
  assert.equal(state.groupProblem('computer'), undefined)
})

test('MCP validation marks only the exact definition and known field open in the drawer', async () => {
  const { state, mount } = harness()
  const name = 'provider:region.v1'
  const definitions = { [name]: { transport: 'stdio', command: '/bin/demo' } }
  let field = 'mcpServers.provider.call_timeout'
  globalThis.fetch = async (url, opts) => {
    if (url.endsWith('/mcp/servers')) return reply({ servers: [] })
    if (opts.method === 'GET') return reply(view(1, { ...cfg(), mcpServers: definitions }))
    assert.ok(url.endsWith('/preview'))
    return reply({ error: { type: 'invalid_settings', field } }, 422)
  }
  await state.refreshSettings()
  const editor = mount('views/McpServersView').state
  editor.open(name)
  editor.draft.value.editor.command = '/bin/next'
  await editor.save(false)
  await vue.nextTick()
  assert.equal(editor.error.value, undefined)
  field = `mcpServers.${name}.call_timeout`
  await editor.save(false)
  await vue.nextTick()
  assert.deepEqual(editor.error.value, { field: 'call_timeout', code: 'fieldRejected' })
})

test('MCP token validation distinguishes loopback literals from lookalike hostnames', async () => {
  const { state, mount } = harness()
  globalThis.fetch = async url => url.endsWith('/mcp/servers') ? reply({ servers: [] }) : reply(view(1))
  await state.refreshSettings()
  const component = mount('views/McpServersView').state
  component.open()
  const draft = component.draft.value
  draft.name = 'loopback-check'
  draft.editor.transport = 'streamable-http'
  draft.editor.bearer_token_file = '/private/test-token'
  for (const host of ['localhost', 'localhost.', '127.0.0.1', '127.1.2.3', '[::1]', '[::ffff:127.0.0.1]']) {
    draft.editor.url = `http://${host}:8931/mcp`
    assert.equal(component.validate(draft), true, `${host} should be recognized as loopback`)
  }
  for (const host of ['localhost.example.test', 'localhostevil.example.test', '127.example.test', '127.0.0.1.example.test', '192.168.1.1', '[::]', '[::ffff:128.0.0.1]']) {
    draft.editor.url = `http://${host}:8931/mcp`
    assert.equal(component.validate(draft), undefined, `${host} must require HTTPS`)
    assert.deepEqual(component.error.value, { field: 'bearer_token_file', code: 'tokenHTTPS' })
    draft.editor.url = `https://${host}:8931/mcp`
    assert.equal(component.validate(draft), true, `${host} can use a token over HTTPS`)
    draft.editor.url = `http://${host}:8931/mcp`
    draft.editor.bearer_token_file = ''
    assert.equal(component.validate(draft), true, `${host} can use HTTP without a token`)
    draft.editor.bearer_token_file = '/private/test-token'
  }
})

test('global apply previews only the saved revision and cancel leaves that target unchanged', async () => {
  const { state } = harness()
  let baseline = view(4, cfg('target'), cfg(), op(4, 'pending'))
  globalThis.fetch = async (url, opts) => {
    if (opts.method === 'GET') return reply(baseline)
    const body = JSON.parse(opts.body)
    if (url.endsWith('/preview')) {
      assert.deepEqual(body, { scope: 'apply', base_revision: 4, apply: true })
      return reply({ ...plan(4), changes: [{ path: 'mcpServers.browser.connection', strategy: 'R', unit: 'mcp:browser:connection' }] })
    }
    if (url.endsWith('/apply')) {
      assert.deepEqual(Object.keys(body).sort(), ['confirmation', 'idempotency_key', 'revision'])
      assert.equal(body.revision, 4)
      baseline = { ...baseline, operation: { ...op(4, 'draining'), cancelable: true } }
    } else {
      assert.ok(url.endsWith(`/operations/${baseline.operation.operation_id}/cancel`))
      baseline = { ...baseline, operation: op(4, 'canceled') }
    }
    return reply(baseline.operation)
  }
  await state.refreshSettings()
  state.setValue('system', 'http.port', 9001)
  const save = state.submit('apply', { apply: true })
  await nextReview(state)
  assert.deepEqual(state.review.value.notes, [])
  state.answerReview(true)
  assert.equal(await save, true)
  await state.cancelOperation()
  assert.equal(state.operation.value.status, 'canceled')
  assert.equal(state.value('computer', 'docker_execution.image'), 'target')
  assert.equal(state.value('system', 'http.port'), 9001)
})

test('applying a target mode group sends only the confirmed saved scope and preserves drafts', async () => {
  const { state } = harness()
  let baseline = view(4, cfg('saved image', 9000), cfg())
  const writes = []
  globalThis.fetch = async (url, opts) => {
    if (opts.method === 'GET') return reply(baseline)
    const body = JSON.parse(opts.body)
    if (url.endsWith('/preview')) {
      assert.deepEqual(body, { scope: 'apply', apply_scope: 'computer', base_revision: 4, apply: true })
      return reply({ ...plan(4), requires_confirmation: true, changes: [{ path: 'mcpServers.browser.connection', strategy: 'R', unit: 'mcp:browser:connection' }] })
    }
    assert.ok(url.endsWith('/apply'))
    assert.match(body.idempotency_key, /^[a-f0-9]{32}$/)
    assert.deepEqual(body, { revision: 4, apply_scope: 'computer', confirmation: 'confirm-4', idempotency_key: body.idempotency_key })
    writes.push(body)
    baseline = view(4, baseline.desired, cfg('saved image'), op(4))
    return reply(baseline.operation, 202)
  }
  await state.refreshSettings()
  state.setValue('computer', 'docker_execution.image', 'unsaved image')
  state.setValue('system', 'http.port', 9090)
  let saved
  const applying = state.submit('apply', { apply: true, applyScope: 'computer', base: 4, notes: ['applyTargetMode'], done: value => { saved = value } })
  await nextReview(state)
  assert.deepEqual(state.review.value.notes, ['applyTargetMode', 'linked'])
  assert.equal(writes.length, 0)
  state.answerReview(true)
  assert.equal(await applying, true)
  assert.equal(saved.operation_id, baseline.operation.operation_id)
  assert.equal(state.settings.value.revision, 4)
  assert.equal(state.value('computer', 'docker_execution.image'), 'unsaved image')
  assert.equal(state.value('system', 'http.port'), 9090)
  assert.deepEqual(state.rollbackValues('computer'), {})
  assert.deepEqual(state.rollbackValues('system'), { 'http.port': 8080 })
})

for (const flow of ['save-draft', 'use-saved', 'already-saved-mode']) {
  test(`Entering Docker (${flow}) prepares and applies pending Computer settings only in mode scope`, async () => {
    const { state, mount } = harness()
    const saveDraft = flow === 'save-draft', alreadySaved = flow === 'already-saved-mode'
    const initial = { ...officialConfig('alibaba'), mode: 'local' }
    const desired = { ...officialConfig(saveDraft ? 'alibaba' : 'debian'), mode: alreadySaved ? 'docker' : 'local' }
    const loaded = officialView(1, 'alibaba', 'alibaba', { desired, effective: initial })
    let baseline = { ...loaded, fields: [...loaded.fields, { scope: 'restricted', path: 'restricted_execution.writable_paths', strategy: 'H', unit: 'restricted_policy' }] }
    const writes = [], previews = []
    const targetPlan = revision => ({ ...templatePlan(revision), groups: [{ key: 'environment', units: ['mode', 'computer_creation'], strategy: 'R', warnings: [], active: 0, requires_confirmation: true }] })
    globalThis.fetch = async (url, opts) => {
      if (opts.method === 'GET') return reply(baseline)
      const body = JSON.parse(opts.body)
      assert.notEqual(body.apply_scope, 'computer', 'no standalone Computer apply or preparation')
      if (url.endsWith('/preview')) {
        previews.push([body.scope, body.apply, body.apply_scope])
        return reply(body.apply ? targetPlan(body.base_revision) : plan(body.base_revision, body.scope === 'mode' ? 'mode' : 'docker_execution.template_id'))
      }
      writes.push([url, body.scope ?? body.apply_scope])
      if (url.endsWith('/computer/prepare')) {
        assert.equal(body.apply_scope, 'mode')
        assert.equal(body.revision, baseline.revision)
        return reply({ id: 'prep', revision: baseline.revision, status: 'ready', has_computer: false })
      }
      if (url.endsWith('/apply')) {
        assert.equal(body.apply_scope, 'mode')
        assert.equal(body.preparation_id, 'prep')
        assert.equal(body.revision, baseline.revision)
        baseline = { ...baseline, effective: baseline.desired, operation: op(baseline.revision) }
      } else {
        assert.equal(body.apply, false)
        assert.equal(body.base_revision, baseline.revision)
        assert.deepEqual(body.changes, body.scope === 'computer' ? { 'docker_execution.template_id': 'debian' } : { mode: 'docker' })
        const next = body.scope === 'computer' ? { ...officialConfig('debian'), mode: 'local' } : { ...baseline.desired, mode: 'docker' }
        baseline = { ...baseline, revision: baseline.revision + 1, desired: next, operation: op(baseline.revision + 1, 'pending') }
      }
      return reply(baseline.operation)
    }
    await state.refreshSettings()
    state.setValue('computer', 'docker_execution.template_id', saveDraft ? 'debian' : 'alibaba')
    state.setValue('system', 'http.port', 9090)
    state.setValue('restricted', 'restricted_execution.writable_paths', ['relative-invalid-path'])
    const execution = mount('views/ExecutionView').state
    assert.equal(execution.computerInactive.value, true)
    execution.computer.value = mount('components/SettingsGroup', { scope: 'computer', inactive: true }).exposed
    execution.target.value = 'docker'
    const switching = execution.switchMode(saveDraft)
    await nextReview(state)
    if (!alreadySaved) {
      assert.equal(state.review.value.request.scope, 'mode')
      assert.equal(state.review.value.request.apply, false)
      assert.equal(writes.length, saveDraft ? 1 : 0)
      state.answerReview(true)
      await nextReview(state)
    }
    assert.equal(state.review.value.request.scope, 'apply')
    assert.equal(state.review.value.request.apply_scope, 'mode')
    assert.deepEqual(state.review.value.plan.groups[0].units, ['mode', 'computer_creation'])
    assert.ok(state.review.value.notes.includes('applyComputerWithMode'))
    state.answerReview(true)
    await nextPreparation(state)
    state.answerPreparation(false)
    await switching
    assert.equal(execution.actual.value, 'docker')
    assert.equal(execution.switching.value, false)
    assert.equal(state.settings.value.effective.docker_execution.template_id, 'debian')
    assert.equal(state.dirtyCount('computer'), saveDraft ? 0 : 1)
    assert.equal(state.value('system', 'http.port'), 9090)
    assert.deepEqual(state.value('restricted', 'restricted_execution.writable_paths'), ['relative-invalid-path'])
    assert.deepEqual(previews, [...(saveDraft ? [['computer', false, undefined]] : []), ...(!alreadySaved ? [['mode', true, undefined], ['mode', false, undefined]] : []), ['apply', true, 'mode']])
    assert.deepEqual(writes.map(([, scope]) => scope), [...(saveDraft ? ['computer'] : []), ...(!alreadySaved ? ['mode'] : []), 'mode', 'mode'])
  })
}

const restrictedPath = 'restricted_execution.writable_paths'
const restrictedUnit = 'restricted_policy'
const withRestricted = (snapshot, paths) => ({ ...snapshot, restricted_execution: { writable_paths: paths } })
function restrictedView(revision, desired, effective, operation) {
  return { ...executionView(revision, desired, effective, operation), fields: [...fields, { scope: 'restricted', path: restrictedPath, strategy: 'H', unit: restrictedUnit }] }
}

for (const result of ['failed', 'canceled', 'pending_restart', 'boot_changed', 'revision_changed', 'applied']) {
  test(`Restricted mode switch handles separate target application: ${result}`, async () => {
    const { state, mount } = harness()
    const initial = { ...cfg(), mode: 'local' }
    let baseline = restrictedView(1, withRestricted(initial, ['/saved']), withRestricted(initial, ['/initial']))
    const writes = []
    globalThis.fetch = async (url, opts) => {
      if (opts.method === 'GET') return reply(baseline)
      const body = JSON.parse(opts.body)
      if (url.endsWith('/preview')) return reply(plan(body.base_revision, body.scope === 'mode' ? 'mode' : restrictedPath))
      writes.push(body)
      if (body.scope === 'mode') {
        assert.equal(result, 'applied', 'an unsuccessful target application must never send a mode mutation')
        assert.deepEqual(body.changes, { mode: 'local-restricted' })
        const next = { ...baseline.desired, mode: 'local-restricted' }
        baseline = restrictedView(2, next, next, op(2))
        return reply(baseline.operation)
      }
      assert.ok(url.endsWith('/apply'))
      assert.equal(body.apply_scope, 'restricted')
      const changed = result === 'boot_changed' || result === 'revision_changed'
      const status = changed ? 'applied' : result
      baseline = {
        ...baseline,
        boot_id: result === 'boot_changed' ? 'new-boot' : baseline.boot_id,
        revision: result === 'revision_changed' ? 2 : baseline.revision,
        effective: status === 'applied' ? baseline.desired : baseline.effective,
        operation: { ...op(1, status, [{ unit: restrictedUnit, status }]), operation_id: 'b'.repeat(32) },
      }
      return reply(baseline.operation)
    }
    await state.refreshSettings()
    state.setValue('restricted', restrictedPath, ['/draft'])
    state.setValue('system', 'http.port', 9090)
    const execution = mount('views/ExecutionView').state
    execution.target.value = 'local-restricted'
    const switching = execution.switchMode(false)
    await nextReview(state)
    assert.equal(state.review.value.request.apply_scope, 'restricted')
    state.answerReview(true)
    if (result === 'applied') {
      await nextReview(state)
      assert.equal(state.review.value.request.scope, 'mode')
      state.answerReview(true)
    }
    await switching
    assert.equal(writes.length, result === 'applied' ? 2 : 1)
    assert.equal(execution.actual.value, result === 'applied' ? 'local-restricted' : 'local')
    assert.equal(execution.modeNotice.value, result === 'applied' ? '' : result === 'pending_restart' ? 'switchNeedsRestart' : 'switchNotDone')
    assert.equal(execution.switching.value, false)
    assert.equal(state.review.value, undefined)
    assert.deepEqual(state.value('restricted', restrictedPath), ['/draft'])
    assert.equal(state.value('system', 'http.port'), 9090)
  })
}

test('Execution save-then-switch validates only the target component and stops on its invalid draft', async () => {
  const { state, mount } = harness()
  const baseline = executionView(1, { ...cfg(), mode: 'local' })
  let previews = 0
  globalThis.fetch = async (url, opts) => {
    if (opts.method === 'GET') return reply(baseline)
    previews++
    return reply(plan(1))
  }
  await state.refreshSettings()
  state.setValue('computer', 'docker_execution.host_ports', { ...defaultHostPorts, novnc: null })
  state.setValue('system', 'http.port', 9090)
  const execution = mount('views/ExecutionView').state
  const computer = mount('components/SettingsGroup', { scope: 'computer', inactive: true })
  execution.computer.value = computer.exposed
  execution.target.value = 'docker'
  await execution.switchMode(true)
  assert.equal(previews, 0)
  assert.equal(computer.state.validation.value, true)
  assert.ok(computer.state.errors.value['docker_execution.host_ports'])
  assert.equal(execution.actual.value, 'local')
  assert.equal(execution.switching.value, false)
  assert.equal(state.value('system', 'http.port'), 9090)
})

for (const current of ['docker', 'local-restricted', 'local']) {
  for (const browsed of [undefined, 'docker', 'local-restricted', 'local']) {
    test(`Execution switch dialog defaults to running ${current} while browsing ${browsed ?? 'default'} with a different saved mode`, async () => {
      const { state, mount } = harness()
      const other = current === 'docker' ? 'local-restricted' : 'docker'
      const baseline = executionView(4, { ...cfg(), mode: other }, { ...cfg(), mode: current })
      let writes = 0
      globalThis.fetch = async (url, opts) => {
        if (!opts.method || opts.method === 'GET') return reply(baseline)
        writes++
        return reply(op(5))
      }
      await state.refreshSettings()
      const execution = mount('views/ExecutionView').state
      if (browsed) execution.choose(browsed)
      execution.openSwitch()
      assert.equal(execution.showSwitch.value, true)
      assert.equal(execution.target.value, current)
      assert.equal(execution.switchDisabled.value, true)
      assert.equal(execution.tab.value, browsed ?? current)
      await execution.switchMode(false)
      await execution.switchMode(true)
      assert.equal(writes, 0)
      execution.showSwitch.value = false
      execution.target.value = other
      execution.openSwitch()
      assert.equal(execution.target.value, current, 'reopening resets a previously selected target')
    })
  }
}

test('Execution switch dialog uses the latest running mode after refresh', async () => {
  const { state, mount } = harness()
  let baseline = executionView(4)
  globalThis.fetch = async () => reply(baseline)
  await state.refreshSettings()
  const execution = mount('views/ExecutionView').state
  execution.openSwitch()
  assert.equal(execution.target.value, 'docker')
  execution.showSwitch.value = false
  baseline = executionView(5, { ...cfg(), mode: 'local-restricted' })
  await state.refreshSettings()
  execution.openSwitch()
  assert.equal(execution.target.value, 'local-restricted')
  assert.equal(execution.switchDisabled.value, true)
})

for (const target of ['docker', 'local-restricted', 'local']) {
  test(`Execution can switch to confirmed ${target} despite unknown current and target readiness`, async () => {
    const { state, mount } = harness()
    const current = target === 'docker' ? 'local' : 'docker'
    let baseline = executionView(4, { ...cfg(), mode: current }), writes = 0
    baseline.runtime = { ...baseline.runtime, computer_unavailable_reason: 'computer_not_verified', restricted_unavailable_reason: 'restricted_not_verified' }
    globalThis.fetch = async (url, opts) => {
      if (opts.method === 'GET') return reply(baseline)
      if (url.endsWith('/preview')) return reply(plan(4, 'mode'))
      const body = JSON.parse(opts.body)
      assert.equal(body.scope, 'mode')
      assert.deepEqual(body.changes, { mode: target })
      writes++
      baseline = executionView(5, { ...baseline.desired, mode: target }, undefined, op(5))
      return reply(baseline.operation)
    }
    await state.refreshSettings()
    const execution = mount('views/ExecutionView').state
    execution.choose(target)
    execution.openSwitch()
    assert.equal(execution.target.value, current)
    assert.equal(execution.switchDisabled.value, true)
    execution.target.value = target
    assert.equal(execution.labels.value.find(option => option.value === target).disabled, false)
    assert.equal(execution.switchDisabled.value, false)
    const switching = execution.switchMode(false)
    await nextReview(state)
    state.answerReview(true)
    await switching
    assert.equal(writes, 1)
    assert.equal(execution.actual.value, target)
  })
}

for (const saveDraft of [false, true]) {
  test(`Execution unsupported choices and programmatic target block ${saveDraft ? 'save-then-switch' : 'use-saved'} without writes`, async () => {
    const { state, mount } = harness({ locale: 'en' })
    const baseline = executionView(4, { ...cfg(), mode: 'local' })
    baseline.runtime.mode_support.docker = { supported: false, reason: 'docker_unavailable' }
    baseline.runtime.mode_support['local-restricted'] = { supported: false, reason: 'platform_unavailable' }
    let writes = 0, saves = 0
    globalThis.fetch = async (url, opts) => {
      if (!opts.method || opts.method === 'GET') return reply(baseline)
      writes++
      return reply(op(5))
    }
    await state.refreshSettings()
    state.setValue('computer', 'docker_execution.image', 'draft')
    state.setValue('system', 'http.port', 9090)
    const execution = mount('views/ExecutionView').state
    execution.computer.value = { save: () => { saves++; return true } }
    execution.target.value = 'docker'
    execution.choose('docker')
    assert.equal(execution.labels.value.length, 3)
    assert.equal(execution.labels.value[0].disabled, true)
    assert.match(execution.labels.value[0].label, /Docker is unavailable/)
    assert.equal(execution.switchAvailable.value, false)
    assert.equal(execution.switchDisabled.value, true)
    execution.openSwitch()
    assert.equal(execution.showSwitch.value, false)
    await execution.switchMode(saveDraft)
    assert.equal(writes, 0)
    assert.equal(saves, 0)
    assert.equal(execution.modeNotice.value, 'reason.docker_unavailable')
    assert.equal(execution.tab.value, 'docker', 'unsupported configurations remain browsable')
    assert.equal(state.editable.value, true)
    assert.equal(state.settings.value.desired.mode, 'local')
    assert.equal(state.settings.value.effective.mode, 'local')
    assert.equal(state.value('computer', 'docker_execution.image'), 'draft')
    assert.equal(state.value('system', 'http.port'), 9090)
    assert.equal(state.review.value, undefined)
  })
}

for (const target of ['docker', 'local-restricted', 'local']) {
  test(`Execution blocks unsupported selected ${target} even while another supported alternative exists`, async () => {
    const { state, mount } = harness()
    const current = target === 'docker' ? 'local' : 'docker'
    const baseline = executionView(4, { ...cfg(), mode: current })
    baseline.runtime.mode_support[target] = { supported: false, reason: 'platform_unavailable' }
    let requests = 0, saves = 0
    globalThis.fetch = async (url, opts) => {
      if (!opts.method || opts.method === 'GET') return reply(baseline)
      requests++
      return reply(op(5))
    }
    await state.refreshSettings()
    const execution = mount('views/ExecutionView').state
    execution.computer.value = execution.restricted.value = { save: () => { saves++; return true } }
    execution.choose(target)
    execution.openSwitch()
    assert.equal(execution.showSwitch.value, true)
    assert.notEqual(execution.target.value, target, 'opening never preselects an unsupported browsed mode')
    execution.target.value = target
    assert.equal(execution.switchAvailable.value, true)
    assert.equal(execution.switchDisabled.value, true)
    await execution.switchMode(false)
    await execution.switchMode(true)
    assert.equal(requests, 0)
    assert.equal(saves, 0)
    assert.equal(execution.tab.value, target)
    assert.equal(execution.actual.value, current)
    assert.equal(execution.desired.value, current)
  })
}

for (const runtime of [undefined, {}, { computer_available: true, restricted_available: true }, { mode_support: { docker: { supported: true }, local: { supported: 'true' } } }]) {
  test(`Execution missing or unknown support never assumes local is selectable (${JSON.stringify(runtime)})`, async () => {
    const { state, mount } = harness({ locale: 'zh' })
    let writes = 0
    globalThis.fetch = async (url, opts) => {
      if (!opts.method || opts.method === 'GET') return reply({ ...view(4), runtime })
      writes++
      return reply(op(5))
    }
    await state.refreshSettings()
    const execution = mount('views/ExecutionView').state
    execution.target.value = 'local'
    const option = execution.labels.value.find(option => option.value === 'local')
    assert.equal(option.disabled, true)
    assert.match(option.label, /模式支持尚未确认/)
    assert.equal(execution.switchAvailable.value, false)
    assert.equal(execution.switchDisabled.value, true)
    await execution.switchMode(false)
    assert.equal(execution.modeNotice.value, 'reason.mode_support_unverified')
    assert.equal(writes, 0)
  })
}

test('Execution polling preserves the existing unsupported mode, browsed tab and selected target without saving', async () => {
  const { state, mount } = harness()
  let baseline = executionView(4, { ...cfg(), mode: 'local' }), writes = 0
  globalThis.fetch = async (url, opts) => {
    if (!opts.method || opts.method === 'GET') return reply(baseline)
    writes++
    return reply(op(5))
  }
  await state.refreshSettings()
  state.setValue('computer', 'docker_execution.image', 'draft')
  state.setValue('mode', 'mode', 'local-restricted')
  const execution = mount('views/ExecutionView').state
  execution.choose('local-restricted')
  execution.target.value = 'docker'
  await state.refreshSettings()
  assert.equal(execution.actual.value, 'local', 'even stronger supported modes never change existing configuration')
  baseline.runtime.mode_support.local = { supported: false, reason: 'platform_unavailable' }
  baseline.runtime.mode_support.docker = { supported: false, reason: 'docker_not_installed' }
  await state.refreshSettings()
  assert.equal(execution.actual.value, 'local')
  assert.equal(execution.desired.value, 'local')
  assert.equal(execution.tab.value, 'local-restricted')
  assert.equal(execution.target.value, 'docker', 'support loss must not silently select a different target')
  assert.equal(execution.labels.value.find(option => option.value === 'local').disabled, true)
  assert.equal(execution.switchAvailable.value, true, 'another supported mode remains usable')
  assert.equal(execution.switchDisabled.value, true)
  execution.choose('local')
  assert.equal(execution.tab.value, 'local')
  assert.equal(state.value('computer', 'docker_execution.image'), 'draft')
  assert.equal(state.value('mode', 'mode'), 'local-restricted')
  assert.equal(writes, 0)
  globalThis.fetch = async () => { throw new TypeError('diagnostics offline') }
  await state.refreshSettings()
  assert.equal(execution.switchAvailable.value, false, 'cached support cannot authorize switching after diagnostic failure')
  assert.ok(execution.labels.value.every(option => option.disabled))
  assert.equal(state.modeSupport('local').reason, 'mode_support_unverified')
})

test('Unsupported execution configurations still allow explicit settings edits and save-only', async () => {
  const { state, mount } = harness()
  let baseline = executionView(4, { ...cfg(), mode: 'local' }), writes = 0
  baseline.runtime.mode_support.docker = { supported: false, reason: 'docker_not_installed' }
  globalThis.fetch = async (url, opts) => {
    if (!opts.method || opts.method === 'GET') return reply(baseline)
    const body = JSON.parse(opts.body)
    assert.equal(body.scope, 'computer')
    assert.equal(body.apply, false)
    assert.deepEqual(body.changes, { 'docker_execution.image': 'updated' })
    if (url.endsWith('/preview')) return reply(plan(4))
    writes++
    baseline = { ...baseline, desired: { ...baseline.desired, docker_execution: { ...baseline.desired.docker_execution, image: 'updated' } }, revision: 5, operation: op(5, 'pending') }
    return reply(baseline.operation)
  }
  await state.refreshSettings()
  const execution = mount('views/ExecutionView').state
  execution.choose('docker')
  const computer = mount('components/SettingsGroup', { scope: 'computer', inactive: true })
  state.setValue('computer', 'docker_execution.image', 'updated')
  assert.equal(computer.state.disabled.value, false)
  assert.equal(await computer.exposed.save(false), true)
  assert.equal(writes, 1)
  assert.equal(execution.tab.value, 'docker')
  assert.equal(execution.actual.value, 'local')
  assert.equal(execution.desired.value, 'local')
  assert.equal(state.settings.value.desired.docker_execution.image, 'updated')
})

test('Execution rechecks support after the save-then-switch nextTick before saving any draft', async () => {
  const { state, mount } = harness()
  globalThis.fetch = async () => reply(executionView(4, { ...cfg(), mode: 'local' }))
  await state.refreshSettings()
  state.setValue('computer', 'docker_execution.image', 'draft')
  const execution = mount('views/ExecutionView').state
  let saves = 0
  execution.computer.value = { save: () => { saves++; return true } }
  execution.target.value = 'docker'
  const switching = execution.switchMode(true)
  state.pollError.value = true
  await switching
  assert.equal(saves, 0)
  assert.equal(execution.modeNotice.value, 'reason.mode_support_unverified')
  assert.equal(state.value('computer', 'docker_execution.image'), 'draft')
})

for (const stage of ['draft_save', 'target_apply']) {
  test(`Execution support lost during ${stage} stops before the mode submit`, async () => {
    const { state, mount } = harness()
    const mode = stage === 'draft_save' ? 'docker' : 'local-restricted'
    const initial = withRestricted({ ...officialConfig('alibaba'), mode: 'local' }, ['/base'])
    const desired = stage === 'target_apply' ? withRestricted(initial, ['/saved']) : initial
    const loaded = officialView(4, 'alibaba', 'alibaba', { desired, effective: initial })
    let baseline = { ...loaded, fields: [...loaded.fields, { scope: 'restricted', path: restrictedPath, strategy: 'H', unit: restrictedUnit }] }
    const writes = []
    globalThis.fetch = async (url, opts) => {
      if (opts.method === 'GET') return reply(baseline)
      if (url.endsWith('/preview')) return reply(plan(4))
      const body = JSON.parse(opts.body)
      assert.notEqual(body.scope, 'mode')
      writes.push(body)
      if (stage === 'draft_save') baseline = { ...baseline, revision: 5, desired: { ...officialConfig('debian'), mode: 'local' }, operation: op(5, 'pending') }
      else baseline = { ...baseline, operation: op(4, 'applying') }
      if (stage === 'draft_save') baseline.runtime.mode_support[mode] = { supported: false, reason: 'platform_unavailable' }
      return reply(baseline.operation)
    }
    await state.refreshSettings()
    state.setValue('computer', 'docker_execution.template_id', 'debian')
    state.setValue('system', 'http.port', 9090)
    const execution = mount('views/ExecutionView').state
    execution.computer.value = mount('components/SettingsGroup', { scope: 'computer', inactive: true }).exposed
    execution.target.value = mode
    const switching = execution.switchMode(stage === 'draft_save')
    if (stage === 'target_apply') {
      await nextReview(state)
      state.answerReview(true)
      for (let i = 0; i < 12 && !state.active.value; i++) await new Promise(resolve => setImmediate(resolve))
      assert.equal(state.active.value, true)
      baseline = { ...baseline, effective: baseline.desired, operation: op(4) }
      baseline.runtime.mode_support[mode] = { supported: false, reason: 'platform_unavailable' }
      await state.refreshSettings()
    }
    await switching
    assert.equal(writes.length, 1, 'only the already-started target settings action may write')
    assert.equal(execution.modeNotice.value, 'reason.platform_unavailable')
    assert.equal(execution.actual.value, 'local')
    assert.equal(execution.desired.value, 'local')
    assert.equal(execution.switching.value, false)
    assert.equal(state.value('system', 'http.port'), 9090)
    assert.equal(state.review.value, undefined)
  })
}

for (const stage of ['preview', 'review']) {
  for (const savedTarget of [false, true]) {
    test(`Execution support loss during mode ${stage} blocks ${savedTarget ? 'scoped apply' : 'mode write'} after awaits`, async () => {
      const { state, mount } = harness()
      let baseline = executionView(4, { ...cfg(), mode: savedTarget ? 'docker' : 'local' }, { ...cfg(), mode: 'local' })
      let writes = 0, finishPreview, previewStarted = false
      const previewGate = new Promise(resolve => { finishPreview = resolve })
      globalThis.fetch = async (url, opts) => {
        if (!opts.method || opts.method === 'GET') return reply(baseline)
        if (url.endsWith('/preview')) {
          previewStarted = true
          if (stage === 'preview') await previewGate
          return reply(plan(4, 'mode'))
        }
        writes++
        return reply(op(5))
      }
      await state.refreshSettings()
      state.setValue('system', 'http.port', 9090)
      const execution = mount('views/ExecutionView').state
      execution.target.value = 'docker'
      const switching = execution.switchMode(false)
      if (stage === 'review') await nextReview(state)
      else assert.equal(previewStarted, true)
      baseline.runtime.mode_support.docker = { supported: false, reason: 'docker_platform_unavailable' }
      await state.refreshSettings()
      if (stage === 'review') state.answerReview(true)
      else finishPreview()
      await switching
      assert.equal(writes, 0)
      assert.equal(execution.modeNotice.value, 'reason.docker_platform_unavailable')
      assert.equal(execution.actual.value, 'local')
      assert.equal(execution.desired.value, savedTarget ? 'docker' : 'local')
      assert.equal(execution.target.value, 'docker')
      assert.equal(execution.switching.value, false)
      assert.equal(state.busy.value, undefined)
      assert.equal(state.review.value, undefined)
      assert.equal(state.value('system', 'http.port'), 9090)
    })
  }
}

for (const [locale, modeLabels, bwrapMessage] of [
  ['en', ['Docker mode', 'Local restricted mode', 'Local direct mode'], 'The system bwrap version is too old to support local restricted mode.'],
  ['zh', ['Docker 模式', '本机受限模式', '本机直接模式'], '系统中的 bwrap 版本较低，暂不支持本机受限模式。'],
]) {
  test(`Execution modes, Docker configuration and tabs use consistent ${locale} naming`, async () => {
    const { state, mount, schema, messages } = harness({ locale })
    globalThis.fetch = async () => reply(executionView(4))
    await state.refreshSettings()
    const execution = mount('views/ExecutionView').state
    const translations = messages()[locale]
    assert.deepEqual(schema.modes, ['docker', 'local-restricted', 'local'])
    assert.deepEqual(Object.keys(translations.settings.mode), schema.modes)
    assert.deepEqual(execution.labels.value.map(({ value, label }) => [value, label]), schema.modes.map((mode, i) => [mode, modeLabels[i]]))
    assert.equal(translations.config.docker, modeLabels[0])
    assert.match(translations.config.docker_desc, /Docker.*Computer/)
    assert.match(translations.config.mode_desc, /<strong>docker<\/strong>/)
    assert.match(translations.config.mode_desc, /confine namespace (isolation|隔离)/)
    assert.equal(translations.overview.computer, 'Computer')
    assert.equal(translations.overview.resources.computer, locale === 'en' ? 'Computer resources' : 'Computer 资源')
    assert.ok(schema.sections.filter(section => section.scope === 'computer').every(section => section.fields.every(field => field.path.startsWith('docker_execution.'))))
    assert.equal(schema.fieldLabel('docker_execution.image'), 'config.computer_image')
    assert.equal(execution.tab.value, 'docker')
    execution.choose('local')
    await vue.nextTick()
    execution.choose('docker')
    await vue.nextTick()
    assert.equal(execution.browsed.value, 'docker')
    assert.equal(execution.modeParam('docker'), 'docker')
    assert.equal(execution.modeParam('unknown'), undefined)
    assert.equal(execution.scope('docker'), 'computer')
    const component = readFileSync(new URL('../src/views/ExecutionView.vue', import.meta.url), 'utf8')
    assert.match(component, /id="execution-panel-docker"[^>]*v-show="tab === 'docker'"[^>]*aria-labelledby="execution-tab-docker"/)
    const mcp = readFileSync(new URL('../src/views/McpServersView.vue', import.meta.url), 'utf8')
    assert.match(mcp, /name: 'execution', query: \{ tab: 'docker' \}/)
  })

  test(`Old bwrap uses the same ${locale} plain-language message in mode summary and restricted details`, async () => {
    const { state, mount } = harness({ locale })
    const baseline = executionView(4)
    baseline.runtime = {
      ...baseline.runtime,
      confine_available: true, bwrap_available: true,
      restricted_unavailable_reason: 'restricted_not_verified',
      mode_support: { ...baseline.runtime.mode_support, 'local-restricted': { supported: false, reason: 'bwrap_version_unsupported' } },
    }
    globalThis.fetch = async () => reply(baseline)
    await state.refreshSettings()
    const execution = mount('views/ExecutionView').state
    assert.equal(execution.supportStatus('local-restricted'), bwrapMessage)
    assert.equal(execution.restrictedStatus.value, bwrapMessage)
    assert.equal(execution.labels.value.find(option => option.value === 'local-restricted').disabled, true)
    baseline.runtime.mode_support['local-restricted'] = { supported: false, reason: 'isolation_probe_failed' }
    await state.refreshSettings()
    assert.equal(execution.restrictedStatus.value, execution.supportStatus('local-restricted'))
    assert.notEqual(execution.restrictedStatus.value, bwrapMessage)
  })
}

const supportReasons = ['platform_unavailable', 'docker_not_installed', 'docker_discovery_failed', 'docker_unavailable', 'docker_platform_unavailable', 'confine_unavailable', 'bwrap_unavailable', 'bwrap_version_unsupported', 'restricted_dependencies_unavailable', 'isolation_probe_failed', 'mode_support_unverified']
for (const locale of ['en', 'zh']) {
  test(`Mode support reasons use allowlisted ${locale} translations in disabled labels and SettingsError`, async () => {
    const { client, state, mount, messages } = harness({ locale })
    let baseline = executionView(4)
    globalThis.fetch = async () => reply(baseline)
    await state.refreshSettings()
    const execution = mount('views/ExecutionView').state
    const status = mount('components/SettingsStatus').state
    for (const reason of [...supportReasons, 'backend_disabled', '<private path or token>', '__proto__', undefined, 1]) {
      const safe = supportReasons.includes(reason) ? reason : 'mode_support_unverified'
      const expected = messages()[locale].settings.reason[safe]
      assert.ok(expected?.trim())
      assert.equal(client.safeModeSupportReason(reason), safe)
      const error = new client.SettingsError(422, 'mode_unavailable', 'mode', undefined, false, undefined, reason)
      assert.equal(error.reason, safe)
      state.captureError(error, 'mode')
      assert.equal(state.groupProblem('mode').code, `reason.${safe}`)
      assert.equal(status.problemText.value, expected)
      baseline.runtime.mode_support.local = { supported: false, reason }
      await state.refreshSettings()
      const option = execution.labels.value.find(option => option.value === 'local')
      assert.equal(option.disabled, true)
      assert.equal(option.label, `${messages()[locale].settings.mode.local} · ${expected}`)
    }
  })
}

for (const scope of ['mode', 'apply', 'apply:mode']) {
  for (const errorAt of ['preview', 'write']) {
    test(`Backend mode rejection at ${errorAt} localizes ${scope} without exposing unknown reason or text`, async () => {
      const { state, mount, client, messages } = harness({ locale: 'zh' })
      const initial = cfg()
      const baseline = executionView(4, { ...initial, mode: 'local' }, initial)
      let reason = 'docker_discovery_failed', writes = 0
      const rejection = () => ({ error: { type: 'mode_unavailable', field: 'mode', reason, message: 'RAW PRIVATE BACKEND MESSAGE' } })
      globalThis.fetch = async (url, opts) => {
        if (opts.method === 'GET') return reply(baseline)
        if (url.endsWith('/preview') && errorAt === 'write') return reply(plan(4, 'mode'))
        if (!url.endsWith('/preview')) writes++
        return reply(rejection(), 422)
      }
      if (errorAt === 'preview') await assert.rejects(client.api.previewSettings({ scope: 'apply', base_revision: 4, apply: true }), err => {
        return err instanceof client.SettingsError && err.reason === reason && err.message === 'mode_unavailable'
      })
      await state.refreshSettings()
      state.setValue('computer', 'docker_execution.image', 'draft')
      const status = mount('components/SettingsStatus').state
      const submit = () => scope === 'mode'
        ? state.submit('mode', { changes: { mode: 'local' }, apply: true })
        : state.submit('apply', { apply: true, ...(scope === 'apply:mode' ? { applyScope: 'mode' } : {}) })
      for (reason of ['docker_discovery_failed', 'UNKNOWN PRIVATE REASON']) {
        const submitting = submit()
        if (errorAt === 'write') { await nextReview(state); state.answerReview(true) }
        assert.equal(await submitting, false)
        const safe = reason === 'docker_discovery_failed' ? reason : 'mode_support_unverified'
        assert.equal(status.problemText.value, messages().zh.settings.reason[safe])
        assert.equal(state.problem.value.code, `reason.${safe}`)
        assert.equal(state.problem.value.scope, scope === 'mode' ? 'mode' : 'apply')
        assert.equal(state.problem.value.field, 'mode')
        if (scope === 'mode') assert.equal(state.groupProblem('mode').code, `reason.${safe}`)
        assert.equal(JSON.stringify(state.problem.value).includes('PRIVATE'), false)
        assert.equal(state.retryPending.value, false)
        assert.equal(state.settings.value.effective.mode, 'docker')
        assert.equal(state.settings.value.desired.mode, 'local')
        assert.equal(state.value('computer', 'docker_execution.image'), 'draft')
      }
      assert.equal(writes, errorAt === 'write' ? 2 : 0)
    })
  }
}

test('Execution support controls reuse accessible NaiveUI flow without disabling configuration tabs', () => {
  const component = readFileSync(new URL('../src/views/ExecutionView.vue', import.meta.url), 'utf8')
  assert.match(component, /<NSelect[^>]*:options="labels"[^>]*:disabled="disabled \|\| !switchAvailable"[^>]*aria-describedby="execution-mode-support"/)
  assert.equal((component.match(/:disabled="switchDisabled"/g) ?? []).length, 2)
  assert.match(component, /id="execution-mode-support"[^>]*role="status"/)
  const tabs = component.match(/<button v-for="mode in modes"[^>]+>/)?.[0]
  assert.ok(tabs)
  assert.doesNotMatch(tabs, /disabled/)
  assert.match(tabs, /@keydown="tabKeys\(\$event, mode\)"/)
})

const specsFields = [
  { scope: 'execution_specs', path: 'execution_specs.local_restricted.enabled', strategy: 'H', unit: 'request_backend' },
  { scope: 'execution_specs', path: 'execution_specs.max_active_executions', strategy: 'H', unit: 'request_limits' },
]
const specsConfig = (mode = 'docker', enabled = false) => ({ ...cfg(), mode, execution_specs: { local_restricted: { enabled }, max_active_executions: 2 } })
const specsView = (revision = 4, desired = specsConfig(), effective = desired, operation) => ({ ...executionView(revision, desired, effective, operation), fields: [...fields, ...specsFields] })

// Setup-state mounts do not render templates; check the actual disclosure tree too.
test('Execution advanced specs are one native global disclosure with a mounted editor and collapsed receipt', () => {
  const filename = path.join(src, 'views/ExecutionView.vue')
  const { descriptor, errors } = parse(readFileSync(filename, 'utf8'), { filename })
  assert.deepEqual(errors, [])
  assert.ok(descriptor.template)
  const ast = baseParse(descriptor.template.content)
  const elements = [], expressions = []
  function walk(node, ancestors = []) {
    if (node.type === NodeTypes.INTERPOLATION) expressions.push(node.content.content)
    if (node.type === NodeTypes.ELEMENT) elements.push({ node, ancestors })
    for (const child of node.children ?? []) walk(child, [...ancestors, node])
  }
  walk(ast)
  const attribute = (node, name) => node.props.find(p => p.type === NodeTypes.ATTRIBUTE && p.name === name)?.value?.content
  const directive = (node, name, arg) => node.props.find(p => p.type === NodeTypes.DIRECTIVE && p.name === name && p.arg?.content === arg)
  const disclosures = elements.filter(({ node }) => attribute(node, 'class')?.split(/\s+/).includes('specs-disclosure'))
  assert.equal(disclosures.length, 1)
  const { node: details, ancestors } = disclosures[0]
  assert.equal(details.tag, 'details')
  assert.equal(elements.filter(({ node }) => attribute(node, 'role') === 'tabpanel').length, 3)
  assert.ok(ancestors.every(node => node.type !== NodeTypes.ELEMENT || attribute(node, 'role') !== 'tabpanel'))
  assert.equal(directive(details, 'bind', 'open')?.exp?.content, 'specsOpen')
  assert.equal(directive(details, 'on', 'toggle')?.exp?.content, 'toggleSpecs')
  const summaries = elements.filter(({ node, ancestors }) => node.tag === 'summary' && ancestors.includes(details))
  assert.equal(summaries.length, 1)
  const summary = summaries[0].node
  assert.ok(details.children.includes(summary), 'summary must be the native direct-child control')
  assert.equal(directive(summary, 'on', 'click'), undefined)
  assert.equal(attribute(summary, 'role'), undefined)
  assert.equal(elements.filter(({ node, ancestors }) => ancestors.includes(summary) && ['button', 'NButton', 'a', 'input', 'select'].includes(node.tag)).length, 0)
  const groups = elements.filter(({ node }) => node.tag === 'SettingsGroup' && attribute(node, 'scope') === 'execution_specs')
  assert.equal(groups.length, 1)
  assert.ok(groups[0].ancestors.includes(details))
  for (const node of [...groups[0].ancestors, groups[0].node]) {
    if (node.type === NodeTypes.ELEMENT) assert.ok(node.props.every(p => p.type !== NodeTypes.DIRECTIVE || !['if', 'else-if', 'else', 'show'].includes(p.name)), 'closing or browsing must not unmount the specs editor')
  }
  const receipts = elements.filter(({ node }) => node.tag === 'SettingsReceipt' && attribute(node, 'scope') === 'execution_specs')
  assert.equal(receipts.length, 1)
  assert.ok(!receipts[0].ancestors.includes(details))
  assert.equal(receipts[0].ancestors.at(-1), ancestors.at(-1), 'collapsed receipt belongs beside the disclosure')
  assert.equal(directive(receipts[0].node, 'if')?.exp?.content, '!specsOpen')
  const docs = elements.filter(({ node, ancestors }) => ancestors.includes(details) && node.tag === 'a' && directive(node, 'bind', 'href')?.exp?.content === 'specsDocs')
  assert.equal(docs.length, 1)
  assert.equal(attribute(docs[0].node, 'target'), '_blank')
  assert.equal(attribute(docs[0].node, 'rel'), 'noopener noreferrer')
  assert.ok(elements.some(({ node, ancestors }) => node.tag === 'code' && ancestors.includes(details) && node.children.some(child => child.type === NodeTypes.INTERPOLATION && child.content.content === 'specsExample')))
  for (const key of ['specsAdvanced', 'specsSummary', 'specsIntro', 'specsOptional', 'specsScenarios', 'specsScenarioTemporary', 'specsScenarioPolicy', 'specsNotFor', 'specsSdk', 'specsSdkReady', 'specsSdkSpec', 'specsSdkResult', 'specsSdkEnv', 'specsPractices', 'specsLeastPrivilege', 'specsLifecycle', 'specsNoRetry', 'specsDocs', 'specsRuntime']) {
    assert.ok(expressions.includes(`t('settings.${key}')`), `${key} must be used by the template`)
  }
  for (const badge of ['specsDirty', 'specsPending', 'specsUncertain', 'specsError', 'specsUnavailable']) {
    assert.ok(elements.some(({ node, ancestors }) => node.tag === 'NTag' && ancestors.includes(summary) && directive(node, 'if')?.exp?.content === badge), `${badge} must remain visible in the summary`)
  }
})

for (const mode of ['docker', 'local-restricted', 'local']) {
  test(`Execution specs toggle and all tab choices preserve drafts and ${mode} global modes without writes`, async () => {
    const { state, mount } = harness()
    const desiredMode = mode === 'docker' ? 'local' : 'docker'
    const baseline = specsView(4, specsConfig(desiredMode), specsConfig(mode))
    let writes = 0
    globalThis.fetch = async (_, opts) => {
      if (opts.method && opts.method !== 'GET') writes++
      return reply(baseline)
    }
    await state.refreshSettings()
    const execution = mount('views/ExecutionView').state
    assert.equal(execution.specsOpen.value, false)
    state.setValue('execution_specs', specsFields[0].path, true)
    state.setValue('execution_specs', specsFields[1].path, 7)
    state.setValue('system', 'http.port', 9090)
    for (const tab of ['docker', 'local-restricted', 'local']) {
      execution.choose(tab)
      await vue.nextTick()
      assert.equal(execution.tab.value, tab)
      for (const open of [true, false, true, false]) {
        const event = new Event('toggle')
        Object.defineProperty(event, 'target', { value: { open } })
        execution.toggleSpecs(event)
        assert.equal(execution.specsOpen.value, open)
        assert.equal(state.value('execution_specs', specsFields[0].path), true)
        assert.equal(state.value('execution_specs', specsFields[1].path), 7)
        assert.equal(execution.specsDirty.value, 2)
        assert.equal(state.value('system', 'http.port'), 9090)
        assert.equal(execution.actual.value, mode)
        assert.equal(execution.desired.value, desiredMode)
        assert.equal(state.settings.value.effective.mode, mode)
        assert.equal(state.settings.value.desired.mode, desiredMode)
        assert.equal(state.dirtyCount('mode'), 0)
        assert.equal(execution.showSwitch.value, false)
        assert.equal(state.review.value, undefined)
        assert.equal(writes, 0)
      }
    }
  })
}

test('Execution specs dirty count follows only execution_specs drafts, including revert and discard', async () => {
  const { state, mount } = harness()
  globalThis.fetch = async () => reply(specsView())
  await state.refreshSettings()
  const execution = mount('views/ExecutionView').state
  state.setValue('computer', 'docker_execution.image', 'unrelated')
  assert.equal(execution.specsDirty.value, 0)
  state.setValue('execution_specs', specsFields[0].path, true)
  assert.equal(execution.specsDirty.value, state.dirtyCount('execution_specs'))
  assert.equal(execution.specsDirty.value, 1)
  state.setValue('execution_specs', specsFields[1].path, 7)
  assert.equal(execution.specsDirty.value, 2)
  state.setValue('execution_specs', specsFields[0].path, false)
  assert.equal(execution.specsDirty.value, 1)
  state.discard('execution_specs')
  assert.equal(execution.specsDirty.value, 0)
  assert.equal(state.dirtyCount('computer'), 1)
})

test('Execution specs pending matches every scope field unit and the execution_specs constant, not other units', async () => {
  const { state, mount } = harness()
  let baseline = specsView()
  globalThis.fetch = async () => reply(baseline)
  await state.refreshSettings()
  const execution = mount('views/ExecutionView').state
  assert.deepEqual([...execution.specsUnits.value].sort(), ['execution_specs', 'request_backend', 'request_limits'])
  assert.equal(execution.specsPending.value, false)
  for (const [path, next, unit] of [[specsFields[0].path, true, 'request_backend'], [specsFields[1].path, 7, 'request_limits'], ['http.port', 9090, 'listener']]) {
    const desired = specsConfig()
    path.split('.').slice(0, -1).reduce((value, key) => value[key], desired)[path.split('.').at(-1)] = next
    baseline = specsView(4, desired, specsConfig())
    await state.refreshSettings()
    assert.deepEqual(state.pending.value, [unit])
    assert.equal(execution.specsPending.value, unit !== 'listener')
  }
  for (const unit of ['execution_specs', 'request_backend', 'request_limits', 'listener']) {
    baseline = { ...specsView(), units: [{ unit, status: 'pending_restart', source_revision: 4 }] }
    await state.refreshSettings()
    assert.deepEqual(state.pending.value, [unit])
    assert.equal(execution.specsPending.value, unit !== 'listener')
  }
  baseline = specsView()
  await state.refreshSettings()
  assert.equal(execution.specsPending.value, false)
})

for (const locale of ['en', 'zh']) {
  test(`Collapsed Execution specs propagate scoped captureError and localized ${locale} receipt headings`, async () => {
    const { state, mount, client, messages } = harness({ locale })
    globalThis.fetch = async () => reply(specsView())
    await state.refreshSettings()
    const execution = mount('views/ExecutionView').state
    const receipt = mount('components/SettingsReceipt', { scope: 'execution_specs' }).state
    const text = messages()[locale].settings
    assert.equal(execution.specsOpen.value, false)
    assert.equal(execution.specsError.value, false)
    assert.equal(receipt.heading.value, '')
    state.setValue('execution_specs', specsFields[0].path, true)
    state.captureError(new client.SettingsError(422, 'invalid_settings', specsFields[0].path), 'execution_specs')
    assert.equal(execution.specsError.value, true)
    assert.equal(receipt.issue.value, state.problem.value)
    assert.equal(receipt.heading.value, text.resultRejected)
    assert.equal(receipt.tone.value, 'error')
    state.problem.value = undefined
    assert.equal(state.groupProblem('execution_specs').code, 'invalid_settings')
    assert.equal(execution.specsError.value, true, 'field problem survives clearing the global notice')
    state.captureError(new client.SettingsError(409, 'conflict'), 'computer')
    assert.equal(execution.specsError.value, true, 'another scope cannot hide the group problem')
    state.discard('execution_specs')
    assert.equal(execution.specsError.value, false)
    state.captureError(new client.SettingsError(409, 'revision_conflict'), 'execution_specs')
    assert.equal(state.groupProblem('execution_specs'), undefined)
    assert.equal(execution.specsError.value, true, 'non-field scoped problems also reach the summary')
    assert.equal(receipt.heading.value, text.resultRejected)
    state.captureError(new client.SettingsError(409, 'conflict'), 'computer')
    assert.equal(execution.specsError.value, false)
    assert.equal(receipt.issue.value, undefined)
    assert.equal(receipt.heading.value, '')
    assert.equal(execution.specsOpen.value, false)
  })

  test(`Execution specs failed receipts remain visible while collapsed with ${locale} failure headings`, async () => {
    const { state, mount, messages } = harness({ locale })
    globalThis.fetch = async () => reply(specsView())
    await state.refreshSettings()
    const execution = mount('views/ExecutionView').state
    const receipt = mount('components/SettingsReceipt', { scope: 'execution_specs' }).state
    state.receipts.computer = { scope: 'computer', apply: true, operation: op(5, 'failed') }
    assert.equal(execution.specsError.value, false)
    for (const result of [...['failed', 'unavailable', 'interrupted', 'timed_out'].map(status => op(5, status)), op(5, 'applied', [{ unit: 'request_backend', status: 'applied', error: 'backend cleanup failed' }])]) {
      state.receipts.execution_specs = { scope: 'execution_specs', apply: true, operation: result }
      assert.equal(execution.specsError.value, true)
      assert.equal(receipt.heading.value, messages()[locale].settings.resultApplyFailed)
      assert.equal(receipt.tone.value, 'error')
      assert.equal(execution.specsOpen.value, false)
    }
    assert.equal(receipt.description.value, 'backend cleanup failed')
    for (const status of ['applied', 'pending', 'canceled', 'degraded', 'recovered_previous', 'superseded']) {
      state.receipts.execution_specs = { scope: 'execution_specs', apply: true, operation: op(5, status) }
      assert.equal(execution.specsError.value, false, `${status} is not a failed receipt`)
    }
    delete state.receipts.execution_specs
    assert.equal(execution.specsError.value, false)
  })

  test(`Execution advanced specs ${locale} copy documents request semantics, SDK names and best practices`, () => {
    const text = harness({ locale }).messages()[locale].settings
    const contracts = locale === 'en' ? {
      specsAdvanced: [/Advanced execution/], specsSummary: [/per request/, /SDK/],
      specsIntro: [/not a fourth execution mode/, /one-shot/, /remote Linux host/, /backend is local restricted/, /global mode is Docker/, /does not run inside Computer, switch the global mode/, /or execute on your own computer/],
      specsOptional: [/Off by default/, /Ordinary shell, code, and shared Computer/, /Omit spec \(or pass None\)/, /global mode/],
      specsScenarioTemporary: [/independent environment for each call/, /child processes/], specsScenarioPolicy: [/filesystem or network policies/, /without changing the global mode/],
      specsNotFor: [/Not for long-lived background services or multi-tenant scheduling/, /Shared mounts still share data/],
      specsSdkReady: [/Enable and apply/, /execution_capabilities\(\)/, /availability, languages, and network policies/, /Do not fall back/],
      specsSdkSpec: [/LocalRestrictedSpec/, /shell\.run or code\.run/, /reusable/, /every call.*independent environment/],
      specsSdkResult: [/check=True/, /status, error_code, and cleanup_complete/, /ManagedExecutionError/],
      specsSdkEnv: [/AgentComputer\.from_env\(\)/, /AGENT_COMPUTER_URL/, /AGENT_COMPUTER_TOKEN/, /do not put tokens in source code/],
      specsLeastPrivilege: [/only the paths and network access.*needs/, /disables writable mounts and isolates networking/, /inherit defaults/, /replace.*defaults, rather than appending/],
      specsLifecycle: [/descendants are cleaned up/, /not a session or background-service handle/, /remote host/, /prepare files there first/],
      specsNoRetry: [/Do not blindly retry/, /timeouts, connection loss, or unconfirmed cleanup/, /side effects/, /verify the outcome first/, /not automatically redacted/],
    } : {
      specsAdvanced: [/高级执行/], specsSummary: [/按请求/, /SDK/],
      specsIntro: [/不是第四种运行模式/, /远端 Linux 宿主机/, /一次性受限执行环境/, /当前后端是本机受限执行/, /全局使用 Docker 模式/, /不会进入 Computer/, /不会切换全局模式或在你的电脑上运行/],
      specsOptional: [/默认关闭/, /普通命令、代码执行或使用同一台 Computer/, /不传 spec（或传 None）/, /全局模式/],
      specsScenarioTemporary: [/每次调用都有独立环境/, /清理剩余子进程/], specsScenarioPolicy: [/文件读写范围或网络策略/, /不希望修改全局模式/],
      specsNotFor: [/不适合.*长期存活的后台服务/, /不是多租户调度器/, /共享挂载仍会共享数据/],
      specsSdkReady: [/开启并应用/, /execution_capabilities\(\)/, /后端可用、所需语言和网络策略/, /不可用时不要回退/],
      specsSdkSpec: [/LocalRestrictedSpec/, /shell\.run 或 code\.run/, /Spec 可复用/, /每次调用仍创建独立环境/],
      specsSdkResult: [/check=True/, /ManagedExecutionError/, /status、error_code 和 cleanup_complete/],
      specsSdkEnv: [/AgentComputer\.from_env\(\)/, /AGENT_COMPUTER_URL/, /AGENT_COMPUTER_TOKEN/, /不要把 Token 写进源码/],
      specsLeastPrivilege: [/只开放任务需要的路径和网络/, /禁用可写挂载并隔离网络/, /继承默认值/, /替换对应默认列表，不是追加/],
      specsLifecycle: [/主进程退出后清理剩余后代/, /不是会话或后台服务句柄/, /远端宿主机/, /文件需事先准备/],
      specsNoRetry: [/不要盲目重试/, /超时、连接中断或清理未确认/, /副作用/, /先核对状态/, /输出也不会自动脱敏/],
    }
    for (const [key, patterns] of Object.entries(contracts)) {
      assert.ok(typeof text[key] === 'string' && text[key].trim(), `${locale}.${key} must exist`)
      for (const pattern of patterns) assert.match(text[key], pattern, `${locale}.${key}`)
    }
    for (const key of ['specsScenarios', 'specsSdk', 'specsPractices', 'specsDocs', 'specsRuntime']) assert.ok(text[key]?.trim(), `${locale}.${key} must exist`)
  })
}

test('Execution specs errors include projection failures and explicit errors only for matching units', async () => {
  const { state, mount } = harness()
  let baseline = specsView()
  globalThis.fetch = async () => reply(baseline)
  await state.refreshSettings()
  const execution = mount('views/ExecutionView').state
  assert.equal(execution.specsError.value, false)
  for (const unit of ['execution_specs', 'request_backend', 'request_limits', 'listener']) {
    for (const status of ['failed', 'unavailable', 'interrupted', 'timed_out', 'applied', 'pending_restart', 'pending_cleanup', 'canceled']) {
      baseline = { ...specsView(), units: [{ unit, status, source_revision: 4 }] }
      await state.refreshSettings()
      assert.equal(execution.specsError.value, unit !== 'listener' && ['failed', 'unavailable', 'interrupted', 'timed_out'].includes(status), `${unit}:${status}`)
    }
    baseline = { ...specsView(), units: [{ unit, status: 'applied', error: 'projection error', source_revision: 4 }] }
    await state.refreshSettings()
    assert.equal(execution.specsError.value, unit !== 'listener', `${unit}:explicit error`)
  }
})

test('Execution specs unavailable requires effective enablement and an explicitly unavailable runtime', async () => {
  const { state, mount } = harness()
  let baseline = specsView()
  globalThis.fetch = async () => reply(baseline)
  await state.refreshSettings()
  const execution = mount('views/ExecutionView').state
  assert.equal(execution.specsEnabled.value, false)
  assert.equal(execution.specsUnavailable.value, false, 'disabled-by-default is not an alarm')
  for (const [effective, reported, available, enabled] of [
    [false, undefined, false, false], [false, undefined, true, false],
    [true, undefined, false, true], [true, undefined, true, true], [true, undefined, undefined, true],
    [true, false, false, false], [false, true, false, true], [false, true, true, true],
    [undefined, undefined, false, undefined],
  ]) {
    const actual = specsConfig('docker', effective)
    if (effective === undefined) delete actual.execution_specs
    baseline = specsView(4, specsConfig('docker', true), actual)
    baseline.runtime = { ...baseline.runtime, execution_specs_enabled: reported, execution_specs_available: available }
    await state.refreshSettings()
    assert.equal(execution.specsEnabled.value, enabled, `effective=${effective}, runtime=${reported}`)
    assert.equal(execution.specsUnavailable.value, enabled === true && available === false)
  }
})

test('Execution specs poll errors hide stale runtime and effective fallback enablement until refreshed', async () => {
  const { state, mount } = harness()
  const baseline = specsView(4, specsConfig('docker', true))
  baseline.runtime = { ...baseline.runtime, execution_specs_enabled: true, execution_specs_available: false }
  globalThis.fetch = async () => reply(baseline)
  await state.refreshSettings()
  const execution = mount('views/ExecutionView').state
  assert.equal(execution.specsEnabled.value, true)
  assert.equal(execution.specsUnavailable.value, true)
  globalThis.fetch = async () => { throw new TypeError('poll response lost') }
  assert.equal(await state.refreshSettings(), false)
  assert.equal(state.pollError.value, true)
  assert.equal(state.settings.value.effective.execution_specs.local_restricted.enabled, true, 'stale values remain in the store')
  assert.equal(execution.runtime.value, undefined)
  assert.equal(execution.specsEnabled.value, undefined, 'do not fall back to stale effective enablement')
  assert.equal(execution.specsUnavailable.value, false)
  globalThis.fetch = async () => reply(baseline)
  assert.equal(await state.refreshSettings(), true)
  assert.equal(execution.specsEnabled.value, true)
  assert.equal(execution.specsUnavailable.value, true)
})

for (const scope of ['execution_specs', 'computer']) {
  test(`Execution specs uncertain badge follows retryScope after a lost ${scope} response, not any retry`, async () => {
    const { state, mount, messages } = harness({ locale: 'zh' })
    let baseline = specsView(), writes = []
    globalThis.fetch = async (url, opts) => {
      if (!opts.method || opts.method === 'GET') return reply(baseline)
      if (url.endsWith('/preview')) return reply(plan(4, scope === 'execution_specs' ? specsFields[0].path : 'docker_execution.image'))
      writes.push(opts.body)
      if (writes.length === 1) throw new TypeError('write response lost')
      baseline = specsView(5, specsConfig('docker', true), specsConfig(), op(5, 'pending'))
      return reply(baseline.operation)
    }
    await state.refreshSettings()
    const execution = mount('views/ExecutionView').state
    const receipt = mount('components/SettingsReceipt', { scope: 'execution_specs' }).state
    assert.equal(execution.specsUncertain.value, false)
    state.setValue('execution_specs', specsFields[0].path, true)
    state.setValue('computer', 'docker_execution.image', 'draft')
    assert.equal(await state.submit(scope, { apply: false }), false)
    assert.equal(state.retryPending.value, true)
    assert.equal(state.retryScope.value, scope)
    assert.equal(execution.specsUncertain.value, scope === 'execution_specs')
    assert.equal(execution.specsError.value, scope === 'execution_specs')
    assert.equal(receipt.heading.value, scope === 'execution_specs' ? messages().zh.settings.resultUnknown : '')
    for (const tab of ['docker', 'local-restricted', 'local']) {
      execution.choose(tab)
      await vue.nextTick()
      assert.equal(execution.specsUncertain.value, scope === 'execution_specs')
      assert.equal(execution.specsOpen.value, false)
    }
    assert.equal(writes.length, 1, 'browsing never retries an uncertain write')
    await state.retryWrite()
    assert.equal(writes.length, 2)
    assert.equal(writes[0], writes[1])
    assert.equal(state.retryScope.value, undefined)
    assert.equal(execution.specsUncertain.value, false)
    assert.equal(execution.specsError.value, false)
    assert.equal(state.value('execution_specs', specsFields[0].path), true)
    assert.equal(execution.actual.value, 'docker')
    assert.equal(execution.desired.value, 'docker')
  })
}

for (const locale of [undefined, 'en', 'zh']) {
  test(`Execution specs docs use ${locale ?? 'default English'} SDK anchors and example is complete Python`, async () => {
    const { state, mount } = harness({ locale })
    globalThis.fetch = async () => reply(specsView())
    await state.refreshSettings()
    const execution = mount('views/ExecutionView').state
    assert.equal(execution.specsDocs.value, `/docs/${locale === 'zh' ? 'zh/' : ''}guide/sdk/python/exec.html#request-level-environments`)
    execution.locale.value = locale === 'zh' ? 'en' : 'zh'
    assert.equal(execution.specsDocs.value, `/docs/${execution.locale.value === 'zh' ? 'zh/' : ''}guide/sdk/python/exec.html#request-level-environments`)
    const example = execution.specsExample
    assert.match(example, /^from agentcomputer import AgentComputer, LocalRestrictedSpec, ManagedExecutionError\nfrom agentcomputer\.local_restricted import FilesystemPolicy, NetworkPolicy\n/)
    assert.match(example, /with AgentComputer\.from_env\(\) as computer:/)
    assert.match(example, /backend = computer\.execution_capabilities\(\)\.spec_types\.get\("local-restricted"\)/)
    assert.match(example, /if backend is None or not backend\.available:\n\s+raise SystemExit\(/)
    assert.match(example, /spec = LocalRestrictedSpec\(\n\s+filesystem=FilesystemPolicy\(read_write=\[\]\),\n\s+network=NetworkPolicy\(mode="unshare"\),\n\s+\)/)
    assert.match(example, /try:\n\s+result = computer\.code\.run\("print\(6 \* 7\)", spec=spec, check=True\)/)
    assert.match(example, /print\(result\.stdout, result\.cleanup_complete\)/)
    assert.match(example, /except ManagedExecutionError as err:\n\s+print\(err\.result\.status, err\.result\.error_code, err\.result\.cleanup_complete\)\n\s+raise$/)
    assert.doesNotMatch(example, /\.\.\.|YOUR_TOKEN|spec=None/)
  })
}

test('reverting the pending target publishes a new revision without saving or deleting drafts', async () => {
  const { state } = harness()
  let baseline = view(4, cfg('saved target'), cfg())
  globalThis.fetch = async (url, opts) => {
    if (opts.method === 'GET') return reply(baseline)
    const body = JSON.parse(opts.body)
    assert.deepEqual(body.changes, { 'docker_execution.image': 'base' })
    assert.equal(body.base_revision, 4)
    assert.equal(body.apply, false)
    if (url.endsWith('/preview')) return reply(plan(4))
    baseline = view(5, cfg(), cfg(), op(5, 'pending'))
    return reply(baseline.operation)
  }
  await state.refreshSettings()
  state.setValue('computer', 'docker_execution.image', 'draft image')
  state.setValue('system', 'http.port', 9090)
  const revert = state.submit('computer', { changes: state.rollbackValues('computer'), apply: false, notes: ['rollback'] })
  await nextReview(state)
  assert.deepEqual(state.review.value.notes, ['rollback'])
  state.answerReview(true)
  assert.equal(await revert, true)
  assert.equal(state.settings.value.revision, 5)
  assert.deepEqual(state.rollbackValues('computer'), {})
  assert.equal(state.value('computer', 'docker_execution.image'), 'draft image')
  assert.equal(state.value('system', 'http.port'), 9090)
})

test('historical restore approves one numbered revision, saves without applying, and retries the identical request', async () => {
  const { state } = harness()
  let baseline = view(4, cfg('target'), cfg()), writes = []
  const restorePlan = { ...plan(4), source_revision: 2, requires_confirmation: true }
  globalThis.fetch = async (url, opts) => {
    if (opts.method === 'GET') return reply(baseline)
    const payload = { scope: 'restore', base_revision: 4, source_revision: 2, apply: false }
    const body = JSON.parse(opts.body)
    if (url.endsWith('/preview')) { assert.deepEqual(body, payload); return reply(restorePlan) }
    assert.equal(opts.method, 'PATCH')
    const { idempotency_key, confirmation, ...request } = body
    assert.deepEqual(request, payload)
    assert.equal(confirmation, restorePlan.confirmation)
    assert.match(idempotency_key, /^[a-f0-9]{32}$/)
    writes.push(opts.body)
    if (writes.length === 1) {
      baseline = view(5, cfg('restored'), cfg(), { ...op(5, 'pending'), plan: restorePlan })
      throw new TypeError('response lost after save')
    }
    return reply(baseline.operation)
  }
  await state.refreshSettings()
  state.setValue('computer', 'docker_execution.image', 'unsaved')
  assert.equal(await state.submit('restore', { sourceRevision: 4 }), false)
  const save = state.submit('restore', { sourceRevision: 2 })
  await nextReview(state)
  assert.equal(state.review.value.request.source_revision, 2)
  assert.equal(writes.length, 0)
  state.answerReview(true)
  assert.equal(await save, false)
  assert.equal(state.retryScope.value, 'restore')
  await state.retryWrite()
  assert.equal(writes.length, 2)
  assert.equal(writes[0], writes[1])
  assert.equal(state.settings.value.revision, 5)
  assert.equal(state.value('computer', 'docker_execution.image'), 'unsaved')
  assert.equal(state.stale('computer'), true)
})

test('a stale restore review cannot save; applying the restored revision needs a separate review', async () => {
  const { state } = harness()
  let baseline = view(4, cfg('target'), cfg()), patches = 0, applies = 0
  globalThis.fetch = async (url, opts) => {
    if (opts.method === 'GET') return reply(baseline)
    const body = JSON.parse(opts.body)
    if (url.endsWith('/preview')) {
      if (body.scope === 'restore') return reply({ ...plan(body.base_revision), source_revision: 2, requires_confirmation: true })
      assert.equal(body.scope, 'apply')
      assert.equal(body.base_revision, 6)
      return reply(plan(6))
    }
    if (opts.method === 'PATCH') {
      patches++
      assert.equal(body.base_revision, 5)
      baseline = view(6, cfg('restored'), cfg(), op(6, 'pending'))
    } else {
      applies++
      assert.ok(url.endsWith('/apply'))
      assert.equal(body.revision, 6)
      assert.equal(body.confirmation, 'confirm-6')
      baseline = view(6, cfg('restored'), cfg('restored'), op(6))
    }
    return reply(baseline.operation)
  }
  await state.refreshSettings()
  const restore = () => state.submit('restore', { sourceRevision: 2 })
  let save = restore()
  await nextReview(state)
  baseline = view(5, cfg('other saved target'), cfg())
  await state.refreshSettings()
  state.answerReview(true)
  assert.equal(await save, false)
  assert.equal(state.problem.value.code, 'revision_conflict')
  assert.equal(patches, 0)
  save = restore()
  await nextReview(state)
  state.answerReview(true)
  assert.equal(await save, true)
  assert.equal(patches, 1)
  assert.equal(applies, 0)
  assert.equal(state.settings.value.effective.docker_execution.image, 'base')
  const apply = state.submit('apply', { apply: true })
  await nextReview(state)
  assert.equal(applies, 0)
  state.answerReview(true)
  assert.equal(await apply, true)
  assert.equal(applies, 1)
})

test('a cancel acknowledgement suppresses duplicate cancel requests until the terminal status arrives', async () => {
  const { state } = harness()
  const draining = { ...op(5, 'draining'), cancelable: true, updated_at: '2026-01-01T00:00:01Z' }
  const staleRow = { ...op(5, 'pending'), updated_at: '2026-01-01T00:00:00Z' }
  let baseline = view(5, cfg('target'), cfg(), draining), cancels = 0
  globalThis.fetch = async (url, opts) => {
    if (opts.method === 'GET') return reply(url.includes('/operations/') ? staleRow : baseline)
    cancels++
    assert.ok(url.endsWith('/cancel'))
    return reply(draining, 202)
  }
  await state.refreshSettings(true)
  assert.equal(state.operation.value.status, 'draining')
  assert.equal(state.active.value, true)
  await state.cancelOperation()
  await state.refreshSettings(true)
  assert.equal(state.operation.value.cancelable, false)
  assert.equal(state.active.value, true)
  await state.cancelOperation()
  assert.equal(cancels, 1)
  baseline = { ...baseline, operation: op(5, 'canceled') }
  await state.refreshSettings()
  assert.equal(state.active.value, false)
  assert.equal(state.operation.value.status, 'canceled')
  assert.deepEqual(state.rollbackValues('computer'), { 'docker_execution.image': 'base' })
})

test('the current projection, not an old operation, determines pending cleanup and restart eligibility', async () => {
  const { state } = harness()
  const cleanup = { unit: 'mcp:example:admission', status: 'pending_cleanup', source_revision: 7 }
  const historical = [{ unit: 'listener', status: 'pending_restart', source_revision: 6 }]
  globalThis.fetch = async (_, opts) => {
    assert.equal(opts.method, 'GET')
    return reply({ ...view(8, cfg(), cfg(), op(6, 'pending_restart', historical)), units: [cleanup], restart_available: true })
  }
  await state.refreshSettings()
  assert.deepEqual(state.pending.value, [cleanup.unit])
  assert.equal(state.canApplySaved.value, false)
  assert.equal(state.canRestart.value, false)
  assert.equal(await state.restartSettings({ revision: 8, boot_id: 'boot' }), false)
  globalThis.fetch = async () => reply({ ...view(9, cfg('base', 9090), cfg()), units: [cleanup] })
  await state.refreshSettings()
  assert.deepEqual(state.pending.value, ['listener', cleanup.unit])
  assert.equal(state.canApplySaved.value, true)
})

test('restart binds to a managed boot and saved revision and retries with the same key', async () => {
  const { state } = harness()
  const units = [{ unit: 'listener', status: 'pending_restart', source_revision: 7 }]
  let baseline = { ...view(7, cfg('base', 9090), cfg(), op(7, 'pending_restart', units)), units, restart_available: false }
  const calls = []
  globalThis.fetch = async (url, opts) => {
    if (opts.method === 'GET') return reply(baseline)
    assert.equal(url, '/admin/api/restart')
    assert.equal(opts.method, 'POST')
    const body = JSON.parse(opts.body)
    assert.equal(body.revision, 7)
    assert.equal(body.boot_id, 'boot')
    assert.match(body.idempotency_key, /^[a-f0-9]{32}$/)
    calls.push(opts.body)
    if (calls.length === 1) throw new TypeError('response lost')
    baseline = { ...baseline, operation: { ...op(7, 'restarting', units), restart: { boot_id: 'boot', listener_changed: true, admin_origin_changed: false } } }
    return reply(baseline.operation, 202)
  }
  const expected = { revision: 7, boot_id: 'boot' }
  await state.refreshSettings()
  assert.equal(await state.restartSettings(expected), false)
  baseline = { ...baseline, restart_available: true }
  await state.refreshSettings()
  assert.equal(await state.restartSettings({ ...expected, boot_id: 'old-boot' }), false)
  assert.equal(state.problem.value.code, 'boot_conflict')
  assert.deepEqual(calls, [])
  assert.equal(await state.restartSettings(expected), false)
  assert.equal(state.retryScope.value, 'restart')
  await state.retryWrite()
  assert.equal(calls.length, 2)
  assert.equal(calls[0], calls[1])
  assert.equal(state.operation.value.status, 'restarting')
  assert.equal(state.active.value, true)
})

test('restart polling keeps an old-boot 200 pending and recovers the new boot after session expiry without replay', async () => {
  const { state, auth, mount } = harness()
  auth.installAuthInterceptor()
  const units = [{ unit: 'listener', status: 'pending_restart', source_revision: 7 }]
  const restart = { boot_id: 'boot', listener_changed: true, admin_origin_changed: false }
  let baseline = { ...view(7, cfg('base', 9090), cfg(), op(7, 'pending_restart', units)), units, restart_available: true }
  let connection = 'available', writes = 0
  const requests = []
  globalThis.fetch = async (url, opts) => {
    requests.push(url)
    assert.ok(url.startsWith('/admin/api/'), 'restart must not send credentials to a new origin')
    assert.equal(opts.credentials, 'same-origin')
    if (url.endsWith('/login')) return new Response(null, { status: 204 })
    if (opts.method === 'GET') {
      if (connection === 'disconnected') throw new TypeError('listener unavailable')
      if (connection === 'expired') return reply({}, 401)
      return reply(url.includes('/operations/') ? baseline.operation : baseline)
    }
    assert.equal(url, '/admin/api/restart')
    assert.equal(opts.method, 'POST')
    const body = JSON.parse(opts.body)
    assert.equal(body.revision, 7)
    assert.equal(body.boot_id, 'boot')
    writes++
    baseline = { ...baseline, operation: { ...op(7, 'restarting', units), restart } }
    return reply(baseline.operation, 202)
  }
  await state.refreshSettings()
  state.setValue('computer', 'docker_execution.image', 'unsaved')
  assert.equal(await state.restartSettings({ revision: 7, boot_id: 'boot' }), true)
  assert.equal(await state.refreshSettings(true), true)
  assert.equal(state.settings.value.boot_id, 'boot')
  assert.equal(state.settings.value.effective.http.port, 8080)
  assert.equal(state.operation.value.restart.result_boot_id, undefined)
  assert.equal(state.active.value, true)
  assert.equal(writes, 1)
  connection = 'disconnected'
  assert.equal(await state.refreshSettings(true), false)
  assert.equal(state.pollError.value, true)
  assert.equal(state.active.value, true)
  assert.equal(state.operation.value.status, 'restarting')
  connection = 'expired'
  assert.equal(await state.refreshSettings(true), false)
  assert.equal(auth.sessionEnded.value, true)
  assert.equal(state.settings.value, undefined)
  assert.equal(state.operation.value, undefined)
  assert.equal(state.retryPending.value, false)
  assert.equal(state.dirtyCount('computer'), 0)
  const appliedUnits = [{ ...units[0], status: 'applied' }]
  baseline = { ...view(7, cfg('base', 9090), cfg('base', 9090), { ...op(7, 'applied', appliedUnits), restart: { ...restart, result_boot_id: 'next-boot' } }), units: appliedUnits, boot_id: 'next-boot', restart_available: true }
  connection = 'available'
  await auth.useAuth().login('test-instance-token')
  assert.equal(await state.refreshSettings(true), true)
  await state.retryWrite()
  const status = mount('components/SettingsStatus').state
  assert.equal(state.settings.value.boot_id, 'next-boot')
  assert.equal(state.settings.value.effective.http.port, 9090)
  assert.equal(status.restartOutcome.value.result_boot_id, state.settings.value.boot_id)
  assert.equal(state.operation.value.target_revision, 7)
  assert.equal(state.operation.value.status, 'applied')
  assert.equal(state.active.value, false)
  assert.equal(state.pollError.value, false)
  assert.equal(status.failure.value, false)
  assert.equal(state.canRestart.value, false)
  assert.deepEqual(state.pending.value, [])
  assert.equal(writes, 1)
  assert.equal(requests.filter(url => url === '/admin/api/restart').length, 1)
})

function computerView(schema, desired, effective = desired, exists = true) {
  return { ...view(4, desired, effective), runtime: { computer_exists: exists }, fields: schema.sections.filter(s => s.scope === 'computer').flatMap(s => s.fields.map(f => ({
    scope: 'computer', path: f.path, strategy: f.path.endsWith('idle_timeout') ? 'H' : 'R', unit: f.path.endsWith('idle_timeout') ? 'computer_idle' : 'computer_creation', readonly: f.path.endsWith('state_dir') || f.path.endsWith('template_version'),
  }))) }
}

test('Computer shows the official template and local settings before a single advanced section', () => {
  const { schema } = harness()
  const groups = schema.sections.filter(s => s.scope === 'computer')
  assert.equal(groups.length, 3)
  assert.deepEqual(groups[0].fields.filter(f => !f.hidden).map(f => f.path), ['docker_execution.template_id'])
  assert.equal(schema.fieldByPath['docker_execution.template_version'].hidden, true)
  assert.deepEqual(groups[1].fields.map(f => f.path.split('.').pop()), ['host_ports', 'volumes', 'cpus', 'memory', 'env'])
  assert.equal(groups[2].advanced, true)
  assert.deepEqual(groups[2].fields.map(f => f.path.split('.').pop()), ['idle_timeout', 'state_dir'])
  for (const runtimeField of ['working_dir', 'network', 'template', 'ports']) assert.equal(schema.fieldByPath[`docker_execution.${runtimeField}`], undefined)
  assert.deepEqual(schema.fieldByPath['restricted_execution.network'].options, ['unshare', 'share'])
  const component = readFileSync(new URL('../src/components/SettingsGroup.vue', import.meta.url), 'utf8')
  assert.match(component, /<ConfigField v-if="!field.hidden"/)
  assert.match(component, /:open="scope === 'computer' && section.advanced \? computerAdvanced : undefined"/)
  for (const state of ['advancedDirty', 'advancedPending', 'advancedError']) assert.match(component, new RegExp(`v-if="${state}"`))
})

test('resource validators accept historical unlimited and binary units but reject invalid percentages, cores and sub-minute sleep', () => {
  const { schema, values } = harness()
  const cpu = schema.fieldByPath['docker_execution.cpus'], memory = schema.fieldByPath['docker_execution.memory'], idle = schema.fieldByPath['docker_execution.idle_timeout']
  for (const raw of ['', '0', '0.0', '0.5', '1.0', '2', '15e-1', '+1.5', '-0']) assert.equal(values.fieldError(cpu, raw), undefined, raw)
  for (const raw of ['-1', 'Infinity', 'NaN', '1e309', null, 1, 'one']) assert.equal(values.fieldError(cpu, raw), 'cpuInvalid', String(raw))
  for (const raw of ['', '0', '0g', '+64k', '50%', '.5%', '100%', '512m', '1g', '268435456', '1610612736', '1048576']) assert.equal(values.fieldError(memory, raw), undefined, raw)
  for (const raw of ['0%', '-1%', '100.1%', 'Infinity%', 'NaN%', '1e309%', '1e2%', '1%%', 'GiB', '0GiB', '256MiB', '1.5GiB', '1.5g', '-0', null]) assert.equal(values.fieldError(memory, raw), 'memoryInvalid', String(raw))
  for (const raw of ['0', '0s', '1m', '3m0s', '1h30m', '0.5h']) assert.equal(values.fieldError(idle, raw), undefined, raw)
  for (const raw of ['', '59s', '0.5m', '-1h', 'Infinitym', '999999999999h']) assert.equal(values.fieldError(idle, raw), 'durationInvalid', raw)
  assert.deepEqual(values.memoryValue('512m'), { amount: 512, unit: 'MiB', bytes: 512 * 1024 ** 2 })
  assert.deepEqual(values.memoryValue('+64k'), { amount: 0.0625, unit: 'MiB', bytes: 65536 })
  assert.equal(values.cpuCores('15e-1'), 1.5)
  assert.equal(values.idleChoice('3m0s'), '3')
  assert.equal(values.idleChoice('1h30m'), 'custom')
})

test('resource editors project historical strings without emitting or making a draft until explicit interaction', async () => {
  const { state, schema, mount } = harness()
  const config = { ...cfg(), docker_execution: { cpus: '1.0', memory: '512m', idle_timeout: '3m0s' } }
  state.settings.value = computerView(schema, config)
  for (const [key, checks] of [
    ['cpus', editor => assert.equal(editor.cpuMode.value, 'custom')],
    ['memory', editor => assert.equal(editor.memoryUnit.value, 'MiB')],
    ['idle_timeout', editor => { assert.equal(editor.idleMode.value, '3'); assert.equal(editor.idleNumber.value, 3) }],
  ]) {
    const path = `docker_execution.${key}`, emitted = []
    const editor = mount('components/ConfigField', { field: schema.fieldByPath[path], value: config.docker_execution[key], 'onUpdate:value': next => { emitted.push(next); state.setValue('computer', path, next) } }).state
    await vue.nextTick()
    checks(editor)
    assert.deepEqual(emitted, [])
    assert.equal(state.dirtyCount('computer'), 0)
    if (key === 'cpus') editor.changeCpuMode('unlimited')
    if (key === 'memory') editor.changeMemory(256)
    if (key === 'idle_timeout') { editor.changeIdleMode('custom'); assert.deepEqual(emitted, []); editor.changeIdleMode('10') }
    assert.deepEqual(emitted, [key === 'cpus' ? '0' : key === 'memory' ? '268435456' : '10m'])
    state.discard('computer')
  }
})

for (const network of ['none', 'host', 'custom-network']) {
  test(`saving a template and filling defaults preserve hidden ${network} network and untouched historical resource strings`, async () => {
    const { state, schema, mount } = harness()
    const config = { ...cfg(), docker_execution: { template_id: 'base', cpus: '1.0', memory: '512m', idle_timeout: '3m0s', network } }
    let baseline = computerView(schema, config), writes = 0
    globalThis.fetch = async (url, opts) => {
      if (url.endsWith('/defaults?scope=computer')) return reply({ 'docker_execution.memory': '50%', 'docker_execution.network': 'bridge' })
      if (opts.method === 'GET') return reply(baseline)
      const body = JSON.parse(opts.body)
      assert.deepEqual(body.changes, { 'docker_execution.template_id': 'updated' })
      if (url.endsWith('/preview')) return reply(plan(4, 'docker_execution.template_id'))
      writes++
      baseline = { ...baseline, revision: 5, desired: { ...config, docker_execution: { ...config.docker_execution, template_id: 'updated' } }, operation: op(5, 'pending') }
      return reply(baseline.operation)
    }
    await state.refreshSettings()
    const group = mount('components/SettingsGroup', { scope: 'computer' })
    state.setValue('computer', 'docker_execution.template_id', 'updated')
    assert.equal(await group.exposed.save(false), true)
    assert.equal(writes, 1)
    for (const key of ['cpus', 'memory', 'idle_timeout', 'network']) assert.equal(state.value('computer', `docker_execution.${key}`), config.docker_execution[key])
    await state.loadDefaults('computer')
    assert.equal(state.value('computer', 'docker_execution.memory'), '50%')
    assert.equal(state.value('computer', 'docker_execution.network'), network)
    assert.equal(state.dirtyCount('computer'), 1)
  })
}

test('fixed-memory editors emit backend byte strings and preserve capacity when switching binary units', () => {
  const { schema, values, mount } = harness()
  const field = schema.fieldByPath['docker_execution.memory']
  for (const [raw, unit, amount, expected] of [
    ['1g', 'MiB', undefined, '1073741824'],
    ['512m', 'GiB', undefined, '536870912'],
    ['50%', 'GiB', undefined, '1073741824'],
    ['1g', undefined, 1.5, '1610612736'],
    ['50%', undefined, 25, '25%'],
    ['0', '%', undefined, '50%'],
  ]) {
    const emitted = []
    const editor = mount('components/ConfigField', { field, value: raw, 'onUpdate:value': next => emitted.push(next) }).state
    assert.deepEqual(emitted, [], 'rendering must preserve the original string')
    if (unit) editor.changeMemoryUnit(unit)
    else editor.changeMemory(amount)
    assert.deepEqual(emitted, [expected])
    assert.equal(values.fieldError(field, expected), undefined)
  }
})

test('resource editors echo new byte values in the selected unit and resync after discard or external updates', async () => {
  const { schema, mount } = harness()
  let memory
  memory = mount('components/ConfigField', { field: schema.fieldByPath['docker_execution.memory'], value: '512m', 'onUpdate:value': next => { memory.props.value = next } })
  memory.state.changeMemoryUnit('GiB')
  await vue.nextTick()
  assert.equal(memory.props.value, '536870912')
  assert.equal(memory.state.memoryUnit.value, 'GiB')
  assert.equal(memory.state.memoryNumber.value, 0.5)
  memory.state.changeMemory(2)
  await vue.nextTick()
  assert.equal(memory.props.value, '2147483648')
  assert.equal(memory.state.memoryNumber.value, 2, 'GiB must not echo a MiB numeric value')
  memory.state.changeMemoryUnit('MiB')
  await vue.nextTick()
  assert.equal(memory.props.value, '2147483648')
  assert.equal(memory.state.memoryNumber.value, 2048)
  let cpu
  cpu = mount('components/ConfigField', { field: schema.fieldByPath['docker_execution.cpus'], value: '', 'onUpdate:value': next => { cpu.props.value = next } })
  cpu.state.changeCpuMode('custom')
  await vue.nextTick()
  assert.equal(cpu.state.cpuMode.value, 'custom')
  cpu.props.value = ''
  await vue.nextTick()
  assert.equal(cpu.state.cpuMode.value, 'unlimited')
  cpu.props.value = '1'
  await vue.nextTick()
  assert.equal(cpu.state.cpuMode.value, 'custom', 'an earlier own write must not hide later external updates')
})

test('small-host percentage warnings do not raise the saved quota automatically', () => {
  const { state, schema, mount } = harness({ locale: 'zh' })
  const config = { ...cfg(), docker_execution: { ...cfg().docker_execution, memory: '50%', cpus: '', idle_timeout: '3m' } }
  state.settings.value = computerView(schema, config)
  const small = mount('components/SettingsGroup', { scope: 'computer', docker: { cpu_count: 1, memory_total_bytes: 1024 ** 3 } }).state
  assert.match(small.memoryWarning.value, /预计内存额度仅 512 MiB/)
  assert.equal(state.value('computer', 'docker_execution.memory'), '50%')
  assert.equal(state.dirtyCount('computer'), 0)
  const tiny = mount('components/SettingsGroup', { scope: 'computer', docker: { cpu_count: 1, memory_total_bytes: 8 * 1024 ** 2 } }).state
  assert.match(tiny.memoryWarning.value, /不足 Docker 最小值 6 MiB/)
  const large = mount('components/SettingsGroup', { scope: 'computer', docker: { cpu_count: 16, memory_total_bytes: 64 * 1024 ** 3 } }).state
  assert.equal(large.memoryWarning.value, '')
})

test('valid resource changes save together from the collapsed advanced section without touching network', async () => {
  const { state, schema, mount } = harness()
  const config = { ...cfg(), docker_execution: { ...cfg().docker_execution, cpus: '', memory: '50%', idle_timeout: '3m', network: 'host' } }
  let baseline = computerView(schema, config), writes = 0
  const changes = { 'docker_execution.cpus': '0.5', 'docker_execution.memory': '2147483648', 'docker_execution.idle_timeout': '1.5h' }
  globalThis.fetch = async (url, opts) => {
    if (opts.method === 'GET') return reply(baseline)
    const body = JSON.parse(opts.body)
    assert.deepEqual(body.changes, changes)
    assert.equal(body.apply, false)
    if (url.endsWith('/preview')) return reply(plan(4))
    writes++
    baseline = { ...baseline, revision: 5, desired: { ...config, docker_execution: { ...config.docker_execution, cpus: '0.5', memory: '2147483648', idle_timeout: '1.5h' } }, operation: op(5, 'pending') }
    return reply(baseline.operation)
  }
  await state.refreshSettings()
  const group = mount('components/SettingsGroup', { scope: 'computer' })
  for (const [path, next] of Object.entries(changes)) state.setValue('computer', path, next)
  assert.equal(group.state.computerAdvanced.value, false)
  assert.equal(await group.exposed.save(false), true)
  assert.equal(writes, 1)
  assert.equal(state.dirtyCount('computer'), 0)
  assert.equal(group.state.advancedPending.value, true)
  assert.equal(state.settings.value.desired.docker_execution.network, 'host')
})

test('idle timeout validation opens advanced settings; local configuration stays in view', async () => {
  const { state, schema, mount, client } = harness()
  const config = { ...cfg(), docker_execution: { ...cfg().docker_execution, cpus: '', memory: '50%', idle_timeout: '3m', network: 'none' } }
  let baseline = computerView(schema, config), requests = 0
  globalThis.fetch = async () => { requests++; return reply(baseline) }
  await state.refreshSettings()
  const group = mount('components/SettingsGroup', { scope: 'computer' })
  assert.equal(group.state.computerAdvanced.value, false)
  state.setValue('computer', 'docker_execution.idle_timeout', '10s')
  await vue.nextTick()
  assert.equal(group.state.computerAdvanced.value, true)
  assert.equal(group.state.advancedDirty.value, 1)
  group.state.computerAdvanced.value = false
  assert.equal(await group.exposed.save(false), false)
  assert.equal(group.state.computerAdvanced.value, true)
  assert.ok(group.state.errors.value['docker_execution.idle_timeout'])
  assert.equal(requests, 1, 'invalid collapsed fields never reach preview')
  state.discard('computer')
  state.setValue('computer', 'docker_execution.host_ports', { ...defaultHostPorts, novnc: config.http.port })
  assert.equal(group.state.errors.value['docker_execution.host_ports'], 'settings.portListener', 'saved HTTP listener supplies validation context')
  state.discard('computer')
  group.state.computerAdvanced.value = false
  state.captureError(new client.SettingsError(422, 'invalid_settings', 'docker_execution.idle_timeout'), 'computer')
  await vue.nextTick()
  assert.equal(group.state.computerAdvanced.value, true)
  assert.equal(group.state.visibleError('docker_execution.idle_timeout'), 'settings.fieldRejected')
  state.discard('computer')
  group.state.computerAdvanced.value = false
  baseline = { ...baseline, units: [{ unit: 'computer_creation', status: 'failed', error: 'creation failed' }] }
  await state.refreshSettings()
  await vue.nextTick()
  assert.equal(group.state.advancedError.value, true)
  assert.equal(group.state.computerAdvanced.value, true)
})

test('Computer summary separates actual persisted limits, saved estimates and unsaved drafts without assuming bridge', async () => {
  const { state, schema, mount } = harness({ locale: 'zh' })
  const current = { ...cfg(), docker_execution: { ...cfg().docker_execution, cpus: '1', memory: '25%', idle_timeout: '3m', network: 'host' } }
  const saved = { ...current, docker_execution: { ...current.docker_execution, memory: '50%', idle_timeout: '10m', network: 'none' } }
  state.settings.value = computerView(schema, saved, current)
  const group = mount('components/SettingsGroup', { scope: 'computer', docker: { cpu_count: 8, memory_total_bytes: 8 * 1024 ** 3 }, containers: [{ id: '1234567890123456', resources: { cpu_limit_cores: 1, memory_limit_bytes: 2 * 1024 ** 3 } }] }).state
  state.setValue('computer', 'docker_execution.memory', '80%')
  const rows = group.computerSummaries.value
  assert.equal(rows[0].label, '当前生效（实际额度） · 123456789012')
  assert.equal(rows[0].memory, '2 GiB')
  assert.equal(rows[0].cpu, '1 核')
  assert.equal(rows[0].idle, '3 分钟')
  assert.equal(rows[0].network, 'host')
  assert.equal(rows[1].label, '待应用')
  assert.equal(rows[1].memory, '50% · 预计 4 GiB')
  assert.equal(rows[1].network, 'none')
  assert.equal(rows[2].label, '未保存草稿')
  assert.equal(rows[2].memory, '80% · 预计 6.4 GiB')
  assert.equal(group.advancedPending.value, true)
  state.discard('computer')
  state.settings.value = computerView(schema, saved, current, false)
  assert.equal(group.computerSummaries.value[0].label, '下次创建（已保存）')
  assert.equal(group.computerSummaries.value.length, 1, 'no existing Computer means no claimed current limit')
  const missing = mount('components/SettingsGroup', { scope: 'computer' }).state
  assert.equal(missing.computerSummaries.value[0].memory, '50% · Docker 容量未报告，无法估算')
  state.settings.value = { ...state.settings.value, runtime: {} }
  assert.equal(missing.computerSummaries.value[0].label, '已保存目标（生效状态未确认）')
  state.settings.value = computerView(schema, current)
  assert.equal(missing.computerSummaries.value[0].cpu, '服务器未报告')
  assert.equal(missing.computerSummaries.value[0].memory, '服务器未报告', 'an effective percentage alone cannot fabricate an actual byte limit')
})

test('structured fields preserve args and the three mode meanings; reject duplicate env keys', () => {
  const { values } = harness()
  const editor = values.mcpEditor({ transport: 'stdio', command: '/bin/command', args: ['one two', '', ' a,b '], modes: [] })
  assert.deepEqual(values.serverDefinition(editor).modes, [])
  assert.deepEqual(values.serverDefinition(editor).args, ['one two', '', ' a,b '])
  editor.applicability = 'all'
  assert.equal(Object.hasOwn(values.serverDefinition(editor), 'modes'), false)
  editor.applicability = 'some'; editor.modes = ['local']
  editor.transport = 'streamable-http'; editor.url = 'https://example.invalid/mcp'
  assert.deepEqual(values.serverDefinition(editor), { transport: 'streamable-http', modes: ['local'], url: 'https://example.invalid/mcp' })
  editor.transport = 'stdio'
  assert.deepEqual(values.serverDefinition(editor).args, ['one two', '', ' a,b '])
  const paths = ['/tmp/with space, comma ']
  assert.equal(values.rowError('paths', paths, 0), undefined)
  assert.deepEqual(values.stringList(paths), paths)
  assert.equal(values.rowError('env', [{ key: 'A', value: 'one' }, { key: 'A', value: 'two' }], 1), 'duplicate')
})

test('MCP defaults stage named updates and deletions without loading or forwarding new token file paths', async () => {
  const { state } = harness()
  const current = { ...cfg(), mcpServers: { obsolete: { transport: 'stdio', command: '/bin/a' }, keep: { transport: 'streamable-http', url: 'https://keep.invalid/mcp', bearer_token_file: '/saved/token', enabled: false } } }
  const defaults = { keep: { transport: 'streamable-http', url: 'https://keep.invalid/mcp' }, fresh: { transport: 'streamable-http', url: 'https://fresh.invalid/mcp', bearer_token_file: '/not-forwarded' } }
  let baseline = view(1, current), writes = 0
  globalThis.fetch = async (url, opts) => {
    if (opts.method === 'GET') return url.endsWith('/defaults?scope=mcp') ? reply(defaults) : reply(baseline)
    const body = JSON.parse(opts.body)
    assert.equal(body.scope, 'mcp')
    assert.deepEqual(body.changes, {})
    assert.deepEqual(body.servers, { keep: { ...defaults.keep, bearer_token_file: '/saved/token' }, fresh: { transport: defaults.fresh.transport, url: defaults.fresh.url }, obsolete: null })
    assert.deepEqual(body.default_servers, ['fresh'])
    if (url.endsWith('/preview')) return reply(plan(1, 'mcpServers.keep.admission'))
    writes++
    baseline = view(2, current, current, op(2, 'pending'))
    return reply(baseline.operation)
  }
  await state.refreshSettings()
  await state.loadDefaults('mcp')
  assert.equal(writes, 0)
  assert.equal(state.anyDirty.value, true)
  assert.ok(!Object.hasOwn(state.mcpDefaults.value.servers.fresh, 'bearer_token_file'))
  const save = state.saveMcpDefaults(false)
  await nextReview(state)
  assert.equal(writes, 0)
  state.answerReview(true)
  assert.equal(await save, true)
  assert.equal(writes, 1)
  assert.equal(state.mcpDefaults.value, undefined)
})

test('restoring a deleted factory MCP retries its trusted binding request without any token path', async () => {
  const { state } = harness()
  const factory = { transport: 'streamable-http', url: 'http://127.0.0.1:8931/mcp', modes: ['docker'], enabled: true, call_timeout: '120s', init_timeout: '120s', health_interval: '30s' }
  let baseline = view(1, { ...cfg(), mcpServers: {} })
  const writes = []
  globalThis.fetch = async (url, opts) => {
    if (opts.method === 'GET') return reply(url.endsWith('/defaults?scope=mcp') ? { playwright: factory } : baseline)
    const body = JSON.parse(opts.body)
    assert.deepEqual(body.default_servers, ['playwright'])
    assert.deepEqual(body.servers, { playwright: factory })
    assert.equal(opts.body.includes('bearer_token_file'), false)
    if (url.endsWith('/preview')) return reply(plan(1, 'mcpServers.playwright.connection'))
    writes.push(opts.body)
    if (writes.length === 1) throw new TypeError('lost response')
    baseline = view(2, { ...cfg(), mcpServers: { playwright: factory } }, cfg(), op(2, 'pending'))
    return reply(baseline.operation)
  }
  await state.refreshSettings()
  await state.loadDefaults('mcp')
  const saving = state.saveMcpDefaults(false)
  await nextReview(state)
  assert.deepEqual(state.review.value.request.default_servers, ['playwright'])
  state.answerReview(true)
  assert.equal(await saving, false)
  assert.equal(state.retryPending.value, true)
  await state.retryWrite()
  assert.equal(writes.length, 2)
  assert.equal(writes[0], writes[1])
  assert.equal(state.retryPending.value, false)
  assert.equal(state.mcpDefaults.value, undefined)
})

test('defaults fill only editable metadata paths and logout clears all drafts', async () => {
  const { state, auth } = harness()
  globalThis.fetch = async (url, opts) => {
    if (url.endsWith('/logout')) return new Response(null, { status: 204 })
    assert.equal(opts.method, 'GET')
    return url.endsWith('defaults?scope=computer') ? reply({ 'docker_execution.image': 'factory', 'docker_execution.state_dir': '/must-not-use', mode: 'local' }) : reply(view(1))
  }
  await state.refreshSettings()
  await state.loadDefaults('computer')
  assert.equal(state.value('computer', 'docker_execution.image'), 'factory')
  assert.equal(state.value('computer', 'docker_execution.state_dir'), '/state')
  assert.equal(state.value('mode', 'mode'), 'docker')
  await auth.useAuth().logout()
  assert.equal(state.anyDirty.value, false)
  assert.equal(state.settings.value, undefined)
})

for (const apply of [false, true]) {
  test(`submitted ${apply ? 'application' : 'save-only'} has a scoped receipt and one success announcement`, async () => {
    const { state, mount, toasts } = harness({ locale: 'zh' })
    let baseline = view(4)
    globalThis.fetch = async (url, opts) => {
      if (opts.method === 'GET') return reply(baseline)
      if (url.endsWith('/preview')) return reply({ ...plan(4), requires_confirmation: true })
      baseline = view(5, cfg('new'), apply ? cfg('new') : cfg(), op(5, apply ? 'applied' : 'pending'))
      return reply(baseline.operation)
    }
    await state.refreshSettings()
    mount('components/SettingsStatus')
    const receipt = mount('components/SettingsReceipt', { scope: 'computer' }).state
    state.setValue('computer', 'docker_execution.image', 'new')
    state.setValue('system', 'http.port', 9000)
    const saving = state.submit('computer', { apply, done: () => state.discard('computer') })
    await nextReview(state)
    assert.equal(receipt.working.value, true)
    assert.equal(receipt.tone.value, 'info')
    state.answerReview(true)
    assert.equal(await saving, true)
    await vue.nextTick()
    assert.equal(state.receipts.computer.apply, apply)
    assert.equal(receipt.heading.value, apply ? '本次设置已生效' : '配置已保存')
    assert.equal(state.dirtyCount('computer'), 0)
    assert.equal(state.value('system', 'http.port'), 9000, 'another group keeps its draft')
    assert.equal(state.settings.value.effective.docker_execution.image, apply ? 'new' : 'base')
    await state.refreshSettings()
    await vue.nextTick()
    assert.equal(toasts.length, 1)
    assert.equal(toasts[0][0], 'success')
    assert.equal(toasts[0][1], receipt.heading.value)
    if (!apply) assert.match(receipt.description.value, /保存/)
  })
}

test('a scoped receipt follows final failure and reports its cause without confusing saved and running values', async () => {
  const { state, mount } = harness({ locale: 'zh' })
  let baseline = view(4)
  globalThis.fetch = async (url, opts) => {
    if (opts.method === 'GET') return reply(baseline)
    if (url.endsWith('/preview')) return reply(plan(4))
    baseline = view(5, cfg('target'), cfg(), op(5, 'applying'))
    return reply(baseline.operation)
  }
  await state.refreshSettings()
  const receipt = mount('components/SettingsReceipt', { scope: 'computer' }).state
  state.setValue('computer', 'docker_execution.image', 'target')
  assert.equal(await state.submit('computer', { apply: true, done: () => state.discard('computer') }), true)
  assert.equal(receipt.heading.value, '配置已保存，正在应用')
  baseline = view(5, cfg('target'), cfg(), op(5, 'failed', [toolsUnit('failed', 'specific component failure')]))
  await state.refreshSettings()
  assert.equal(receipt.tone.value, 'error')
  assert.equal(receipt.heading.value, '配置已保存，但本次应用未完成')
  assert.equal(receipt.description.value, 'specific component failure')
  assert.equal(state.settings.value.desired.docker_execution.image, 'target')
  assert.equal(state.settings.value.effective.docker_execution.image, 'base')
})

test('pending summary does not label a new saved target as an older applied operation', async () => {
  const { state, mount } = harness()
  let baseline = view(4, cfg('target'), cfg(), op(3))
  globalThis.fetch = async () => reply(baseline)
  await state.refreshSettings()
  const status = mount('components/SettingsStatus').state
  assert.equal(status.summaryStatus.value, 'pending')
  baseline = { ...view(5, cfg('target', 9090), cfg(), op(3)), units: [{ unit: 'listener', status: 'pending_restart', source_revision: 5 }] }
  await state.refreshSettings()
  assert.equal(status.summaryStatus.value, 'pending_restart')
  baseline = view(5, cfg('target'), cfg(), op(5, 'applying'))
  await state.refreshSettings()
  assert.equal(status.summaryStatus.value, 'applying')
  baseline = view(5, cfg('target'), cfg(), op(5, 'failed'))
  await state.refreshSettings()
  assert.equal(status.summaryStatus.value, 'failed')
})

for (const status of ['canceled', 'degraded', 'recovered_previous', 'superseded']) {
  test(`${status} is not a complete failure and is announced once with its own severity`, async () => {
    const { state, schema, mount, toasts } = harness({ locale: 'zh' })
    const result = op(5, status, [toolsUnit(status, 'partial outcome')])
    let baseline = view(4)
    globalThis.fetch = async () => reply(baseline)
    await state.refreshSettings()
    const page = mount('components/SettingsStatus').state
    const receipt = mount('components/SettingsReceipt', { scope: 'tools' }).state
    state.receipts.tools = { scope: 'tools', apply: true, operation: op(5, 'applying') }
    baseline = view(5, cfg(), cfg(), result)
    await state.refreshSettings()
    await vue.nextTick()
    assert.equal(schema.operationFailed(result), false)
    assert.equal(page.failure.value, false)
    assert.equal(receipt.tone.value, status === 'canceled' ? 'default' : 'warning')
    assert.equal(receipt.heading.value, status === 'canceled' ? '本次应用已取消' : '本次操作未完全生效，请核对运行状态')
    assert.equal(toasts.length, 1)
    assert.equal(toasts[0][0], status === 'canceled' ? 'info' : 'warning')
    await state.refreshSettings()
    await vue.nextTick()
    assert.equal(toasts.length, 1)
  })
}

test('consecutive different failed operations are each announced, while repeated polling is quiet', async () => {
  const { state, mount, toasts } = harness()
  let baseline = view(4, cfg(), cfg(), op(5, 'applying'))
  globalThis.fetch = async () => reply(baseline)
  await state.refreshSettings()
  mount('components/SettingsStatus')
  await vue.nextTick()
  baseline = view(5, cfg(), cfg(), op(5, 'failed', [toolsUnit('failed', 'first failure')]))
  await state.refreshSettings()
  await vue.nextTick()
  baseline = view(6, cfg(), cfg(), { ...op(6, 'failed', [toolsUnit('failed', 'second failure')]), operation_id: 'b'.repeat(32) })
  await state.refreshSettings()
  await vue.nextTick()
  assert.equal(toasts.length, 2)
  assert.match(toasts[0][1], /first failure/)
  assert.match(toasts[1][1], /second failure/)
  await state.refreshSettings()
  await vue.nextTick()
  assert.equal(toasts.length, 2)
})

test('preview comparisons snapshot non-sensitive values and exclude sensitive metadata, changes and MCP definitions', async () => {
  const { state } = harness()
  const baseline = { ...view(4), fields: [...fields,
    { scope: 'system', path: 'auth.token', strategy: 'C', unit: 'listener', sensitive: true },
    { scope: 'system', path: 'http.addr', strategy: 'C', unit: 'listener' },
  ] }
  globalThis.fetch = async (url, opts) => opts.method === 'GET' ? reply(baseline) : reply({
    ...plan(4, 'http.port'), requires_confirmation: true,
    changes: [
      { path: 'http.port', strategy: 'C', unit: 'listener' },
      { path: 'auth.token', strategy: 'C', unit: 'listener' },
      { path: 'http.addr', strategy: 'C', unit: 'listener', sensitive: true },
      { path: 'mcpServers.private.env', strategy: 'R', unit: 'mcp' },
    ],
  })
  await state.refreshSettings()
  state.setValue('system', 'http.port', 9090)
  state.setValue('system', 'http.addr', '127.0.0.1')
  state.setValue('system', 'auth.token', 'never in comparisons')
  const saving = state.submit('system', { apply: false })
  await nextReview(state)
  assert.deepEqual(state.review.value.comparisons, { 'http.port': { before: 8080, after: 9090 } })
  state.setValue('system', 'http.port', 9191)
  assert.equal(state.review.value.comparisons['http.port'].after, 9090, 'a pending review is a fixed request snapshot')
  state.answerReview(false)
  assert.equal(await saving, false)
})

test('applying saved values compares running with saved values instead of an unrelated draft', async () => {
  const { state } = harness()
  globalThis.fetch = async (url, opts) => opts.method === 'GET' ? reply(view(4, cfg('saved'), cfg('running'))) : reply(plan(4))
  await state.refreshSettings()
  state.setValue('computer', 'docker_execution.image', 'unrelated draft')
  const applying = state.submit('apply', { apply: true })
  await nextReview(state)
  assert.deepEqual(state.review.value.comparisons, { 'docker_execution.image': { before: 'running', after: 'saved' } })
  state.answerReview(false)
  assert.equal(await applying, false)
  assert.equal(state.value('computer', 'docker_execution.image'), 'unrelated draft')
})

test('uncertain scope feedback is persistent and authentication loss clears all receipts', async () => {
  const { state, auth, mount } = harness({ locale: 'zh' })
  globalThis.fetch = async (url, opts) => {
    if (opts.method === 'GET') return reply(view(4))
    if (url.endsWith('/preview')) return reply(plan(4))
    throw new TypeError('lost write response')
  }
  await state.refreshSettings()
  const receipt = mount('components/SettingsReceipt', { scope: 'computer' }).state
  state.receipts.system = { scope: 'system', apply: false, operation: op(3) }
  state.setValue('computer', 'docker_execution.image', 'target')
  assert.equal(await state.submit('computer', { apply: false }), false)
  assert.equal(state.retryPending.value, true)
  assert.equal(receipt.heading.value, '提交结果待核对')
  assert.equal(receipt.tone.value, 'warning')
  assert.equal(state.dirtyCount('computer'), 1)
  auth.authed.value = false
  assert.deepEqual(Object.keys(state.receipts), [])
  assert.equal(receipt.receipt.value, undefined)
  assert.equal(receipt.issue.value, undefined)
  assert.equal(state.retryPending.value, false)
})

async function settle(check, iterations = 12) {
  for (let i = 0; i < iterations && !check(); i++) await new Promise(resolve => setImmediate(resolve))
}
const toolsUnit = (status, error) => ({ unit: 'tools', source_revision: 5, status, ...(error ? { error } : {}) })

test('an apply that fails after submission raises one toast naming the failed unit and its cause', async () => {
  const { state, mount, toasts } = harness({ locale: 'zh' })
  let polls = 0
  globalThis.fetch = async (url, opts) => {
    if (opts.method === 'GET') return reply(view(4, cfg(), cfg(), ++polls === 1 ? op(5, 'applying', [toolsUnit('pending')]) : op(5, 'failed', [toolsUnit('failed', 'The component could not apply the target')])))
    return reply(op(5))
  }
  await state.refreshSettings()
  mount('components/SettingsStatus')
  await settle(() => toasts.length > 0)
  await state.refreshSettings()
  assert.equal(toasts.length, 1, 'a re-polled failure must not toast again')
  const [kind, content, options] = toasts[0]
  assert.equal(kind, 'error')
  assert.match(content, /应用失败/)
  assert.match(content, /MCP 工具策略/)
  assert.match(content, /could not apply the target/)
  assert.equal(options.closable, true)
})

test('a failure that predates the page load is shown inline but not re-announced as a toast', async () => {
  const { state, mount, toasts } = harness({ locale: 'zh' })
  globalThis.fetch = async (url, opts) => opts.method === 'GET' ? reply(view(4, cfg(), cfg(), op(5, 'failed', [toolsUnit('failed', 'boom')]))) : reply(op(5))
  await state.refreshSettings()
  const status = mount('components/SettingsStatus').state
  await settle(() => status.failure.value)
  await state.refreshSettings()
  assert.equal(toasts.length, 0)
  assert.equal(status.failure.value, true)
})

test('a structured rejection names the rejected mount and the protected path in the console language', async () => {
  const { state, mount, toasts } = harness({ locale: 'zh' })
  const rejected = { unit: 'restricted_policy', source_revision: 5, status: 'failed', reason: 'invalid_defaults', error: 'The target was rejected: mount "/etc" rejected: overlaps protected path "/etc/agentcomputer/secrets.key"', details: { rule: 'protected_path', path: '/etc', conflicts: '/etc/agentcomputer/secrets.key' } }
  let polls = 0
  globalThis.fetch = async (url, opts) => {
    if (opts.method === 'GET') return reply(view(4, cfg(), cfg(), ++polls === 1 ? op(5, 'applying', [{ unit: 'restricted_policy', source_revision: 5, status: 'pending' }]) : op(5, 'failed', [rejected])))
    return reply(op(5))
  }
  await state.refreshSettings()
  const status = mount('components/SettingsStatus').state
  await settle(() => toasts.length > 0)
  const text = status.unitErrorText(rejected)
  assert.match(text, /受保护路径/)
  assert.match(text, /\/etc\/agentcomputer\/secrets\.key/)
  assert.match(text, /\/etc/)
  assert.doesNotMatch(text, /The target was rejected/)
  assert.match(toasts[0][1], /受保护路径/)
  const generic = { unit: 'tools', source_revision: 5, status: 'failed', error: 'The component could not apply the target; inspect runtime health before retrying.' }
  assert.equal(status.unitErrorText(generic), generic.error)
})

test('a protected-mount rejection at save time explains the exact path on the offending field', async () => {
  const { state, mount, messages } = harness({ locale: 'zh' })
  const readonlyPaths = { scope: 'restricted', path: 'restricted_execution.readonly_paths', strategy: 'H', unit: 'restricted_policy' }
  const rejection = { error: { type: 'invalid_filesystem', field: 'restricted_execution.readonly_paths', reason: 'invalid_defaults', details: { rule: 'protected_path', path: '/etc', conflicts: '/etc/agentcomputer/secrets.key' }, message: 'RAW SERVER TEXT' } }
  globalThis.fetch = async (url, opts) => {
    if (opts.method === 'GET') return reply({ ...view(4, cfg(), cfg()), fields: [...fields, readonlyPaths] })
    return reply(rejection, 422)
  }
  await state.refreshSettings()
  state.setValue('restricted', 'restricted_execution.readonly_paths', ['/usr', '/etc'])
  const group = mount('components/SettingsGroup', { scope: 'restricted' }).state
  assert.equal(await state.submit('restricted', { apply: false }), false)
  const text = group.visibleError('restricted_execution.readonly_paths')
  assert.match(text, /受保护路径/)
  assert.match(text, /\/etc\/agentcomputer\/secrets\.key/)
  assert.doesNotMatch(text, /RAW SERVER TEXT/)
  assert.notEqual(text, messages().zh.settings.fieldRejected)
  // A field rejection without structured detail keeps the generic text.
  rejection.error = { type: 'invalid_filesystem', field: 'restricted_execution.readonly_paths', message: 'RAW SERVER TEXT' }
  assert.equal(await state.submit('restricted', { apply: false }), false)
  assert.equal(group.visibleError('restricted_execution.readonly_paths'), messages().zh.settings.fieldRejected)
})

test('Overview publishes runtime and Computer while an independent MCP request is pending', async () => {
  overviewEnvironment()
  const { state, mount } = harness()
  state.settings.value = view(4)
  const mcp = overviewDeferred()
  const api = overviewApi()
  api.results.mcp = mcp.promise
  const page = mount('views/OverviewView').state
  await settle(() => page.containers.value !== null)
  assert.deepEqual(page.overview.value, overviewFixture())
  assert.deepEqual(page.containers.value, overviewComputers)
  assert.equal(page.services.value, null)
  assert.match(page.clientConfig.value, /runtime-token-from-api/)
  mcp.resolve({ servers: overviewServers })
  await settle(() => !page.loading.value)
  assert.deepEqual(page.services.value, overviewServers)
})

test('Overview generation changes refresh immediately and reject superseded runtime responses', async () => {
  overviewEnvironment()
  const { state, mount } = harness()
  state.settings.value = view(4)
  const runtime = overviewDeferred(), mcp = overviewDeferred()
  const api = overviewApi()
  api.results.overview = runtime.promise
  api.results.mcp = mcp.promise
  const page = mount('views/OverviewView').state
  api.results.overview = overviewFixture('local')
  api.results.mcp = { servers: [] }
  state.settings.value = { ...view(5, cfg(), { ...cfg(), mode: 'local' }), generation: 2 }
  await settle(() => !page.loading.value)
  assert.deepEqual(api.calls, ['overview', 'mcp', 'overview', 'mcp'])
  assert.equal(page.overview.value.mode, 'local')
  assert.deepEqual(page.services.value, [])
  runtime.resolve(overviewFixture())
  mcp.resolve({ servers: overviewServers })
  await new Promise(resolve => setImmediate(resolve))
  assert.equal(page.overview.value.mode, 'local')
  assert.deepEqual(page.services.value, [])
  assert.equal(page.containers.value, null)
})

test('Overview aborts a hanging read after its deadline and permits an explicit retry', async context => {
  overviewEnvironment()
  context.mock.timers.enable({ apis: ['setTimeout'] })
  const { state, mount } = harness()
  state.settings.value = view(4)
  const api = overviewApi()
  const fetch = globalThis.fetch
  globalThis.fetch = (url, init) => url.endsWith('/mcp')
    ? new Promise((_, reject) => init.signal.addEventListener('abort', () => reject(new Error('read aborted')), { once: true }))
    : fetch(url, init)
  const page = mount('views/OverviewView').state
  await settle(() => page.containers.value !== null)
  context.mock.timers.tick(30_000)
  await settle(() => !page.loading.value)
  assert.equal(page.servicesError.value, true)
  assert.equal(page.loading.value, false)
  globalThis.fetch = fetch
  await page.load()
  assert.equal(page.servicesError.value, false)
  assert.deepEqual(page.services.value, overviewServers)
  assert.ok(api.calls.includes('mcp'))
})

function overviewEnvironment(storage = { getItem: () => 'cursor', setItem: () => {} }) {
  for (const [key, value] of Object.entries({
    location: { protocol: 'https:', host: '127.0.0.1:18443' },
    localStorage: storage,
    document: { hidden: false, addEventListener: () => {}, removeEventListener: () => {} },
  })) {
    const descriptor = Object.getOwnPropertyDescriptor(globalThis, key)
    Object.defineProperty(globalThis, key, { configurable: true, value })
    cleanups.push(() => {
      if (descriptor) Object.defineProperty(globalThis, key, descriptor)
      else delete globalThis[key]
    })
  }
}
const overviewFixture = (mode = 'docker') => ({
  status: 'running', uptime: '3h 27m', mode, transport: 'streamable-http',
  version: 'v20261214', addr: '0.0.0.0', port: 8080, token: 'runtime-token-from-api',
})
const overviewServers = [
  { name: 'workspace-files', state: 'connected', transport: 'stdio', registered: 7, toolCount: 9 },
  { name: 'browser-tools', state: 'connecting', transport: 'streamable-http', registered: 0, toolCount: 5 },
  { name: 'remote-search', state: 'disconnected', transport: 'streamable-http', registered: 0, toolCount: 4 },
]
const overviewComputers = [
  { id: 'abcdef0123456789abcdef0123456789', image: 'registry.example.test/computer:v20261214', status: 'running', active: 2, created_at: '2026-12-14T10:00:00Z', last_used: '2026-12-14T10:05:00Z' },
  { id: 'fedcba9876543210fedcba9876543210', image: 'registry.example.test/computer:previous', status: 'frozen', active: 0, created_at: '2026-12-13T10:00:00Z', last_used: '2026-12-13T10:05:00Z' },
]
function overviewApi(runtime = overviewFixture(), servers = overviewServers, computers = overviewComputers) {
  const calls = []
  const results = { overview: runtime, mcp: { servers }, containers: computers }
  globalThis.fetch = async (url, init) => {
    assert.equal(init.method, 'GET')
    assert.ok(url.startsWith('/admin/api/'), `unexpected endpoint: ${url}`)
    const resource = url.slice('/admin/api/'.length)
    assert.ok(Object.hasOwn(results, resource), `unexpected resource: ${resource}`)
    calls.push(resource)
    const result = await results[resource]
    if (result instanceof Error) throw result
    return reply(result)
  }
  return { calls, results }
}
function overviewDeferred() {
  let resolve, reject
  const promise = new Promise((yes, no) => { resolve = yes; reject = no })
  return { promise, resolve, reject }
}
function overviewSnapshot(state) {
  return Object.fromEntries(['overview', 'services', 'containers', 'loading', 'overviewError', 'servicesError', 'computerError'].map(key => [key, state[key].value]))
}

test('Overview computed presentation uses API data, effective mode and the viewing origin', async () => {
  const savedClients = []
  overviewEnvironment({ getItem: key => { assert.equal(key, 'agentcomputer.console.client'); return 'cursor' }, setItem: (...args) => savedClients.push(args) })
  const { state, mount } = harness({ locale: 'en' })
  state.settings.value = view(4, { ...cfg(), mode: 'local' }, cfg())
  const runtime = overviewFixture('local-restricted')
  const api = overviewApi(runtime)
  const page = mount('views/OverviewView').state
  assert.equal(page.overview.value, null)
  assert.equal(page.services.value, null)
  assert.equal(page.containers.value, null)
  assert.deepEqual(page.metrics.value, [], 'no fabricated metrics before the API responds')
  assert.equal(JSON.parse(page.clientConfig.value).mcpServers.agentcomputer.headers.Authorization, '', 'no fabricated token before loading')
  await settle(() => !page.loading.value)
  assert.equal(page.loading.value, false)
  assert.deepEqual(api.calls, ['overview', 'mcp', 'containers'])
  assert.deepEqual(page.overview.value, runtime)
  assert.deepEqual(page.services.value, overviewServers)
  assert.deepEqual(page.containers.value, overviewComputers)
  assert.deepEqual(page.computer.value, overviewComputers[0])
  assert.equal(page.actualMode.value, 'docker', 'effective beats both desired and observed mode')
  assert.equal(page.modeLabel.value, 'Docker mode')
  assert.equal(page.computerLabel.value, 'Running')
  assert.equal(page.computerTone.value, 'badge-ok')
  assert.equal(page.serviceLabel.value, 'Running')
  assert.equal(page.serviceTone.value, 'badge-ok')
  assert.equal(page.connected.value, 1)
  assert.deepEqual(page.metrics.value, [
    { label: 'Uptime', value: runtime.uptime, mono: true },
    { label: 'Exec Mode', value: 'Docker mode' },
    { label: 'MCP connections', value: '1 / 3', mono: true },
  ])
  for (const [status, tone] of [['connected', 'badge-ok'], ['connecting', 'badge-accent'], ['disconnected', 'badge-warn'], ['ready', 'badge-idle']]) assert.equal(page.serverTone(status), tone)
  assert.equal(page.endpoint, 'https://127.0.0.1:18443/mcp')
  assert.deepEqual(JSON.parse(page.clientConfig.value), { mcpServers: { agentcomputer: {
    url: page.endpoint, headers: { Authorization: runtime.token },
  } } }, 'the entire recipe comes from the viewing origin and actual token, not sample data')
  assert.doesNotMatch(page.clientConfig.value, /0\.0\.0\.0|:8080/)
  page.clientId.value = 'qwen-code'
  await vue.nextTick()
  assert.deepEqual(JSON.parse(page.clientConfig.value), { mcpServers: { agentcomputer: {
    httpUrl: page.endpoint, headers: { Authorization: runtime.token }, timeout: 5000,
  } } })
  assert.deepEqual(savedClients, [['agentcomputer.console.client', 'qwen-code']])
  page.clientId.value = 'generic'
  assert.equal(page.clientConfig.value, '')
  state.settings.value = { ...state.settings.value, recovery: true }
  assert.equal(page.serviceLabel.value, 'Management recovery')
  assert.equal(page.serviceTone.value, 'badge-warn')
})

test('Overview falls back to observed mode, never desired mode, without effective settings', async () => {
  overviewEnvironment()
  const { state, mount } = harness({ locale: 'en' })
  state.settings.value = { ...view(4), effective: null }
  const api = overviewApi(overviewFixture('local-restricted'))
  const page = mount('views/OverviewView').state
  await settle(() => !page.loading.value)
  assert.equal(page.loading.value, false)
  assert.deepEqual(api.calls, ['overview', 'mcp'])
  assert.equal(page.actualMode.value, 'local-restricted')
  assert.equal(page.modeLabel.value, 'Local restricted mode')
  assert.equal(page.metrics.value[1].value, 'Local restricted mode')
  state.settings.value = { ...state.settings.value, effective: {} }
  assert.equal(page.actualMode.value, 'local-restricted')
  page.overview.value = { ...page.overview.value, mode: 'unrecognized' }
  assert.equal(page.modeLabel.value, '—')
  page.overview.value = null
  assert.equal(page.actualMode.value, undefined)
  assert.equal(page.modeLabel.value, '—')
  assert.deepEqual(page.metrics.value, [])
})

for (const mode of ['local', 'local-restricted']) {
  test(`Overview ${mode} never requests containers despite desired and observed docker mode`, async () => {
    overviewEnvironment()
    const { state, mount, messages } = harness({ locale: 'en' })
    state.settings.value = view(4, cfg(), { ...cfg(), mode })
    const api = overviewApi(overviewFixture('docker'), [])
    const page = mount('views/OverviewView').state
    await settle(() => !page.loading.value)
    assert.equal(page.loading.value, false)
    assert.equal(page.actualMode.value, mode)
    assert.equal(page.modeLabel.value, messages().en.settings.mode[mode])
    assert.deepEqual(api.calls, ['overview', 'mcp'])
    assert.equal(page.containers.value, null)
    assert.equal(page.computer.value, undefined)
    assert.equal(page.computerError.value, false)
    assert.equal(page.computerLabel.value, messages().en.settings.onDemand)
    assert.equal(page.computerTone.value, 'badge-idle')
    assert.equal(page.metrics.value[2].value, '0 / 0', 'zero is valid only after a successful empty MCP response')
    await page.load()
    assert.deepEqual(api.calls, ['overview', 'mcp', 'overview', 'mcp'])
  })
}

test('Overview failed reloads retain prior data, mark each error and never report failed MCP as zero', async () => {
  overviewEnvironment()
  const { state, mount } = harness({ locale: 'en' })
  state.settings.value = view(4)
  const api = overviewApi()
  const page = mount('views/OverviewView').state
  await settle(() => !page.loading.value)
  assert.equal(page.loading.value, false)
  const previous = overviewSnapshot(page)
  api.results.mcp = new TypeError('MCP unavailable')
  api.results.containers = new TypeError('Computer unavailable')
  await page.load()
  assert.deepEqual(page.overview.value, previous.overview)
  assert.deepEqual(page.services.value, previous.services)
  assert.deepEqual(page.containers.value, previous.containers)
  assert.equal(page.overviewError.value, false)
  assert.equal(page.servicesError.value, true)
  assert.equal(page.computerError.value, true)
  assert.equal(page.computerLabel.value, 'Status unavailable')
  assert.equal(page.computerTone.value, 'badge-warn')
  assert.equal(page.connected.value, 1, 'retained MCP data is not presented as a current measurement')
  assert.equal(page.metrics.value[2].value, '—')
  assert.equal(page.loading.value, false)
  api.results.overview = new TypeError('Overview unavailable')
  const containerCalls = api.calls.filter(name => name === 'containers').length
  await page.load()
  assert.deepEqual(page.overview.value, previous.overview)
  assert.deepEqual(page.services.value, previous.services)
  assert.equal(page.overviewError.value, true)
  assert.equal(page.servicesError.value, true)
  assert.deepEqual(page.containers.value, previous.containers)
  assert.equal(page.computerError.value, true)
  assert.equal(page.computerLabel.value, 'Status unavailable')
  assert.equal(page.serviceLabel.value, 'Status unavailable')
  assert.equal(page.serviceTone.value, 'badge-warn')
  assert.equal(page.metrics.value[0].value, previous.overview.uptime)
  assert.equal(page.metrics.value[2].value, '—')
  assert.equal(api.calls.filter(name => name === 'containers').length, containerCalls, 'a failed overview cannot authorize a Computer request')
  api.results.overview = { ...overviewFixture(), uptime: '4h 01m', token: 'refreshed-runtime-token' }
  api.results.mcp = { servers: [] }
  api.results.containers = []
  await page.load()
  assert.equal(page.overviewError.value, false)
  assert.equal(page.servicesError.value, false)
  assert.equal(page.computerError.value, false)
  assert.equal(page.metrics.value[0].value, '4h 01m')
  assert.equal(page.metrics.value[2].value, '0 / 0')
  assert.equal(JSON.parse(page.clientConfig.value).mcpServers.agentcomputer.headers.Authorization, 'refreshed-runtime-token')
  assert.equal(page.computer.value, undefined)
  assert.equal(page.computerTone.value, 'badge-idle')
})

test('Overview initial load failure exposes no fabricated runtime or MCP metrics', async () => {
  overviewEnvironment()
  const { mount } = harness({ locale: 'en' })
  const api = overviewApi()
  api.results.overview = new TypeError('Overview unavailable')
  api.results.mcp = new TypeError('MCP unavailable')
  const page = mount('views/OverviewView').state
  await settle(() => !page.loading.value)
  assert.equal(page.loading.value, false)
  assert.equal(page.overviewError.value, true)
  assert.equal(page.servicesError.value, true)
  assert.equal(page.computerError.value, false)
  assert.equal(page.overview.value, null)
  assert.equal(page.services.value, null)
  assert.equal(page.containers.value, null)
  assert.deepEqual(page.metrics.value, [])
  assert.deepEqual(api.calls, ['overview', 'mcp'])
})

test('Overview client selection keeps the default when localStorage throws and still permits selection', async () => {
  const writes = []
  overviewEnvironment({
    getItem: () => { throw new Error('storage access denied') },
    setItem: (...args) => { writes.push(args); throw new Error('storage write denied') },
  })
  const { mount } = harness({ locale: 'en' })
  const runtime = overviewFixture('local')
  overviewApi(runtime)
  const page = mount('views/OverviewView').state
  assert.equal(page.clientId.value, 'claude-code')
  await settle(() => !page.loading.value)
  assert.equal(page.loading.value, false)
  assert.equal(page.clientConfig.value, `claude mcp add --transport http agentcomputer ${page.endpoint} \\\n  --header "Authorization: ${runtime.token}"`)
  page.clientId.value = 'cursor'
  await vue.nextTick()
  assert.equal(page.clientId.value, 'cursor')
  assert.equal(page.preset.value.id, 'cursor')
  assert.equal(JSON.parse(page.clientConfig.value).mcpServers.agentcomputer.url, page.endpoint)
  assert.deepEqual(writes, [['agentcomputer.console.client', 'cursor']])
})

for (const outcome of ['success', 'failure']) {
  test(`Overview late overview and MCP ${outcome} cannot update state after unmount`, async () => {
    overviewEnvironment()
    const { state, mount } = harness()
    state.settings.value = view(4)
    const runtime = overviewDeferred(), mcp = overviewDeferred()
    const api = overviewApi()
    api.results.overview = runtime.promise
    api.results.mcp = mcp.promise
    const page = mount('views/OverviewView')
    assert.deepEqual(api.calls, ['overview', 'mcp'])
    assert.equal(page.state.loading.value, true)
    const before = overviewSnapshot(page.state)
    page.unmount()
    if (outcome === 'success') {
      runtime.resolve(overviewFixture())
      mcp.resolve({ servers: overviewServers })
    } else {
      runtime.reject(new TypeError('late overview failure'))
      mcp.reject(new TypeError('late MCP failure'))
    }
    await new Promise(resolve => setImmediate(resolve))
    assert.deepEqual(overviewSnapshot(page.state), before)
    assert.deepEqual(api.calls, ['overview', 'mcp'], 'late responses must not start a Computer request')
    await page.state.load()
    assert.deepEqual(api.calls, ['overview', 'mcp'], 'unmounted load is a no-op')
  })

  test(`Overview late Computer ${outcome} cannot update state after unmount`, async () => {
    overviewEnvironment()
    const { state, mount } = harness()
    state.settings.value = view(4)
    const computer = overviewDeferred()
    const api = overviewApi()
    api.results.containers = computer.promise
    const page = mount('views/OverviewView')
    await settle(() => api.calls.includes('containers'))
    assert.deepEqual(api.calls, ['overview', 'mcp', 'containers'])
    assert.deepEqual(page.state.overview.value, overviewFixture())
    assert.deepEqual(page.state.services.value, overviewServers)
    assert.equal(page.state.containers.value, null)
    assert.equal(page.state.loading.value, true)
    const before = overviewSnapshot(page.state)
    page.unmount()
    if (outcome === 'success') computer.resolve(overviewComputers)
    else computer.reject(new TypeError('late Computer failure'))
    await new Promise(resolve => setImmediate(resolve))
    assert.deepEqual(overviewSnapshot(page.state), before)
    assert.equal(page.state.computerError.value, false)
  })
}
