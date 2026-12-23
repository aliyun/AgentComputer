import assert from 'node:assert/strict'
import { readFileSync } from 'node:fs'
import { createRequire } from 'node:module'
import { fileURLToPath } from 'node:url'
import { afterEach, test } from 'node:test'

const require = createRequire(import.meta.url)
const ts = require('typescript')
const { parse, compileScript } = require('@vue/compiler-sfc')
const vue = require('vue')
const root = fileURLToPath(new URL('../', import.meta.url))
const compiled = new Map()
const metadata = {
  id: 'secret-id', name: 'api_key', description: 'metadata only', version: 1,
  created_at: '2026-01-01T00:00:00Z', updated_at: '2026-01-01T00:00:00Z', etag: '"v1"',
}
const originalFetch = globalThis.fetch
const cleanups = []

afterEach(async () => {
  for (const cleanup of cleanups.splice(0).reverse()) cleanup()
  await vue.nextTick()
  globalThis.fetch = originalFetch
})

function compile(path) {
  if (!compiled.has(path)) {
    const filename = root + path
    let source = readFileSync(filename, 'utf8')
    if (path.endsWith('.vue')) {
      const { descriptor, errors } = parse(source, { filename })
      assert.deepEqual(errors, [])
      source = compileScript(descriptor, { id: 'state-regression' }).content
    }
    const result = ts.transpileModule(source, {
      fileName: filename + (path.endsWith('.vue') ? '.ts' : ''),
      compilerOptions: { target: ts.ScriptTarget.ES2022, module: ts.ModuleKind.CommonJS },
      reportDiagnostics: true,
    })
    assert.deepEqual(result.diagnostics, [])
    compiled.set(path, result.outputText)
  }
  return compiled.get(path)
}

function harness() {
  const modules = new Map()
  const document = new EventTarget()
  const window = new EventTarget()
  const successes = []
  const errors = []
  const navigator = { clipboard: { writeText: async () => {} } }
  class HTMLElement {
    focus(options) {
      document.activeElement = this
      this.focusOptions = options
    }
  }
  document.activeElement = new HTMLElement()
  document.body = {
    children: [],
    appendChild(node) { this.children.push(node) },
  }
  document.createElement = () => {
    const node = new HTMLElement()
    node.style = {}
    node.setAttribute = () => {}
    node.select = () => { document.activeElement = node }
    node.remove = () => {
      document.body.children = document.body.children.filter(child => child !== node)
    }
    return node
  }
  document.execCommand = () => true
  window.setTimeout = (...args) => setTimeout(...args)
  function load(path) {
    if (modules.has(path)) return modules.get(path).exports
    const module = { exports: {} }
    modules.set(path, module)
    function localRequire(id) {
      if (id === 'vue') return vue
      if (id === 'naive-ui') return { NSwitch: {}, useMessage: () => ({ success: (key) => successes.push(key), error: (key) => errors.push(key) }) }
      if (id === 'vue-i18n') return { useI18n: () => ({ t: (key) => key, locale: vue.ref('en') }) }
      if (id.endsWith('CopyField.vue') || id.endsWith('LogViewer.vue')) return { default: {} }
      if (id.startsWith('@/')) return load('src/' + id.slice(2) + '.ts')
      throw new Error(`Unexpected runtime import: ${id}`)
    }
    // Execute compiled setup with event-only lifecycle shims, not a browser/DOM.
    new Function('require', 'module', 'exports', 'document', 'window', 'navigator', 'HTMLElement', compile(path))(
      localRequire, module, module.exports, document, window, navigator, HTMLElement,
    )
    return module.exports
  }
  const client = load('src/api/client.ts')
  const auth = load('src/stores/auth.ts')
  const secrets = load('src/stores/secrets.ts')
  auth.installAuthInterceptor()

  // A renderless Vue renderer gives setup its real watch scope and unmount hooks.
  const renderer = vue.createRenderer({
    createComment: () => ({}), insert: () => {}, remove: () => {}, parentNode: () => null,
    nextSibling: () => null, createElement: () => ({}), createText: () => ({}),
    setText: () => {}, setElementText: () => {}, patchProp: () => {},
  })
  function mount(path = 'src/views/SecretsView.vue', initialProps = {}) {
    const component = load(path).default
    const props = vue.reactive({ ...initialProps })
    let state
    const mountedComponent = {
      ...component,
      setup(props, context) {
        state = component.setup(props, context)
        return () => null
      },
    }
    const app = renderer.createApp({ render: () => vue.h(mountedComponent, { ...props }) })
    app.mount({})
    let mounted = true
    function unmount() {
      if (mounted) app.unmount()
      mounted = false
    }
    cleanups.push(unmount)
    return { state, unmount, updateProps: (values) => Object.assign(props, values) }
  }
  return { ...client, auth, secrets, mount, successes, errors, document, window, navigator }
}

function deferred() {
  let resolve
  const promise = new Promise((done) => { resolve = done })
  return { promise, resolve }
}

function response(status, data) {
  return new Response(status === 204 || status === 205 ? null : JSON.stringify(data ?? {}), {
    status, headers: { 'Content-Type': 'application/json' },
  })
}

