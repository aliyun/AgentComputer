import assert from 'node:assert/strict'
import { readFileSync } from 'node:fs'
import { createRequire } from 'node:module'
import path from 'node:path'
import { fileURLToPath } from 'node:url'
import { afterEach, test } from 'node:test'

const require = createRequire(import.meta.url)
const ts = require('typescript')
const vue = require('vue')
const { parse, compileScript, compileTemplate } = require('@vue/compiler-sfc')
const src = fileURLToPath(new URL('../src/', import.meta.url))
const originalFetch = globalThis.fetch
const originalLocation = globalThis.location
const originalDocument = globalThis.document
const originalCreateObjectURL = URL.createObjectURL
const originalRevokeObjectURL = URL.revokeObjectURL
const compiled = new Map()
afterEach(() => {
  for (const cleanup of cleanups.splice(0).reverse()) cleanup()
  globalThis.fetch = originalFetch
  if (originalLocation === undefined) delete globalThis.location
  else globalThis.location = originalLocation
  if (originalDocument === undefined) delete globalThis.document
  else globalThis.document = originalDocument
  URL.createObjectURL = originalCreateObjectURL
  URL.revokeObjectURL = originalRevokeObjectURL
})

function harness({ locale } = {}) {
  const modules = new Map()
  let root, app
  const lookup = (messages, key) => key.split('.').reduce((value, segment) => value?.[segment], messages)
  const stub = name => vue.defineComponent({
    name, props: ['value'],
    setup: (props, { slots }) => () => vue.h('div', { 'data-component': name },
      name === 'CopyField' ? String(props.value ?? '') : slots.default?.()),
  })
  function load(name) {
    const filename = path.join(src, name.endsWith('.vue') ? name : `${name}.ts`)
    if (modules.has(filename)) return modules.get(filename).exports
    if (!compiled.has(filename)) {
      let source = readFileSync(filename, 'utf8')
      if (name.endsWith('.vue')) {
        const { descriptor, errors } = parse(source, { filename })
        assert.deepEqual(errors, [])
        const script = compileScript(descriptor, { id: 'api-debug' })
        const template = compileTemplate({ source: descriptor.template.content, filename, id: 'api-debug',
          compilerOptions: { bindingMetadata: script.bindings } })
        assert.deepEqual(template.errors, [])
        source = `${script.content}\n${template.code}`
      }
      compiled.set(filename, ts.transpileModule(source, {
        fileName: `${filename}.ts`, compilerOptions: { target: ts.ScriptTarget.ES2022, module: ts.ModuleKind.CommonJS },
      }).outputText)
    }
    const module = { exports: {} }
    modules.set(filename, module)
    const localRequire = id => {
      if (id === 'vue-i18n') return { useI18n: (options = {}) => ({ t: (key, args) => {
        const message = locale ? lookup(options.messages?.[locale], key) ?? lookup(load(`i18n/${locale}`).default, key) ?? key : key
        return message.replace(/\{(\w+)\}/g, (match, name) => String(args?.[name] ?? match))
      } }) }
      if (id === 'naive-ui') return Object.fromEntries(['NAlert', 'NButton', 'NCheckbox', 'NInput', 'NInputNumber', 'NSelect', 'NUpload'].map(name => [name, stub(name)]))
      if (id.endsWith('.vue')) return { default: stub(path.basename(id, '.vue')) }
      return id.startsWith('@/') ? load(id.slice(2)) : id.startsWith('.') ? load(path.join(path.dirname(name), id)) : require(id)
    }
    new Function('require', 'module', 'exports', 'window', compiled.get(filename))(localRequire, module, module.exports, globalThis)
    if (name.endsWith('.vue')) module.exports.default.render = module.exports.render
    return module.exports
  }
  function mount(name) {
    const node = (kind, text = '') => ({
      kind, tagName: kind.toUpperCase(), text, props: {}, children: [], parent: null,
      addEventListener(event, listener) { this.props[`on${event}`] = listener },
      removeEventListener(event) { delete this.props[`on${event}`] },
    })
    const remove = child => {
      if (child.parent) child.parent.children.splice(child.parent.children.indexOf(child), 1)
      child.parent = null
    }
    const renderer = vue.createRenderer({
      createComment: text => node('comment', text),
      insert: (child, parent, anchor) => {
        remove(child)
        const index = anchor ? parent.children.indexOf(anchor) : -1
        parent.children.splice(index < 0 ? parent.children.length : index, 0, child)
        child.parent = parent
      },
      remove, parentNode: child => child.parent,
      nextSibling: child => child.parent?.children[child.parent.children.indexOf(child) + 1] ?? null,
      createElement: kind => node(kind), createText: text => node('text', text),
      setText: (child, text) => { child.text = text },
      setElementText: (child, text) => { child.text = text; child.children = [] },
      patchProp: (child, key, previous, next) => { child.props[key] = next },
    })
    const component = load(`${name}.vue`).default
    let state
    app = renderer.createApp({
      ...component,
      setup(props, context) {
        state = component.setup(props, context)
        return state
      },
    }, {})
    root = node('root')
    app.mount(root)
    cleanups.push(unmount)
    return state
  }
  const unmount = () => { if (app) { const current = app; app = undefined; current.unmount() } }
  const textOf = node => node.kind === 'comment' ? '' : node.text + node.children.map(textOf).join(' ')
  const all = node => [node, ...node.children.flatMap(all)]
  return { load, mount, rendered: () => textOf(root), elements: kind => all(root).filter(node => node.kind === kind), unmount }
}
const cleanups = []

