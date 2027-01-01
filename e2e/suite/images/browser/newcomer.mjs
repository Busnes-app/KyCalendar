// Two brand-new people go the whole way through the hosted apps in Chromium, doing only what the
// pages tell them: sign up, recovery, second factor, Emergency Kit, one real thing in every app, an
// invitation, and a sign-in in a fresh browser. NEWCOMER.md says what it needs and leaves behind.
//
//   node newcomer.mjs            settings come from NEWCOMER_* (see `env` below)
//
// Each step ends as PASS, FAIL, NOT RUN or SKIPPED. SKIPPED is only for what the service is known not to
// offer, checked in the run, with the reason; it never counts as passed. The exit code is 0 when every
// other step passed: 1 after a FAIL, 2 when nothing failed but something was not run.
import { chromium } from 'playwright-core';
import { randomBytes } from 'node:crypto';
import { mkdirSync, readFileSync, writeFileSync, existsSync, readdirSync, rmSync } from 'node:fs';
import { createInterface } from 'node:readline/promises';

const env = (name, fallback = '') => (process.env['NEWCOMER_' + name] ?? '').trim() || fallback;
const must = (name) => env(name) || (console.error(`NEWCOMER_${name} is missing; see NEWCOMER.md`), process.exit(64));

const issuer = new URL(must('ID')).origin; // the identity service, for example https://id.example.test
const out = env('OUT', '/out');
const state = env('STATE', '/profile'); // browser profiles, passkeys, passwords and kits: private, deleted by the caller
const parts = env('PARTS', 'first,second,together,again').split(',');
const mailpit = env('MAILPIT'); // a test mail sink's address; without it the run asks for codes and links on the terminal
const domain = must('MAIL_DOMAIN');
const agreement = env('AGREEMENT'); // where the page has to ask for the agreement to the documents; elsewhere it may
if (!['', 'signup', 'setup', 'required'].includes(agreement)) { console.error('NEWCOMER_AGREEMENT is signup, setup or required (both)'); process.exit(64); }
if (!mailpit) for (const who of ['FIRST', 'SECOND']) must(`${who}_CONTACT`); // real mail goes only to inboxes somebody can read
mkdirSync(out, { recursive: true });
mkdirSync(state, { recursive: true, mode: 0o700 });

// ---- what lasts from one part to the next ----
const file = `${state}/newcomer.json`;
const saved = existsSync(file) ? JSON.parse(readFileSync(file, 'utf8')) : { run: randomBytes(3).toString('hex'), people: {}, steps: [], stuck: [] };
// New people start with empty browsers: a profile left by an earlier run is signed in as somebody else.
if (!existsSync(file)) for (const d of existsSync(state) ? readdirSync(state) : []) if (/^(first|second)-\d+$/.test(d)) rmSync(`${state}/${d}`, { recursive: true, force: true });
const save = () => writeFileSync(file, JSON.stringify(saved), { mode: 0o600 });
function person(key, number) {
  const p = saved.people[key] ??= {
    key, local: env(`${number}_LOCAL`, `try-${saved.run}-${key}`), name: env(`${number}_NAME`, `Try ${key}`),
    contact: env(`${number}_CONTACT`), password: env(`${number}_PASSWORD`, 'Pw-' + randomBytes(12).toString('hex')),
    passkeys: [], kit: '', count: 1, browser: 1,
  };
  p.mailbox = `${p.local}@${domain}`;
  p.contact ||= `${p.local}@${env('CONTACT_DOMAIN', 'people.e2e.test')}`;
  p.login = key === 'first' ? p.mailbox : p.contact; // an invited person signs in with the address the invitation went to
  return p;
}
const first = person('first', 'FIRST'), second = person('second', 'SECOND');
save();

