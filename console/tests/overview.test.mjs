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
const src = fileURLToPath(new URL('../src/', import.meta.url))
const compiled = new Map()
const cleanups = []
afterEach(() => { for (const cleanup of cleanups.splice(0).reverse()) cleanup() })

const sampledAt = '2026-01-01T12:00:00.000Z'
const sample = (extra = {}) => ({ cpu_percent: 25.25, memory_used_bytes: 2 * 1024 ** 3, sampled_at: sampledAt, ...extra })
const overview = (extra = {}) => ({ status: 'ok', uptime: '2h', mode: 'docker', transport: 'http', version: 'test', addr: 'localhost', port: 8080, token: 'existing-token', host: sample({ memory_total_bytes: 8 * 1024 ** 3 }), ...extra })
const container = (extra = {}) => ({ id: '1234567890123456', image: 'base', status: 'running', active: 0, created_at: sampledAt, last_used: sampledAt, resources: sample({ cpu_percent: 175.25, memory_used_bytes: 512 * 1024 ** 2, memory_limit_bytes: 1024 ** 3 }), ...extra })
const flush = async () => { for (let i = 0; i < 4; i++) { await new Promise(resolve => setImmediate(resolve)); await vue.nextTick() } }
const deferred = () => { let resolve, reject; const promise = new Promise((yes, no) => { resolve = yes; reject = no }); return { promise, resolve, reject } }

// Like settings.test.mjs, compile the real SFC without a browser or new dependencies.
// Render its template with Vue's renderer so assertions observe user-visible values.
function harness({ locale = 'en', mode = 'docker', data = overview(), computers = [container()], hidden = false } = {}) {
  const modules = new Map(), timers = new Map(), listeners = new Set(), calls = []
  let now = Date.parse(sampledAt), timerId = 0
  class ClockDate extends Date { static now() { return now } }
  const document = {
    hidden,
    addEventListener: (event, handler) => { assert.equal(event, 'visibilitychange'); listeners.add(handler) },
    removeEventListener: (event, handler) => { assert.equal(event, 'visibilitychange'); listeners.delete(handler) },
  }
  const window = {
    location: { protocol: 'http:', host: 'localhost:8080' },
    setTimeout: (callback, delay) => { const id = ++timerId; timers.set(id, { callback, delay, interval: false }); return id },
    setInterval: (callback, delay) => { const id = ++timerId; timers.set(id, { callback, delay, interval: true }); return id },
  }
  const clearTimer = id => timers.delete(id)
  const settings = vue.ref({ generation: 1, effective: { mode } })
  const api = Object.fromEntries([
    ['overview', () => data], ['containers', () => computers], ['mcpServers', () => ({ servers: [] })],
  ].map(([name, reply]) => [name, async signal => { calls.push({ name, signal }); return reply() }]))
  const translation = (key, params) => {
    const value = key.split('.').reduce((obj, segment) => obj?.[segment], load(`i18n/${locale}`).default)
    return typeof value === 'string' ? value.replace(/\{(\w+)\}/g, (_, name) => params?.[name] ?? `{${name}}`) : key
  }
  function load(name) {
    const filename = path.join(src, name.endsWith('.vue') ? name : `${name}.ts`)
    if (modules.has(filename)) return modules.get(filename).exports
    if (!compiled.has(filename)) {
      let source = readFileSync(filename, 'utf8')
      if (name.endsWith('.vue')) {
        const { descriptor, errors } = parse(source, { filename })
        assert.deepEqual(errors, [])
        source = compileScript(descriptor, { id: 'overview-regression', inlineTemplate: true, templateOptions: { compilerOptions: { hoistStatic: false } } }).content
      }
      compiled.set(filename, ts.transpileModule(source, {
        fileName: `${filename}.ts`, compilerOptions: { target: ts.ScriptTarget.ES2022, module: ts.ModuleKind.CommonJS },
      }).outputText)
    }
    const module = { exports: {} }
    modules.set(filename, module)
    const localRequire = id => {
      if (id === '@/stores/settings') return { settings, pending: vue.ref([]) }
      if (id === '@/api/client') return { api }
      if (id === 'vue-i18n') return { useI18n: () => ({ t: translation, te: key => translation(key) !== key, locale: vue.ref(locale) }) }
      if (id.endsWith('.vue')) return { __esModule: true, default: { render: () => null } }
      return id.startsWith('@/') ? load(id.slice(2)) : id.startsWith('.') ? load(path.join(path.dirname(name), id)) : require(id)
    }
    new Function('require', 'module', 'exports', 'window', 'document', 'localStorage', 'clearTimeout', 'clearInterval', 'Date', compiled.get(filename))(
      localRequire, module, module.exports, window, document, { getItem: () => null, setItem: () => {} }, clearTimer, clearTimer, ClockDate,
    )
    return module.exports
  }
  const node = (tag, text = '') => ({
    tag, text, props: {}, children: [], parent: null, addEventListener: () => {},
    get options() { return this.children.filter(child => child.tag === 'option') },
  })
  const remove = child => {
    if (child.parent) child.parent.children.splice(child.parent.children.indexOf(child), 1)
    child.parent = null
  }
  const renderer = vue.createRenderer({
    createElement: tag => node(tag), createText: text => node('#text', text), createComment: () => node('#comment'),
    insert: (child, parent, anchor) => { remove(child); child.parent = parent; const index = parent.children.indexOf(anchor); parent.children.splice(index < 0 ? parent.children.length : index, 0, child) },
    remove, parentNode: child => child.parent, nextSibling: child => child.parent?.children[child.parent.children.indexOf(child) + 1] ?? null,
    setText: (child, text) => { child.text = text },
    setElementText: (child, text) => { child.text = text; child.children = [] },
    patchProp: (child, key, previous, value) => { child.props[key] = value },
  })
  const root = node('root')
  const app = renderer.createApp(load('views/OverviewView.vue').default)
  app.component('RouterLink', { props: ['to'], setup: (_, { slots }) => () => vue.h('a', null, slots.default?.()) })
  app.mount(root)
  let mounted = true
  const unmount = () => { if (mounted) { mounted = false; app.unmount() } }
  cleanups.push(unmount)
  const nodes = (parent = root) => [parent, ...parent.children.flatMap(child => nodes(child))]
  const text = (parent = root) => parent.text + parent.children.map(child => text(child)).join(' ')
  const find = className => nodes().find(child => String(child.props.class ?? '').split(' ').includes(className))
  return {
    api, settings, calls, timers, listeners, root, nodes, text, find, t: translation, unmount,
    visibility(value) { document.hidden = value; for (const handler of listeners) handler() },
    tick(ms = 15_000) { now += ms; for (const timer of [...timers.values()]) if (timer.interval) timer.callback() },
    timeout() { const timer = [...timers.values()].find(timer => !timer.interval); assert.equal(timer?.delay, 30_000); timer.callback() },
  }
}

