/** Connection recipes for the "Connect an Agent" panel.
 *
 * MCP has no single spelling for "remote HTTP server". Cursor and Qoder read the
 * endpoint from `url`, Qwen Code reads it from `httpUrl`, and Claude Code takes
 * no JSON at all — it registers servers through its own CLI. One hardcoded
 * snippet is therefore wrong for most readers, which is why each client gets its
 * own builder here.
 *
 * Every entry mirrors a page under docs/guide/integration/. Change one without
 * the other and the console starts contradicting the documentation about what to
 * paste, which is how the single-snippet version drifted in the first place.
 */

export type PresetKind = 'json' | 'bash' | 'facts'

export interface ClientPreset {
  id: string
  /** Product name. Not an i18n key: product names are not translated. */
  label?: string
  /** i18n key, for the one entry whose name is a description rather than a product. */
  labelKey?: string
  kind: PresetKind
  /** i18n key for the line telling the reader where this configuration goes. */
  hintKey: string
  /** Absent on `facts`, which lists connection fields instead of a snippet. */
  build?: (endpoint: string, token: string) => string
}

/** The `mcpServers` wrapper shared by every client that takes a JSON entry.
 * Only the URL field name and the trailing extras differ between them. */
function serverEntry(
  urlField: 'url' | 'httpUrl',
  endpoint: string,
  token: string,
  extra: Record<string, unknown> = {},
): string {
  return JSON.stringify(
    {
      mcpServers: {
        agentcomputer: {
          [urlField]: endpoint,
          headers: { Authorization: token },
          ...extra,
        },
      },
    },
    null,
    2,
  )
}

export const clientPresets: ClientPreset[] = [
  {
    id: 'claude-code',
    label: 'Claude Code',
    kind: 'bash',
    hintKey: 'overview.hint_claude_code',
    build: (endpoint, token) =>
      `claude mcp add --transport http agentcomputer ${endpoint} \\\n  --header "Authorization: ${token}"`,
  },
  {
    id: 'cursor',
    label: 'Cursor',
    kind: 'json',
    hintKey: 'overview.hint_cursor',
    build: (endpoint, token) => serverEntry('url', endpoint, token),
  },
  {
    id: 'qwen-code',
    label: 'Qwen Code',
    kind: 'json',
    hintKey: 'overview.hint_qwen_code',
    // `httpUrl`, not `url`. Qwen Code ignores the latter and reports the server
    // as unreachable without saying why.
    build: (endpoint, token) => serverEntry('httpUrl', endpoint, token, { timeout: 5000 }),
  },
  {
    id: 'qoder',
    label: 'Qoder',
    kind: 'json',
    hintKey: 'overview.hint_qoder',
    build: (endpoint, token) => serverEntry('url', endpoint, token, { timeout: 5000 }),
  },
  {
    id: 'generic',
    labelKey: 'overview.client_generic',
    kind: 'facts',
    hintKey: 'overview.hint_generic',
  },
]

export const defaultClientId = clientPresets[0].id

export function findPreset(id: string | null): ClientPreset {
  return clientPresets.find((p) => p.id === id) ?? clientPresets[0]
}