// ---- nothing private in the output ----
const cut = (s) => {
  let t = String(s);
  for (const p of [first, second]) for (const x of [p.password, p.kit, ...p.passkeys.map((k) => k.privateKey)]) if (x) t = t.replaceAll(x, '<secret>');
  return t.replace(/KYR1-[A-Z0-9-]+/gi, 'KYR1-<kit>')
    .replace(/([#?&](?:grant|kh|code|state|nonce|token|interaction|keyring_pk|code_challenge|id_token_hint)=)[^&#\s"']+/gi, '$1<cut>')
    .replace(/[\w.+-]+@[\w-]+(?:\.[\w-]+)+/g, '<address>');
};

const log = [];
const note = (line) => { log.push(cut(line).slice(0, 400)); if (log.length > 150) log.shift(); };
const unanswered = new Map(); // requests still open, by window
const squash = (s) => s.replace(/\s+/g, ' ').trim();

// ---- browsers ----
/** One person's browser: a profile, every window with the person's passkeys. */
async function browser(p) {
  const options = {
    viewport: { width: 1280, height: 900 }, locale: 'en-GB', timezoneId: 'UTC', acceptDownloads: true,
    args: env('SPKI') ? ['--ignore-certificate-errors-spki-list=' + env('SPKI')] : [],
  };
  p.count += 10_000; // past what the caller may have used between two parts
  const ctx = await chromium.launchPersistentContext(`${state}/${p.key}-${p.browser}`, options);
  const ready = new WeakMap();
  const window = (page) => {
    if (ready.has(page)) return ready.get(page);
    page.on('console', (m) => { if (m.type() === 'error') note(`console: ${m.text()}`); });
    page.on('pageerror', (e) => note(`page error: ${e.message}`));
    page.on('requestfailed', (r) => note(`request failed: ${r.method()} ${r.url()} ${r.failure()?.errorText}`));
    page.on('response', (r) => { if (r.status() >= 400 || ['fetch', 'xhr'].includes(r.request().resourceType())) note(`answer ${r.status()}: ${r.request().method()} ${r.url()}`); });
    page.on('request', (r) => unanswered.set(r, page));
    for (const end of ['requestfinished', 'requestfailed']) page.on(end, (r) => unanswered.delete(r));
    page.on('close', () => { for (const [r, of] of unanswered) if (of === page) unanswered.delete(r); });
    page.on('dialog', (d) => { note(`dialog: ${d.message()}`); void (d.type() === 'prompt' ? d.accept(p.prompt || d.defaultValue()) : d.accept()); });
    const set = passkeys(ctx, page, p).catch((e) => note(`no passkey in a window: ${e.message}`));
    ready.set(page, set);
    return set;
  };
  ctx.on('page', window);
  // Vault: whether this browser made the account's keys, and which kind the server then reports. No key is kept.
  ctx.on('response', async (r) => {
    if (!r.ok()) return;
    const path = new URL(r.url()).pathname, method = r.request().method();
    if (method === 'POST' && path.endsWith('/tenancy/keyring/initialize')) p.vaultMade = true;
    if (method !== 'GET' || path !== '/api/sync') return;
    const sync = await r.json().catch(() => null), keys = sync?.profile?.accountKeys;
    p.vaultPassword = sync?.userDecryption?.hasMasterPassword;
    if (keys) p.vaultKeys = keys.securityState && keys.signatureKeyPair ? 'V2' : 'V1';
  });
  for (const page of ctx.pages()) await window(page);
  return { p, ctx, window, page: ctx.pages()[0] ?? await ctx.newPage() };
}

/** Gives a window an authenticator that holds the person's passkeys and keeps the ones made in it. */
async function passkeys(ctx, page, p) {
  const cdp = await ctx.newCDPSession(page);
  await cdp.send('WebAuthn.enable', { enableUI: false });
  const { authenticatorId } = await cdp.send('WebAuthn.addVirtualAuthenticator', { options: {
    protocol: 'ctap2', transport: 'internal', hasResidentKey: true, hasUserVerification: true, isUserVerified: true, automaticPresenceSimulation: true } });
  // Every window's copy counts on from the highest number used so far: a lower one looks like a copied key.
  const held = { page, async take() {
    p.count += 1;
    for (const { credentialId } of (await cdp.send('WebAuthn.getCredentials', { authenticatorId })).credentials) await cdp.send('WebAuthn.removeCredential', { authenticatorId, credentialId });
    for (const credential of p.passkeys) await cdp.send('WebAuthn.addCredential', { authenticatorId, credential: { ...credential, signCount: p.count } });
  } };
  await held.take();
  const all = windows.get(p) ?? windows.set(p, new Set()).get(p);
  all.add(held);
  page.on('close', () => all.delete(held));
  const others = async (count) => {
    p.count = Math.max(p.count, count);
    save();
    for (const w of all) if (w !== held && !w.page.isClosed()) await w.take().catch((e) => note(`a passkey was not carried over: ${e.message}`));
  };
  cdp.on('WebAuthn.credentialAdded', ({ credential }) => {
    const { credentialId, isResidentCredential, rpId, privateKey, userHandle, signCount } = credential;
    if (p.passkeys.some((k) => k.credentialId === credentialId)) return;
    p.passkeys.push({ credentialId, isResidentCredential, rpId, privateKey, ...(userHandle ? { userHandle } : {}) });
    void others(signCount);
  });
  cdp.on('WebAuthn.credentialAsserted', ({ credential }) => void others(credential.signCount));
}
const windows = new Map(); // by person

let now; // the browser a step works in
const page = () => now.page;
const shown = (l) => l.first().isVisible().catch(() => false);
const where = (p = page()) => { try { const u = new URL(p.url()); return u.host + u.pathname; } catch { return p.url(); } };
const button = (p, name) => p.getByRole('button', { name, ...(typeof name === 'string' ? { exact: true } : {}) }).filter({ visible: true });

/** What a person sees now, for an error that names the missing control. */
async function onPage(p = page()) {
  const list = async (role) => (await p.getByRole(role).filter({ visible: true }).evaluateAll((els) =>
    els.map((e) => (e.getAttribute('aria-label') || e.textContent || '').trim()).filter(Boolean)).catch(() => [])).slice(0, 25).join(' | ');
  return cut(squash(`on ${where(p)}; headings: ${await list('heading')}; alerts: ${await list('alert')}; buttons: ${await list('button')}`));
}
const missing = (what) => async () => { throw new Error(`${what} is not there ${await onPage()}`); };
async function see(l, what, timeout = 30_000) { const f = l.filter({ visible: true }).first(); await f.waitFor({ timeout }).catch(missing(what)); return f; }
const control = (scope, role, name, timeout) => see(scope.getByRole(role, { name, ...(typeof name === 'string' ? { exact: true } : {}) }), `${role} "${name}"`, timeout);
const click = async (scope, role, name, timeout) => (await control(scope, role, name, timeout)).click();
async function press(p, name) {
  const b = button(p, name).first();
  if (!(await shown(b)) || !(await b.isEnabled().catch(() => false)) || await b.getAttribute('aria-disabled').catch(() => '') === 'true') return false;
  const label = squash(await b.textContent().catch(() => '') || '');
  if (!(await b.click({ timeout: 5_000 }).then(() => true, () => false))) return false;
  trail(`${where(p)}: "${label}"`);
  return true;
}
/** Waits for a check, or says what the page showed instead. */
async function wait(what, check, limit = 60_000, every = 400) {
  for (const end = Date.now() + limit; Date.now() < end; await page().waitForTimeout(every)) if (await check()) return;
  await missing(`${what} (waited ${Math.round(limit / 1000)} s)`)();
}

// ---- pictures: no address, password or key in them ----
let pictures = saved.steps.length * 10;
async function picture(label, p = page()) {
  const name = `${String(++pictures).padStart(3, '0')}-${label.replace(/\W+/g, '-')}.png`;
  const hide = () => {
    const undo = [], secret = /[\w.+-]+@[\w-]+(\.[\w-]+)+|KYR1[-\w ]*/g;
    const walk = document.createTreeWalker(document.body, NodeFilter.SHOW_TEXT);
    while (walk.nextNode()) { const n = walk.currentNode; if (n.data.match(secret)) { undo.push([n, n.data]); n.data = n.data.replace(secret, '•••••'); } }
    globalThis.__unhide = () => { for (const [n, d] of undo) n.data = d; };
  };
  try {
    for (const f of p.frames()) await f.evaluate(hide).catch(() => {});
    await p.screenshot({ path: `${out}/${name}`, timeout: 10_000, style: 'input,textarea,code,.keyring-code{color:transparent!important;text-shadow:none!important}input::placeholder{color:#888!important}' });
    for (const f of p.frames()) await f.evaluate(() => globalThis.__unhide?.()).catch(() => {});
    return name;
  } catch (e) { note(`no picture: ${e.message}`); return ''; }
}

// ---- steps ----
let current;
const trail = (what) => { note(what); current?.trail.push(cut(what)); };
/** A place where a newcomer would not know what to do, or would wait without being told why. */
async function stuck(what, p = page()) {
  const line = cut(what);
  if (saved.stuck.some((s) => s.what === line)) return;
  saved.stuck.push({ step: current?.id, what: line, picture: await picture('stuck', p) });
  save();
}
const result = (id) => saved.steps.find((s) => s.id === id)?.result;

/** Thrown by a step after it checked that the service is known not to offer this: the step is then SKIPPED. */
class Expected extends Error {}
async function step(id, title, needs, run) {
  saved.steps = saved.steps.filter((s) => s.id !== id);
  const s = current = { id, title, result: 'NOT RUN', why: '', seconds: 0, trail: [], pictures: [] };
  saved.steps.push(s);
  const missed = needs.filter((n) => result(n) !== 'PASS');
  if (missed.length) s.why = `needs ${missed.join(', ')}`;
  else if (typeof run === 'string') s.why = run;
  else {
    const since = Date.now();
    log.length = 0;
    try { await run(s); s.result = 'PASS'; } catch (e) { s.result = e instanceof Expected ? 'SKIPPED' : 'FAIL'; s.why = cut(e.message).slice(0, 1500); s.log = [...log.slice(-40), ...[...unanswered.keys()].map((r) => cut(`no answer yet: ${r.method()} ${r.url()}`).slice(0, 400))]; }
    s.seconds = Math.round((Date.now() - since) / 1000);
    if (now) {
      const shot = await picture(`${id}-${s.result}`);
      if (shot) s.pictures.push(shot);
      for (const extra of now.ctx.pages().slice(1)) await extra.close().catch(() => {});
      now.page = now.ctx.pages()[0] ?? await now.ctx.newPage();
    }
  }
  console.log(`${s.result.padEnd(7)} ${id}: ${title}${s.seconds ? ` (${s.seconds} s)` : ''}${s.why ? `\n        ${s.why}` : ''}`);
  if (s.result === 'FAIL') console.log(s.log.map((l) => '        | ' + l).join('\n'));
  save();
  report();
}

function report() {
  const row = (s) => `| ${s.result} | ${s.id} | ${s.title} | ${s.seconds || ''} | ${s.why.replaceAll('|', '/').slice(0, 300)} |`;
  writeFileSync(`${out}/report.md`, ['# Newcomer run', '', '| Result | Step | What | Seconds | Why |', '|---|---|---|---|---|', ...saved.steps.map(row), '',
    '## Where a newcomer would get stuck (found by the run)', '', ...(saved.stuck.length ? saved.stuck.map((s) => `- ${s.step}: ${s.what} (${s.picture})`) : ['- nothing found']), '',
    '## What was pressed', '', ...saved.steps.filter((s) => s.trail.length).map((s) => `- ${s.id}: ${s.trail.join(' → ')}`), ''].join('\n'));
  writeFileSync(`${out}/report.json`, JSON.stringify({ steps: saved.steps, stuck: saved.stuck }, null, 1));
}

// ---- mail from the service: a test sink, or a person who reads it out ----
async function mailed(to, pattern, what) {
  if (!mailpit) {
    const ask = createInterface({ input: process.stdin, output: process.stdout });
    const answer = await ask.question(`\n>>> ${what} was sent to the ${to === first.contact ? 'first' : 'second'} person's own inbox. Paste it here: `);
    ask.close();
    return answer.trim();
  }
  for (const end = Date.now() + 90_000; Date.now() < end; await new Promise((r) => setTimeout(r, 1_000))) {
    const list = await (await fetch(`${mailpit}/api/v1/messages?limit=200`)).json();
    for (const { ID, To } of list.messages ?? []) { // the newest first
      if (!To?.some((t) => t.Address.toLowerCase() === to.toLowerCase())) continue;
      const found = (await (await fetch(`${mailpit}/api/v1/message/${ID}`)).json()).Text.match(pattern);
      if (found) return found[1];
    }
  }
  throw new Error(`${what} did not arrive within 90 s`);
}

// ---- the agreement to the service's documents ----
/** Opens each document from the page, as its greyed-out box asks, and ticks the box. */
async function agree(box, links, documents) {
  const held = async (when) => { if (await box.isEnabled()) throw new Error(`the box for the agreement could be ticked ${when}`); };
  const names = (await links.allInnerTexts()).map(squash);
  if (names.length !== documents) throw new Error(`the agreement links to ${names.length} documents, not ${documents}: ${names.join(', ')}`);
  await held('before any document was opened');
  for (const [i, name] of names.entries()) {
    const [tab] = await Promise.all([now.ctx.waitForEvent('page', { timeout: 30_000 }).catch(() => { throw new Error(`"${name}" opened no new tab`); }), links.nth(i).click()]);
    await tab.waitForLoadState('domcontentloaded', { timeout: 30_000 }).catch(() => {});
    const status = await tab.evaluate(() => performance.getEntriesByType('navigation')[0]?.responseStatus).catch(() => 0);
    trail(`opened "${name}" in a new tab (${status === 200 ? where(tab) : 'it did not load'})`);
    // The documents are on the service's public website, which a throwaway install doesn't have.
    if (status !== 200 && !mailpit) await stuck(`"${name}" did not load, and the page asks to read it`);
    await tab.close();
    await page().bringToFront();
    if (i < names.length - 1) await held(`before "${names[i + 1]}" was opened`);
  }
  await wait('a box that can be ticked once every document was opened', () => box.isEnabled(), 10_000);
  await box.check();
  trail('ticked the box for the agreement');
}

// ---- the identity service's pages ----
const id = new URL(issuer).host;
const sidebar = () => page().locator('.ky-sidebar');
async function choosePassword() {
  const p = now.p;
  await (await see(page().locator('#new-password'), 'the field for a new password', 60_000)).fill(p.password);
  await page().locator('#confirm-password').fill(p.password);
  const send = page().locator('form button[type=submit]').filter({ visible: true }).first();
  // The page asks the service whether this person still has to agree, and holds the button until it knows.
  const box = page().locator('#setup-agreement');
  await wait('the box for the agreement or a button that is not held for it', async () => await shown(box) || !(await send.evaluate((b) => b.disabled)));
  if (await shown(box)) {
    if (p.agreed) throw new Error('the account setup asks for the agreement again, after the sign-up asked for it');
    await agree(box, page().locator('.ky-setup-agreement a'), 2);
  } else if (['setup', 'required'].includes(agreement) && !p.agreed && (p === second || trial)) await missing('the box for the agreement')();
  else trail(p.agreed ? 'no box for the agreement: it was given at the sign-up' : 'no box for the agreement');
  const since = Date.now();
  await wait('the button that saves the password', async () => await send.getAttribute('aria-disabled') !== 'true' && await send.isEnabled(), 180_000);
  if (Date.now() - since > 15_000) await stuck(`The button after the new password stayed off for ${Math.round((Date.now() - since) / 1000)} s`);
  await send.click();
  trail('chose a password');
}
async function addPasskey() {
  await click(page(), 'button', 'Use a passkey', 60_000);
  trail('"Use a passkey"');
}
/** The kit that is on the page, typed in again as the page asks. */
async function keepKit(p, shownIn, field) {
  const kit = (await p.locator(shownIn).filter({ visible: true }).first().textContent({ timeout: 2_000 }).catch(() => ''))?.match(/KYR1(?:-[0-9A-F]{8}){8}/)?.[0];
  if (!kit) return false;
  now.p.kit = kit;
  save();
  await field.fill(kit, { timeout: 5_000 });
  trail(`${where(p)}: kept the Emergency Kit`);
  return true;
}

/** One thing on a page of the identity service, as a person would: sign in, confirm, set up or unlock encryption. */
async function identity(p) {
  const me = now.p;
  const stepUp = p.locator('#admin-stepup-password');
  if (await shown(stepUp)) {
    if (await shown(p.locator('.step-up-card [role=status]'))) return;
    if (!(await stepUp.inputValue())) await stepUp.fill(me.password);
    if (await press(p, 'Continue')) { now.confirmed = (now.confirmed ?? 0) + 1; return true; }
    return false;
  }
  const password = p.locator('#password');
  if (await shown(password) && !(await password.inputValue().catch(() => 'x'))) {
    const username = p.locator('#username');
    if (await username.isEditable().catch(() => false)) await username.fill(me.login);
    await password.fill(me.password);
    return press(p, 'Sign in');
  }
  const confirm = p.locator('#handoff-kit-confirm');
  if (await shown(confirm)) return (await keepKit(p, '.alert-box code, .keyring-code', confirm)) && press(p, 'Finish & continue');
  const unlock = p.locator('#handoff-recovery');
  if (await shown(unlock) && me.kit) {
    if (!(await unlock.inputValue())) await unlock.fill(me.kit);
    return press(p, 'Unlock with Emergency Kit');
  }
  return await press(p, 'Continue with passkey') || await press(p, 'Set up encryption') || press(p, /^Enable encryption for /);
}

/** What an app itself asks on the way in, in the order a page would show it. */
const ways = [/^Unlock with (?!master)/, /^Yes, set up/, 'Finish unlocking', 'Finish setup', /^Set up keys/, /^Confirm with /, /^Continue (to|with) /, 'Add it later', 'Skip to web app', 'Skip', 'Use single sign-on'];

/** Follows the pages until done() is true. */
async function follow(what, done, limit = 180_000) {
  const end = Date.now() + limit;
  let quiet = Date.now(), failing = 0, told = false;
  now.confirmed = 0;
  while (Date.now() < end) {
    await page().waitForTimeout(500);
    if (now.confirmed > 3) await missing(`${what}: the password was asked for more than 3 times and`)(); // never run into the rate limit
    // Drive's own questions, each with a general word on its button.
    const first = page().getByRole('alert', { name: 'Nothing earlier to compare with' });
    if (await shown(first)) { await first.getByRole('button', { name: 'Open', exact: true }).click({ timeout: 5_000 }).catch(() => {}); trail('"Open" after "Nothing earlier to compare with"'); continue; }
    if (await shown(page().getByText('Your new encrypted workspace is ready')) && await press(page(), 'Start')) { quiet = Date.now(); continue; }
    if (await done()) return;
    let did = false;
    for (const p of now.ctx.pages()) if (!p.isClosed() && p.url().startsWith(issuer)) did = !!(await identity(p).catch(() => false)) || did;
    if (!did && !page().url().startsWith(issuer)) for (const name of ways) if (did = await press(page(), name)) break;
    if (did) { quiet = Date.now(); told = false; failing = 0; continue; }
    const alert = page().getByRole('alert').filter({ visible: true, hasText: /\S/ });
    failing = (await shown(alert)) ? failing || Date.now() : 0;
    if (failing && Date.now() - failing > 30_000) await missing(`${what}: the page shows an error and`)();
    if (!told && Date.now() - quiet > 20_000) { told = true; await stuck(`${what}: nothing to press and no progress for 20 s, ${await onPage()}`); }
  }
  await missing(`${what} (waited ${limit / 1000} s)`)();
}

const dashboard = async () => {
  if (!page().url().startsWith(issuer) || !(await shown(sidebar()))) {
    await page().goto(issuer + '/', { waitUntil: 'domcontentloaded' });
    await follow('the dashboard', () => shown(sidebar()));
  }
};

// ---- the apps ----
const apps = {
  mail: { name: /mail|kypost/i, open: () => shown(button(page(), 'New email')) },
  drive: { name: /drive/i, open: () => shown(button(page(), 'Upload files')) },
  calendar: { name: /calendar/i, open: () => shown(button(page(), 'New event')) },
  notes: { name: /notes/i, open: () => shown(button(page(), /New (notebook|page)$/)) },
  chat: { name: /chat|messages/i, open: async () => await shown(button(page(), 'New direct message')) && !(await shown(page().getByTestId('keyring-locked'))) && !(await shown(button(page(), /^Yes, set up/))) },
  vault: { name: /vault/i, open: () => shown(button(page(), /^(Add item|New|New item|Add)$/)) },
};
/** Opens an app by its card on the dashboard, which opens a new tab, and follows it until it is ready. */
async function openApp(key) {
  await dashboard();
  const card = page().locator('a[target=_blank]').filter({ visible: true, hasText: apps[key].name }).first();
  await wait(`the card of ${key} on the dashboard`, async () => {
    if (await shown(card)) return true;
    await page().reload({ waitUntil: 'domcontentloaded' });
    await page().waitForTimeout(5_000);
    return shown(card);
  }, 90_000);
  // When an app's page says to come back later, note it, wait a minute and open the app from the dashboard again, for as long as somebody might.
  const since = Date.now();
  for (let tries = 1; ; tries++) {
    const [tab] = await Promise.all([now.ctx.waitForEvent('page', { timeout: 20_000 }), card.click()]);
    await now.window(tab);
    const home = page();
    now.page = tab;
    await tab.waitForLoadState('domcontentloaded');
    let refusal = '';
    await follow(`${key} is ready`, async () => await apps[key].open() || !!(refusal = await refused(tab)));
    if (!refusal) {
      if (tries > 1) await stuck(`${key} opened only at try ${tries}, ${Math.round((Date.now() - since) / 1000)} s after the first`);
      return;
    }
    if (tries === 1) await stuck(`${key} was not ready at the first try: ${refusal}`);
    if (Date.now() - since > 420_000) throw new Error(`${key} still refuses after 7 minutes: ${refusal}`);
    await tab.waitForTimeout(60_000);
    // "wait a minute, then sign out here and sign in again"
    if (await press(tab, 'Sign out')) { trail('"Sign out", as the page says'); await tab.waitForTimeout(5_000); }
    await tab.close();
    now.page = home;
    await page().reload({ waitUntil: 'domcontentloaded' });
    await dashboard();
  }
}
/** What an app says when it asks to come back later: on a page, or as JSON; else ''. */
async function refused(tab) {
  const alert = tab.getByRole('alert').filter({ visible: true, hasText: /no mailbox yet|not (yet )?(active|ready|available)|try again (later|in a)/i }).first();
  if (await shown(alert)) return squash(await alert.innerText().catch(() => 'an error'));
  const text = await tab.locator('body').innerText({ timeout: 1_000 }).catch(() => '');
  const json = /\{.*"(?:error|code)".*\}/s.exec(text);
  try { const v = JSON.parse(json[0]); return squash(`${v.code ?? ''} ${v.error ?? v.message ?? ''}`) || 'an error'; } catch { return ''; }
}
const again = async (key) => { await page().reload({ waitUntil: 'domcontentloaded' }); await follow(`${key} is ready after a reload`, () => apps[key].open()); };

// Mail
async function send(to, subject, text) {
  await click(page(), 'button', 'New email');
  const form = await control(page(), 'dialog', 'New message');
  await form.getByLabel('To recipients', { exact: true }).fill(to);
  await page().keyboard.press('Enter');
  await form.getByPlaceholder('Subject').fill(subject);
  await form.locator('.ql-editor').click();
  await page().keyboard.type(text);
  await click(form, 'button', 'Send');
  const refused = form.getByRole('alert').filter({ visible: true, hasText: /\S/ }).first();
  await Promise.race([form.waitFor({ state: 'hidden', timeout: 45_000 }), refused.waitFor({ timeout: 45_000 }).then(async () => { throw new Error(`Mail refused the message: ${squash(await refused.innerText())}`); })]);
}
async function readMail(subject, text) {
  const row = page().getByRole('button').filter({ visible: true, hasText: subject }).first();
  await wait(`the message "${subject}" in the inbox`, async () => { if (await shown(row)) return true; await press(page(), 'Refresh inbox'); return false; }, 90_000, 2_000);
  await row.click();
  await wait(`the text of "${subject}"`, async () => {
    for (const f of page().frames()) for (const l of await f.getByText(text).filter({ visible: true }).all().catch(() => [])) {
      if (!(await l.evaluate((e) => !!e.closest('button, tr[role], [role="button"]')).catch(() => true))) return true;
    }
    return false;
  }, 30_000);
}

// Drive
const fileRow = (name) => button(page(), name).first();
async function download(name) {
  const [d] = await Promise.all([page().waitForEvent('download', { timeout: 60_000 }), fileRow(name).click()]);
  const parts = [];
  for await (const part of await d.createReadStream()) parts.push(part);
  return Buffer.concat(parts);
}
async function sameBytes(p) {
  await (await see(button(page(), p.file.name), `the file ${p.file.name}`, 60_000)).waitFor();
  const got = await download(p.file.name), want = Buffer.from(p.file.bytes, 'base64');
  if (!got.equals(want)) throw new Error(`${p.file.name} came back with ${got.length} bytes that differ from the ${want.length} uploaded`);
}

// Calendar
async function findEvent(title) {
  await (await control(page(), 'button', /^month( view)?$/i)).click();
  await see(page().getByRole('button', { name: title }), `the event "${title}" in the month view`, 20_000);
}

// Notes
async function findNote(p) {
  const row = page().locator('button.note-row').filter({ visible: true });
  await see(row, 'the page in the list of notes', 60_000);
  await wait('the text of the page', async () => {
    if ((await page().locator('.bn-editor').first().innerText({ timeout: 1_000 }).catch(() => '')).includes(p.note)) return true;
    for (const r of await row.all()) { await r.click({ timeout: 3_000 }).catch(() => {}); await page().waitForTimeout(1_500); if ((await page().locator('.bn-editor').first().innerText({ timeout: 1_000 }).catch(() => '')).includes(p.note)) return true; }
    return false;
  }, 60_000);
}

// Chat
async function chatWith(other) {
  await click(page(), 'button', 'New direct message');
  const pick = await control(page(), 'dialog', 'New direct message');
  await (await see(pick.locator('.chat-picker-item').filter({ hasText: other.name }), `${other.key} in the list of teammates`)).click();
  await see(page().getByLabel('Message input'), 'the field for a message');
}
async function say(text) {
  await (await see(page().getByLabel('Message input'), 'the field for a message')).fill(text);
  await click(page(), 'button', 'Send message');
  const row = page().locator('.chat-msg').filter({ hasText: text });
  await see(row, 'the message in the conversation');
  // The app itself gives up after two minutes and then says why.
  await wait('the message without "Sending…"', async () => !(await shown(row.getByText('Sending…'))), 130_000);
  if (await shown(row.getByRole('button', { name: /retry/i }))) throw new Error(`the message was not sent: ${squash(await row.first().innerText())}`);
}
const heard = async (text) => { await see(page().getByText(text, { exact: true }), 'the message of the other person', 60_000); };

// Vault
async function findLogin(p) {
  await click(page(), 'link', 'Vaults');
  await (await see(page().getByRole('button', { name: p.item }).or(page().getByRole('link', { name: p.item })), 'the login in the list', 60_000)).click();
  await wait('the saved user name', async () => {
    for (const l of await page().locator('input').all()) if (await l.inputValue().catch(() => '') === p.itemUser) return true;
    return shown(page().getByText(p.itemUser, { exact: true }));
  }, 20_000);
  await closeLogin();
}
/** Vault shows a login in a window, which it opens again after a reload. */
async function closeLogin() {
  const view = await see(page().getByRole('dialog').filter({ hasText: 'View login' }), 'the window with the login');
  await click(view, 'button', 'Close');
  await view.waitFor({ state: 'hidden', timeout: 10_000 });
}

/** What a new person does in each app alone. */
async function useApps(p) {
  const k = p.key, mark = `${saved.run} ${k}`;
  await step(`${k}.mail`, 'Mail opens and is set up', [`${k}.ready`], () => openApp('mail'));
  await step(`${k}.drive`, 'Drive: upload, download, same bytes', [`${k}.ready`], async () => {
    p.file ??= { name: `Trip ${mark}.bin`, bytes: randomBytes(200_000).toString('base64') };
    save();
    await openApp('drive');
    await page().getByLabel('Choose files to upload').setInputFiles({ name: p.file.name, mimeType: 'application/octet-stream', buffer: Buffer.from(p.file.bytes, 'base64') });
    await see(button(page(), p.file.name), 'the file after the upload', 90_000);
    await page().getByText('Still saving. Keep this page open until it finishes.').waitFor({ state: 'hidden', timeout: 90_000 });
    await again('drive');
    await sameBytes(p);
  });
  await step(`${k}.calendar`, 'Calendar: an event, still there after a reload', [`${k}.ready`], async () => {
    p.event = `Dinner ${mark}`;
    save();
    await openApp('calendar');
    await click(page(), 'button', 'New event');
    const form = await control(page(), 'dialog', 'New event');
    await form.getByLabel('Title', { exact: true }).fill(p.event);
    await click(form, 'button', 'Save'); // the page proposes a time
    await form.waitFor({ state: 'hidden', timeout: 20_000 }).catch(missing('the event was not saved: the closed form'));
    await again('calendar');
    await findEvent(p.event);
  });
  await step(`${k}.notes`, 'Notes: a page, still there after a reload', [`${k}.ready`], async () => {
    p.note = `Shopping list ${mark}`;
    p.prompt = `Home ${mark}`;
    save();
    await openApp('notes');
    if (!(await shown(button(page(), 'New page')))) {
      await click(page(), 'button', /New notebook$/);
      await follow('the new notebook', () => shown(button(page(), 'New page'))); // confirmed in a window of its own
    }
    await click(page(), 'button', 'New page', 60_000);
    await follow('the new page', () => shown(button(page(), 'Add text')));
    await click(page(), 'button', 'Add text'); // "Click anywhere to type, or choose Add text."
    await see(page().locator('.bn-editor').first(), 'the place to write');
    const editor = page().locator('.bn-editor').first();
    await editor.click();
    await page().keyboard.press('ControlOrMeta+End');
    await page().keyboard.type(p.note);
    await wait('"Saved to server"', async () => /Saved to server/.test(await page().locator('.save-state').first().innerText().catch(() => '')), 45_000);
    p.noteAt = page().url();
    save();
    await again('notes');
    await findNote(p);
  });
  await step(`${k}.chat`, 'Chat opens and is set up', [`${k}.ready`], async () => {
    await openApp('chat');
    await page().waitForTimeout(15_000); // let Chat finish its set-up in this browser
    await follow('chat is still ready', () => apps.chat.open()); // its question about setting up can come late
  });
  await step(`${k}.vault`, 'Vault: new V2 keys, a login, sign out, sign in', [`${k}.ready`], env('VAULT', 'yes') === 'no' ? 'there is no Vault here' : async () => {
    Object.assign(p, { item: `Shop ${mark}`, itemUser: `user-${saved.run}-${k}` });
    save();
    await openApp('vault');
    if (!p.vaultMade) throw new Error('the first open did not make keys for a new account');
    await wait('the kind of keys the account has', async () => !!p.vaultKeys, 30_000);
    if (p.vaultKeys !== 'V2') throw new Error(`the first open made ${p.vaultKeys} keys, not V2`);
    trail('made V2 keys');
    await (await see(button(page(), /^(Add item|New|New item)$/), 'the button for a new item')).click();
    const login = page().getByRole('menuitem', { name: 'Login', exact: true });
    if (await login.waitFor({ timeout: 4_000 }).then(() => true, () => false)) await login.click();
    await (await see(page().getByLabel(/^Item name/), 'the field for the name')).fill(p.item);
    await page().getByLabel('Username', { exact: true }).fill(p.itemUser);
    await page().getByLabel('Password', { exact: true }).first().fill('Saved-' + randomBytes(6).toString('hex'));
    await click(page(), 'button', 'Save');
    await see(page().getByText('Item added'), '"Item added"');
    await closeLogin();
    await page().reload({ waitUntil: 'domcontentloaded' });
    await follow('Vault after a reload', () => apps.vault.open());
    await findLogin(p);
    await click(page(), 'button', 'Log out');
    await see(page().getByTestId('hosted-sso-button'), 'the sign-in page of Vault', 60_000);
    await follow('Vault after signing in again', () => apps.vault.open());
    await findLogin(p);
  });
  await step(`${k}.vault-lock`, 'Vault: lock, unlock, the login is there', [`${k}.vault`], async () => {
    await openApp('vault');
    await click(page(), 'link', 'Settings');
    await see(page().getByRole('heading', { name: 'Settings' }), 'the settings');
    await page().waitForTimeout(3_000);
    const lock = button(page(), 'Lock now');
    if (!(await shown(lock))) {
      if (p.vaultPassword !== false) throw new Error('Vault has no "Lock now", and did not say that this person has no master password');
      throw new Expected('expected: Vault offers a lock only to people with a master password, and this person has none');
    }
    await lock.click();
    await see(button(page(), /^Unlock/), 'the lock screen');
    await follow('Vault unlocks', () => apps.vault.open());
    await findLogin(p);
  });
}

// ---- the path ----
const start = env('START'), trial = env('TRIAL'), members = env('MEMBERS');
if (parts.includes('first')) {
  now = await browser(first);
  let setup = start;
  await step('first.signup', 'Sign up on the trial page, without a card', [], !trial ? 'no trial page given; the run began at the set-up link' : async () => {
    await page().goto(trial, { waitUntil: 'domcontentloaded' });
    await (await see(page().locator('#local'), 'the field for the new address')).fill(first.local);
    await page().locator('#name').fill(first.name);
    const plan = page().locator('#plan');
    if (await shown(plan)) await plan.selectOption(env('PLAN', 'family')).catch(async () => plan.selectOption({ label: 'Family' }));
    const box = page().locator('#agree');
    if (await shown(box)) {
      await agree(box, page().locator('#agree-text a'), 3);
      first.agreed = true;
      save();
    } else if (['signup', 'required'].includes(agreement)) await missing('the box for the agreement')();
    else trail('no box for the agreement');
    await picture('trial-form');
    await click(page(), 'button', 'Start free trial', 60_000);
    trail('"Start free trial"');
    const next = page().locator('#setup');
    const since = Date.now();
    await wait('"Continue account setup"', () => shown(next), 180_000);
    if (Date.now() - since > 30_000) await stuck(`The account was ready to set up only ${Math.round((Date.now() - since) / 1000)} s after "Start free trial"`);
    await next.click();
    await page().waitForURL((u) => u.origin === issuer, { timeout: 30_000 });
    setup = '';
  });
  if (trial && result('first.signup') !== 'PASS') setup = 'none';
  await step('first.password', 'Choose a password', setup === 'none' || (!trial && !start) ? ['first.signup'] : [], async () => {
    if (setup) await page().goto(setup, { waitUntil: 'domcontentloaded' });
    await choosePassword();
    await see(page().locator('#guided-contact'), 'the field for a recovery contact', 60_000);
  });
  await step('first.contact', 'Confirm a recovery address with the code that is sent', ['first.password'], async () => {
    await page().locator('#guided-contact').fill(first.contact);
    await click(page(), 'button', 'Send code');
    const box = await see(page().locator('#guided-code'), 'the field for the code');
    await box.fill(await mailed(first.contact, /\b(\d{6})\b/, 'The 6-digit code'));
    await click(page(), 'button', 'Verify');
    await see(page().getByRole('heading', { name: 'Add a second factor' }), '"Add a second factor"');
  });
  await step('first.factor', 'Add a passkey as the second factor', ['first.contact'], async () => {
    await addPasskey();
    await see(page().locator('#guided-kit'), 'the Emergency Kit', 60_000);
  });
  await step('first.ready', 'Keep the Emergency Kit and reach the dashboard', ['first.factor'], async () => {
    if (!(await keepKit(page(), '.keyring-code', page().locator('#guided-kit')))) await missing('the Emergency Kit')();
    await click(page(), 'button', 'Confirm and finish');
    await see(page().getByText(/You.re all set/), '"You’re all set"', 60_000);
    await picture('all-set');
    const on = page().getByRole('button').or(page().getByRole('link')).filter({ visible: true, hasText: /sign in|apps|dashboard|continue|open|get started/i }).first();
    if (await shown(on)) { trail(`"${squash(await on.innerText())}"`); await on.click(); } else await stuck('"You’re all set" has no button that leads to the apps');
    await follow('the dashboard', () => shown(sidebar()), 60_000);
  });
  await useApps(first);
  await step('first.invite', 'Invite a second person on the members page', ['first.ready'], !members ? 'no members page given; the invitation was made for the run' : async () => {
    await page().goto(members, { waitUntil: 'domcontentloaded' });
    await follow('the members page', async () => {
      const link = page().getByRole('link', { name: 'Manage members', exact: true }); // signing in ends on the billing page
      if (await shown(link)) { await link.first().click({ timeout: 5_000 }).catch(() => {}); trail('"Manage members"'); }
      return shown(page().locator('#member-email'));
    });
    await page().locator('#member-name').fill(second.name);
    await page().locator('#member-email').fill(second.contact);
    await page().locator('#member-local').fill(second.local);
    const invited = page().locator('.billing-member-status').filter({ hasText: /^\s*Invited\s*$/ }), before = await invited.count();
    await click(page(), 'button', 'Send invite');
    await wait('the new person in the list, as "Invited"', async () => {
      const said = squash(await page().locator('#member-status').innerText().catch(() => ''));
      if (said && !/^Working/.test(said)) throw new Error(`the members page says: ${said}`);
      return await invited.count().catch(() => 0) > before; // the page loads itself again
    }, 60_000);
  });
  await now.ctx.close();
}

if (parts.includes('second')) {
  now = await browser(second);
  await step('second.password', 'Open the invitation link and choose a password', members ? ['first.invite'] : [], async () => {
    const link = await mailed(second.contact, /(https:\/\/\S+\/activate\?token=[\w-]+)/, 'The invitation link');
    if (new URL(link).origin !== issuer) throw new Error('the invitation link leads to another site');
    await page().goto(link, { waitUntil: 'domcontentloaded' });
    await choosePassword();
    await see(page().getByRole('heading', { name: 'Add a second factor' }), '"Add a second factor"', 60_000);
  });
  await step('second.ready', 'Add a passkey and reach the dashboard', ['second.password'], async () => {
    await addPasskey();
    await follow('the dashboard', () => shown(sidebar()), 90_000);
  });
  await useApps(second);
  await now.ctx.close();
}

if (parts.includes('together')) {
  const a = await browser(first), b = await browser(second);
  const as = (who) => { now = who; };
  const mail = { subject: `Hello ${saved.run}`, text: `Lunch on Friday ${saved.run}?`, answer: `Answer ${saved.run}`, reply: `Yes, at noon ${saved.run}` };
  const chat = { ask: `Are you there ${saved.run}?`, answer: `Yes, here ${saved.run}` };
  Object.assign(saved, { mail, chat });
  as(a);
  await step('mail.send', 'Mail: the first person writes to the second', ['first.mail', 'second.mail'], async () => { await openApp('mail'); await send(second.mailbox, mail.subject, mail.text); });
  as(b);
  await step('mail.answer', 'Mail: the second person reads it and answers', ['mail.send'], async () => { await openApp('mail'); await readMail(mail.subject, mail.text); await again('mail'); await send(first.mailbox, mail.answer, mail.reply); });
  as(a);
  await step('mail.read', 'Mail: the first person reads the answer', ['mail.answer'], async () => { await openApp('mail'); await readMail(mail.answer, mail.reply); });
  await step('chat.send', 'Chat: the first person writes to the second', ['first.chat', 'second.chat'], async () => { await openApp('chat'); await chatWith(second); await say(chat.ask); });
  as(b);
  await step('chat.answer', 'Chat: the second person reads it and answers', ['chat.send'], async () => { await openApp('chat'); await chatWith(first); await heard(chat.ask); await say(chat.answer); });
  as(a);
  await step('chat.read', 'Chat: the first person reads the answer', ['chat.answer'], async () => { await openApp('chat'); await chatWith(second); await heard(chat.answer); });
  await a.ctx.close();
  await b.ctx.close();
}

if (parts.includes('again')) for (const p of [first, second]) {
  const k = p.key, other = p === first ? second : first;
  now = await browser(p);
  await step(`${k}.signout`, 'Sign out', [`${k}.ready`], async () => {
    await dashboard();
    await click(page(), 'button', 'Sign out');
    await see(page().locator('#password'), 'the sign-in page', 60_000);
  });
  await now.ctx.close();
  p.browser++; // an empty profile, as on another computer; the passkey is the person's own and comes along
  save();
  now = await browser(p);
  await step(`${k}.signin`, 'Sign in again in a fresh browser', [`${k}.signout`], dashboard);
  const back = (key, title, needs, check) => step(`${k}.${key}-again`, `${title} in the fresh browser`, [`${k}.signin`, ...needs], async () => { await openApp(key); await check(); });
  await back('mail', 'Mail is readable', [p === first ? 'mail.read' : 'mail.answer'], () => (p === first ? readMail(saved.mail.answer, saved.mail.reply) : readMail(saved.mail.subject, saved.mail.text)));
  await back('drive', 'The file has the same bytes', [`${k}.drive`], () => sameBytes(p));
  await back('calendar', 'The event is there', [`${k}.calendar`], () => findEvent(p.event));
  await back('notes', 'The page is readable', [`${k}.notes`], () => findNote(p));
  await back('chat', 'The messages are readable', ['chat.read'], async () => { await chatWith(other); await heard(saved.chat.ask); await heard(saved.chat.answer); });
  await back('vault', 'The login is there', [`${k}.vault`], () => findLogin(p));
  await now.ctx.close();
}

report();
const count = (r) => saved.steps.filter((s) => s.result === r).length;
console.log(`\n${count('PASS')} passed, ${count('FAIL')} failed, ${count('NOT RUN')} not run, ${count('SKIPPED')} skipped as expected; ${out}/report.md`);
if (!env('KEEP_STATE') && parts.includes('again')) {
  rmSync(file, { force: true });
  for (const p of [first, second]) for (let n = 1; n <= p.browser; n++) rmSync(`${state}/${p.key}-${n}`, { recursive: true, force: true });
}
process.exitCode = count('FAIL') ? 1 : count('NOT RUN') ? 2 : 0;
