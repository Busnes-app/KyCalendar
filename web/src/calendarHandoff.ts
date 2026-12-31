import {
  consumeHandoff, encodeBytes, KeyringError, wipeSeed,
  type CachedKek, type HandoffBinding, type KeyringStore, type RawFragment, type XWingAdapter,
} from './ky-ui/keyring';
import { announceOrgNotActive } from './api';

export type CalendarBinding = HandoffBinding & {
  handoff_expected: boolean;
  delivered: boolean;
  /** This sign-in only reads, for an export: its key opens what is there and sets nothing up. */
  export_only?: boolean;
  enrollment_cap_sealed?: string;
};

export type CalendarSession = { issuer: string; orgId: string; subject: string; redirectUri: string };
const label = 'kycalendar/initial-setup-cap/v1';
const utf8 = new TextEncoder();

/** EE13 signs the Calendar account ID and the binding for this live browser session. */
type WebProofSession = { accountID: string; orgID: string; proofBinding: string };

/** The sign-in ended because KyIdentity was restored from a backup: only that end leaves this browser its key. */
export class SessionRestored extends Error {
  constructor() { super('Calendar session unavailable.'); }
}

export async function liveCalendarSession() {
  const response = await fetch('/api/auth/session', {
    method: 'GET', mode: 'same-origin', credentials: 'same-origin', cache: 'no-store', redirect: 'error',
  });
  if (response.status === 401) {
    if ((await response.json().catch(() => null))?.code === 'session_restored') throw new SessionRestored();
    throw new KeyringError('binding_expired', 'Calendar session unavailable.');
  }
  await announceOrgNotActive(response);
  if (!response.ok) throw new Error('Calendar session unavailable.');
  const row: unknown = await response.json();
  if (typeof row !== 'object' || row === null ||
      !('org_id' in row) || typeof row.org_id !== 'string' || !row.org_id ||
      !('subject' in row) || typeof row.subject !== 'string' || !row.subject ||
      !('account_id' in row) || typeof row.account_id !== 'string' || !row.account_id ||
      !('proof_binding' in row) || typeof row.proof_binding !== 'string' ||
      row.proof_binding.length !== 64 || !/^[a-f0-9]+$/.test(row.proof_binding)) {
    throw new Error('Calendar session unavailable.');
  }
  return { accountID: row.account_id, orgID: row.org_id, subject: row.subject, proofBinding: row.proof_binding };
}

export async function readWebProofSession(session: CalendarSession): Promise<WebProofSession> {
  const { subject, ...proof } = await liveCalendarSession();
  if (proof.orgID !== session.orgId || subject !== session.subject) throw new Error('Calendar session unavailable.');
  return proof;
}

// A v1 X-Wing packet containing exactly one 32-byte capability (raw base64url).
function capabilityPacket(value: string): Uint8Array {
  if (value.length !== 1559 || !/^[A-Za-z0-9_-]+$/.test(value)) throw new KeyringError('decrypt_failed');
  const packet = Uint8Array.from(atob(value.replaceAll('-', '+').replaceAll('_', '/')), c => c.charCodeAt(0));
  if (packet[0] !== 1 || encodeBytes(packet) !== value) throw new KeyringError('decrypt_failed');
  return packet;
}

/** Use the ephemeral recipient seed before the suite helper consumes it. The callback owns
 * enrollment or reconciliation for this attempt, and stores the KEK if this browser is to keep it: the
 * one that is there may still be needed. */
export async function withCalendarHandoff(
  session: CalendarSession, binding: CalendarBinding, fragment: RawFragment | null,
  adapter: XWingAdapter, store: KeyringStore,
  useKey: (kek: CachedKek, capability: Uint8Array | undefined, proofSession: WebProofSession) => Promise<void>,
): Promise<void> {
  let capability: Uint8Array | undefined;
  try {
    if (binding.issuer !== session.issuer || binding.org_id !== session.orgId ||
        binding.user_id !== session.subject || binding.client_id !== 'kycalendar' ||
        binding.redirect_uri !== session.redirectUri) throw new KeyringError('decrypt_failed');
    // A sign-in for an export sets nothing up, so one that says it could is not what it claims.
    const usable = binding.export_only === true ? binding.delivered === false && binding.enrollment_cap_sealed === undefined : binding.delivered === true;
    if (binding.handoff_expected !== true || !usable || !fragment?.kh) throw new KeyringError('continued_without_key');
    const proofSession = await readWebProofSession(session);
    if (binding.enrollment_cap_sealed !== undefined) {
      const packet = capabilityPacket(binding.enrollment_cap_sealed);
      const row = await store.getSeed(binding.keyring_pk);
      if (!row || row.expiresAt <= Date.now()) throw new KeyringError('seed_missing');
      try {
        const aad = JSON.stringify([label, binding.org_id, binding.user_id, binding.code, binding.keyring_pk]);
        capability = await adapter.open(row.seed, utf8.encode(label + '\0' + aad), utf8.encode(aad), packet);
        if (capability.length !== 32) throw new KeyringError('decrypt_failed');
      } finally {
        row.seed.fill(0);
      }
    }
    const kek = await consumeHandoff({
      binding, fragment, adapter, store: { ...store, putKek: async () => {} },
      expected: { issuer: session.issuer, clientId: 'kycalendar', redirectUri: session.redirectUri },
    });
    await useKey(kek, capability, proofSession);
  } finally {
    capability?.fill(0);
    await wipeSeed(store, binding.keyring_pk);
  }
}
