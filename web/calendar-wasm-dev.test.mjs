import assert from 'node:assert/strict';
import test from 'node:test';
import { createHash } from 'node:crypto';
import { createServer } from 'vite';
import { calendarWasm } from './calendar-wasm-build.ts';

test('the hosted development module points to the matching Wasm bytes', async () => {
  const server = await createServer({
    configFile: false,
    plugins: [calendarWasm(true)],
    server: { host: '127.0.0.1', port: 0, hmr: false, watch: null },
    optimizeDeps: { noDiscovery: true },
  });
  try {
    await server.listen();
    const origin = server.resolvedUrls.local[0];
    const module = await server.transformRequest('virtual:calendar-wasm');
    const response = await fetch(new URL('/@calendar/crypto.wasm', origin));
    assert.equal(response.headers.get('content-type'), 'application/wasm');
    const bytes = await response.arrayBuffer();
    assert.ok(WebAssembly.validate(bytes));
    assert.ok(module.code.includes('/@calendar/crypto.wasm'));
    assert.ok(module.code.includes('sha384-' + createHash('sha384').update(Buffer.from(bytes)).digest('base64')));
  } finally {
    await server.close();
  }
});
