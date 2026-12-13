import { test, expect } from '@playwright/test';

const ownIP = { 'X-Forwarded-For': '203.0.113.42' };

// Tasks under the production CSP: quick add with its preview, the row's words (not colour
// alone), completing, the detail dialog, the capture box on n, and one left column.
test('tasks: quick add, complete, detail and capture', async ({ browser }, testInfo) => {
  const { viewport, colorScheme } = testInfo.project.use;
  const context = await browser.newContext({ extraHTTPHeaders: ownIP, viewport, colorScheme });
  const page = await context.newPage();
  const violations = [];
  page.on('console', (m) => { if (/Content Security Policy/i.test(m.text())) violations.push(m.text()); });
  await page.goto('/');
  await page.getByLabel('Username', { exact: true }).fill('walter');
  await page.locator('input[type=password]').fill('WalterUpdated456!');
  await page.getByRole('button', { name: 'Sign in', exact: true }).click();
  await page.getByRole('navigation', { name: 'Primary' }).getByRole('button', { name: 'Tasks' }).click();
  await expect(page.getByRole('heading', { level: 1 })).toBeVisible();
  const narrow = viewport.width <= 720;
  const lists = page.getByRole('navigation', { name: 'Task lists' });
  const open = async (name) => {
    if (narrow) await page.locator('.kc-picker > summary').click();
    await lists.getByRole('button', { name: new RegExp(`^${name}`) }).click();
    await expect(page.getByRole('heading', { level: 1, name })).toBeVisible();
  };
  // One left column: the lists live in the app sidebar slot.
  await expect(page.locator('.app-sidebar-slot .tk-sidebar')).toHaveCount(1);
  await open('Inbox');
  if (!narrow) {
    // Choosing a list that already fits never scrolls the sidebar (scrollIntoView "nearest").
    const slot = page.locator('.app-sidebar-slot');
    await slot.evaluate((el) => { el.scrollTop = 0; });
    await lists.getByRole('button', { name: /^Today/ }).click();
    expect(await slot.evaluate((el) => el.scrollTop)).toBe(0);
    await open('Inbox');
  }

  const title = `Spec ${testInfo.project.name} ${Date.now()}`;
  const quick = page.getByLabel('Quick add a task');
  await quick.fill(`${title} tomorrow !high #spec`);
  await expect(page.locator('#tk-quick-preview')).toContainText('High priority');
  await expect(page.locator('#tk-quick-preview')).toContainText('#spec');
  await quick.press('Enter');
  const row = page.locator('.tk-row', { hasText: title });
  await expect(row).toContainText('Tomorrow');
  await expect(row).toContainText('High');
  await expect(row).toHaveAttribute('data-priority', 'high');

  await row.getByRole('button', { name: new RegExp(title) }).click();
  const dialog = page.getByRole('dialog', { name: 'Edit task' });
  await expect(dialog.getByLabel('Title')).toHaveValue(title);
  await page.keyboard.press('Escape');
  await expect(dialog).toHaveCount(0);

  await row.getByRole('checkbox', { name: `Complete ${title}` }).click();
  await expect(row).toHaveCount(0);
  await open('All tasks');
  await page.getByRole('navigation', { name: 'All tasks views' }).getByRole('button', { name: 'Completed' }).click();
  await expect(page.locator('.tk-row', { hasText: title })).toBeVisible();

  // The capture box, from anywhere: n outside fields.
  await page.locator('h1').click();
  await page.keyboard.press('n');
  const capture = page.getByRole('dialog', { name: 'Add' });
  await expect(capture).toBeVisible();

  const pasteFile = (bytes, name, type) =>
    capture.locator('#capture-text').evaluate((el, { bytes: raw, name: n, type: t }) => {
      const dt = new DataTransfer();
      dt.items.add(new File([new Uint8Array(raw)], n, { type: t }));
      const ev = new ClipboardEvent('paste', { bubbles: true, cancelable: true, clipboardData: dt });
      el.dispatchEvent(ev);
    }, { bytes, name, type });

  // Non-image bytes labelled image/png and mismatched image bytes are refused before upload.
  await pasteFile([0x4d, 0x5a, 0x90, 0x00, 0x03, 0x00, 0x00, 0x00, 0x04, 0x00, 0x00, 0x00], 'fake.png', 'image/png');
  await expect(capture.getByRole('alert')).toHaveText('That paste is not a PNG, JPEG or WebP image.');
  await expect(capture.locator('.tk-image')).toHaveCount(0);

  await pasteFile([0xff, 0xd8, 0xff, 0xe0, 0x00, 0x10, 0x4a, 0x46, 0x49, 0x46, 0x00, 0x01], 'mismatch.png', 'image/png');
  await expect(capture.getByRole('alert')).toHaveText('The pasted file does not match its declared image type.');
  await expect(capture.locator('.tk-image')).toHaveCount(0);

  // A real 1x1 PNG matching its declared type attaches, submits, and serves back as image/png.
  const png1x1 = [
    0x89, 0x50, 0x4e, 0x47, 0x0d, 0x0a, 0x1a, 0x0a, 0x00, 0x00, 0x00, 0x0d, 0x49, 0x48, 0x44, 0x52,
    0x00, 0x00, 0x00, 0x01, 0x00, 0x00, 0x00, 0x01, 0x08, 0x06, 0x00, 0x00, 0x00, 0x1f, 0x15, 0xc4,
    0x89, 0x00, 0x00, 0x00, 0x0a, 0x49, 0x44, 0x41, 0x54, 0x78, 0x9c, 0x63, 0x00, 0x01, 0x00, 0x00,
    0x05, 0x00, 0x01, 0x0d, 0x0a, 0x2d, 0xb4, 0x00, 0x00, 0x00, 0x00, 0x49, 0x45, 0x4e, 0x44, 0xae,
    0x42, 0x60, 0x82,
  ];
  await pasteFile(png1x1, 'shot.png', 'image/png');
  await expect(capture.locator('.tk-image img')).toBeVisible();
  await expect(capture.getByRole('alert')).toHaveCount(0);
  const [createRes] = await Promise.all([
    page.waitForResponse((r) => r.request().method() === 'POST' && /\/api\/calendars\/[^/]+\/tasks$/.test(r.url())),
    capture.getByRole('button', { name: 'Add' }).click(),
  ]);
  expect(createRes.status()).toBe(201);
  const created = await createRes.json();
  await expect(capture).toHaveCount(0);
  const imgRes = await context.request.get(`/api/tasks/${encodeURIComponent(created.calendar_id)}/${encodeURIComponent(created.uid)}/images/0`);
  expect(imgRes.status()).toBe(200);
  expect(imgRes.headers()['content-type']).toBe('image/png');

  expect(await page.evaluate(() => document.documentElement.scrollWidth <= window.innerWidth)).toBe(true);
  expect(violations).toEqual([]);
  await context.close();
});
