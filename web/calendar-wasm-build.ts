import { execFileSync } from 'node:child_process';
import { createHash } from 'node:crypto';
import { mkdtempSync, readFileSync, rmSync } from 'node:fs';
import { tmpdir } from 'node:os';
import { join } from 'node:path';
import { fileURLToPath } from 'node:url';
import type { Plugin } from 'vite';

const moduleID = 'virtual:calendar-wasm';

// Keep Go's JS runtime and the module from the same pinned toolchain. Binary
// output goes straight into the hosted bundle; no generated source is committed.
export function calendarWasm(hosted: boolean): Plugin {
  const devPath = '/@calendar/crypto.wasm';
  let devBytes: Buffer | undefined;
  return {
    name: 'calendar-wasm',
    configureServer(server) {
      if (!hosted) return;
      server.middlewares.use((req, res, next) => {
        if (req.url !== devPath) return next();
        res.setHeader('Cache-Control', 'no-store');
        if (!devBytes) {
          res.statusCode = 404;
          return res.end();
        }
        res.setHeader('Content-Type', 'application/wasm');
        res.end(devBytes);
      });
    },
    resolveId(id) { if (id === moduleID) return '\0' + id; },
    load(id) {
      if (id !== '\0' + moduleID) return;
      if (!hosted) return "export const url = ''; export const pin = '';";
      const cwd = fileURLToPath(new URL('../', import.meta.url));
      const version = /^go (\d+\.\d+\.\d+)$/m.exec(readFileSync(join(cwd, 'go.mod'), 'utf8'))?.[1];
      if (!version) throw new Error('Expected a pinned Go version in go.mod');
      const env = { ...process.env, GOTOOLCHAIN: 'go' + version, GOOS: 'js', GOARCH: 'wasm', CGO_ENABLED: '0' };
      const dir = mkdtempSync(join(tmpdir(), 'calendar-wasm-'));
      try {
        const out = join(dir, 'calendar.wasm');
        execFileSync('go', ['build', '-trimpath', '-buildvcs=false', '-ldflags=-s -w -buildid=', '-o', out, './cmd/calendarwasm'], { cwd, env, stdio: 'inherit' });
        const bytes = readFileSync(out);
        const pin = 'sha384-' + createHash('sha384').update(bytes).digest('base64');
        let url;
        if (this.environment.mode === 'dev') {
          devBytes = bytes;
          url = JSON.stringify(devPath);
        } else {
          const ref = this.emitFile({ type: 'asset', name: 'calendar.wasm', source: bytes });
          url = `import.meta.ROLLUP_FILE_URL_${ref}`;
        }
        const goroot = execFileSync('go', ['env', 'GOROOT'], { cwd, env, encoding: 'utf8' }).trim();
        const runtime = readFileSync(join(goroot, 'lib/wasm/wasm_exec.js'), 'utf8');
        return runtime + `\nexport const url = ${url};\nexport const pin = ${JSON.stringify(pin)};`;
      } finally {
        rmSync(dir, { recursive: true, force: true });
      }
    },
  };
}