async function settle() {
  // Drain fetch/body parsing promises as well as Vue's queued watchers.
  await new Promise((resolve) => setImmediate(resolve))
  await vue.nextTick()
}

const requestCases = [
  ['general', (api) => api.overview()],
  ['Settings PATCH', (api) => api.saveSettings({ base_revision: 1, scope: 'tools', changes: { disabled_tools: [] }, apply: false, idempotency_key: 'test' })],
  ['Secret GET', (api) => api.secrets()],
  ['Secret create', (api) => api.createSecret({ name: 'api_key', value: 'local-only' })],
  ['Secret rotate', (api) => api.rotateSecret('api_key', { value: 'local-only' }, metadata.etag)],
  ['Secret delete', (api) => api.deleteSecret('api_key', metadata.etag)],
]

for (const [kind, start] of requestCases) {
  for (const logoutFirst of [false, true]) {
    test(`old ${kind} 401 cannot clear a new session (${logoutFirst ? 'logout/login' : 'login'})`, async () => {
      const { api, ApiError, auth } = harness()
      const old = deferred()
      const calls = []
      globalThis.fetch = (url) => {
        calls.push(url)
        return url.endsWith('/login') || url.endsWith('/logout')
          ? Promise.resolve(response(204)) : old.promise
      }
      const pending = start(api)
      const rejected = assert.rejects(pending, (err) => err instanceof ApiError && err.status === 401 && err.unauthorized)
      if (logoutFirst) await auth.useAuth().logout()
      await auth.useAuth().login('new-session')
      assert.equal(auth.authed.value, true)
      old.resolve(response(401))
      await rejected
      assert.equal(auth.authed.value, true, 'a delayed old 401 must not revoke the successful login')
      assert.equal(calls.length, logoutFirst ? 3 : 2, 'requests must not be retried')
    })
  }

  test(`current ${kind} 401 clears authentication and local value`, async () => {
    const { api, ApiError, auth, mount } = harness()
    globalThis.fetch = async () => response(204)
    await auth.useAuth().login('current-session')
    globalThis.fetch = async () => response(200, { items: [metadata] })
    const { state } = mount()
    await settle()
    state.create()
    state.value.value = 'local-only'
    globalThis.fetch = async () => response(401)
    await assert.rejects(start(api), (err) => err instanceof ApiError && err.status === 401)
    assert.equal(auth.authed.value, false)
    assert.equal(auth.sessionEnded.value, true)
    assert.equal(state.value.value, '')
    assert.equal(state.mode.value, null)
    assert.equal(state.items.value, null)
  })
}

test('logout invalidates an old 401 immediately, even while its request is pending', async () => {
  const { api, auth, setUnauthorizedHandler } = harness()
  const old = deferred()
  const logout = deferred()
  let unauthorizedCalls = 0
  // A spy makes generation invalidation observable while authed=false.
  setUnauthorizedHandler(() => { unauthorizedCalls++ })
  globalThis.fetch = (url) => url.endsWith('/logout') ? logout.promise : old.promise
  const pending = api.overview()
  const rejected = assert.rejects(pending, { status: 401 })
  auth.authed.value = true
  const loggingOut = auth.useAuth().logout()
  assert.equal(auth.authed.value, false)
  assert.equal(auth.loggingOut.value, true)
  old.resolve(response(401))
  await rejected
  const observedCalls = unauthorizedCalls
  logout.resolve(response(204))
  await loggingOut
  assert.equal(observedCalls, 0)
  assert.equal(auth.loggingOut.value, false)
})

test('login waits for an existing logout and concurrent logouts share one request', async () => {
  const { auth } = harness()
  const logout = deferred()
  const calls = []
  globalThis.fetch = (url) => {
    calls.push(url)
    return url.endsWith('/logout') ? logout.promise : Promise.resolve(response(204))
  }
  const first = auth.useAuth().logout()
  const second = auth.useAuth().logout()
  const login = auth.useAuth().login('new-session')
  assert.deepEqual(calls, ['/admin/api/logout'])
  assert.equal(auth.authed.value, false)
  logout.resolve(response(204))
  await Promise.all([first, second, login])
  assert.deepEqual(calls, ['/admin/api/logout', '/admin/api/login'])
  assert.equal(auth.authed.value, true)
  assert.equal(auth.loggingOut.value, false)
})

test('logout during an in-flight login cannot be undone by its late success', async () => {
  const { auth } = harness()
  const pending = deferred()
  let loginCompleted = false
  let logoutAfterLogin = false
  globalThis.fetch = (url) => {
    if (url.endsWith('/login')) return pending.promise
    logoutAfterLogin = loginCompleted
    return Promise.resolve(response(204))
  }
  const login = auth.useAuth().login('pending-session')
  const result = login.then(() => null, (err) => err)
  const logout = auth.useAuth().logout()
  assert.equal(auth.authed.value, false)
  loginCompleted = true
  pending.resolve(response(204))
  const error = await result
  await logout
  assert.equal(auth.authed.value, false, 'logout must win over a late login response')
  assert.ok(error instanceof Error, 'superseded login must not report success to its caller')
  assert.equal(logoutAfterLogin, true, 'logout cookie must be sent after the pending login response')
  assert.equal(auth.loggingOut.value, false)
})

