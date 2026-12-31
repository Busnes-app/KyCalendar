/// <reference types="node" />
import { webcrypto } from 'node:crypto';
import { beforeEach, afterEach, expect, it, vi } from 'vitest';
import { liveCalendarSession, readWebProofSession, SessionRestored, withCalendarHandoff } from './calendarHandoff';
import { encodeBytes, type KeyringStore, type XWingAdapter } from './ky-ui/keyring';

const proofRow = { account_id: 'usr-member', org_id: 'org-a', subject: 'member', proof_binding: 'a'.repeat(64) };
beforeEach(() => {
  vi.stubGlobal('crypto', webcrypto);
  vi.stubGlobal('fetch', vi.fn(async () => Response.json(proofRow)));
});
afterEach(() => { vi.unstubAllGlobals(); });

function fixture() {
  const session = { issuer: 'https://id.example', orgId: 'org-a', subject: 'member', redirectUri: 'https://cal.example/cb' };
  const packet = new Uint8Array(1169);
  packet[0] = 1;
  const encoded = encodeBytes(packet);
  const binding = { issuer: session.issuer, org_id: session.orgId, user_id: session.subject, client_id: 'kycalendar',
    code: 'code', nonce: 'nonce', keyring_pk: 'pk', redirect_uri: session.redirectUri, handoff_expected: true, delivered: true, enrollment_cap_sealed: encoded };
  const fragment = { kh: encoded, kh_kv: '1', kh_pk: 'xwing:1', kh_rv: '891e7472-6f51-4579-8fe8-d1f0280be898' };
  const capability = new Uint8Array(32).fill(4);
  let consumed = false;
  const store: KeyringStore = {
    putSeed: vi.fn(), deleteSeed: async () => { consumed = true; },
    // IndexedDB returns a structured clone on each get.
    getSeed: async () => consumed ? undefined : { seed: new Uint8Array(32).fill(3), expiresAt: Date.now()+60000, keyring_pk: 'pk' },
    putKek: vi.fn(), getKek: vi.fn(), deleteKek: vi.fn(), purgeSeeds: vi.fn(),
  };
  const adapter: XWingAdapter = { generate: vi.fn(), open: vi.fn(async (seed, info, aad) => {
    expect(seed[0]).toBe(3);
    const label = 'kycalendar/initial-setup-cap/v1';
    const transcript = new TextDecoder().decode(aad);
    if (JSON.parse(transcript)[0] === label) {
      expect(transcript).toBe(JSON.stringify([label,'org-a','member','code','pk']));
      expect(new TextDecoder().decode(info)).toBe(label + '\0' + transcript);
      return capability;
    }
    expect(JSON.parse(transcript)[0]).toBe('ky-keyring/1');
    return new Uint8Array(32).fill(8);
  }) };
  return { session, binding, fragment, capability, adapter, store };
}

it.each([true, false])('erases the capability after an enrollment attempt (commit=%s)', async succeeds => {
  const {session,binding,fragment,capability,adapter,store} = fixture();
  const useKey = vi.fn(async (cached, cap, sessionProof) => {
    expect(sessionProof).toEqual({ accountID: proofRow.account_id, orgID: proofRow.org_id, proofBinding: proofRow.proof_binding });
    expect(cached.kek.extractable).toBe(false);
    expect(cap[0]).toBe(4);
    expect(await store.getSeed('pk')).toBeUndefined();
    if (!succeeds) throw new Error('commit failed');
  });
  const result = withCalendarHandoff(session,binding,fragment,adapter,store,useKey);
  if (succeeds) await result;
  else await expect(result).rejects.toThrow('commit failed');
  expect(useKey).toHaveBeenCalledOnce();
  expect(capability.every(byte => byte === 0)).toBe(true);
});

it('rejects a different session scope before opening either packet', async () => {
  const f=fixture();
  await expect(withCalendarHandoff({...f.session, orgId:'another'}, f.binding, f.fragment, f.adapter, f.store, vi.fn()))
    .rejects.toMatchObject({code:'decrypt_failed'});
  expect(f.adapter.open).not.toHaveBeenCalled();
  expect(await f.store.getSeed('pk')).toBeUndefined();
});

it('erases the opened capability when the subsequent suite handoff fails', async () => {
  const f=fixture();
  await expect(withCalendarHandoff(f.session, f.binding, {...f.fragment,kh:'invalid'}, f.adapter, f.store, vi.fn()))
    .rejects.toMatchObject({code:'downgrade_refused'});
  expect(f.capability.every(byte => byte === 0)).toBe(true);
  expect(await f.store.getSeed('pk')).toBeUndefined();
});

