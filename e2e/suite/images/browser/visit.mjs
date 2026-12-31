// One visit of one person to a hosted app, in Chromium, through the shipped web apps: KyIdentity's
// sign-in and keyring pages, then the app with its own WebAssembly.
//
//   node visit.mjs < visit.json
//
// visit: {origin, ready, issuer, username, password, passkey: {id, key, count}, spki, profile, steps: [...]}.
// ready is the button that shows the app is open. The steps are below, by app.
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

// Every window has the person's passkey: an app may confirm an action in a second one. Each has an
// authenticator of its own, so each counts on from a higher number than the one before.
let used = visit.passkey.count;
async function passkey(p) {
  const cdp = await ctx.newCDPSession(p);
  await cdp.send('WebAuthn.enable', { enableUI: false });
  const { authenticatorId } = await cdp.send('WebAuthn.addVirtualAuthenticator', { options: {
    protocol: 'ctap2', transport: 'internal', hasResidentKey: true, hasUserVerification: true, isUserVerified: true, automaticPresenceSimulation: true } });
  const signCount = used;
  used += 20;
  await cdp.send('WebAuthn.addCredential', { authenticatorId, credential: {
    credentialId: visit.passkey.id, isResidentCredential: false, rpId: new URL(visit.issuer).hostname, privateKey: visit.passkey.key, signCount } });
}
await passkey(page);
ctx.on('page', (p) => {
  note(`second window ${p.url()}`);
  p.on('console', (m) => note(`console ${m.type()} (second window): ${m.text()}`));
  passkey(p).catch((e) => note(`no passkey in the second window: ${e.message}`));
});

const where = (p = page) => { const u = new URL(p.url()); return u.host + u.pathname; };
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

const button = (p, name) => p.getByRole('button', { name }).filter({ visible: true, hasNotText: '…' });
async function press(p, name) {
  const b = button(p, name).first();
  if (!(await shown(b)) || !(await b.isEnabled().catch(() => false))) return false;
  note(`press "${(await b.textContent().catch(() => ''))?.trim()}" on ${where(p)}`);
  await b.click({ timeout: 5_000 }).catch(() => {});
  return true;
}

/** One step on a page of KyIdentity, as a person takes it: sign in, confirm, or set up the keyring. */
async function identity(p) {
  const prompt = p.getByRole('dialog').filter({ visible: true });
  if (await shown(prompt.getByLabel('Password'))) { // "Confirm it's you"
    await prompt.getByLabel('Password').fill(visit.password).catch(() => {});
    await prompt.getByRole('button', { name: 'Continue', exact: true }).click({ timeout: 5_000 }).catch(() => {});
    return;
  }
  const password = p.getByLabel('Password', { exact: true });
  if (await shown(password) && await shown(button(p, 'Sign in')) && !(await password.inputValue().catch(() => ''))) {
    const username = p.getByLabel('Username', { exact: true });
    if (await username.isEditable().catch(() => false)) await username.fill(visit.username).catch(() => {});
    await password.fill(visit.password).catch(() => {});
    await press(p, 'Sign in');
    return;
  }
  const confirm = p.getByLabel('Confirm Emergency Kit');
  if (await shown(confirm)) {
    const kit = (await p.locator('code').first().textContent({ timeout: 1_000 }).catch(() => ''))?.trim() ?? '';
    if (!/^KYR1-/.test(kit)) return; // the page has moved on, or is not ready
    if (!secrets.includes(kit)) secrets.push(kit);
    await confirm.fill(kit, { timeout: 5_000 }).catch(() => {});
    await press(p, 'Finish & continue');
    return;
  }
  await press(p, 'Continue with passkey') || await press(p, 'Set up encryption') || await press(p, /^Enable encryption for /);
}