test('parallel login is rejected without sending another session-changing request', async () => {
  const { auth } = harness()
  const pending = deferred()
  let calls = 0
  globalThis.fetch = () => {
    calls++
    return pending.promise
  }
  const first = auth.useAuth().login('first-session')
  const second = assert.rejects(auth.useAuth().login('second-session'), { message: 'login already in progress' })
  pending.resolve(response(204))
  await Promise.all([first, second])
  assert.equal(calls, 1)
  assert.equal(auth.authed.value, true)
})

test('a failed in-flight login does not prevent logout or a later login', async () => {
  const { auth } = harness()
  const pending = deferred()
  const calls = []
  globalThis.fetch = (url) => {
    calls.push(url)
    return calls.length === 1 ? pending.promise : Promise.resolve(response(204))
  }
  const failed = assert.rejects(auth.useAuth().login('failed-session'), { status: 401 })
  const logout = auth.useAuth().logout()
  const nextLogin = auth.useAuth().login('next-session')
  assert.equal(auth.authed.value, false)
  pending.resolve(response(401))
  await Promise.all([failed, logout, nextLogin])
  assert.deepEqual(calls, ['/admin/api/login', '/admin/api/logout', '/admin/api/login'])
  assert.equal(auth.authed.value, true)
  assert.equal(auth.loggingOut.value, false)
})

for (const status of [200, 201, 202, 205, 206, 299]) {
  test(`delete ${status} is outcome unknown, never success or retried`, async () => {
    const { api, ApiError } = harness()
    const calls = []
    globalThis.fetch = async (url, init) => {
      calls.push({ url, ...init })
      return response(status, { value: 'echoed secret must not escape' })
    }
    await assert.rejects(api.deleteSecret(metadata.name, metadata.etag), (err) => {
      assert.ok(err instanceof ApiError)
      assert.equal(err.status, 502)
      assert.equal(err.message, 'secret_invalid_response')
      assert.equal(err.outcomeUnknown, true)
      assert.equal(JSON.stringify(err).includes('echoed secret'), false)
      return true
    })
    assert.equal(calls.length, 1)
    assert.equal(calls[0].method, 'DELETE')
    assert.equal(calls[0].headers['If-Match'], metadata.etag)
    assert.equal(calls[0].body, undefined)
  })
}

test('delete 204 confirms completion without decoding a body', async () => {
  const { api } = harness()
  let count = 0
  globalThis.fetch = async () => {
    count++
    return response(204)
  }
  assert.equal(await api.deleteSecret(metadata.name, metadata.etag), undefined)
  assert.equal(count, 1)
})

test('delete 202 keeps the record and shared unknown recovery across unmount', async () => {
  const { mount, secrets, successes } = harness()
  let writes = 0
  globalThis.fetch = async (url, init) => {
    if (init.method === 'DELETE') {
      writes++
      return response(202, { value: 'echoed secret must not escape' })
    }
    return response(200, url.endsWith('/secrets') ? { items: [metadata] } : metadata)
  }
  const { state, unmount } = mount()
  await settle()
  await state.detail(metadata)
  state.edit('delete')
  state.confirmation.value = metadata.name
  await state.submit()
  await settle()
  assert.equal(writes, 1)
  assert.equal(successes.length, 0)
  assert.equal(state.items.value.length, 1)
  assert.equal(state.items.value[0].id, metadata.id)
  assert.equal(state.confirmation.value, '')
  assert.equal(state.writeBlocked.value, true)
  assert.deepEqual({ ...secrets.secretWriteRecovery.value }, { kind: 'unknown', name: metadata.name, checked: false })
  unmount()
  const remounted = mount()
  await settle()
  assert.equal(remounted.state.writeBlocked.value, true)
  assert.equal(remounted.state.confirmation.value, '')
  await remounted.state.submit()
  assert.equal(writes, 1)
})