it('reads the binding only from the current same-origin authenticated session', async () => {
  const { session } = fixture();
  const first = await readWebProofSession(session);
  vi.mocked(fetch).mockResolvedValueOnce(Response.json({ ...proofRow, proof_binding: 'b'.repeat(64) }));
  const second = await readWebProofSession(session);
  expect(second.proofBinding).not.toBe(first.proofBinding);
  expect(fetch).toHaveBeenCalledWith('/api/auth/session', {
    method: 'GET', mode: 'same-origin', credentials: 'same-origin', cache: 'no-store', redirect: 'error',
  });
});

it('tells a restore of KyIdentity from every other end of the sign-in', async () => {
  vi.mocked(fetch).mockResolvedValueOnce(Response.json({ code: 'session_restored' }, { status: 403 }));
  await expect(liveCalendarSession()).rejects.toBeInstanceOf(SessionRestored);
  for (const other of [
    Response.json({ code: 'session_revoked' }, { status: 401 }), Response.json({ code: 'session_restored' }, { status: 401 }), Response.json({}, { status: 401 }),
    Response.json(null, { status: 401 }), new Response('session_restored', { status: 401 }),
  ]) {
    vi.mocked(fetch).mockResolvedValueOnce(other);
    await expect(liveCalendarSession()).rejects.toMatchObject({ code: 'binding_expired' });
  }
});

it.each([
  Response.json({}, { status: 401 }),
  Response.json({ ...proofRow, subject: 'different' }),
  Response.json({ ...proofRow, org_id: 'different' }),
  Response.json({ ...proofRow, proof_binding: 'invalid' }),
])('refuses handoff after an invalid or changed session', async response => {
  vi.mocked(fetch).mockResolvedValueOnce(response);
  const f = fixture();
  const useKey = vi.fn();
  await expect(withCalendarHandoff(f.session, f.binding, f.fragment, f.adapter, f.store, useKey))
    .rejects.toThrow('Calendar session unavailable.');
  expect(f.adapter.open).not.toHaveBeenCalled();
  expect(useKey).not.toHaveBeenCalled();
  expect(await f.store.getSeed(f.binding.keyring_pk)).toBeUndefined();
});

it('requires server-confirmed delivery before opening an enrollment capability', async () => {
  const f = fixture();
  const useKey = vi.fn();
  await expect(withCalendarHandoff(f.session, { ...f.binding, delivered: false }, f.fragment, f.adapter, f.store, useKey))
    .rejects.toMatchObject({ code: 'continued_without_key' });
  expect(f.adapter.open).not.toHaveBeenCalled();
  expect(useKey).not.toHaveBeenCalled();
  expect(await f.store.getSeed(f.binding.keyring_pk)).toBeUndefined();
});

it('opens the key of an export-only sign-in, which confirms no delivery', async () => {
  const f = fixture();
  const useKey = vi.fn();
  const { enrollment_cap_sealed: _, ...binding } = f.binding;
  await withCalendarHandoff(f.session, { ...binding, delivered: false, export_only: true }, f.fragment, f.adapter, f.store, useKey);
  expect(useKey).toHaveBeenCalledOnce();
  expect(useKey.mock.calls[0][1]).toBeUndefined(); // no leave to set anything up
});

it.each([{ delivered: true, enrollment_cap_sealed: undefined }, { delivered: false }])('refuses a sign-in for an export that could set something up', async (claims) => {
  const f = fixture();
  const useKey = vi.fn();
  await expect(withCalendarHandoff(f.session, { ...f.binding, ...claims, export_only: true }, f.fragment, f.adapter, f.store, useKey)).rejects.toMatchObject({ code: 'continued_without_key' });
  expect(f.adapter.open).not.toHaveBeenCalled();
  expect(useKey).not.toHaveBeenCalled();
  expect(await f.store.getSeed(f.binding.keyring_pk)).toBeUndefined();
});

it('leaves the key this browser keeps alone', async () => {
  const f = fixture();
  vi.mocked(f.store.getKek).mockResolvedValue({ keyring_version: 'old' } as never);
  const useKey = vi.fn();
  await withCalendarHandoff(f.session, f.binding, f.fragment, f.adapter, f.store, useKey);
  expect(useKey).toHaveBeenCalledOnce();
  expect(f.store.putKek).not.toHaveBeenCalled();
  expect(f.store.deleteKek).not.toHaveBeenCalled();
  expect(await f.store.getSeed('pk')).toBeUndefined();
});
