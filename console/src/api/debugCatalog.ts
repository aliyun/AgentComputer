/**
 * Endpoint catalogue of the API debug page.
 *
 * A REST field, an agc flag and an SDK argument rarely share a name, a default
 * or even a shape (REST takes seconds, agc a duration, the SDK an integer that
 * means something else than REST's zero). Each entry therefore declares its own
 * mapping instead of there being a JSON-to-arguments converter.
 *
 * This file has no Vue or browser dependency, so the snippet generators built on
 * it run under `node --test`.
 */

export type FieldValue = string | number | boolean | string[] | Record<string, string>
export type DebugValues = Record<string, FieldValue>

export type FieldKind =
  | 'text'
  | 'code'
  | 'number'
  | 'boolean'
  /** A boolean whose absence, false and true each mean something different. */
  | 'occurrences'
  | 'paths'
  | 'env'
  | 'secrets'
  | 'language'
  | 'encoding'
  /** The multipart file part. It never enters the form values or a snippet. */
  | 'file'

export interface DebugField {
  /** The REST body key, or the query parameter for the upload and download paths. */
  key: string
  kind: FieldKind
  /** Snippets for agc and the SDK stay unwritten until a required field has a value. */
  required?: boolean
  /** Capability that has to be enabled for the field to be offered. */
  feature?: string
  /** i18n key of the note shown under the control. */
  hint?: string
  initial?: FieldValue
}

type Format = (value: FieldValue) => string

export type AgcArg =
  | { kind: 'pos'; field: string }
  | { kind: 'flag'; flag: string; field: string; format?: Format }
  | { kind: 'bool'; flag: string; field: string; when?: boolean }
  | { kind: 'pairs'; flag: string; field: string }
  /** Emits the note instead of a command once `active` holds for the field. */
  | { kind: 'unsupported'; field: string; note: string; active: (value: FieldValue | undefined) => boolean }

export type AgcSpec = { verbs: string[]; args: AgcArg[] } | { unavailable: string }

export type PyArg =
  | { kind: 'pos'; field: string }
  /** Omitted while the value is empty, or equal to `omit`. */
  | { kind: 'kw'; name: string; field: string; omit?: FieldValue }
  | { kind: 'bool'; name: string; field: string }
  | { kind: 'map'; name: string; field: string }
  | { kind: 'list'; field: string }

export interface PySpec {
  method: string
  args: PyArg[]
  /** Prints stdout and the exit code instead of the result object. */
  exec?: boolean
}

export interface DebugEndpoint {
  id: string
  group: 'exec' | 'query' | 'file'
  method: 'GET' | 'POST'
  path: string
  /** i18n key of a one-line description. */
  desc: string
  /** Capability that has to be enabled for the endpoint to be selectable. */
  feature?: string
  /** Requests are sent without a token. */
  anonymous?: boolean
  /** The body is multipart with a `file` part instead of JSON. */
  upload?: boolean
  /** The response is a file, which the page saves rather than shows. */
  download?: boolean
  fields: DebugField[]
  agc: AgcSpec
  python: PySpec
}

/** The local side of a transfer: a placeholder for upload, since a browser
 * cannot read a local path, and the file's own name for download. */
export const LOCAL = 'local'

const seconds: Format = value => `${value}s`
const truthy = (value: FieldValue | undefined): boolean => value === true

const pathField = (hint?: string): DebugField => ({ key: 'path', kind: 'text', required: true, hint })
const plainPath: DebugField[] = [pathField()]

function execFields(kind: 'shell' | 'code'): DebugField[] {
  return [
    { key: 'timeout', kind: 'number', hint: 'debug.hint.timeout' },
    { key: 'cwd', kind: 'text', feature: `${kind}.cwd`, hint: 'debug.hint.cwd' },
    { key: 'env', kind: 'env', feature: `${kind}.env`, hint: 'debug.hint.env' },
    { key: 'secrets', kind: 'secrets', feature: `${kind}.secrets`, hint: 'debug.hint.secrets' },
  ]
}

