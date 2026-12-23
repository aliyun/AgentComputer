import { describe, it, expect } from 'vitest';
import { mapPath, rewriteSource, collectDependencies, resolveRegistryUrl } from './fetch-aui-registry.mjs';

describe('mapPath', () => {
  it('maps assistant-ui elements and shadcn ui', () => {
    expect(mapPath('components/assistant-ui/elements/thread.aui.tsx')).toBe('src/components/assistant-ui/elements/thread.aui.tsx');
    expect(mapPath('components/assistant-ui/utils/href.ts')).toBe('src/components/assistant-ui/utils/href.ts');
    expect(mapPath('registry/new-york-v4/ui/button.tsx')).toBe('src/components/ui/button.tsx');
    expect(mapPath('hooks/use-copy-to-clipboard.ts')).toBe('src/hooks/use-copy-to-clipboard.ts');
  });
  it('rejects unknown or unsafe paths', () => {
    expect(() => mapPath('/etc/passwd')).toThrow();
    expect(() => mapPath('components/assistant-ui/elements/../../secret.tsx')).toThrow();
    expect(() => mapPath('lib/utils.ts')).toThrow();
  });
});

describe('rewriteSource', () => {
  it('rewrites cn package import to project alias', () => {
    expect(rewriteSource('import { cn } from "cn"')).toBe('import { cn } from "@/lib/utils"');
  });
  it('rewrites registry source paths to project aliases', () => {
    expect(rewriteSource('import { Button } from "@/registry/new-york-v4/ui/button"')).toBe('import { Button } from "@/components/ui/button"');
  });
  it('leaves registry source paths intact', () => {
    expect(rewriteSource('import { Button } from "@/components/ui/button"')).toBe('import { Button } from "@/components/ui/button"');
  });
});

describe('collectDependencies', () => {
  it('unions npm deps, skips cn, and keeps registry deps', () => {
    const items = [
      { dependencies: ['@assistant-ui/react@^0.15.40', 'lucide-react'], registryDependencies: ['button', 'https://r.assistant-ui.com/tool-group.json'] },
      { dependencies: ['lucide-react', 'cn'], registryDependencies: [] },
    ];
    expect(collectDependencies(items)).toEqual({
      npm: ['@assistant-ui/react', 'lucide-react'],
      registry: ['button', 'https://r.assistant-ui.com/tool-group.json'],
    });
  });
});

describe('resolveRegistryUrl', () => {
  it('accepts known hosts and bare names, rejects others', () => {
    expect(resolveRegistryUrl('https://r.assistant-ui.com/thread.json')).toBe('https://r.assistant-ui.com/thread.json');
    expect(resolveRegistryUrl('button')).toBe('https://ui.shadcn.com/r/styles/new-york-v4/button.json');
    expect(() => resolveRegistryUrl('https://evil.example.com/x.json')).toThrow();
    expect(() => resolveRegistryUrl('../etc')).toThrow();
  });
});