for (const operation of ['create', 'rotate', 'delete']) {
  test(`${operation} 503 retains unknown_unavailable, clears value and keeps shared locks without retry`, async () => {
    const { mount, secrets, successes } = harness()
    const write = deferred()
    const calls = []
    let retainedInit
    globalThis.fetch = (url, init) => {
      calls.push({ url, method: init.method, body: init.body, headers: { ...init.headers } })
      if (init.method !== 'GET') {
        retainedInit = init
        return write.promise
      }
      return Promise.resolve(response(200, url.endsWith('/secrets') ? { items: [metadata] } : metadata))
    }
    const { state, unmount } = mount()
    await settle()
    if (operation === 'create') {
      state.create()
      state.name.value = metadata.name
    } else {
      await state.detail(metadata)
      state.edit(operation)
    }
    if (operation === 'delete') state.confirmation.value = metadata.name
    else state.value.value = 'local-secret\nwith whitespace '
    state.description.value = 'local description'
    const submitted = state.submit()
    assert.equal(secrets.secretWritePending.value, true)
    assert.equal(state.writeBlocked.value, true)
    const secondView = mount()
    await settle()
    assert.equal(secondView.state.writeBlocked.value, true, 'in-flight lock is shared across views')
    secondView.state.create()
    assert.equal(secondView.state.mode.value, null)
    await state.submit()
    assert.equal(calls.filter((call) => call.method !== 'GET').length, 1)
    const sent = calls.find((call) => call.method !== 'GET')
    assert.equal(sent.method, { create: 'POST', rotate: 'PATCH', delete: 'DELETE' }[operation])
    if (operation !== 'create') assert.equal(sent.headers['If-Match'], metadata.etag)
    if (operation === 'delete') assert.equal(sent.body, undefined)
    else assert.equal(JSON.parse(sent.body).value, 'local-secret\nwith whitespace ')

    write.resolve(response(503, {
      error_type: 'secrets_unavailable', error: 'backend text must not enter shared state', value: 'echoed secret',
    }))
    await submitted
    await settle()
    assert.equal(secrets.secretWritePending.value, false)
    assert.equal(retainedInit.body, undefined)
    assert.equal(state.value.value, '')
    assert.equal(state.revealed.value, false)
    assert.equal(state.description.value, '')
    assert.equal(state.confirmation.value, '')
    assert.deepEqual({ ...secrets.secretWriteRecovery.value }, { kind: 'unknown', name: metadata.name, checked: false })
    assert.equal(state.writeBlocked.value, true)
    assert.equal(secondView.state.writeBlocked.value, true)
    assert.equal(secondView.state.issue.value, 'secrets.unknown', 'other views only share metadata-only recovery')
    assert.equal(successes.length, 0)
    await state.submit()
    await secondView.state.submit()
    await settle()
    assert.equal(calls.filter((call) => call.method !== 'GET').length, 1, '503 must never retry a write')
    assert.equal(state.issue.value, 'secrets.unknown_unavailable', 'queued recovery watcher must not erase the 503 classification')
    unmount()
    secondView.unmount()
    const remounted = mount()
    await settle()
    assert.equal(remounted.state.value.value, '')
    assert.equal(remounted.state.writeBlocked.value, true)
    assert.equal(remounted.state.issue.value, 'secrets.unknown')
    assert.deepEqual({ ...secrets.secretWriteRecovery.value }, { kind: 'unknown', name: metadata.name, checked: false })
  })
}

for (const status of [412, 404]) {
  test(`Secret rotation ${status} verifies metadata without replaying the rejected value`, async () => {
    const { mount, secrets, successes } = harness()
    const current = { ...metadata, version: 2, etag: '"v2"' }
    let rejected = false
    const writes = []
    globalThis.fetch = async (url, init) => {
      if (init.method === 'GET') {
        if (url.endsWith('/secrets')) return response(200, { items: rejected && status === 404 ? [] : [rejected ? current : metadata] })
        return rejected && status === 404 ? response(404, { error_type: 'secret_not_found' }) : response(200, rejected ? current : metadata)
      }
      writes.push({ method: init.method, body: JSON.parse(init.body), etag: init.headers['If-Match'] })
      rejected = true
      return response(status, { error_type: status === 412 ? 'secret_version_conflict' : 'secret_not_found', error: 'unsafe backend text' })
    }
    const { state } = mount()
    await settle()
    await state.detail(metadata)
    state.edit('rotate')
    state.value.value = 'rejected input must be discarded'
    await state.submit()
    await settle()
    assert.equal(state.value.value, '')
    assert.equal(state.writeBlocked.value, true)
    assert.equal(state.issue.value, status === 412 ? 'secrets.conflict' : 'secrets.missing')
    assert.deepEqual({ ...secrets.secretWriteRecovery.value }, { kind: status === 412 ? 'conflict' : 'missing', name: metadata.name, checked: false })
    await state.verify()
    await settle()
    assert.equal(writes.length, 1)
    assert.equal(writes[0].etag, metadata.etag)
    assert.equal(successes.length, 0)
    assert.equal(secrets.secretWriteRecovery.value, null)
    assert.equal(state.writeBlocked.value, false)
    assert.equal(state.value.value, '')
    assert.equal(state.verificationNote.value, status === 412 ? 'secrets.verified' : 'secrets.verified_missing')
    assert.equal(state.mode.value, status === 412 ? 'detail' : null)
    assert.equal(state.selected.value?.etag ?? null, status === 412 ? current.etag : null)
    if (status === 412) {
      state.edit('rotate')
      assert.equal(state.value.value, '')
      state.value.value = 'fresh explicit rotation'
      await state.submit()
      assert.equal(writes.length, 2)
      assert.equal(writes[1].etag, current.etag)
      assert.deepEqual(writes[1].body, { value: 'fresh explicit rotation' })
    }
  })
}

