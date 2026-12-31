import { KEY_LEFT } from './api';
import { liveCalendarSession, SessionRestored } from './calendarHandoff';
import { storeKeyAgain } from './calendarAccount';
import { calendarCrypto, wipeCalendarAccount, type AccountIdentity, type GuestOperation } from './calendarWasm';
import { keepGrantMarks } from './grantMarks';
import { openKeyringStore, KeyringError, loadCachedKek, type CachedKek } from './ky-ui/keyring';

const epochKey = 'ky-calendar-revocation-epoch';
const channelName = 'ky-calendar-session';
const maxAge = 60_000;
type Session = Awaited<ReturnType<typeof liveCalendarSession>>;

function epoch() {
  const value = localStorage.getItem(epochKey);
  if (value === null) return null;
  if (!/^\d+$/.test(value) || !Number.isSafeInteger(Number(value))) throw new Error('Calendar storage unavailable.');
  return Number(value);
}

// Every other tab locks at once, or at its next key operation if it misses the message. A browser that
// keeps no key keeps no epoch either, unless it had one: other tabs hear of it all the same.
function wipeOtherTabs(seen: number, channel: BroadcastChannel | null, kept = true) {
  let next = seen + 1;
  try {
    const before = epoch();
    next = Math.max(next, (before ?? 0) + 1);
    localStorage.setItem(epochKey, String(next));
    if (!kept && before === null) localStorage.removeItem(epochKey);
  } catch { /* The broadcast and local wipe still run if storage is unavailable. */ }
  try { channel?.postMessage({ type: 'wipe', epoch: next }); } catch { /* Storage events also deliver the epoch. */ }
}

// deleteKey never throws: whoever calls it is ending a sign-in already. A key it couldn't delete is told to the page,
// also when the browser won't say whether there is one.
async function deleteKey(store: ReturnType<typeof openKeyringStore>) {
  const left = await store.deleteKek().then(() => false, () => store.getKek().then(key => key !== undefined, () => true));
  window.dispatchEvent(new CustomEvent(KEY_LEFT, { detail: left }));
}

/** Deletes the key at a sign-out from a page that has no CalendarSession, such as an administrator's. */
export async function forgetKey() {
  const channel = typeof BroadcastChannel === 'undefined' ? null : new BroadcastChannel(channelName);
  wipeOtherTabs(0, channel, false);
  channel?.close();
  await deleteKey(openKeyringStore('calendar'));
}

/** The key this browser keeps, read before the server is asked who is signed in. */
export const keptKey = () => openKeyringStore('calendar').getKek().catch(() => 'unreadable' as const);

/** Whether the key of a sign-in that is over may still be here (dropEndedKey). */
export async function endedKeyLeft(kept: Awaited<ReturnType<typeof keptKey>>) {
  if (!kept) return false;
  return kept === 'unreadable' || await dropEndedKey(kept).then(() => false, () => true);
}

/** Drops the key of a sign-in that is over, as the server or another person's sign-in says, here and in every other tab. Only the one that was
 * kept when the server was asked: another tab may have signed in meanwhile, and its key and open work stay. The
 * comparison, the word to the other tabs and the deletion are one transaction, in this order: a sign-in that stores
 * its key after it began with the new epoch and stays open. It throws if the key could not be deleted. */
async function dropEndedKey(kept: CachedKek) {
  const db = await new Promise<IDBDatabase>((resolve, reject) => {
    const open = indexedDB.open('ky-calendar-keyring', 1); // openKeyringStore's
    open.onupgradeneeded = () => open.transaction?.abort(); // gone since it was read: nothing may be created here
    open.onsuccess = () => resolve(open.result);
    open.onerror = () => reject(open.error);
  });
  const channel = typeof BroadcastChannel === 'undefined' ? null : new BroadcastChannel(channelName);
  await new Promise<void>((resolve, reject) => {
    const tx = db.transaction('kek', 'readwrite');
    const keys = tx.objectStore('kek');
    const now: IDBRequest<CachedKek | undefined> = keys.get('current');
    now.onsuccess = () => {
      const found = now.result;
      const same = !!found && found.cachedAt === kept.cachedAt && found.keyring_version === kept.keyring_version && found.key_version === kept.key_version;
      if (!same) return;
      wipeOtherTabs(0, channel);
      keys.delete('current');
    };
    tx.oncomplete = () => resolve();
    tx.onerror = tx.onabort = () => reject(tx.error);
  }).finally(() => { db.close(); channel?.close(); });
}