const lib = () => ({
  catalog: harness().load('api/debugCatalog'),
  form: harness().load('api/debugForm'),
  snippets: harness().load('api/debugSnippets'),
  client: harness().load('api/client'),
})
const origin = 'http://127.0.0.1:8080'
const options = token => ({ origin, token, maskToken: false })
const endpoint = (id, values, hasFile) => ({ endpoint: id, values, hasFile })
const json = values => JSON.stringify(values)
const reply = (data, status = 200) => new Response(JSON.stringify(data), { status, headers: { 'Content-Type': 'application/json' } })

test('shell words are quoted so nothing in them is expanded', () => {
  const { shellQuote } = lib().snippets
  assert.equal(shellQuote(`it's`), `'it'\\''s'`)
  assert.equal(shellQuote('plain/path-1.2:x'), `'plain/path-1.2:x'`)
  for (const value of ['$HOME', '`id`', 'a b', 'a\nb', '中文', '', 'a;b', '"q"', '--flag-like']) {
    assert.equal(shellQuote(value), `'${value}'`)
  }
  assert.equal(shellQuote("it's `x`"), `'it'\\''s \`x\`'`)
})

test('python literals are exact for newlines, quotes and emoji', () => {
  const { pyString } = lib().snippets
  assert.equal(pyString('a\nb'), '"a\\nb"')
  assert.equal(pyString('say "hi"'), `'say "hi"'`)
  assert.equal(pyString("it's"), `"it's"`)
  assert.equal(pyString('both "\''), '"both \\"\'"')
  assert.equal(pyString('中文 😀'), '"中文 😀"')
})

test('curl carries the token unless masked or anonymous, and the body as typed', () => {
  const { toCurl } = lib().snippets
  const shell = toCurl(endpoint('shell', { command: 'echo hi', timeout: 30 }), options('tok'))
  assert.equal(shell, [
    `curl -X POST '${origin}/api/v1/exec/shell'`,
    `-H 'Authorization: Bearer tok'`,
    `-H 'Content-Type: application/json'`,
    `-d '{"command":"echo hi","timeout":30}'`,
  ].join(' \\\n  '))
  const masked = toCurl(endpoint('shell', { command: 'x' }), { ...options('s3cret'), maskToken: true })
  assert.ok(masked.includes('Bearer <your-token>') && !masked.includes('s3cret'))
  const health = toCurl(endpoint('health', {}), options('tok'))
  assert.equal(health, `curl -X GET '${origin}/api/v1/health'`)
  assert.equal(toCurl(endpoint('shell', { command: 'x' }), { ...options('tok'), rawBody: '{"command":"x",}' }), `curl -X POST '${origin}/api/v1/exec/shell' \\\n  -H 'Authorization: Bearer tok' \\\n  -H 'Content-Type: application/json' \\\n  -d '{"command":"x",}'`)
  const listed = toCurl(endpoint('list_directory', { path: '/tmp/a b' }), options('tok'))
  assert.ok(listed.endsWith(`-d '{"path":"/tmp/a b"}'`), listed)
})

test('transfers put the path in the query and the file where each client expects it', () => {
  const { toCurl, toAgc, toPython } = lib().snippets
  const upload = toCurl(endpoint('upload', { path: '/data/in.txt' }, true), options('tok'))
  assert.ok(upload.includes(`${origin}/api/v1/file/upload?path=%2Fdata%2Fin.txt`))
  assert.ok(upload.endsWith(`-F 'file=@<local-path>'`))
  const download = toCurl(endpoint('download', { path: '/data/in.txt' }), options('tok'))
  assert.ok(download.endsWith(`-o 'in.txt'`))
  assert.equal(toAgc(endpoint('upload', { path: '/data/in.txt' }, true), options('tok')).text, "agc upload '<local-path>' '/data/in.txt'")
  assert.equal(toAgc(endpoint('download', { path: '/data/in.txt' }), options('tok')).text, "agc download '/data/in.txt' 'in.txt'")
  assert.match(toPython(endpoint('upload', { path: '/data/in.txt' }, true)).text, /computer\.files\.upload\(\n        "<local-path>",\n        "\/data\/in\.txt",\n    \)/)
  assert.match(toPython(endpoint('download', { path: '/data/in.txt' })).text, /computer\.files\.download\(\n        "\/data\/in\.txt",\n        "in\.txt",\n    \)/)
})

