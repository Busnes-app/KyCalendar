// unregister() does not release the current document's controller. A new document
// must check its own controller and registrations before handling any keys.
const cleanupAttempt = 'kycalendar-worker-cleanup';

export async function assertWorkerFree(): Promise<void> {
  if (!('serviceWorker' in navigator)) return;
  const workers = navigator.serviceWorker;
  try {
    if ((await workers.getRegistrations()).length === 0 && workers.controller === null) return;
  } catch {
    // An inaccessible registration list cannot establish the unlock precondition.
  }
  stripHandoff();
  throw new Error('Clear site data and reload to unlock.');
}

function stripHandoff() {
  if (/^#(?:.*&)?kh=/.test(location.hash)) history.replaceState(history.state, '', location.pathname + location.search);
}

async function clearWorkerCaches() {
  if (!('caches' in window)) return;
  await Promise.all((await caches.keys()).map(key => caches.delete(key)));
  if ((await caches.keys()).length) throw new Error('Calendar worker caches are still present.');
}

export async function prepareHostedDocument(): Promise<'ready' | 'navigating' | 'blocked'> {
  try {
    if (!('serviceWorker' in navigator)) return 'ready';
    const workers = navigator.serviceWorker;
    const registrations = await workers.getRegistrations();
    if (!registrations.length && workers.controller === null) {
      if (sessionStorage.getItem(cleanupAttempt)) {
        await clearWorkerCaches();
        sessionStorage.removeItem(cleanupAttempt);
      }
      return 'ready';
    }
    stripHandoff();
    if (sessionStorage.getItem(cleanupAttempt)) return 'blocked';
    sessionStorage.setItem(cleanupAttempt, '1');
    await Promise.all(registrations.map(registration => registration.unregister()));
    await clearWorkerCaches();
    // reload performs a top-level navigation even on a hash-routed view.
    location.reload();
    return 'navigating';
  } catch {
    stripHandoff();
    return 'blocked';
  }
}