/** What a write sends beside its method and path. */
export type SignedMethod = 'POST' | 'PUT' | 'PATCH' | 'DELETE';
export type SignedWrite = { body?: string; query?: string; ifMatch?: string; ifNoneMatch?: string };

// A single document owns the Wasm instance. Aborting its lifetime also fences
// pending fetches and late crypto results before another account can use them.
export class CalendarSession {
  identity?: AccountIdentity;
  readonly store = openKeyringStore('calendar');
  readonly lifetime = new AbortController();
  /** The Krotri Mail cell of the user's organization: mail to and from people outside is sealed for it. */
  mailCell?: string;
  /** The server takes new shares of the user's own calendars, as its settings say. */
  sharing = false;
  /** The key this sign-in delivered, where only the one this browser keeps opens the account's copy (storeKeyAgain). */
  fresh?: CachedKek;
  private readonly channel = typeof BroadcastChannel === 'undefined' ? null : new BroadcastChannel(channelName);
  private readonly initialEpoch: number | null;
  private checkedAt = 0;
  private session?: Session;
  private cached?: CachedKek;
  private kept = true;
  private pending?: Promise<void>;
  private readonly timer: ReturnType<typeof setInterval>;

  constructor(private readonly locked: () => void) {
    this.initialEpoch = epoch(); // null in a browser where nobody signed out yet; reading it writes nothing
    const options = { signal: this.lifetime.signal };
    this.channel?.addEventListener('message', e => {
      if (e.data?.type === 'wipe') this.lock();
    }, options);
    window.addEventListener('storage', e => {
      if (e.storageArea === localStorage && (e.key === null || e.key === epochKey)) this.lock();
    }, options);
    window.addEventListener('focus', this.wake, options);
    document.addEventListener('visibilitychange', this.wake, options);
    window.addEventListener('pagehide', () => this.lock(), options);
    window.addEventListener('ky-calendar-session-revoked', () => { void this.revoke(); }, options);
    window.addEventListener('ky-calendar-session-restored', () => this.lock(), options);
    this.timer = setInterval(this.wake, maxAge);
  }

  private wake = () => {
    if (!document.hidden && this.session) void this.guard(true).catch(() => {});
  };

  close() {
    if (this.lifetime.signal.aborted) return;
    this.lifetime.abort();
    clearInterval(this.timer);
    this.channel?.close();
    this.cached = undefined;
    this.fresh = undefined;
    this.identity = undefined;
    this.session = undefined;
    wipeCalendarAccount();
  }

  private lock() {
    if (this.lifetime.signal.aborted) return;
    this.close();
    this.locked();
  }

  /** What the server's word on the sign-in means here. After a restore of KyIdentity only this tab locks: the key in the
   * browser may be the last one that opens the account's copy. Each other tab asks for itself. */
  private async signInOver(error: unknown) {
    if (error instanceof SessionRestored) this.lock();
    if (error instanceof KeyringError && error.code === 'binding_expired') await this.revoke();
  }

  // Sign-out must clear the shared key even from a tab that already locked itself.
  async revoke() {
    wipeOtherTabs(this.initialEpoch ?? 0, this.channel, this.kept);
    this.lock();
    // A one-time seed that stays opens nothing: what it was for went with the page.
    await Promise.allSettled([deleteKey(this.store), this.store.purgeSeeds(Number.MAX_SAFE_INTEGER)]);
  }

  // Recheck on both sides of the IndexedDB transaction: a concurrent sign-out
  // can overtake a handoff while WebCrypto is importing its KEK.
  handoffStore() {
    return { ...this.store, putKek: async (key: CachedKek) => {
      this.checkEpoch();
      await this.store.putKek(key);
      try { this.checkEpoch(); } catch (error) {
        await deleteKey(this.store);
        throw error;
      }
    } };
  }

  private checkEpoch() {
    this.lifetime.signal.throwIfAborted();
    try {
      if (epoch() === this.initialEpoch) return;
    } catch { /* An unreadable epoch cannot authorize a key operation. */ }
    this.lock();
    throw new Error('Calendar locked.');
  }

  async start(accountID: string) {
    this.checkEpoch();
    const session = await liveCalendarSession().catch(async error => {
      await this.signInOver(error);
      throw error;
    });
    this.checkEpoch();
    if (session.accountID !== accountID) {
      await this.revoke();
      throw new Error('Calendar account changed.');
    }
    this.session = session;
    this.checkedAt = Date.now();
    return session;
  }