test('agc mirrors the form with its own flags, units and env syntax', () => {
  const { toAgc } = lib().snippets
  const shell = toAgc(endpoint('shell', {
    command: 'echo "$NAME"', timeout: 30, cwd: '/work', env: { NAME: 'a b' }, secrets: { KEY: 'store-key' },
  }), { ...options('tok'), maskToken: true })
  assert.deepEqual(shell.exports, [`export AGENT_COMPUTER_URL='${origin}'`, `export AGENT_COMPUTER_TOKEN='<your-token>'`])
  assert.equal(shell.text, `agc run 'echo "$NAME"' --timeout '30s' --cwd '/work' --env 'NAME=a b' --secret 'KEY=store-key'`)
  assert.equal(toAgc(endpoint('shell', { command: '' }), options('tok')).unavailable, 'debug.incomplete')
  assert.equal(toAgc(endpoint('shell', { command: '' }), options('tok')).field, 'command')
  assert.equal(toAgc(endpoint('code', { code: 'print(1)', language: 'python' }), options('tok')).text, "agc code -l 'python' 'print(1)'")
  assert.equal(toAgc(endpoint('languages', {}), options('tok')).text, 'agc languages')
  assert.equal(toAgc(endpoint('capabilities', {}), options('tok')).unavailable, 'debug.agc.noCapabilities')
  const modify = occurrence => toAgc(endpoint('modify_file', { path: '/f', find: 'a', replace: 'b', all_occurrences: occurrence }), options('tok')).text
  assert.equal(modify(''), "agc fs modify '/f' --find 'a' --replace 'b'")
  assert.equal(modify(true), "agc fs modify '/f' --find 'a' --replace 'b'")
  assert.equal(modify(false), "agc fs modify '/f' --find 'a' --replace 'b' --first")
  assert.equal(toAgc(endpoint('read_file', { path: '/f', start_line: 3 }), options('tok')).unavailable, 'debug.agc.readRange')
  assert.equal(toAgc(endpoint('write_file', { path: '/f', content: 'x', encoding: 'base64' }), options('tok')).unavailable, 'debug.agc.writeEncoding')
  assert.equal(toAgc(endpoint('tree', { path: '/', depth: 2, follow_symlinks: true }), options('tok')).text, "agc fs tree '/' --depth '2' --follow-symlinks")
  assert.equal(toAgc(endpoint('search_within_files', { path: '/', substring: 'err', depth: 2, max_results: 5 }), options('tok')).text, "agc fs grep '/' 'err' --depth '2' --max-results '5'")
})

test('python omits defaults, names the rest and prints exec output', () => {
  const { toPython } = lib().snippets
  assert.equal(toPython(endpoint('health', {})).text, 'from agentcomputer import AgentComputer\n\nwith AgentComputer.from_env() as computer:\n    result = computer.health()\n    print(result)')
  const shell = toPython(endpoint('shell', { command: 'echo "hi"\n', timeout: 30, env: { A: '1' } })).text
  assert.ok(shell.includes(`result = computer.shell.run(\n        'echo "hi"\\n',\n        execution_timeout=30,\n        env={"A": "1"},\n    )`), shell)
  assert.ok(shell.endsWith('    print(result.stdout, end="")\n    print(result.exit_code)'))
  const replace = toPython(endpoint('modify_file', { path: '/f', find: 'a', replace: '', all_occurrences: false, regex: true })).text
  assert.ok(replace.includes('result = computer.files.replace(\n        "/f",\n        "a",\n        "",\n        all_occurrences=False,\n        regex=True,\n    )'), replace)
  const replaceAll = toPython(endpoint('modify_file', { path: '/f', find: 'a' })).text
  assert.ok(!replaceAll.includes('all_occurrences'))
  assert.equal(toPython(endpoint('shell', { command: '' })).field, 'command')
  const tree = toPython(endpoint('tree', { path: '/' })).text
  assert.ok(tree.includes('result = computer.files.tree(\n        "/",\n    )'), tree)
})

test('the form and the JSON body stay two views of one request', () => {
  const { findEndpoint } = lib().catalog
  const { bodyOf, defaultValues, readBody, requestPath } = lib().form
  const write = findEndpoint('write_file')
  assert.deepEqual(defaultValues(write), { path: '', content: '', encoding: '', append: false, leading_newline: false, trailing_newline: false })
  assert.deepEqual(bodyOf(write, { path: '/f', content: 'x', append: true }), { path: '/f', content: 'x', append: true })
  const edit = readBody(write, json({ path: '/f', content: 'x', append: true, encoding: 'base64' }))
  assert.equal(edit.state, 'synced')
  assert.deepEqual(bodyOf(write, edit.values), { path: '/f', content: 'x', append: true, encoding: 'base64' })
  assert.equal(readBody(write, '{not json').state, 'invalid')
  assert.equal(readBody(write, '[1]').state, 'invalid')
  assert.deepEqual(readBody(write, json({ path: '/f', nope: 1 })), { state: 'unknown', keys: ['nope'] })
  const modify = findEndpoint('modify_file')
  assert.deepEqual(bodyOf(modify, readBody(modify, json({ path: '/f', find: 'a', all_occurrences: false })).values), { path: '/f', find: 'a', all_occurrences: false })
  assert.equal(requestPath(findEndpoint('shell'), {}), '/api/v1/exec/shell')
  assert.equal(requestPath(findEndpoint('download'), { path: '/a b' }), '/api/v1/file/download?path=%2Fa%20b')
})