/** Does what KyIdentity and the app ask on the way until done() is true. */
async function until(done, what) {
  const id = new URL(visit.issuer).host;
  const end = Date.now() + 180_000;
  let failing = 0; // since when the page has shown an error
  while (Date.now() < end) {
    await page.waitForTimeout(400);
    // Drive asks this on a browser that opens a workspace for the first time.
    const first = page.getByRole('alert', { name: 'Nothing earlier to compare with' });
    if (await shown(first)) { await first.getByRole('button', { name: 'Open', exact: true }).click({ timeout: 5_000 }).catch(() => {}); continue; }
    if (await shown(page.getByText('Your new encrypted workspace is ready')) && await press(page, 'Start')) continue;
    const alert = page.getByRole('alert').filter({ visible: true, hasText: /\S/ });
    failing = (await shown(alert)) ? failing || Date.now() : 0;
    if (failing && Date.now() - failing > 15_000) throw new Error(`the page shows an error ${await onPage()}`);
    if (await done()) return;
    let busy = false;
    for (const p of ctx.pages()) {
      if (p.isClosed() || new URL(p.url()).host !== id) continue;
      await identity(p).catch(() => {});
      busy = true;
    }
    if (busy || !page.url().startsWith(visit.origin)) continue;
    await press(page, /^Unlock with /) || await press(page, /^Continue to /) || await press(page, 'Finish setup');
  }
  throw new Error(`${what} within 3 minutes: ${await onPage()}`);
}