for (const locale of ['en', 'zh']) {
  test(`renders host and Docker readings with accessible memory progress (${locale})`, async () => {
    const h = harness({ locale })
    await flush()
    const host = h.find('host-resources'), computer = h.find('computer-resources')
    assert.match(h.text(host), /25\.3%/)
    assert.match(h.text(host), /2\.0 GiB \/ 8\.0 GiB/)
    assert.match(h.text(computer), /175\.3%/)
    assert.match(h.text(computer), /512\.0 MiB \/ 1\.0 GiB/)
    assert.ok(h.text(computer).includes(h.t('overview.resources.container_cpu_hint')))
    const progress = h.nodes().filter(child => child.props.role === 'progressbar')
    assert.equal(progress.length, 1, 'no 0–100 CPU bar for Docker')
    assert.equal(progress[0].props['aria-valuenow'], 25)
    assert.equal(progress[0].props['aria-valuemax'], 100)
    assert.equal(progress[0].props['aria-valuetext'], '2.0 GiB / 8.0 GiB')
    assert.equal(h.nodes().filter(child => child.tag === 'time').length, 2)
    assert.ok(!h.text().includes(h.t('overview.resources.stale')))
  })
}

test('frozen, freezing and waking remain lifecycle states, not on-demand or fake zero', async () => {
  for (const status of ['frozen', 'freezing', 'waking']) {
    const h = harness({ computers: [container({ status, resources: sample({ cpu_percent: null, memory_used_bytes: null, memory_limit_bytes: null, sampled_at: null, cpu_unavailable_reason: 'not_running', memory_unavailable_reason: 'not_running' }) })] })
    await flush()
    assert.ok(h.text().includes(h.t(`overview.container_states.${status}`)))
    assert.ok(h.text(h.find('computer-resources')).includes(h.t('overview.resources.reason.not_running')))
    assert.ok(!h.text(h.find('computer-resources')).includes('0.0'))
    assert.ok(!h.text().includes(h.t('settings.onDemand')))
    h.unmount()
  }
})