function execAgc(lead: AgcArg[]): AgcSpec {
  return {
    verbs: [],
    args: [
      ...lead,
      { kind: 'flag', flag: '--timeout', field: 'timeout', format: seconds },
      { kind: 'flag', flag: '--cwd', field: 'cwd' },
      { kind: 'pairs', flag: '--env', field: 'env' },
      { kind: 'pairs', flag: '--secret', field: 'secrets' },
    ],
  }
}

function execPython(kind: 'shell' | 'code', lead: PyArg[]): PySpec {
  return {
    method: `computer.${kind}.run`,
    exec: true,
    args: [
      ...lead,
      { kind: 'kw', name: 'execution_timeout', field: 'timeout' },
      { kind: 'kw', name: 'cwd', field: 'cwd' },
      { kind: 'map', name: 'env', field: 'env' },
      { kind: 'map', name: 'secrets', field: 'secrets' },
    ],
  }
}

const agcVerbs: Record<string, string> = {
  read_file: 'cat', read_multiple_files: 'read-multi', write_file: 'write', modify_file: 'modify',
  delete_file: 'rm', copy_file: 'cp', move_file: 'mv', list_directory: 'ls', create_directory: 'mkdir',
  get_file_info: 'stat', search_files: 'find', search_within_files: 'grep', list_allowed_directories: 'dirs', tree: 'tree',
}

function fileEndpoint(
  id: string,
  fields: DebugField[],
  agc: AgcArg[],
  python: PySpec,
  extra: Partial<Pick<DebugEndpoint, 'upload' | 'download'>> = {},
): DebugEndpoint {
  return {
    id, fields, ...extra,
    desc: `debug.endpoint.${id}`,
    group: 'file', method: extra.download ? 'GET' : 'POST', path: `/api/v1/file/${id}`, feature: 'files',
    agc: { verbs: agcVerbs[id] ? ['fs', agcVerbs[id]] : [id], args: agc },
    python,
  }
}

const transfer = (method: string): PySpec => ({ method, args: [{ kind: 'pos', field: 'source' }, { kind: 'pos', field: 'destination' }] })
const transferArgs: AgcArg[] = [{ kind: 'pos', field: 'source' }, { kind: 'pos', field: 'destination' }]
const at = (method: string): PySpec => ({ method, args: [{ kind: 'pos', field: 'path' }] })
const atArgs: AgcArg[] = [{ kind: 'pos', field: 'path' }]