test('the page can only call catalogue paths under /api/v1', async () => {
  const { restRequest, ApiError } = lib().client
  let sent
  globalThis.fetch = async (url, init) => { sent = { url, init }; return new Response('{}') }
  for (const bad of ['https://example.com/api/v1/health', '/api/v1/../admin', '/api/v1/Exec/Shell', '/api/v1//x', '//host/api/v1/health', '/api/v2/exec/capabilities']) {
    await assert.rejects(restRequest('tok', 'GET', bad), error => error instanceof ApiError && error.message === 'invalid_rest_path', bad)
  }
  assert.equal(sent, undefined)
  await restRequest('tok', 'POST', '/api/v1/exec/shell', { body: '{"a":1}' })
  assert.equal(sent.init.headers.Authorization, 'Bearer tok')
  assert.equal(sent.init.headers['Content-Type'], 'application/json')
  assert.equal(sent.init.body, '{"a":1}')
  assert.equal(sent.init.redirect, 'error')
  await restRequest(null, 'GET', '/api/v1/file/download?path=%2Fa')
  assert.equal(sent.url, '/api/v1/file/download?path=%2Fa')
  assert.equal(sent.init.headers.Authorization, undefined)
  assert.equal(sent.init.method, 'GET')
})

async function settle(condition) {
  for (let i = 0; i < 20 && !condition(); i++) await new Promise(resolve => setImmediate(resolve))
  assert.ok(condition(), 'expected the view to settle')
}

test('every catalogue text exists in both languages', () => {
  const { debugEndpoints } = lib().catalog
  const { load } = harness()
  const en = load('i18n/en').default, zh = load('i18n/zh').default
  const has = (messages, key) => typeof key.split('.').reduce((value, segment) => value?.[segment], messages) === 'string'
  for (const entry of debugEndpoints) {
    for (const messages of [en, zh]) {
      assert.ok(has(messages, `debug.group.${entry.group}`), entry.group)
      assert.ok(has(messages, entry.desc), entry.desc)
      assert.ok(has(messages, `debug.endpoint.${entry.id}`), entry.id)
      for (const field of entry.fields) if (field.hint) assert.ok(has(messages, field.hint), field.hint)
      for (const note of entry.agc.args ?? []) {
        if (note.note) assert.ok(has(messages, note.note), note.note)
        if (note.flag && entry.fields.find(field => field.key === note.field)?.kind === 'boolean') assert.ok(has(messages, `debug.flag.${note.field}`), note.field)
      }
    }
  }
  assert.equal(debugEndpoints.length, 21)
  assert.equal(new Set(debugEndpoints.map(entry => `${entry.method} ${entry.path}`)).size, 21)
  assert.equal(debugEndpoints.filter(entry => entry.feature).length, 18)
})

async function openView(respond, { locale, read, token = 'tok' } = {}) {
  globalThis.location = { origin }
  const calls = []
  globalThis.fetch = async (url, init = {}) => {
    calls.push({ url, method: init.method ?? 'GET', init })
    const override = read?.(url, init)
    if (override !== undefined) return override
    if (url.endsWith('/overview')) return reply({ token })
    if (url.endsWith('/api/v1/capabilities')) return reply({ mode: 'local', features: { files: { supported: true, enabled: true } } })
    if (url.endsWith('/api/v1/languages')) return reply({ mode: 'local', languages: ['python', 'bash'] })
    if (url.endsWith('/secrets')) return reply({ items: [{ id: 'id', name: 'store-key', description: '', version: 1, created_at: '', updated_at: '', etag: 'e' }] })
    return respond ? respond(url, init) : reply({ stdout: '', stderr: '', exit_code: 0 })
  }
  const view = harness({ locale })
  const state = view.mount('views/ApiDebugView')
  await settle(() => !state.loading.value)
  await vue.nextTick()
  return { state, calls, view, auth: view.load('stores/auth') }
}

test('mounted: all three examples stay visible while sending a request and viewing its response', async () => {
  const { state, view } = await openView(() => reply({ stdout: 'preview response', stderr: '', exit_code: 0 }), { locale: 'en' })
  state.set('command', 'echo all-examples')
  await vue.nextTick()
  const copies = () => view.elements('div').filter(node => node.props['data-component'] === 'CopyField')
  assert.deepEqual(copies().map(node => node.props.label), ['curl', 'agc', 'Python SDK'])
  assert.ok(copies().every(node => node.text.includes('all-examples')))
  assert.ok(!view.elements('button').some(node => node.props.role === 'tab'))
  await state.send()
  await vue.nextTick()
  const work = view.elements('div').find(node => node.props.class === 'debug-work')
  const examples = view.elements('section').find(node => node.props.class === 'panel debug-examples')
  assert.deepEqual(work.parent.children.filter(node => [work, examples].includes(node)), [work, examples])
  const panels = work.children.filter(node => node.kind === 'section')
  assert.deepEqual(view.elements('h2').map(node => node.text), ['Request', 'Response', 'Code examples'])
  assert.equal(view.elements('pre').find(node => node.text === 'preview response').parent.parent.parent, panels[1])
  assert.deepEqual(copies().map(node => node.props.label), ['curl', 'agc', 'Python SDK'])
})

