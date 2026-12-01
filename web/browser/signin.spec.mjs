import { expect, test } from '@playwright/test';

async function signInSettings(page, fields) {
  await page.route('**/api/settings', async (route) => {
    const response = await route.fetch();
    await route.fulfill({ response, json: { ...await response.json(), ...fields } });
  });
}

test('hosted deep links start SSO without a form and wait for an explicit retry on failure', async ({ page }) => {
  await signInSettings(page, { sso_required: true, signin_name: 'Zentri.me Account' });
  await page.addInitScript(() => {
    const observer = new MutationObserver(() => {
      if (document.querySelector('#login-email, #login-username, #login-password')) {
        sessionStorage.setItem('saw-sign-in-form', 'yes');
      }
    });
    observer.observe(document, { childList: true, subtree: true });
  });
  const starts = [];
  page.on('request', (request) => {
    const url = new URL(request.url());
    if (url.pathname === '/api/sso/kysignon/login') starts.push(url.searchParams);
  });

  await page.goto('/?view=week#/tasks');
  await expect(page.getByRole('heading', { name: "Couldn't sign in" })).toBeVisible();
  expect(starts).toHaveLength(1);
  expect(starts[0].get('return_to')).toBe('/?view=week#/tasks');
  expect(await page.evaluate(() => sessionStorage.getItem('saw-sign-in-form'))).toBeNull();

  await page.reload();
  await expect(page.getByRole('button', { name: 'Try again' })).toBeVisible();
  expect(starts).toHaveLength(1);
  await page.getByRole('button', { name: 'Try again' }).click();
  await expect.poll(() => starts.length).toBe(2);
  expect(starts[1].get('retry')).toBe('1');
  expect(starts[1].get('return_to')).toBe('/?view=week#/tasks');
  await expect(page.getByRole('heading', { name: "Couldn't sign in" })).toBeVisible();
});

test('self-hosted suite email offers a hinted redirect and a working password fallback', async ({ page }) => {
  await signInSettings(page, { signin_name: 'Zentri.me Account' });
  await page.route('**/api/auth/signin-route', async (route) => {
    const { email } = route.request().postDataJSON();
    expect(email).toBe('walter@suite.example');
    await route.fulfill({ json: { method: 'sso' } });
  });
  await page.setExtraHTTPHeaders({ 'X-Forwarded-For': '203.0.113.48' });
  await page.goto('/#/tasks');
  await expect(page.getByLabel('Email', { exact: true })).toBeVisible();
  await expect(page.getByLabel('Password', { exact: true })).toHaveCount(0);
  await page.getByLabel('Email', { exact: true }).fill('walter@suite.example');
  await page.getByRole('button', { name: 'Continue', exact: true }).click();
  const link = page.getByRole('link', { name: 'Continue with Zentri.me Account' });
  await expect(link).toBeFocused();
  const start = new URL(await link.getAttribute('href'), page.url());
  expect(start.pathname).toBe('/api/sso/kysignon/login');
  expect(start.searchParams.get('login_hint')).toBe('walter@suite.example');
  expect(start.searchParams.get('return_to')).toBe('/#/tasks');
  await page.getByRole('button', { name: 'Use a password instead' }).click();
  await page.getByLabel('Username', { exact: true }).fill('walter');
  await page.getByLabel('Password', { exact: true }).fill('WalterUpdated456!');
  await page.getByRole('button', { name: 'Sign in', exact: true }).click();
  await expect(page.getByRole('button', { name: 'Sign out', exact: true }).first()).toBeVisible();
});
