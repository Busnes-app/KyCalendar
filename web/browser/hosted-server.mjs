import { spawn } from 'node:child_process';
import { setTimeout } from 'node:timers/promises';
import { preview } from 'vite';

// Exercise the real Krotri bundle with real local API state, not hosted tenancy admission.
const backend = spawn(process.execPath, ['browser/server.mjs'], {
  env: { ...process.env, KY_BROWSER_BACKEND_PORT: '5392' }, stdio: 'inherit',
});
let frontend;
const close = () => { frontend?.httpServer.close(); backend.kill('SIGTERM'); };
for (const signal of ['SIGTERM', 'SIGINT']) process.on(signal, close);
backend.on('exit', code => { frontend?.httpServer.close(); process.exit(code ?? 1); });
backend.on('error', error => { console.error(error); close(); process.exitCode = 1; });
try {
  let response;
  for (let attempt = 0; attempt < 100; attempt++) {
    response = await fetch('http://127.0.0.1:5392/').catch(() => null);
    if (response?.ok) break;
    await setTimeout(100);
  }
  if (!response?.ok) throw new Error('Disposable Calendar backend did not become ready');
  const csp = response.headers.get('content-security-policy');
  if (!csp) throw new Error('Production Content Security Policy is missing');
  frontend = await preview({
    build: { outDir: 'hosted/dist' },
    preview: {
      host: '127.0.0.1', port: 5391, strictPort: true,
      headers: { 'Content-Security-Policy': csp, 'Cache-Control': 'no-store' },
      proxy: { '/api': 'http://127.0.0.1:5392', '/scim': 'http://127.0.0.1:5392', '/saml': 'http://127.0.0.1:5392' },
    },
  });
} catch (error) { console.error(error); close(); process.exitCode = 1; }