export const debugEndpoints: DebugEndpoint[] = [
  {
    id: 'shell', group: 'exec', method: 'POST', path: '/api/v1/exec/shell', feature: 'shell',
    desc: 'debug.endpoint.shell',
    fields: [{ key: 'command', kind: 'code', required: true }, ...execFields('shell')],
    agc: { ...execAgc([{ kind: 'pos', field: 'command' }]), verbs: ['run'] },
    python: execPython('shell', [{ kind: 'pos', field: 'command' }]),
  },
  {
    id: 'code', group: 'exec', method: 'POST', path: '/api/v1/exec/code', feature: 'code',
    desc: 'debug.endpoint.code',
    fields: [
      { key: 'language', kind: 'language', required: true, initial: 'python' },
      { key: 'code', kind: 'code', required: true },
      ...execFields('code'),
    ],
    agc: { ...execAgc([{ kind: 'flag', flag: '-l', field: 'language' }, { kind: 'pos', field: 'code' }]), verbs: ['code'] },
    python: execPython('code', [{ kind: 'kw', name: 'language', field: 'language', omit: 'python' }, { kind: 'pos', field: 'code' }]),
  },
  {
    id: 'languages', group: 'query', method: 'GET', path: '/api/v1/languages', desc: 'debug.endpoint.languages',
    fields: [], agc: { verbs: ['languages'], args: [] }, python: { method: 'computer.languages', args: [] },
  },
  {
    id: 'capabilities', group: 'query', method: 'GET', path: '/api/v1/capabilities', desc: 'debug.endpoint.capabilities',
    fields: [],
    agc: { unavailable: 'debug.agc.noCapabilities' },
    python: { method: 'computer.capabilities', args: [] },
  },
  {
    id: 'health', group: 'query', method: 'GET', path: '/api/v1/health', desc: 'debug.endpoint.health', anonymous: true,
    fields: [], agc: { verbs: ['health'], args: [] }, python: { method: 'computer.health', args: [] },
  },

  fileEndpoint('read_file', [
    pathField('debug.hint.path'),
    { key: 'encoding', kind: 'encoding', hint: 'debug.hint.encoding' },
    { key: 'start_line', kind: 'number', hint: 'debug.hint.lines' },
    { key: 'end_line', kind: 'number' },
  ], [
    { kind: 'pos', field: 'path' },
    { kind: 'unsupported', field: 'encoding', note: 'debug.agc.readEncoding', active: value => !!value },
    { kind: 'unsupported', field: 'start_line', note: 'debug.agc.readRange', active: value => !!value },
    { kind: 'unsupported', field: 'end_line', note: 'debug.agc.readRange', active: value => !!value },
  ], {
    method: 'computer.files.read',
    args: [
      { kind: 'pos', field: 'path' },
      { kind: 'kw', name: 'encoding', field: 'encoding' },
      { kind: 'kw', name: 'start_line', field: 'start_line' },
      { kind: 'kw', name: 'end_line', field: 'end_line' },
    ],
  }),
  fileEndpoint('read_multiple_files', [
    { key: 'paths', kind: 'paths', required: true, hint: 'debug.hint.paths' },
  ], [{ kind: 'pos', field: 'paths' }], { method: 'computer.files.read_many', args: [{ kind: 'list', field: 'paths' }] }),
  fileEndpoint('write_file', [
    pathField('debug.hint.path'),
    { key: 'content', kind: 'code', hint: 'debug.hint.content' },
    { key: 'encoding', kind: 'encoding' },
    { key: 'append', kind: 'boolean' },
    { key: 'leading_newline', kind: 'boolean' },
    { key: 'trailing_newline', kind: 'boolean' },
  ], [
    { kind: 'pos', field: 'path' },
    { kind: 'pos', field: 'content' },
    { kind: 'bool', flag: '--append', field: 'append' },
    { kind: 'unsupported', field: 'encoding', note: 'debug.agc.writeEncoding', active: value => value === 'base64' },
    { kind: 'unsupported', field: 'leading_newline', note: 'debug.agc.writeNewlines', active: truthy },
    { kind: 'unsupported', field: 'trailing_newline', note: 'debug.agc.writeNewlines', active: truthy },
  ], {
    method: 'computer.files.write',
    args: [
      { kind: 'pos', field: 'path' },
      { kind: 'pos', field: 'content' },
      { kind: 'kw', name: 'encoding', field: 'encoding', omit: 'utf-8' },
      { kind: 'bool', name: 'append', field: 'append' },
      { kind: 'bool', name: 'leading_newline', field: 'leading_newline' },
      { kind: 'bool', name: 'trailing_newline', field: 'trailing_newline' },
    ],
  }),
  fileEndpoint('modify_file', [
    pathField('debug.hint.path'),
    { key: 'find', kind: 'text', required: true },
    { key: 'replace', kind: 'text', hint: 'debug.hint.replace' },
    { key: 'all_occurrences', kind: 'occurrences', hint: 'debug.hint.occurrences' },
    { key: 'regex', kind: 'boolean' },
  ], [
    { kind: 'pos', field: 'path' },
    { kind: 'flag', flag: '--find', field: 'find' },
    { kind: 'flag', flag: '--replace', field: 'replace' },
    { kind: 'bool', flag: '--first', field: 'all_occurrences', when: false },
    { kind: 'bool', flag: '--regex', field: 'regex' },
  ], {
    method: 'computer.files.replace',
    args: [
      { kind: 'pos', field: 'path' },
      { kind: 'pos', field: 'find' },
      { kind: 'pos', field: 'replace' },
      { kind: 'kw', name: 'all_occurrences', field: 'all_occurrences', omit: true },
      { kind: 'bool', name: 'regex', field: 'regex' },
    ],
  }),
  fileEndpoint('delete_file', [
    pathField('debug.hint.path'), { key: 'recursive', kind: 'boolean' },
  ], [
    { kind: 'pos', field: 'path' }, { kind: 'bool', flag: '--recursive', field: 'recursive' },
  ], {
    method: 'computer.files.delete',
    args: [{ kind: 'pos', field: 'path' }, { kind: 'bool', name: 'recursive', field: 'recursive' }],
  }),
  fileEndpoint('copy_file', [
    { key: 'source', kind: 'text', required: true }, { key: 'destination', kind: 'text', required: true },
  ], transferArgs, transfer('computer.files.copy')),
  fileEndpoint('move_file', [
    { key: 'source', kind: 'text', required: true }, { key: 'destination', kind: 'text', required: true },
  ], transferArgs, transfer('computer.files.move')),
  fileEndpoint('list_directory', plainPath, atArgs, at('computer.files.list')),
  fileEndpoint('create_directory', plainPath, atArgs, at('computer.files.mkdir')),
  fileEndpoint('tree', [
    pathField('debug.hint.path'),
    { key: 'depth', kind: 'number', hint: 'debug.hint.depth' },
    { key: 'follow_symlinks', kind: 'boolean' },
  ], [
    { kind: 'pos', field: 'path' },
    { kind: 'flag', flag: '--depth', field: 'depth' },
    { kind: 'bool', flag: '--follow-symlinks', field: 'follow_symlinks' },
  ], {
    method: 'computer.files.tree',
    args: [
      { kind: 'pos', field: 'path' },
      { kind: 'kw', name: 'depth', field: 'depth', omit: 3 },
      { kind: 'bool', name: 'follow_symlinks', field: 'follow_symlinks' },
    ],
  }),
  fileEndpoint('get_file_info', plainPath, atArgs, at('computer.files.stat')),
  fileEndpoint('search_files', [
    pathField('debug.hint.path'), { key: 'pattern', kind: 'text', required: true },
  ], [
    { kind: 'pos', field: 'path' }, { kind: 'pos', field: 'pattern' },
  ], { method: 'computer.files.find', args: [{ kind: 'pos', field: 'path' }, { kind: 'pos', field: 'pattern' }] }),
  fileEndpoint('search_within_files', [
    pathField('debug.hint.path'),
    { key: 'substring', kind: 'text', required: true },
    { key: 'depth', kind: 'number', hint: 'debug.hint.grepDepth' },
    { key: 'max_results', kind: 'number', hint: 'debug.hint.maxResults' },
  ], [
    { kind: 'pos', field: 'path' },
    { kind: 'pos', field: 'substring' },
    { kind: 'flag', flag: '--depth', field: 'depth' },
    { kind: 'flag', flag: '--max-results', field: 'max_results' },
  ], {
    method: 'computer.files.grep',
    args: [
      { kind: 'pos', field: 'path' },
      { kind: 'pos', field: 'substring' },
      { kind: 'kw', name: 'depth', field: 'depth' },
      { kind: 'kw', name: 'max_results', field: 'max_results' },
    ],
  }),
  fileEndpoint('list_allowed_directories', [], [], { method: 'computer.files.allowed_directories', args: [] }),
  fileEndpoint('upload', [
    { key: 'path', kind: 'text', required: true, hint: 'debug.hint.uploadPath' },
    { key: 'file', kind: 'file', required: true },
  ], [{ kind: 'pos', field: LOCAL }, { kind: 'pos', field: 'path' }], {
    method: 'computer.files.upload',
    args: [{ kind: 'pos', field: LOCAL }, { kind: 'pos', field: 'path' }],
  }, { upload: true }),
  fileEndpoint('download', [pathField('debug.hint.path')], [{ kind: 'pos', field: 'path' }, { kind: 'pos', field: LOCAL }], {
    method: 'computer.files.download',
    args: [{ kind: 'pos', field: 'path' }, { kind: 'pos', field: LOCAL }],
  }, { download: true }),
]

export function findEndpoint(id: string): DebugEndpoint {
  return debugEndpoints.find(endpoint => endpoint.id === id) ?? debugEndpoints[0]
}