test('the page loads its token, edits the body two-way and sends what is shown', async () => {
  const sent = []
  const { state, calls } = await openView((url, init) => { sent.push({ url, body: init.body }); return reply({ stdout: 'hi', stderr: '', exit_code: 0 }) })
  assert.equal(state.token.value, 'tok')
  assert.deepEqual([...state.secretNames.value], ['store-key'])
  assert.equal(state.endpointId.value, 'shell')
  assert.equal(state.bodyText.value, '{}')
  const pretty = values => JSON.stringify(values, null, 2)
  state.set('command', 'echo "x"')
  assert.equal(state.bodyText.value, pretty({ command: 'echo "x"' }))
  state.editBody(json({ command: 'ls', timeout: 5, env: { A: '1' } }))
  assert.deepEqual(state.values.value, { command: 'ls', timeout: 5, cwd: '', env: { A: '1' }, secrets: {} })
  state.editBody('{"command":')
  assert.equal(state.bodyState.value, 'invalid')
  assert.ok(state.agc.value.text.includes("'ls'"))
  assert.ok(state.python.value.text.includes('ls'))
  assert.equal(state.lastValidForm.value.values.command, 'ls')
  assert.match(state.curl.value, /-d '\{"command":'$/)
  await state.send()
  assert.deepEqual(sent, [{ url: '/api/v1/exec/shell', body: '{"command":' }])
  assert.deepEqual(state.result.value.exec, { stdout: 'hi', stderr: '', exitCode: 0 })
  state.editBody(json({ command: 'ls', extra: 1 }))
  assert.equal(state.bodyState.value, 'unknown')
  assert.deepEqual([...state.unknownKeys.value], ['extra'])
  state.endpointId.value = 'health'
  await vue.nextTick()
  assert.equal(state.result.value, undefined)
  await state.send()
  assert.equal(calls.at(-1).url, '/api/v1/health')
  assert.equal(calls.at(-1).init.headers.Authorization, undefined)
  state.endpointId.value = 'read_multiple_files'
  await vue.nextTick()
  state.editBody('{"paths":["/a","/b c"]}')
  assert.equal(state.bodyText.value, '{"paths":["/a","/b c"]}')
  assert.deepEqual(state.values.value, { paths: ['/a', '/b c'] })
  state.set('paths', ['/a', '/b c', '/d'])
  assert.deepEqual(state.bodyText.value, pretty({ paths: ['/a', '/b c', '/d'] }))
  state.endpointId.value = 'upload'
  await vue.nextTick()
  assert.equal(state.canSend.value, false)
  state.fileList.value = [{ file: new Blob(['x']) }]
  state.set('path', '/data/f')
  assert.equal(state.canSend.value, true)
  await state.send()
  const upload = calls.at(-1)
  assert.equal(upload.url, '/api/v1/file/upload?path=%2Fdata%2Ff')
  assert.ok(upload.init.body instanceof FormData)
  assert.equal(upload.init.headers['Content-Type'], undefined)
})

test('a cancelled request reports an unknown outcome and never retries', async () => {
  let attempts = 0
  const { state, calls } = await openView((url, init) => { attempts++; return new Promise((_, reject) => init.signal.addEventListener('abort', () => reject(new DOMException('aborted', 'AbortError')))) })
  state.set('command', 'sleep 60')
  const sending = state.send()
  await settle(() => state.running.value)
  assert.equal(state.canSend.value, false)
  state.cancel()
  await sending
  assert.equal(attempts, 1)
  assert.equal(state.requestError.value, 'debug.cancelled')
  assert.equal(state.running.value, false)
  assert.equal(calls.filter(call => call.url === '/api/v1/exec/shell').length, 1)
})

test('a network failure is reported, and files are saved rather than shown', async () => {
  let downloads = 0
  const clicked = []
  globalThis.document = { createElement: () => ({ click: () => clicked.push('click'), remove: () => {} }), body: { appendChild: () => {} } }
  globalThis.URL.createObjectURL = () => 'blob:x'
  globalThis.URL.revokeObjectURL = () => {}
  const { state } = await openView(url => {
    if (url.startsWith('/api/v1/file/download')) { downloads++; return new Response('abc', { status: 200 }) }
    return Promise.reject(new TypeError('offline'))
  })
  state.set('command', 'true')
  await state.send()
  assert.equal(state.requestError.value, 'debug.network')
  state.endpointId.value = 'download'
  await vue.nextTick()
  state.set('path', '/data/report.csv')
  await state.send()
  assert.equal(downloads, 1)
  assert.deepEqual(state.result.value.saved, { name: 'report.csv', bytes: 3 })
  assert.deepEqual(clicked, ['click'])
  delete globalThis.document
})

function deferred() {
  let resolve, reject
  const promise = new Promise((yes, no) => { resolve = yes; reject = no })
  return { promise, resolve, reject }
}

