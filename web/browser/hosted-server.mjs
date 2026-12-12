import { spawn } from 'node:child_process';
import { fileURLToPath } from 'node:url';
import { setTimeout } from 'node:timers/promises';

// Use the tagged binary's immutable assets and headers with the test API. The
// hosted product start gate still applies to the real server.
const backend = spawn(process.execPath, ['browser/server.mjs'], {
  env: { ...process.env, KY_BROWSER_BACKEND_PORT: '5392' }, stdio: 'inherit',
});
let frontend;
let stopping = false;
function close(code) {
  if (stopping) return;
  stopping = true;
  process.exitCode = code;
  frontend?.kill('SIGTERM');
  backend.kill('SIGTERM');
}
for (const signal of ['SIGTERM', 'SIGINT']) process.on(signal, () => close(0));
backend.on('exit', code => close(code ?? 1));
backend.on('error', () => close(1));
try {
  let response;
  for (let attempt = 0; !stopping && attempt < 100; attempt++) {
    response = await fetch('http://127.0.0.1:5392/').catch(() => null);
    if (response?.ok) break;
    await setTimeout(100);
  }
  if (!stopping) {
    if (!response?.ok) throw new Error('Disposable Calendar backend did not become ready');
    frontend = spawn(fileURLToPath(new URL('../../.browser/hostedassets', import.meta.url)), [], { stdio: 'inherit' });
    frontend.on('exit', code => close(code ?? 1));
    frontend.on('error', error => { console.error(error.message); close(1); });
  }
} catch (error) { console.error(error); close(1); }