for (const outcome of ['network', 'invalid_response']) {
  test(`Secret rotation ${outcome} remains blocked after newer metadata until explicit acknowledgement`, async () => {
    const { mount, secrets, successes } = harness()
    const current = { ...metadata, version: 2, etag: '"v2"' }
    let attempted = false
    let writes = 0
    globalThis.fetch = async (url, init) => {
      if (init.method === 'GET') return response(200, url.endsWith('/secrets') ? { items: [attempted ? current : metadata] } : attempted ? current : metadata)
      attempted = true
      writes++
      if (outcome === 'network') throw new TypeError('disconnected after sending request')
      return response(200, { value: 'unsafe response must not survive' })
    }
    const { state } = mount()
    await settle()
    await state.detail(metadata)
    state.edit('rotate')
    state.value.value = 'uncertain value must not survive'
    await state.submit()
    await settle()
    assert.equal(state.value.value, '')
    assert.equal(state.writeBlocked.value, true)
    assert.deepEqual({ ...secrets.secretWriteRecovery.value }, { kind: 'unknown', name: metadata.name, checked: false })
    state.acknowledge()
    assert.equal(state.writeBlocked.value, true)
    await state.verify()
    await settle()
    assert.equal(state.selected.value.etag, current.etag)
    assert.equal(state.verificationNote.value, 'secrets.verified')
    assert.deepEqual({ ...secrets.secretWriteRecovery.value }, { kind: 'unknown', name: metadata.name, checked: true })
    assert.equal(state.writeBlocked.value, true, 'a newer version does not prove which value was committed')
    await state.submit()
    assert.equal(writes, 1)
    assert.equal(successes.length, 0)
    assert.equal(state.value.value, '')
    assert.equal(JSON.stringify(secrets.secretWriteRecovery.value).includes('unsafe'), false)
    state.acknowledge()
    assert.equal(state.writeBlocked.value, false)
    assert.equal(secrets.secretWriteRecovery.value, null)
    assert.equal(state.value.value, '')
    assert.equal(writes, 1, 'acknowledgement never replays the original write')
  })
}

test('usage snippets enforce the exact 128-byte ASCII environment name contract', async () => {
  const { mount } = harness()
  globalThis.fetch = async (url) => response(200, url.endsWith('/secrets') ? { items: [metadata] } : metadata)
  const { state } = mount()
  await settle()
  await state.detail(metadata)
  for (const name of ['A', '_', 'AGC_KEY_9', 'A'.repeat(128)]) {
    state.env.value = name
    assert.equal(state.envValid.value, true)
    const snippets = state.examples.value
    assert.ok(snippets)
    assert.deepEqual(JSON.parse(snippets.json).secrets, { [name]: metadata.name })
    assert.ok(snippets.cli.includes(`--secret ${name}=${metadata.name}`))
    assert.ok(snippets.python.includes(JSON.stringify({ [name]: metadata.name })))
  }
  for (const name of ['', 'A'.repeat(129), 'PWD', '1BAD', 'BAD-NAME', '变量', 'A\n']) {
    state.env.value = name
    assert.equal(state.envValid.value, false, JSON.stringify(name))
    assert.equal(state.examples.value, null)
  }
})

test('description NUL bytes remain literal in create and description-only requests', async () => {
  const { mount } = harness()
  const writes = []
  let saved = metadata
  globalThis.fetch = async (url, init) => {
    if (init.method !== 'GET') {
      const body = JSON.parse(init.body)
      writes.push({ method: init.method, body })
      saved = { ...metadata, description: body.description, version: writes.length, etag: `"v${writes.length}"` }
      return response(init.method === 'POST' ? 201 : 200, saved)
    }
    return response(200, url.endsWith('/secrets') ? { items: writes.length ? [saved] : [] } : saved)
  }
  const { state } = mount()
  await settle()
  state.create()
  state.name.value = metadata.name
  state.value.value = 'local-only'
  const description = '\0' + '中'.repeat(341)
  assert.equal(new TextEncoder().encode(description).length, 1024)
  state.description.value = description
  assert.equal(state.descriptionValid.value, true)
  assert.equal(state.formValid.value, true)
  await state.submit()
  assert.deepEqual(writes, [{ method: 'POST', body: { name: metadata.name, value: 'local-only', description } }])
  assert.equal(state.selected.value.description, description)
  assert.equal(state.value.value, '')
  state.edit('description')
  state.description.value = '\0'.repeat(1024)
  assert.equal(state.formValid.value, true)
  await state.submit()
  assert.deepEqual(writes[1], { method: 'PATCH', body: { description: '\0'.repeat(1024) } })
  assert.equal(state.selected.value.description, '\0'.repeat(1024))
})