for (const locale of ['en', 'zh']) {
  test(`mounted ${locale}: masking an invalid body's last valid agc example never leaks the Token`, async () => {
    const token = 'dummy-credential-mask-regression'
    const { state, view } = await openView(undefined, { locale, token })
    state.set('command', 'echo last-valid')
    state.set('env', { NAME: 'old' })
    await vue.nextTick()
    assert.ok(view.rendered().includes(token))
    state.editBody('{"command":')
    state.hideToken.value = true
    await vue.nextTick()
    assert.equal(state.bodyState.value, 'invalid')
    assert.equal(state.bodyText.value, '{"command":')
    assert.ok(state.agc.value.text.includes('last-valid'))
    assert.ok(state.agc.value.text.includes('NAME=old'))
    assert.ok(state.agc.value.exports.join('\n').includes('<your-token>'))
    assert.ok(state.python.value.text.includes('last-valid'))
    assert.ok(!view.rendered().includes(token))
    assert.ok(!JSON.stringify(state.lastValidForm.value).includes(token))
    assert.ok(view.rendered().includes(locale === 'en' ? 'not valid JSON' : '不是合法 JSON'))
    assert.ok(view.rendered().includes('{"command":'))
    state.hideToken.value = false
    await vue.nextTick()
    assert.ok(view.rendered().includes(token))
    assert.ok(state.agc.value.text.includes('last-valid'))
  })

  test(`mounted ${locale}: failed reads are not empty Secrets and each has an independent retry`, async () => {
    let fail = true
    const { state, view, calls } = await openView(undefined, { locale, read: url => {
      if (url.endsWith('/api/v1/capabilities') && fail) return Promise.reject(new TypeError('offline'))
      if (url.endsWith('/api/v1/languages') && fail) return reply({ error: 'unavailable' }, 503)
      if (url.endsWith('/secrets')) return fail ? Promise.reject(new TypeError('offline')) : reply({ items: [] })
    } })
    assert.deepEqual([...state.readErrors.value], ['features', 'languages', 'secrets'])
    assert.equal(state.noSecrets.value, false)
    const empty = locale === 'en' ? 'No Secrets saved yet.' : '还没有保存任何 Secret。'
    assert.ok(!view.rendered().includes(empty))
    assert.ok(view.rendered().includes(locale === 'en' ? 'capabilities are unknown' : '能力未知'))
    assert.equal(state.enabled('files'), undefined)
    assert.equal(state.endpointUnavailable.value, false)
    assert.equal(state.canSend.value, true)
    assert.ok(state.endpointOptions.value[2].children.every(option => !option.disabled))
    assert.ok(state.endpointOptions.value[2].children.every(option => option.label.includes(locale === 'en' ? 'unknown' : '未知')))
    const retry = locale === 'en' ? 'Retry' : '重试'
    assert.equal(view.elements('button').filter(button => button.text === retry).length, 3)
    assert.equal(calls.length, 4, 'reads must not retry automatically')
    fail = false
    for (const kind of ['features', 'languages', 'secrets']) {
      view.elements('button').find(button => button.text === retry).props.onClick()
      await settle(() => state.readStates.value[kind] === 'ready')
      await vue.nextTick()
    }
    assert.deepEqual([...state.readErrors.value], [])
    assert.equal(state.noSecrets.value, true)
    assert.ok(view.rendered().includes(empty))
    assert.equal(calls.length, 7)
  })
}

for (const outcome of ['resolve', 'reject']) {
  test(`mounted: endpoint switching isolates the old ${outcome}, catch and finally from a new request`, async () => {
    const old = deferred(), next = deferred()
    const { state, view, calls } = await openView(url => url.endsWith('/exec/shell') ? old.promise : next.promise)
    state.set('command', 'slow')
    const oldSending = state.send()
    const signal = calls.at(-1).init.signal
    state.endpointId.value = 'health'
    assert.equal(signal.aborted, true)
    assert.equal(state.running.value, false)
    const newSending = state.send()
    await oldSending
    assert.equal(state.running.value, true, 'old finally must not clear the new spinner')
    if (outcome === 'resolve') old.resolve(reply({ stdout: 'old output', exit_code: 0 }))
    else old.reject(new TypeError('late old error'))
    await vue.nextTick()
    assert.equal(state.result.value, undefined)
    assert.equal(state.requestError.value, '')
    assert.equal(state.running.value, true)
    next.resolve(reply({ status: 'healthy' }))
    await newSending
    await vue.nextTick()
    assert.equal(state.result.value.path, '/api/v1/health')
    assert.equal(state.result.value.method, 'GET')
    assert.ok(!view.rendered().includes('old output'))
    assert.equal(calls.at(-1).init.headers.Authorization, undefined)
    assert.equal(calls.length, 6)
  })
}

test('mounted: cancel only stops waiting, and a late old failure cannot overwrite a manual new request', async () => {
  const old = deferred(), next = deferred()
  let attempts = 0
  const { state, view } = await openView(() => ++attempts === 1 ? old.promise : next.promise, { locale: 'en' })
  const first = state.send()
  state.cancel()
  await first
  await vue.nextTick()
  assert.equal(state.running.value, false)
  assert.ok(view.rendered().includes('Stopped waiting. The command may have run'))
  assert.equal(attempts, 1)
  const second = state.send()
  old.reject(new TypeError('old request failed'))
  await vue.nextTick()
  assert.equal(state.running.value, true)
  assert.equal(state.requestError.value, '')
  next.resolve(reply({ stdout: 'manual request', exit_code: 0 }))
  await second
  assert.equal(state.result.value.exec.stdout, 'manual request')
  assert.equal(attempts, 2)
})