  /** With kept false the key is in this page's memory only, and the browser's store says nothing about it. */
  use(kek: CachedKek, kept = true) { this.checkEpoch(); this.cached = kek; this.kept = kept; keepGrantMarks(kept); }

  /** Stores the account's copy again under `fresh` and goes on with that key (storeKeyAgain). */
  async storeAgain() {
    this.checkEpoch();
    if (!this.session || !this.cached || !this.fresh) throw new Error('Calendar locked.');
    const fresh = this.fresh;
    const outcome = await storeKeyAgain(this.session.orgID, this.cached, fresh, this);
    if (outcome === 'stored') {
      this.use(fresh);
      this.fresh = undefined;
    }
    return outcome;
  }

  private async refresh() {
    this.checkedAt = 0;
    try {
      const now = await liveCalendarSession();
      this.checkEpoch();
      if (now.accountID !== this.session?.accountID || now.orgID !== this.session.orgID || now.subject !== this.session.subject) {
        await this.revoke();
        throw new Error('Calendar session changed.');
      }
      // The same person signed in again, maybe in another tab: lock only this stale tab.
      // A global revoke here would wipe the key that fresh tab just stored.
      if (now.proofBinding !== this.session.proofBinding) {
        this.lock();
        throw new Error('Calendar session changed.');
      }
      this.checkedAt = Date.now();
    } catch (error) {
      await this.signInOver(error);
      throw error;
    }
  }

  async personalCollectionRequest(id: string, name: string, component: string, feed = false) {
    await this.guard(true);
    if (!this.session) throw new Error('Calendar locked.');
    return calendarCrypto.createPersonalCalendar({ id, name, component, binding: this.session.proofBinding, feed });
  }

  async confirmRequest(request: object) {
    await this.guard(true);
    if (!this.session) throw new Error('Calendar locked.');
    return calendarCrypto.confirmContact({ ...request, Binding: this.session.proofBinding });
  }

  async shareRequest(request: object) {
    await this.guard(true);
    if (!this.session) throw new Error('Calendar locked.');
    return calendarCrypto.shareCalendar({ ...request, Binding: this.session.proofBinding });
  }

  async accessRequest(request: object) {
    await this.guard(true);
    if (!this.session) throw new Error('Calendar locked.');
    return calendarCrypto.changeAccess({ ...request, Binding: this.session.proofBinding });
  }

  /** An operation on an event with guests. The ones that only read don't ask for the session again. */
  async guestRequest(op: GuestOperation, snapshot: object, item: object, request: object) {
    await this.guard(op !== 'openInboxItem' && op !== 'guestPeople');
    if (!this.session) throw new Error('Calendar locked.');
    return calendarCrypto.guests(op, snapshot, item, { ...request, Binding: this.session.proofBinding, ...(this.mailCell ? { Cell: this.mailCell } : {}) });
  }

  /** A device proof of one whole write, of a sealed object, its calendar's name, an inbox message or an outside calendar: `path` decoded,
   * as the server reads it, and the rest exactly as it is sent. */
  async writeProof(method: SignedMethod, path: string, { body = '', query = '', ifMatch = '', ifNoneMatch = '' }: SignedWrite = {}) {
    await this.guard(true);
    if (!this.session) throw new Error('Calendar locked.');
    return calendarCrypto.writeProof({ Method: method, Path: path, Query: query, IfMatch: ifMatch, IfNoneMatch: ifNoneMatch,
      Binding: this.session.proofBinding }, body);
  }

  async guard(force = false) {
    this.checkEpoch();
    if (!this.session || !this.cached) throw new Error('Calendar locked.');
    if (this.kept) {
      const known = [this.cached, this.fresh]; // storeAgain may put the one in the other's place meanwhile
      let stored: CachedKek | null | undefined;
      try { stored = await loadCachedKek(this.store, this.cached.scope); }
      catch { await this.revoke(); throw new Error('Calendar storage unavailable.'); }
      this.checkEpoch();
      if (!stored) {
        await this.revoke();
        throw new Error('Calendar key changed.');
      }
      // Another tab stored a newer key of the same account. It stays: a revoke here would wipe it.
      if (!known.some(key => key && stored.keyring_version === key.keyring_version && stored.key_version === key.key_version)) {
        this.lock();
        throw new Error('Calendar key changed.');
      }
    }
    const age = Date.now() - this.checkedAt;
    if (this.pending || force || age < 0 || age >= maxAge) {
      this.pending ??= this.refresh().finally(() => { this.pending = undefined; });
      await this.pending;
    }
    this.checkEpoch();
  }
}