test('unlimited memory requires valid usage, including a real zero', async () => {
  const h = harness({ data: overview({ host: sample({ cpu_percent: 0, memory_used_bytes: 0, memory_total_bytes: 1024 ** 3 }) }), computers: [container({ resources: sample({ cpu_percent: 220, memory_used_bytes: 0, memory_limit_bytes: null }) })] })
  await flush()
  assert.match(h.text(h.find('host-resources')), /0\.0%/)
  assert.match(h.text(h.find('computer-resources')), /220\.0%/)
  assert.ok(h.text(h.find('computer-resources')).includes(`0.0 MiB / ${h.t('overview.resources.unlimited')}`))
  h.api.containers = async () => [container({ resources: sample({ cpu_percent: null, memory_used_bytes: null, memory_limit_bytes: null, sampled_at: null }) })]
  h.tick()
  await flush()
  assert.ok(!h.text(h.find('computer-resources')).includes(h.t('overview.resources.unlimited')))
})

test('partial and null readings are independent, with only safe reason messages', async () => {
  const h = harness({ data: overview({ host: sample({ cpu_percent: null, cpu_unavailable_reason: 'sampling', memory_total_bytes: null }) }), computers: [container({ resources: sample({ cpu_percent: null, memory_used_bytes: null, memory_limit_bytes: 1024 ** 3, cpu_unavailable_reason: 'raw-secret-error', memory_unavailable_reason: 'memory_sample_unavailable' }) })] })
  await flush()
  assert.ok(h.text(h.find('host-resources')).includes(h.t('overview.resources.sampling')))
  assert.match(h.text(h.find('host-resources')), /2\.0 GiB \/ —/)
  assert.equal(h.nodes().filter(child => child.props.role === 'progressbar').length, 0)
  assert.match(h.text(h.find('computer-resources')), /— \/ 1\.0 GiB/)
  assert.ok(h.text(h.find('computer-resources')).includes(h.t('overview.resources.unavailable')))
  assert.ok(!h.text().includes('raw-secret-error'))
  h.api.overview = async () => overview({ host: sample({ cpu_percent: 42, memory_used_bytes: null, memory_total_bytes: null, memory_unavailable_reason: 'unsupported_platform' }) })
  h.api.containers = async () => [container({ resources: sample({ cpu_percent: null, memory_used_bytes: null, memory_limit_bytes: null, cpu_unavailable_reason: 'stats_unavailable', memory_unavailable_reason: 'stats_unavailable' }) })]
  h.tick()
  await flush()
  assert.match(h.text(h.find('host-resources')), /42\.0%/)
  assert.ok(h.text(h.find('host-resources')).includes(h.t('overview.resources.reason.unsupported_platform')))
  assert.ok(h.text(h.find('computer-resources')).includes(h.t('overview.resources.reason.stats_unavailable')))
  assert.ok(!h.text().includes(h.t('settings.onDemand')))
})

test('refresh errors remove old resource readings and times without leaking raw errors', async () => {
  const h = harness()
  await flush()
  h.api.containers = async () => { throw new Error('private-backend-error') }
  h.tick()
  await flush()
  assert.match(h.text(h.find('host-resources')), /25\.3%/)
  assert.ok(!h.text(h.find('computer-resources')).includes('175.3%'))
  assert.ok(h.text().includes(h.t('overview.computer_error')))
  h.api.overview = async () => { throw new Error('private-backend-error') }
  h.tick()
  await flush()
  assert.ok(!h.text(h.find('host-resources')).includes('25.3%'))
  assert.equal(h.nodes().filter(child => child.tag === 'time').length, 0)
  assert.equal(h.nodes().filter(child => child.props.role === 'progressbar').length, 0)
  assert.ok(!h.text().includes('private-backend-error'))
})