test('mounted: a superseded capability retry cannot overwrite the latest read status', async () => {
  const old = deferred()
  let attempts = 0
  const { state } = await openView(undefined, { read: url => {
    if (url.endsWith('/api/v1/capabilities') && ++attempts === 2) return old.promise
  } })
  const first = state.loadRead('features')
  const second = state.loadRead('features')
  await first
  await second
  old.resolve(reply({ features: { files: { enabled: false } } }))
  await new Promise(resolve => setImmediate(resolve))
  assert.equal(state.readStates.value.features, 'ready')
  assert.equal(state.enabled('files'), true)
  assert.equal(attempts, 3)
})

test('mounted: switching endpoints during response body reading also isolates the old result', async () => {
  const body = deferred()
  const { state } = await openView(url => url.endsWith('/exec/shell')
    ? { status: 200, ok: true, text: () => body.promise } : reply({ status: 'healthy' }))
  const oldSending = state.send()
  await new Promise(resolve => setImmediate(resolve))
  state.endpointId.value = 'health'
  const newSending = state.send()
  await oldSending
  await newSending
  body.resolve('{"stdout":"late body","exit_code":0}')
  await vue.nextTick()
  assert.equal(state.result.value.method, 'GET')
  assert.equal(state.result.value.path, '/api/v1/health')
  assert.ok(!state.result.value.text.includes('late body'))
})

test('mounted: form and body changes mark a bound response stale, preserving HTTP 200 and nonzero exit code', async () => {
  const pending = deferred()
  let attempts = 0
  const { state, view } = await openView(() => ++attempts === 1 ? pending.promise : reply({ stdout: 'new', stderr: '', exit_code: 0 }), { locale: 'en' })
  state.set('command', 'first')
  const sending = state.send()
  state.set('command', 'second')
  pending.resolve(reply({ stdout: 'first', stderr: 'failed', exit_code: 7 }))
  await sending
  await vue.nextTick()
  assert.equal(state.result.value.status, 200)
  assert.equal(state.result.value.exec.exitCode, 7)
  assert.equal(state.result.value.exec.stdout, 'first')
  assert.equal(state.result.value.method, 'POST')
  assert.equal(state.result.value.path, '/api/v1/exec/shell')
  assert.equal(state.resultStale.value, true)
  assert.ok(view.rendered().includes('Previous request result'))
  assert.ok(view.rendered().includes('POST /api/v1/exec/shell'))
  assert.equal(attempts, 1, 'nonzero exit codes must never cause an automatic retry')
  await state.send()
  assert.equal(state.resultStale.value, false)
  state.editBody('{broken')
  await vue.nextTick()
  assert.equal(state.resultStale.value, true)
  assert.ok(view.rendered().includes('Previous request result'))
})

test('mounted: replacing a selected upload file marks an existing response stale', async () => {
  const { state, view } = await openView(undefined, { locale: 'zh' })
  state.endpointId.value = 'upload'
  state.set('path', '/data/file')
  state.fileList.value = [{ file: new Blob(['first']) }]
  await state.send()
  assert.equal(state.resultStale.value, false)
  state.fileList.value = [{ file: new Blob(['second']) }]
  await vue.nextTick()
  assert.equal(state.resultStale.value, true)
  assert.ok(view.rendered().includes('旧请求结果'))
})

test('mounted: a download uses the original path for both response identity and saved filename', async () => {
  const blob = deferred()
  let reading = false
  const downloads = []
  globalThis.document = { createElement: () => {
    const link = { click: () => downloads.push(link.download), remove: () => {} }
    return link
  }, body: { appendChild: () => {} } }
  const { state, view } = await openView(() => ({ status: 200, ok: true, blob: () => { reading = true; return blob.promise } }), { locale: 'en' })
  state.endpointId.value = 'download'
  state.set('path', '/data/original.csv')
  const sending = state.send()
  await settle(() => reading)
  state.set('path', '/data/new.csv')
  blob.resolve(new Blob(['abc']))
  await sending
  await vue.nextTick()
  assert.deepEqual(downloads, ['original.csv'])
  assert.equal(state.result.value.path, '/api/v1/file/download?path=%2Fdata%2Foriginal.csv')
  assert.equal(state.result.value.method, 'GET')
  assert.equal(state.result.value.saved.name, 'original.csv')
  assert.equal(state.resultStale.value, true)
  assert.ok(view.rendered().includes('GET /api/v1/file/download?path=%2Fdata%2Foriginal.csv'))
})

