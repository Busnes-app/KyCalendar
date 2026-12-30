import { afterEach, beforeEach, expect, it, vi } from 'vitest';
import { calendarCrypto } from './calendarWasm';
import { sawGrant } from './grantMarks';

vi.mock('virtual:calendar-wasm', () => ({ url: '/calendar.wasm', pin: 'pin' }));
vi.mock('./assetPin', () => ({ checkedWasm: async (bytes: ArrayBuffer) => bytes }));

// Every binding keeps the calendar it was handed, wherever its request holds it.
const handed: { op: string; seen: unknown }[] = [];
const wasm = new Proxy({}, { get: (_t, op: string) => op === 'then' ? undefined : (...inputs: Uint8Array[]) => {
  const request = JSON.parse(new TextDecoder().decode(inputs[0])) as Record<string, { SeenGrant?: string }> & { SeenGrant?: string };
  handed.push({ op, seen: (request.Calendar ?? request.Shared ?? request).SeenGrant });
  return {};
} });
beforeEach(() => {
  vi.stubGlobal('fetch', vi.fn(async () => new Response(new Uint8Array([0]))));
  vi.stubGlobal('Go', class { importObject = {}; async run() { (globalThis as { calendarWasm?: unknown }).calendarWasm = wasm; } });
  vi.spyOn(WebAssembly, 'instantiate').mockResolvedValue({ instance: {} } as never);
});
afterEach(() => { vi.unstubAllGlobals(); vi.restoreAllMocks(); localStorage.clear(); handed.length = 0; });

const hash = (c: string) => c.repeat(43) + '=';

it('hands the newest grant record seen to everything that opens or signs in a calendar, whenever it was opened', async () => {
  const snapshot = { ID: 'cal', Grants: ['AQ=='] };
  const item = { uid: 'a' };
  const uses: Record<string, () => Promise<unknown>> = {
    readPersonalItem: () => calendarCrypto.readPersonalItem(snapshot, item),
    writePersonalItem: () => calendarCrypto.writePersonalItem(snapshot, item, {}),
    newPersonalEvent: () => calendarCrypto.newPersonalEvent(snapshot, item, {}),
    editPersonalEvent: () => calendarCrypto.editPersonalEvent(snapshot, item, {}),
    deletePersonalOccurrence: () => calendarCrypto.deletePersonalOccurrence(snapshot, item, ''),
    newPersonalTask: () => calendarCrypto.newPersonalTask(snapshot, item, {}),
    editPersonalTask: () => calendarCrypto.editPersonalTask(snapshot, item, {}),
    saveGuests: () => calendarCrypto.guests('saveGuests', snapshot, item, {}),
    sealPersonalMetadata: () => calendarCrypto.sealPersonalMetadata(snapshot, 'Work'),
    sealImportedObject: () => calendarCrypto.sealImportedObject(snapshot, item, ''),
    exportItem: () => calendarCrypto.exportItem(snapshot, item),
    personalMetadata: () => calendarCrypto.personalMetadata(snapshot),
    sharedMetadata: () => calendarCrypto.sharedMetadata(snapshot),
    grantHead: () => calendarCrypto.grantHead(snapshot),
    newSharedOwner: () => calendarCrypto.newSharedOwner(snapshot),
    confirmContact: () => calendarCrypto.confirmContact({ Shared: snapshot }),
    shareCalendar: () => calendarCrypto.shareCalendar({ Calendar: snapshot }),
    changeAccess: () => calendarCrypto.changeAccess({ Calendar: snapshot }),
    calendarMembers: () => calendarCrypto.calendarMembers({ Calendar: snapshot }),
  };
  for (const [sequence, seen] of [[0, ''], [1, hash('A')], [2, hash('B')]] as const) {
    if (seen) sawGrant('cal', { sequence, hash: seen });
    handed.length = 0;
    for (const use of Object.values(uses)) await use();
    expect(handed).toEqual(Object.keys(uses).map((op) => ({ op, seen })));
  }
  // What the page keeps of the calendar isn't touched, and another calendar has no mark of this one's.
  expect(snapshot).toEqual({ ID: 'cal', Grants: ['AQ=='] });
  handed.length = 0;
  await calendarCrypto.personalMetadata({ ID: 'other' });
  await calendarCrypto.confirmContact({ Account: 'usr_bob' });
  expect(handed.map((h) => h.seen)).toEqual(['', undefined]);
});

it('takes in a record seen while the module was still loading', async () => {
  const opening = calendarCrypto.personalMetadata({ ID: 'late' });
  sawGrant('late', { sequence: 1, hash: hash('A') });
  await opening;
  expect(handed).toEqual([{ op: 'personalMetadata', seen: hash('A') }]);
});
