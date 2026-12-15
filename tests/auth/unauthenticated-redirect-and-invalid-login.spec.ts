// spec: specs/norisk-mvp.plan.md
// seed: tests/seed.spec.ts

import { test, expect, DEFAULT_ADMIN_PASSWORD } from '../fixtures';

test.describe('Авторизация и управление сессией (обычный режим)', () => {
  test('unauthenticated-redirect-and-invalid-login', async ({ page }) => {
    // 1. Открыть защищённую страницу /queue без авторизации.
    const response = await page.goto('/queue');
    expect(response).not.toBeNull();

    const redirectedFrom = response!.request().redirectedFrom();
    expect(redirectedFrom).not.toBeNull();
    const redirectResponse = await redirectedFrom!.response();
    expect(redirectResponse?.status()).toBe(303);
    expect(redirectResponse?.headers()['location']).toBe('/login');

    await expect(page).toHaveURL(/\/login$/);
    await expect(page.getByRole('heading', { name: 'Вход в рабочую панель' })).toBeVisible();
    await expect(page.getByRole('textbox', { name: 'Имя оператора' })).toBeVisible();
    await expect(page.getByRole('textbox', { name: 'Пароль' })).toBeVisible();
    await expect(page.getByRole('button', { name: 'Войти в панель' })).toBeVisible();

    await expect(page.getByText('NORISK_DEMO_MODE=true')).toHaveCount(0);
    await expect(page.getByRole('button', { name: 'Войти в демо' })).toHaveCount(0);

    // 2. Оставить поле «Имя оператора» пустым, ввести корректный пароль и проверить отклонение.
    const operatorInput = page.getByRole('textbox', { name: 'Имя оператора' });
    const passwordInput = page.getByRole('textbox', { name: 'Пароль' });
    const submitButton = page.getByRole('button', { name: 'Войти в панель' });

    await operatorInput.fill('');
    await passwordInput.fill(DEFAULT_ADMIN_PASSWORD);
    const isEmptyOperatorValid = await operatorInput.evaluate((el: HTMLInputElement) =>
      el.checkValidity(),
    );
    expect(isEmptyOperatorValid).toBe(false);

    // Отправка одних пробелов обходит HTML5 required и должна отклоняться сервером с HTTP 401.
    await operatorInput.fill('   ');
    await passwordInput.fill(DEFAULT_ADMIN_PASSWORD);
    const whitespaceLoginPromise = page.waitForResponse(
      (res) => new URL(res.url()).pathname === '/login' && res.request().method() === 'POST',
    );
    await submitButton.click();
    const whitespaceLoginResponse = await whitespaceLoginPromise;

    expect(whitespaceLoginResponse.status()).toBe(401);
    await expect(page).toHaveURL(/\/login$/);
    const whitespaceAlert = page.getByRole('alert');
    await expect(whitespaceAlert).toBeVisible();
    await expect(whitespaceAlert).toHaveText('Неверные учётные данные или не указано имя оператора.');
    await expect(whitespaceAlert).not.toContainText(DEFAULT_ADMIN_PASSWORD);

    // 3. Ввести «Имя оператора» = Анна Смирнова, неверный пароль wrong-password и нажать «Войти в панель».
    await operatorInput.fill('Анна Смирнова');
    await passwordInput.fill('wrong-password');
    const wrongPassLoginPromise = page.waitForResponse(
      (res) => new URL(res.url()).pathname === '/login' && res.request().method() === 'POST',
    );
    await submitButton.click();
    const wrongPassLoginResponse = await wrongPassLoginPromise;

    expect(wrongPassLoginResponse.status()).toBe(401);
    await expect(page).toHaveURL(/\/login$/);
    const wrongPassAlert = page.getByRole('alert');
    await expect(wrongPassAlert).toBeVisible();
    await expect(wrongPassAlert).toHaveText('Неверные учётные данные или не указано имя оператора.');
    await expect(wrongPassAlert).not.toContainText('wrong-password');
    await expect(wrongPassAlert).not.toContainText(DEFAULT_ADMIN_PASSWORD);
    await expect(operatorInput).toHaveValue('Анна Смирнова');
  });
});