test('Secret management keeps values local while detail, description, rotation and deletion use current metadata', async () => {
  const { mount, secrets, successes } = harness()
  const writes = []
  let current = null
  globalThis.fetch = async (url, init) => {
    if (init.method === 'GET') return response(200, url.endsWith('/secrets') ? { items: current ? [current] : [] } : current)
    const body = init.body ? JSON.parse(init.body) : undefined
    writes.push({ method: init.method, body, etag: init.headers['If-Match'] })
    if (init.method === 'DELETE') {
      current = null
      return response(204)
    }
    const version = (current?.version ?? 0) + 1
    current = { ...metadata, description: body.description ?? current?.description ?? '', version, etag: `"v${version}"` }
    return response(init.method === 'POST' ? 201 : 200, current)
  }
  const { state } = mount()
  await settle()
  state.create()
  state.name.value = metadata.name
  state.description.value = 'initial description'
  state.value.value = 'initial local value\nwith whitespace '
  await state.submit()
  await settle()
  assert.deepEqual(writes[0], { method: 'POST', body: { name: metadata.name, value: 'initial local value\nwith whitespace ', description: 'initial description' }, etag: undefined })
  assert.equal(state.value.value, '')
  assert.equal(state.mode.value, 'detail')
  assert.equal(state.items.value.length, 1)
  await state.detail(state.items.value[0])
  assert.equal(state.selected.value.etag, '"v1"')
  for (const snippet of Object.values(state.examples.value)) {
    assert.ok(snippet.includes(metadata.name))
    assert.equal(snippet.includes('initial local value'), false)
  }
  state.edit('description')
  state.description.value = 'changed description'
  state.value.value = 'not a rotation'
  await state.submit()
  assert.deepEqual(writes[1], { method: 'PATCH', body: { description: 'changed description' }, etag: '"v1"' })
  assert.equal(state.value.value, '')
  assert.equal(state.selected.value.etag, '"v2"')
  state.edit('rotate')
  state.value.value = 'replacement local value'
  state.description.value = 'not a description update'
  await state.submit()
  assert.deepEqual(writes[2], { method: 'PATCH', body: { value: 'replacement local value' }, etag: '"v2"' })
  assert.equal(state.value.value, '')
  assert.equal(state.selected.value.description, 'changed description')
  assert.equal(state.selected.value.etag, '"v3"')
  assert.equal(JSON.stringify(state.selected.value).includes('replacement local value'), false)
  assert.equal(JSON.stringify(secrets.secretWriteRecovery.value).includes('replacement local value'), false)
  state.edit('delete')
  state.confirmation.value = 'wrong name'
  await state.submit()
  assert.equal(writes.length, 3)
  state.confirmation.value = metadata.name
  await state.submit()
  await settle()
  assert.deepEqual(writes[3], { method: 'DELETE', body: undefined, etag: '"v3"' })
  assert.equal(state.selected.value, null)
  assert.equal(state.mode.value, null)
  assert.equal(state.confirmation.value, '')
  assert.deepEqual(state.items.value, [])
  assert.equal(secrets.secretWritePending.value, false)
  assert.equal(secrets.secretWriteRecovery.value, null)
  assert.equal(successes.length, 4)
})

for (const boundary of ['close', 'back', 'pagehide', 'unmount']) {
  test(`Secret rotation value is cleared on ${boundary} without entering shared state`, async () => {
    const { mount, secrets, window } = harness()
    globalThis.fetch = async (url) => response(200, url.endsWith('/secrets') ? { items: [metadata] } : metadata)
    const { state, unmount } = mount()
    await settle()
    await state.detail(metadata)
    state.edit('rotate')
    state.value.value = 'short-lived local input'
    state.multiline.value = true
    await vue.nextTick()
    state.revealValue()
    assert.equal(state.revealed.value, true)
    if (boundary === 'unmount') unmount()
    else if (boundary === 'pagehide') window.dispatchEvent(new Event('pagehide'))
    else state[boundary]()
    assert.equal(state.value.value, '')
    assert.equal(state.revealed.value, false)
    assert.equal(state.multiline.value, false)
    assert.equal(secrets.secretWritePending.value, false)
    assert.equal(secrets.secretWriteRecovery.value, null)
  })
}

test('Secret input reveal expires after fifteen seconds and hides when the page loses visibility', async (t) => {
  t.mock.timers.enable({ apis: ['setTimeout'] })
  const { mount, document } = harness()
  globalThis.fetch = async () => response(200, { items: [] })
  const { state } = mount()
  await settle()
  state.create()
  state.value.value = 'local input still editable'
  state.revealValue()
  t.mock.timers.tick(14999)
  assert.equal(state.revealed.value, true)
  t.mock.timers.tick(1)
  assert.equal(state.revealed.value, false)
  assert.equal(state.value.value, 'local input still editable')
  state.revealValue()
  document.hidden = true
  document.dispatchEvent(new Event('visibilitychange'))
  assert.equal(state.revealed.value, false)
  assert.equal(state.value.value, 'local input still editable')
})

test('the rendered Secret hide action stays hidden when input blur runs before click', async (t) => {
  t.mock.timers.enable({ apis: ['setTimeout'] })
  const { mount } = harness()
  globalThis.fetch = async () => response(200, { items: [] })
  const { state } = mount()
  await settle()
  state.create()
  state.value.value = 'short-lived local input'
  const { descriptor } = parse(readFileSync(root + 'src/views/SecretsView.vue', 'utf8'))
  function buttons(node) {
    return [...(node.tag === 'button' ? [node] : []), ...(node.children ?? []).flatMap(buttons)]
  }
  const nodes = buttons(descriptor.template.ast)
  function action(label) {
    const node = nodes.find(node => node.loc.source.includes(`secrets.${label}`))
    assert.ok(node, `missing ${label} button`)
    const handler = node.props.find(prop => prop.name === 'on' && prop.arg?.content === 'click')?.exp?.content
    assert.equal(typeof state[handler], 'function')
    return state[handler]
  }
  action('reveal')()
  assert.equal(state.revealed.value, true)
  const hide = action('hide')
  state.hideValue()
  hide()
  assert.equal(state.revealed.value, false, 'the hide click must not reopen input hidden by blur')
  t.mock.timers.tick(15000)
  assert.equal(state.revealed.value, false)
  assert.equal(state.value.value, 'short-lived local input')
})