async function open() {
  await page.goto(visit.origin + '/', { waitUntil: 'domcontentloaded' });
  await until(async () => page.url().startsWith(visit.origin) && !(await shown(page.getByRole('dialog').filter({ visible: true }))) && await shown(button(page, visit.ready)), 'the app did not open');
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

/** Mail: a new message, written and not sent. */
async function compose(to, title, text) {
  await (await control(page, 'button', 'New email')).click();
  const form = await control(page, 'dialog', 'New message');
  await (await field(form, 'To recipients')).fill(to);
  await page.keyboard.press('Enter');
  await form.getByPlaceholder('Subject').fill(title);
  await form.locator('.ql-editor').click();
  await page.keyboard.type(text);
  return form;
}

/** Mail: the message with this subject in a folder, or null. */
async function message(folder, title, wait = 90_000) {
  const name = new RegExp(`^${folder}\\b`);
  if (!(await shown(page.getByRole('heading', { name: folder, exact: true })))) {
    const entry = ['link', 'button', 'treeitem', 'tab', 'option'].map((role) => page.getByRole(role, { name })).reduce((a, b) => a.or(b)).filter({ visible: true }).first();
    await entry.waitFor({ timeout: 20_000 }).catch(async () => { throw new Error(`folder "${folder}" not found ${await onPage()}`); });
    await entry.click();
    await page.getByRole('heading', { name: folder, exact: true }).first().waitFor({ timeout: 20_000 }).catch(async () => { throw new Error(`folder "${folder}" did not open ${await onPage()}`); });
  }
  const row = page.getByRole('button').filter({ visible: true, hasText: title }).first();
  for (const end = Date.now() + wait; Date.now() < end;) {
    if (await row.waitFor({ timeout: 3_000 }).then(() => true, () => false)) return row;
    await press(page, 'Refresh inbox');
  }
  return null;
}

/** Waits until the text is shown on the page or in a frame of it. */
async function inFrames(text, what) {
  for (const end = Date.now() + 20_000; Date.now() < end; await page.waitForTimeout(500)) {
    for (const f of page.frames()) {
      const l = f.getByText(text).filter({ visible: true });
      for (let i = await l.count().catch(() => 0); i-- > 0;) {
        if (!(await l.nth(i).evaluate((e) => !!e.closest('button, tr[role], [role="button"]')).catch(() => true))) return; // not the list's preview
      }
    }
  }
  throw new Error(`${what} is not shown ${await onPage()}`);
}

async function reload() {
  await page.reload({ waitUntil: 'domcontentloaded' });
  await until(async () => shown(button(page, visit.ready)), 'the app did not open again');
}
const file = (title) => page.getByRole('button', { name: title, exact: true }).filter({ visible: true }).first();
/** Drive: the bytes that a click saves. */
async function saved(p, click) {
  const [download] = await Promise.all([p.waitForEvent('download', { timeout: 60_000 }), click()]);
  const parts = [];
  for await (const part of await download.createReadStream()) parts.push(part);
  return { name: download.suggestedFilename(), text: Buffer.concat(parts).toString() };
}
/** Drive: a browser without an account opens the public link: the file it saves, or null when the link has ended. */
async function stranger() {
  const other = await chromium.launch({ args: ['--ignore-certificate-errors-spki-list=' + visit.spki] });
  try {
    const p = await other.newPage();
    await p.goto(link);
    const get = p.getByRole('button', { name: 'Download', exact: true });
    const ended = p.getByText('This link is not available.');
    await get.or(ended).first().waitFor({ timeout: 30_000 }).catch(() => { throw new Error('the public link shows neither a file nor that it has ended'); });
    return (await shown(ended)) ? null : await saved(p, () => get.click());
  } finally { await other.close(); }
}
let link = ''; // Drive's public link; its last part is the file's key

const steps = {
  // Drive, which opens on the person's own "My files"
  async upload({ title, text }) {
    await page.getByLabel('Choose files to upload').setInputFiles({ name: title, mimeType: 'text/plain', buffer: Buffer.from(text) });
    await file(title).waitFor({ timeout: 60_000 }).catch(async () => { throw new Error(`the file was not uploaded ${await onPage()}`); });
    await page.getByText('Still saving. Keep this page open until it finishes.').waitFor({ state: 'hidden', timeout: 60_000 });
  },
  // fetch loads the app anew, finds the file by its name and compares what a click saves.
  async fetch({ title, text }) {
    await reload();
    await file(title).waitFor({ timeout: 30_000 }).catch(async () => { throw new Error(`file "${title}" not found ${await onPage()}`); });
    const got = await saved(page, () => file(title).click());
    if (got.name !== title || got.text !== text) throw new Error(`file "${title}" came back as "${got.name}", ${got.text.length} bytes, not as it was uploaded`);
  },
  async without({ title }) {
    await reload();
    await page.getByText('No files here yet').or(page.getByRole('table')).first().waitFor({ timeout: 30_000 });
    if (await shown(file(title))) throw new Error(`file "${title}" is shown and must not be`);
  },
  // share makes a public link, confirming at KyIdentity when Drive asks.
  async share({ title }) {
    for (const again of [false, true]) {
      await (await control(page, 'button', `Actions for ${title}`)).click();
      await (await control(page, 'menuitem', 'Public link')).click();
      const form = await control(page, 'dialog', `Public link to ${title}`);
      await (await control(form, 'button', 'Create link')).click();
      const made = form.getByLabel('Public link', { exact: true });
      const confirm = page.getByRole('dialog', { name: "Confirm it's you" }).getByRole('button', { name: /^Continue to / });
      await made.or(confirm).first().waitFor({ timeout: 60_000 }).catch(async () => { throw new Error(`no public link ${await onPage()}`); });
      if (await shown(made)) {
        link = await made.inputValue();
        secrets.push(link, link.slice(link.indexOf('#') + 1));
        await (await control(form, 'button', 'Done')).click();
        return;
      }
      if (again) throw new Error('Drive asks for a confirmation again right after one');
      await confirm.click();
      await page.waitForURL((u) => u.href.startsWith(visit.issuer), { timeout: 30_000 });
      await until(async () => page.url().startsWith(visit.origin) && await shown(button(page, visit.ready)), 'the app did not open after the confirmation');
    }
  },
  async linked({ title, text }) {
    const got = await stranger();
    if (got?.name !== title || got.text !== text) throw new Error(got ? `the public link gave "${got.name}", ${got.text.length} bytes` : 'the public link does not open');
  },
  async unshare() {
    await page.goto(visit.origin + '/#/settings/files');
    const links = await control(page, 'table', 'Public links');
    await (await control(links, 'button', 'Revoke')).click();
    await (await control(page, 'button', 'Revoke link')).click();
    await links.getByText('Revoked by you').waitFor({ timeout: 20_000 }).catch(async () => { throw new Error(`the link was not revoked ${await onPage()}`); });
  },
  async unlinked() { if (await stranger()) throw new Error('the public link still gives the file after it was revoked'); },
  // Calendar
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
  // again signs out at KyIdentity, waits until the app has been told, and signs in to it with the cookies left.
  async again() {
    const session = async () => (await ctx.cookies(visit.origin)).find((c) => c.name === 'ky_session')?.value;
    const old = await session();
    await page.goto(visit.issuer + '/', { waitUntil: 'domcontentloaded' });
    const status = await page.evaluate(async () => {
      const { csrfToken } = await (await fetch('/api/auth/csrf')).json();
      return (await fetch('/api/auth/logout', { method: 'POST', headers: { 'X-CSRF-Token': csrfToken } })).status;
    });
    if (status >= 300) throw new Error(`KyIdentity's sign-out answered ${status}`);
    await page.goto(visit.origin + '/healthz');
    for (const end = Date.now() + 60_000; ; await page.waitForTimeout(1_000)) {
      // Without this answer's cookies: the page has to get its token by itself.
      const me = await page.evaluate(async () => (await (await fetch('/api/calendars')).json()).code);
      if (me === 'session_revoked') break;
      if (Date.now() > end) throw new Error(`the app was not told of the sign-out: ${me}`);
    }
    if (!old || (await session()) !== old) throw new Error('the ended session left no cookie: this step shows nothing');
    await open();
    if ((await session()) === old) throw new Error('the app opened without a new sign-in');
  },
  // Mail
  async write({ to, title, text }) {
    const form = await compose(to, title, text);
    await (await control(form, 'button', 'Send')).click();
    await form.waitFor({ state: 'hidden', timeout: 30_000 }).catch(async () => { throw new Error(`the message was not sent ${await onPage()}`); });
  },
  // attempt presses Send and says whether the message went out or Mail refused it, and with what words.
  async attempt({ to, title, text }) {
    const form = await compose(to, title, text);
    await (await control(form, 'button', 'Send')).click();
    const refusal = form.getByRole('alert').filter({ visible: true, hasText: /\S/ }).first();
    const outcome = await Promise.race([form.waitFor({ state: 'hidden', timeout: 30_000 }).then(() => 'SENT'), refusal.waitFor({ timeout: 30_000 }).then(async () => 'REFUSED: ' + clean(await refusal.innerText()).replace(/\s+/g, ' '))])
      .catch(async () => { throw new Error(`neither sent nor refused ${await onPage()}`); });
    console.log(`${visit.username}: attempt "${title}" ${outcome}`);
    if (outcome !== 'SENT') { await page.reload({ waitUntil: 'domcontentloaded' }); await until(async () => shown(button(page, visit.ready)), 'the app did not open again'); }
  },
  // read finds a message by its subject, with the lock, opens it and reads the text, then once more
  // after a reload.
  async read({ title, text, folder }) {
    const since = Date.now();
    for (const again of [false, true]) {
      if (again) { await page.reload({ waitUntil: 'domcontentloaded' }); await until(async () => shown(button(page, visit.ready)), 'the app did not open again'); }
      const row = await message(folder, title);
      if (!row) throw new Error(`message "${title}" not found in ${folder} ${await onPage()}`);
      if (!again) console.log(`${visit.username}: "${title}" was in ${folder} ${Math.round((Date.now() - since) / 1000)} s after the look for it began`);
      if (!(await row.evaluate((e) => (e.closest('tr, li') ?? e).textContent.includes('🔒')))) throw new Error(`message "${title}" in ${folder} has no lock`);
      await row.click();
      await inFrames(text, `the text of "${title}"`);
    }
  },
  async none({ title, folder }) { if (await message(folder, title, 5_000)) throw new Error(`message "${title}" is in ${folder} and must not be`); },
  // draft writes and saves a draft, and finds its text again after a reload.
  async draft({ to, title, text }) {
    const form = await compose(to, title, text);
    await (await control(form, 'button', 'Save Draft')).click();
    await page.waitForTimeout(3_000);
    note(`after saving: ${await onPage()}`);
    await (await control(form, 'button', 'Close')).click();
    await page.reload({ waitUntil: 'domcontentloaded' });
    await until(async () => shown(button(page, visit.ready)), 'the app did not open again');
    const row = await message('Drafts', title);
    if (!row) throw new Error(`draft "${title}" not found ${await onPage()}`);
    await row.click();
    await inFrames(text, `the text of the draft "${title}"`);
  },
  async look() { console.log(await onPage()); console.log((await page.locator('body').innerText()).slice(0, 1800)); },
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
