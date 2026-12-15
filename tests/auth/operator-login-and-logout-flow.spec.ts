// spec: specs/norisk-mvp.plan.md
// seed: tests/seed.spec.ts

import { test, expect, DEFAULT_ADMIN_PASSWORD, DEFAULT_OPERATOR_NAME } from '../fixtures';

test.describe('Авторизация и управление сессией (обычный режим)', () => {
  test('operator-login-and-logout-flow', async ({ page, context }) => {
    // Предусловие: пользователь не авторизован и нет cookie сессии.
    expect(await context.cookies()).toHaveLength(0);
    await page.goto('/login');
    await expect(page.getByRole('heading', { name: 'Вход в рабочую панель' })).toBeVisible();
    const preAuthCookie = (await context.cookies()).find((c) => c.name === 'norisk_session');

    // 1. Ввести «Имя оператора» = Анна Смирнова, «Пароль» = test-secret-pass и нажать «Войти в панель».
    await page.getByRole('textbox', { name: 'Имя оператора' }).fill(DEFAULT_OPERATOR_NAME);
    await page.getByRole('textbox', { name: 'Пароль' }).fill(DEFAULT_ADMIN_PASSWORD);

    const loginResponsePromise = page.waitForResponse(
      (res) => new URL(res.url()).pathname === '/login' && res.request().method() === 'POST',
    );
    await page.getByRole('button', { name: 'Войти в панель' }).click();
    const loginResponse = await loginResponsePromise;
    expect(loginResponse.status()).toBe(303);

    await expect(page).toHaveURL(/\/import$/);

    const banner = page.getByRole('banner');
    const nav = page.getByRole('navigation', { name: 'Разделы' });
    await expect(nav.getByRole('link', { name: 'Импорт' })).toBeVisible();
    await expect(nav.getByRole('link', { name: 'Очередь' })).toBeVisible();
    await expect(nav.getByRole('link', { name: 'Отчёт' })).toBeVisible();
    await expect(banner).toContainText(`Оператор: ${DEFAULT_OPERATOR_NAME}`);
    await expect(banner.getByRole('button', { name: 'Выйти' })).toBeVisible();

    const cookiesAfterLogin = await context.cookies();
    const sessionCookie = cookiesAfterLogin.find((c) => c.httpOnly && c.value.length > 0);
    expect(sessionCookie, 'Expected an HttpOnly session cookie after login').toBeDefined();
    if (preAuthCookie) {
      expect(sessionCookie!.value).not.toBe(preAuthCookie.value);
    }

    // 2. Нажать кнопку «Выйти» в шапке (POST /logout).
    const logoutResponsePromise = page.waitForResponse(
      (res) => new URL(res.url()).pathname === '/logout' && res.request().method() === 'POST',
    );
    await banner.getByRole('button', { name: 'Выйти' }).click();
    const logoutResponse = await logoutResponsePromise;
    expect(logoutResponse.status()).toBe(303);
    await expect(page).toHaveURL(/\/login$/);

    // 3. Перейти напрямую по URL /queue после выхода.
    const queueResponse = await page.goto('/queue');
    const redirectFromQueue = queueResponse?.request().redirectedFrom();
    expect((await redirectFromQueue?.response())?.status()).toBe(303);
    await expect(page).toHaveURL(/\/login$/);
  });
});