for (const failure of ['false', 'throw']) {
  test(`CopyField fallback ${failure} never reports copied and permits retry with focus restored`, async (t) => {
    t.mock.timers.enable({ apis: ['setTimeout'] })
    const { mount, navigator, document } = harness()
    navigator.clipboard.writeText = async () => { throw new Error('insecure context') }
    const focused = document.activeElement
    document.execCommand = () => {
      if (failure === 'throw') throw new Error('copy denied')
      return false
    }
    const { state } = mount('src/components/CopyField.vue', { label: 'Token', value: 'local-only' })
    await state.copy()
    assert.equal(state.copied.value, false)
    assert.equal(state.copying.value, false)
    assert.equal(state.copyError.value, true)
    assert.deepEqual(document.body.children, [], 'temporary textarea is removed on failure')
    assert.equal(document.activeElement, focused)
    assert.deepEqual(focused.focusOptions, { preventScroll: true })
    t.mock.timers.tick(5000)
    assert.equal(state.copyError.value, true, 'failure is persistent, not a toast or copied timer')
    document.execCommand = () => true
    await state.copy()
    assert.equal(state.copyError.value, false)
    assert.equal(state.copied.value, true)
    assert.deepEqual(document.body.children, [])
    assert.equal(document.activeElement, focused)
    t.mock.timers.tick(1600)
    assert.equal(state.copied.value, false)
  })
}

test('CopyField value changes reset feedback and ignore old clipboard completions', async (t) => {
  t.mock.timers.enable({ apis: ['setTimeout'] })
  const { mount, navigator, document } = harness()
  const { state, updateProps } = mount('src/components/CopyField.vue', { label: 'Token', value: 'first', secret: true })
  await state.copy()
  assert.equal(state.copied.value, true)
  state.revealed.value = true
  updateProps({ value: 'second' })
  await vue.nextTick()
  assert.equal(state.copied.value, false)
  assert.equal(state.revealed.value, false)
  const old = deferred()
  navigator.clipboard.writeText = () => old.promise
  const pending = state.copy()
  updateProps({ value: 'third' })
  await vue.nextTick()
  assert.equal(state.copying.value, false)
  navigator.clipboard.writeText = async () => { throw new Error('denied') }
  document.execCommand = () => false
  await state.copy()
  assert.equal(state.copyError.value, true)
  old.resolve()
  await pending
  assert.equal(state.copied.value, false, 'old success cannot mark the new value copied')
  assert.equal(state.copyError.value, true, 'old completion cannot erase the new error')
  updateProps({ value: 'fourth' })
  await vue.nextTick()
  assert.equal(state.copyError.value, false)
})

test('CopyField unmount clears feedback and ignores a pending failed clipboard request', async (t) => {
  t.mock.timers.enable({ apis: ['setTimeout'] })
  const { mount, navigator, document, window } = harness()
  let scheduled = 0
  let expired = 0
  window.setTimeout = (callback, delay) => {
    scheduled++
    return setTimeout(() => { expired++; callback() }, delay)
  }
  const copied = mount('src/components/CopyField.vue', { label: 'Token', value: 'local-only' })
  await copied.state.copy()
  assert.equal(scheduled, 1)
  copied.unmount()
  t.mock.timers.tick(5000)
  assert.equal(expired, 0, 'unmount must cancel an active copied timer')
  assert.equal(copied.state.copied.value, false)
  const old = deferred()
  navigator.clipboard.writeText = () => old.promise.then(() => { throw new Error('denied') })
  const { state, unmount } = mount('src/components/CopyField.vue', { label: 'Token', value: 'local-only' })
  let fallbacks = 0
  document.execCommand = () => { fallbacks++; return true }
  const pending = state.copy()
  unmount()
  old.resolve()
  await pending
  t.mock.timers.tick(5000)
  assert.equal(fallbacks, 0, 'unmounted requests must not touch the DOM')
  assert.equal(scheduled, 1)
  assert.equal(state.copied.value, false)
  assert.equal(state.copyError.value, false)
})

test('LogsView tab switches discard an old success without clearing current loading', async () => {
  const { mount } = harness()
  const service = deferred()
  const audit = deferred()
  const calls = []
  globalThis.fetch = (url) => { calls.push(url); return url.endsWith('type=service') ? service.promise : audit.promise }
  const { state } = mount('src/views/LogsView.vue')
  assert.equal(state.loading.value, true)
  assert.equal(state.loaded.value, false)
  state.select('audit')
  service.resolve(response(200, { lines: ['old service'] }))
  await settle()
  assert.equal(state.active.value, 'audit')
  assert.deepEqual(state.lines.value, [])
  assert.equal(state.loading.value, true, 'old finally cannot finish the audit request')
  assert.equal(state.loaded.value, false)
  audit.resolve(response(200, { lines: ['current audit'] }))
  await settle()
  assert.deepEqual(state.lines.value, ['current audit'])
  assert.equal(state.loading.value, false)
  assert.deepEqual(calls, ['/admin/api/logs?type=service', '/admin/api/logs?type=audit'])
})