test('missing resource payload is unavailable; no container is on-demand; non-docker hides container resources', async () => {
  const missing = harness({ data: overview({ host: undefined }), computers: [container({ resources: undefined })] })
  await flush()
  assert.ok(missing.text(missing.find('host-resources')).includes(missing.t('overview.resources.unavailable')))
  assert.ok(missing.text(missing.find('computer-resources')).includes(missing.t('overview.resources.unavailable')))
  assert.ok(!missing.text().includes(missing.t('settings.onDemand')))
  missing.unmount()
  const empty = harness({ computers: [] })
  await flush()
  assert.equal(empty.find('computer-resources'), undefined)
  assert.ok(empty.text().includes(empty.t('settings.onDemand')))
  empty.unmount()
  for (const mode of ['local', 'local-restricted']) {
    const h = harness({ mode })
    await flush()
    assert.ok(h.find('host-resources'))
    assert.equal(h.find('computer-resources'), undefined)
    assert.equal(h.calls.filter(call => call.name === 'containers').length, 0)
    h.unmount()
  }
})

test('retained samples become visibly stale during a slow poll', async () => {
  const h = harness(), slow = deferred()
  await flush()
  h.api.overview = () => slow.promise
  h.tick()
  h.tick(45_001)
  await flush()
  assert.ok(h.text(h.find('host-resources')).includes(h.t('overview.resources.stale')))
  assert.ok(h.text(h.find('computer-resources')).includes(h.t('overview.resources.stale')))
  slow.resolve(overview())
  await flush()
})

test('hidden pages abort, clear loading, ignore old responses and immediately refresh on return', async () => {
  const h = harness(), slow = deferred()
  await flush()
  let signal
  h.api.overview = incoming => { signal = incoming; return slow.promise }
  h.tick()
  await flush()
  h.visibility(true)
  assert.equal(signal.aborted, true)
  assert.equal([...h.timers.values()].filter(timer => !timer.interval).length, 0)
  const count = h.calls.length
  h.tick()
  assert.equal(h.calls.length, count)
  h.api.overview = async () => overview({ host: sample({ cpu_percent: 63, memory_total_bytes: 8 * 1024 ** 3 }) })
  h.api.containers = async () => [container()]
  h.visibility(false)
  await flush()
  slow.resolve(overview({ host: sample({ cpu_percent: 99, memory_total_bytes: 8 * 1024 ** 3 }) }))
  await flush()
  assert.match(h.text(h.find('host-resources')), /63\.0%/)
  assert.ok(!h.text(h.find('host-resources')).includes('99.0%'))
  assert.ok(!h.text().includes(h.t('overview.load_error')))
  const before = h.calls.filter(call => call.name === 'mcpServers').length
  h.tick()
  await flush()
  assert.equal(h.calls.filter(call => call.name === 'mcpServers').length, before + 1, 'polling resumes with loading cleared')
  h.unmount()
  assert.equal(h.listeners.size, 0)
  assert.equal(h.timers.size, 0)
})

test('initial hidden state pauses all requests; generation changes reject stale responses', async () => {
  const h = harness({ hidden: true }), old = deferred()
  assert.equal(h.calls.length, 0)
  h.api.overview = () => old.promise
  h.visibility(false)
  await flush()
  assert.equal(h.calls.filter(call => call.name === 'mcpServers').length, 1, 'MCP runs concurrently with overview')
  h.api.overview = async () => overview({ host: sample({ cpu_percent: 71, memory_total_bytes: 8 * 1024 ** 3 }) })
  h.settings.value.generation++
  await flush()
  old.resolve(overview())
  await flush()
  assert.match(h.text(h.find('host-resources')), /71\.0%/)
  assert.ok(!h.text(h.find('host-resources')).includes('25.3%'))
})

test('30-second timeout marks unavailable and allows a subsequent poll', async () => {
  const h = harness()
  await flush()
  h.api.overview = signal => new Promise((resolve, reject) => signal.addEventListener('abort', () => reject(new Error('raw timeout')), { once: true }))
  h.tick()
  h.timeout()
  await flush()
  assert.ok(h.text().includes(h.t('overview.load_error')))
  assert.ok(!h.text(h.find('host-resources')).includes('25.3%'))
  h.api.overview = async () => overview()
  h.tick()
  await flush()
  assert.match(h.text(h.find('host-resources')), /25\.3%/)
  assert.ok(!h.text().includes(h.t('overview.load_error')))
})