for (const action of ['logout', 'unmount']) {
  test(`mounted: ${action} stops waiting and ignores a late download without side effects`, async () => {
    const blob = deferred()
    let reading = false, downloads = 0
    globalThis.document = { createElement: () => ({ click: () => { downloads++ }, remove: () => {} }), body: { appendChild: () => {} } }
    const { state, view, auth, calls } = await openView(() => ({ status: 200, ok: true, blob: () => { reading = true; return blob.promise } }))
    state.endpointId.value = 'download'
    state.set('path', '/data/old.txt')
    const sending = state.send()
    await settle(() => reading)
    const signal = calls.at(-1).init.signal
    if (action === 'logout') auth.authed.value = false
    else view.unmount()
    await sending
    assert.equal(signal.aborted, true)
    assert.equal(state.running.value, false)
    blob.resolve(new Blob(['late']))
    await vue.nextTick()
    assert.equal(downloads, 0)
    assert.equal(state.result.value, undefined)
    assert.equal(state.token.value, '')
    assert.equal(state.lastValidForm.value, undefined)
    assert.equal(state.requestError.value, '')
  })
}

test('mounted: a Token network failure stays visible until an explicit read retry', async () => {
  let failed = true, attempts = 0
  const { state, view } = await openView(undefined, { locale: 'en', read: url => {
    if (url.endsWith('/overview')) { attempts++; if (failed) return Promise.reject(new TypeError('offline dummy-sensitive-message')) }
  } })
  assert.equal(state.loadError.value, 'debugLocal.tokenFailed')
  assert.equal(state.token.value, '')
  assert.equal(state.canSend.value, false)
  assert.ok(view.rendered().includes('Could not load the Token'))
  assert.ok(!view.rendered().includes('dummy-sensitive-message'))
  await vue.nextTick()
  assert.equal(attempts, 1)
  assert.equal(state.loadError.value, 'debugLocal.tokenFailed')
  failed = false
  view.elements('button').find(button => button.text === 'Retry').props.onClick()
  await settle(() => state.token.value === 'tok' && !state.loading.value)
  await vue.nextTick()
  assert.equal(attempts, 2)
  assert.equal(state.loadError.value, '')
  assert.ok(!view.rendered().includes('Could not load the Token'))
})

for (const action of ['logout', 'unmount']) {
  test(`mounted: a late Token read cannot restore credentials after ${action}`, async () => {
    const pending = deferred()
    globalThis.location = { origin }
    globalThis.fetch = () => pending.promise
    const view = harness()
    const state = view.mount('views/ApiDebugView')
    const auth = view.load('stores/auth')
    if (action === 'logout') auth.authed.value = false
    else view.unmount()
    pending.resolve(reply({ token: 'dummy-late-token' }))
    await new Promise(resolve => setImmediate(resolve))
    assert.equal(state.token.value, '')
    assert.equal(state.lastValidForm.value, undefined)
    assert.equal(state.canSend.value, false)
  })
}

test('mounted: a Secret session 401 clears credentials and ignores concurrently successful reads', async () => {
  const caps = deferred(), langs = deferred()
  globalThis.location = { origin }
  globalThis.fetch = async url => {
    if (url.endsWith('/overview')) return reply({ token: 'dummy-session-token' })
    if (url.endsWith('/api/v1/capabilities')) return caps.promise
    if (url.endsWith('/api/v1/languages')) return langs.promise
    return reply({ error: 'unauthorized' }, 401)
  }
  const view = harness({ locale: 'en' })
  const auth = view.load('stores/auth')
  auth.installAuthInterceptor()
  const state = view.mount('views/ApiDebugView')
  await settle(() => !auth.authed.value)
  caps.resolve(reply({ features: { files: { enabled: true } } }))
  langs.resolve(reply({ languages: ['python'] }))
  await new Promise(resolve => setImmediate(resolve))
  assert.equal(state.token.value, '')
  assert.equal(state.features.value, undefined)
  assert.deepEqual([...state.languages.value], [])
  assert.deepEqual([...state.secretNames.value], [])
  assert.equal(state.noSecrets.value, false)
  assert.equal(state.canSend.value, false)
  assert.ok(!view.rendered().includes('dummy-session-token'))
})

test('disabled capabilities hide their endpoints and fields', async () => {
  globalThis.fetch = async url => {
    if (url.endsWith('/overview')) return reply({ token: 'tok' })
    if (url.endsWith('/api/v1/capabilities')) return reply({ mode: 'local', features: { files: { supported: true, enabled: false }, 'shell.env': { supported: true, enabled: false } } })
    if (url.endsWith('/api/v1/languages')) return reply({ mode: 'local', languages: [] })
    return reply({ items: [] })
  }
  globalThis.location = { origin }
  const state = harness().mount('views/ApiDebugView')
  await settle(() => !state.loading.value)
  assert.equal(state.endpointUnavailable.value, false)
  assert.equal(state.visibleFields.value.some(field => field.key === 'env'), false)
  const files = state.endpointOptions.value[2].children
  assert.ok(files.every(option => option.disabled))
  assert.ok(files.every(option => option.label.endsWith('debug.disabled.files')))
  state.endpointId.value = 'write_file'
  await vue.nextTick()
  assert.equal(state.endpointUnavailable.value, true)
  assert.equal(state.canSend.value, false)
})