test('LogsView tab round trips discard old failures and same-tab stale successes', async () => {
  const { mount, errors } = harness()
  const requests = [deferred(), deferred(), deferred()]
  let calls = 0
  globalThis.fetch = () => requests[calls++].promise
  const { state } = mount('src/views/LogsView.vue')
  state.select('audit')
  state.select('service')
  requests[1].resolve(response(503))
  requests[0].resolve(response(200, { lines: ['first service request'] }))
  await settle()
  assert.equal(state.error.value, false)
  assert.equal(state.loading.value, true)
  assert.deepEqual(state.lines.value, [])
  requests[2].resolve(response(200, { lines: ['latest service request'] }))
  await settle()
  assert.deepEqual(state.lines.value, ['latest service request'])
  assert.deepEqual(errors, [], 'stale errors must not produce toasts')
})

test('LogsView distinguishes failed initial load from empty logs and retries without losing old output', async (t) => {
  t.mock.timers.enable({ apis: ['setTimeout'] })
  const { mount, errors } = harness()
  const initial = deferred()
  globalThis.fetch = () => initial.promise
  const { state } = mount('src/views/LogsView.vue')
  initial.resolve(response(503))
  await settle()
  assert.equal(state.loading.value, false)
  assert.equal(state.error.value, true)
  assert.equal(state.loaded.value, false, 'a failure is not a successful empty log')
  globalThis.fetch = async () => response(200, { lines: [] })
  await state.load()
  assert.equal(state.error.value, false)
  assert.equal(state.loaded.value, true)
  assert.deepEqual(state.lines.value, [])
  globalThis.fetch = async () => response(200, { lines: ['last good output'] })
  await state.load()
  state.setFollow(true)
  let failedCalls = 0
  globalThis.fetch = async () => { failedCalls++; return response(503) }
  await state.load()
  assert.equal(state.error.value, true)
  assert.equal(state.loaded.value, true)
  assert.deepEqual(state.lines.value, ['last good output'])
  t.mock.timers.tick(10000)
  await settle()
  assert.equal(failedCalls, 1, 'failed follow waits for explicit retry')
  assert.deepEqual(errors, [], 'failures are inline, not repeated toasts')
  const retry = deferred()
  globalThis.fetch = () => retry.promise
  const retrying = state.load()
  assert.equal(state.loading.value, true)
  assert.equal(state.error.value, true, 'the error remains visible until retry succeeds')
  assert.deepEqual(state.lines.value, ['last good output'])
  retry.resolve(response(200, { lines: ['recovered output'] }))
  await retrying
  assert.equal(state.error.value, false)
  assert.deepEqual(state.lines.value, ['recovered output'])
})

test('LogsView follow never overlaps and closing or unmounting prevents later polls and updates', async (t) => {
  t.mock.timers.enable({ apis: ['setTimeout'] })
  const { mount } = harness()
  const requests = [deferred(), deferred(), deferred()]
  let calls = 0
  globalThis.fetch = () => requests[calls++].promise
  const { state, unmount } = mount('src/views/LogsView.vue')
  state.setFollow(true)
  t.mock.timers.tick(10000)
  assert.equal(calls, 1, 'enabling follow during initial load cannot overlap it')
  requests[0].resolve(response(200, { lines: ['initial'] }))
  await settle()
  t.mock.timers.tick(4999)
  assert.equal(calls, 1)
  t.mock.timers.tick(1)
  assert.equal(calls, 2)
  t.mock.timers.tick(15000)
  await state.load()
  assert.equal(calls, 2, 'slow polls and manual refresh cannot overlap')
  state.setFollow(false)
  requests[1].resolve(response(200, { lines: ['last poll'] }))
  await settle()
  t.mock.timers.tick(10000)
  assert.equal(calls, 2, 'closing follow cannot be undone by pending completion')
  state.setFollow(true)
  state.setFollow(false)
  t.mock.timers.tick(5000)
  assert.equal(calls, 2, 'closing follow also clears an already scheduled poll')
  state.setFollow(true)
  t.mock.timers.tick(5000)
  assert.equal(calls, 3)
  unmount()
  requests[2].resolve(response(200, { lines: ['after unmount'] }))
  await settle()
  t.mock.timers.tick(10000)
  assert.equal(calls, 3)
  assert.deepEqual(state.lines.value, ['last poll'], 'unmounted requests cannot mutate state')
})

test('value NUL and invalid Unicode remain rejected while UTF-8 byte limits are exact', async () => {
  const { mount } = harness()
  globalThis.fetch = async () => response(200, { items: [] })
  const { state } = mount()
  await settle()
  state.create()
  state.name.value = metadata.name
  for (const value of ['a', 'a'.repeat(8192), '中'.repeat(2730) + 'ab']) {
    state.value.value = value
    assert.equal(state.valueValid.value, true)
  }
  for (const value of ['', 'a'.repeat(8193), '中'.repeat(2731), 'x\0', '\ud800', 'x\udc00']) {
    state.value.value = value
    assert.equal(state.valueValid.value, false)
    assert.equal(state.formValid.value, false)
  }
  for (const description of ['a'.repeat(1025), '中'.repeat(342), '\ud800', 'x\udc00']) {
    state.description.value = description
    assert.equal(state.descriptionValid.value, false)
  }
})
