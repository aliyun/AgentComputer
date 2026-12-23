import { existsSync } from 'node:fs';
import { fileURLToPath } from 'node:url';
import path from 'node:path';
import { defineConfig } from 'vite';
import react from '@vitejs/plugin-react';
import tailwindcss from '@tailwindcss/vite';

const __dirname = path.dirname(fileURLToPath(import.meta.url));

function findNovncDir() {
  const candidates = [
    path.resolve(__dirname, 'node_modules/@novnc/novnc'),
    path.resolve(__dirname, '../node_modules/@novnc/novnc'),
  ];
  const found = candidates.find((dir) => existsSync(path.join(dir, 'core/rfb.js')));
  if (!found) throw new Error('@novnc/novnc not found in workspace node_modules');
  return found;
}

export default defineConfig({
  plugins: [react(), tailwindcss()],
  resolve: {
    alias: {
      '@': path.resolve(__dirname, 'src'),
      '@novnc/novnc': findNovncDir(),
    },
  },
  server: { proxy: { '/api': { target: 'http://127.0.0.1:3000', ws: true } } },
});
