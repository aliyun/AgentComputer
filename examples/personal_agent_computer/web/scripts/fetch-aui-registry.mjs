import { access, mkdir, writeFile } from 'node:fs/promises';
import path from 'node:path';
import { fileURLToPath } from 'node:url';

export const SHADCN_BASE = 'https://ui.shadcn.com/r/styles/new-york-v4';
const ALLOWED_HOSTS = new Set(['r.assistant-ui.com', 'ui.shadcn.com']);
const ROOT = path.resolve(path.dirname(fileURLToPath(import.meta.url)), '..');

const KNOWN_PREFIXES = [
  ['components/assistant-ui/elements/', 'src/components/assistant-ui/elements'],
  ['components/assistant-ui/utils/', 'src/components/assistant-ui/utils'],
  ['registry/new-york-v4/ui/', 'src/components/ui'],
  ['hooks/', 'src/hooks'],
];

export function mapPath(registryPath) {
  const normalized = path.posix.normalize(registryPath);
  if (path.posix.isAbsolute(normalized) || normalized.startsWith('..')) throw new Error(`unsafe path: ${registryPath}`);
  for (const [prefix, target] of KNOWN_PREFIXES) {
    if (normalized.startsWith(prefix)) return path.posix.join(target, normalized.slice(prefix.length));
  }
  throw new Error(`unexpected registry path: ${registryPath}`);
}

export function rewriteSource(source) {
  return source
    .replace(/import\s*\{\s*cn\s*\}\s*from\s*["']cn["']/g, 'import { cn } from "@/lib/utils"')
    .replace(/@\/registry\/new-york-v4\/ui\//g, '@/components/ui/');
}

export function resolveRegistryUrl(name) {
  if (/^https:\/\//.test(name)) {
    const { host } = new URL(name);
    if (!ALLOWED_HOSTS.has(host)) throw new Error(`registry host not allowed: ${host}`);
    return name;
  }
  if (!/^[a-z0-9-]+$/.test(name)) throw new Error(`invalid registry name: ${name}`);
  return `${SHADCN_BASE}/${name}.json`;
}

function dependencyName(spec) {
  if (spec.startsWith('@')) return spec.slice(0, spec.indexOf('@', 1));
  return spec.split('@')[0];
}

export function collectDependencies(items) {
  const npm = new Set();
  const registry = new Set();
  for (const item of items) {
    for (const dep of item.dependencies ?? []) {
      const name = dependencyName(dep);
      if (name !== 'cn') npm.add(name);
    }
    for (const dep of item.registryDependencies ?? []) registry.add(dep);
  }
  return { npm: [...npm].sort(), registry: [...registry] };
}

async function fetchItem(url) {
  const resp = await fetch(url);
  if (!resp.ok) throw new Error(`fetch failed ${resp.status}: ${url}`);
  return resp.json();
}

export async function run({ seeds, force = false, dryRun = false } = {}) {
  const queue = [...(seeds ?? ['https://r.assistant-ui.com/thread.json'])];
  const seen = new Set();
  const items = [];
  const files = [];
  while (queue.length) {
    const url = resolveRegistryUrl(queue.shift());
    if (seen.has(url)) continue;
    seen.add(url);
    const item = await fetchItem(url);
    items.push(item);
    for (const dep of item.registryDependencies ?? []) queue.push(dep);
    for (const file of item.files ?? []) {
      files.push({ target: mapPath(file.path), content: rewriteSource(file.content ?? '') });
    }
  }
  const deps = collectDependencies(items);
  if (dryRun) return { files, deps };
  const written = new Set();
  for (const file of files) {
    if (written.has(file.target)) continue;
    written.add(file.target);
    const absolute = path.resolve(ROOT, file.target);
    if (!absolute.startsWith(ROOT + path.sep)) throw new Error(`refusing to write outside web/: ${file.target}`);
    if (!force) {
      const exists = await access(absolute).then(() => true, () => false);
      if (exists) throw new Error(`exists, use --force to overwrite: ${file.target}`);
    }
    await mkdir(path.dirname(absolute), { recursive: true });
    await writeFile(absolute, file.content);
  }
  return { files, deps };
}

if (process.argv[1] === fileURLToPath(import.meta.url)) {
  const force = process.argv.includes('--force');
  const dryRun = process.argv.includes('--dry-run');
  run({ force, dryRun })
    .then(({ files, deps }) => {
      console.log(`files: ${files.length}`);
      for (const f of files) console.log(`  ${f.target}`);
      console.log(`npm deps: ${deps.npm.join(', ')}`);
    })
    .catch((err) => {
      console.error(err.message);
      process.exit(1);
    });
}
