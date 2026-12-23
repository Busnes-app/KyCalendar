// One visit of one person to the hosted KyCalendar, in Chromium, through the shipped web apps:
// KyIdentity's sign-in and keyring pages, then Calendar with its own WebAssembly.
//
//   node calendar.mjs < visit.json
//
// visit: {origin, issuer, username, password, passkey: {id, key, count}, spki, profile, steps: [...]}, a step
// one of {do: "create", title, start, end}, {do: "see", title}, {do: "miss", title}, {do: "delete", title}.
// Secrets come on stdin only. The profile under /profile keeps the browser's keys between visits.
import { chromium } from 'playwright-core';

const visit = JSON.parse(await new Response(process.stdin).text());
const secrets = [visit.password, visit.passkey.key];
const clean = (s) => secrets.reduce((t, x) => t.replaceAll(x, '<secret>'), String(s))
  .replace(/KYR1-[A-Z0-9-]+/gi, 'KYR1-<kit>')
  .replace(/([#?&](?:kh|code|state|nonce|token|interaction|keyring_pk|code_challenge)=)[^&#\s"']+/gi, '$1<cut>');
const log = [];
const note = (line) => { log.push(clean(line).slice(0, 400)); if (log.length > 200) log.shift(); };

const ctx = await chromium.launchPersistentContext('/profile/' + visit.profile, {
  viewport: { width: 1280, height: 900 }, locale: 'en-GB', timezoneId: 'UTC', serviceWorkers: 'allow',
  // Only the run's own certificate is accepted, by its key.
  args: ['--ignore-certificate-errors-spki-list=' + visit.spki],
});
const page = ctx.pages()[0] ?? await ctx.newPage();
page.on('console', (m) => note(`console ${m.type()}: ${m.text()}`));
page.on('pageerror', (e) => note(`page error: ${e.message}`));
page.on('requestfailed', (r) => note(`request failed: ${r.method()} ${r.url()} ${r.failure()?.errorText}`));
page.on('response', (r) => { if (r.status() >= 400) note(`answer ${r.status()}: ${r.request().method()} ${r.url()}`); });
page.on('dialog', (d) => { note(`dialog: ${d.message()}`); void d.accept(); });

const cdp = await ctx.newCDPSession(page);
await cdp.send('WebAuthn.enable', { enableUI: false });
const { authenticatorId } = await cdp.send('WebAuthn.addVirtualAuthenticator', { options: {
  protocol: 'ctap2', transport: 'internal', hasResidentKey: true, hasUserVerification: true, isUserVerified: true, automaticPresenceSimulation: true } });
await cdp.send('WebAuthn.addCredential', { authenticatorId, credential: {
  credentialId: visit.passkey.id, isResidentCredential: false, rpId: new URL(visit.issuer).hostname, privateKey: visit.passkey.key, signCount: visit.passkey.count } });

const where = () => { const u = new URL(page.url()); return u.host + u.pathname; };
const shown = (l) => l.first().isVisible().catch(() => false);

/** What a person sees now, for an error that names the missing control. */
async function onPage() {
  const list = async (role) => (await page.getByRole(role).filter({ visible: true }).evaluateAll((els) =>
    els.map((e) => (e.getAttribute('aria-label') || e.textContent || '').trim()).filter(Boolean)).catch(() => [])).slice(0, 25).join(' | ');
  return clean(`on ${where()}; headings: ${await list('heading')}; alerts: ${await list('alert')}; buttons: ${await list('button')}`);
}

/** The control with this role and name, or an error that says it isn't there. */
async function control(scope, role, name, exact = true) {
  const l = scope.getByRole(role, { name, exact }).filter({ visible: true }).first();
  await l.waitFor({ timeout: 20_000 }).catch(async () => { throw new Error(`${role} "${name}" not found ${await onPage()}`); });
  return l;
}
async function field(scope, label) {
  const l = scope.getByLabel(label, { exact: true }).filter({ visible: true }).first();
  await l.waitFor({ timeout: 20_000 }).catch(async () => { throw new Error(`field "${label}" not found ${await onPage()}`); });
  return l;
}

/** Goes on through the sign-in and keyring pages, pressing what a person presses, until Calendar is open. */
async function open() {
  await page.goto(visit.origin + '/', { waitUntil: 'domcontentloaded' });
  const id = new URL(visit.issuer).host;
  const button = (name) => page.getByRole('button', { name }).filter({ visible: true, hasNotText: '…' });
  const press = async (name) => {
    const b = button(name).first();
    if (!(await shown(b)) || !(await b.isEnabled().catch(() => false))) return false;
    note(`press "${(await b.textContent().catch(() => ''))?.trim()}" on ${where()}`);
    await b.click({ timeout: 5_000 }).catch(() => {});
    return true;
  };
  const end = Date.now() + 180_000;
  let failing = 0; // since when the page has shown an error
  while (Date.now() < end) {
    await page.waitForTimeout(400);
    const alert = page.getByRole('alert').filter({ visible: true, hasText: /\S/ });
    failing = (await shown(alert)) ? failing || Date.now() : 0;
    if (failing && Date.now() - failing > 15_000) throw new Error(`the page shows an error ${await onPage()}`);
    if (page.url().startsWith(visit.origin)) {
      if (await shown(button('New event'))) return;
      await press(/^Unlock with /);
      continue;
    }
    if (new URL(page.url()).host !== id) continue;
    const prompt = page.getByRole('dialog').filter({ visible: true });
    if (await shown(prompt.getByLabel('Password'))) { // "Confirm it's you"
      await prompt.getByLabel('Password').fill(visit.password).catch(() => {});
      await prompt.getByRole('button', { name: 'Continue', exact: true }).click({ timeout: 5_000 }).catch(() => {});
      continue;
    }
    const password = page.getByLabel('Password', { exact: true });
    if (await shown(password) && await shown(button('Sign in')) && !(await password.inputValue().catch(() => ''))) {
      await page.getByLabel('Username', { exact: true }).fill(visit.username).catch(() => {});
      await password.fill(visit.password).catch(() => {});
      await press('Sign in');
      continue;
    }
    const confirm = page.getByLabel('Confirm Emergency Kit');
    if (await shown(confirm)) {
      const kit = (await page.locator('code').first().textContent({ timeout: 1_000 }).catch(() => ''))?.trim() ?? '';
      if (!/^KYR1-/.test(kit)) continue; // the page has moved on, or is not ready
      if (!secrets.includes(kit)) secrets.push(kit);
      await confirm.fill(kit, { timeout: 5_000 }).catch(() => {});
      await press(/^Save keyring/);
      continue;
    }
    await press('Continue with passkey') || await press('Set up suite keyring') || await press(/^Enable encryption for /);
  }
  throw new Error(`Calendar did not open within 3 minutes: ${await onPage()}`);
}

/** The event's button in the month view, this month or the next, or null. */
async function event(title) {
  await (await control(page, 'button', /^month( view)?$/i)).click();
  const today = page.getByRole('button', { name: /^(today|this month)$/i }).filter({ visible: true }).first();
  if (await today.isEnabled().catch(() => false)) await today.click();
  const b = page.getByRole('button', { name: title }).filter({ visible: true }).first();
  for (const move of [null, /^next/i]) { // two days ahead may be next month
    if (move) await (await control(page, 'button', move)).click();
    if (await b.waitFor({ timeout: 8_000 }).then(() => true, () => false)) return b;
  }
  return null;
}

const steps = {
  async create({ title, start, end }) {
    await (await control(page, 'button', 'New event')).click();
    const form = await control(page, 'dialog', 'New event');
    await (await field(form, 'Title')).fill(title);
    await (await field(form, 'Start')).fill(start);
    await (await field(form, 'End')).fill(end);
    await (await control(form, 'button', 'Save')).click();
    await form.waitFor({ state: 'hidden', timeout: 20_000 }).catch(async () => { throw new Error(`the event was not saved ${await onPage()}`); });
  },
  async see({ title }) { if (!(await event(title))) throw new Error(`event "${title}" not found ${await onPage()}`); },
  async miss({ title }) { if (await event(title)) throw new Error(`event "${title}" is shown and must not be`); },
  async delete({ title }) {
    const b = await event(title);
    if (!b) throw new Error(`event "${title}" not found ${await onPage()}`);
    await b.click();
    const form = await control(page, 'dialog', 'Edit event');
    await (await control(form, 'button', 'Delete')).click();
    await form.waitFor({ state: 'hidden', timeout: 20_000 }).catch(async () => { throw new Error(`the event was not deleted ${await onPage()}`); });
  },
};

try {
  await open();
  for (const step of visit.steps) {
    await steps[step.do](step);
    console.log(`${visit.username}: ${step.do} "${step.title}" ok`);
  }
} catch (e) {
  process.exitCode = 1;
  console.log(clean(`FAILED for ${visit.username}: ${e.message}`));
  console.log(log.join('\n'));
  // No Emergency Kit, password or typed text in the picture.
  await page.evaluate(() => { for (const x of document.querySelectorAll('input, textarea, code')) x.style.visibility = 'hidden'; })
    .then(() => page.screenshot({ path: `/out/${visit.username.replace(/\W/g, '_')}-${Date.now()}.png` }))
    .catch((x) => console.log('no screenshot: ' + clean(x.message)));
} finally {
  await ctx.close();
}
