// spec: docs/spec.md
// seed: tests/seed.spec.ts

import { test, expect } from '../fixtures';
import type { Page } from '@playwright/test';

async function assertNoHorizontalOverflow(page: Page): Promise<void> {
  const metrics = await page.evaluate(() => ({
    scrollWidth: document.documentElement.scrollWidth,
    innerWidth: window.innerWidth,
  }));
  expect(
    metrics.scrollWidth,
    `Horizontal overflow on ${page.url()}: scrollWidth=${metrics.scrollWidth} > innerWidth=${metrics.innerWidth}`,
  ).toBeLessThanOrEqual(metrics.innerWidth + 1);
}

test.describe('Публичный лендинг, обратная связь и авто-сидируемое демо (public_demo)', () => {
  test.use({ noriskMode: 'public_demo' });

  test('public-landing-feedback-and-autoseed-demo-flow', async ({ page, runtimeMonitor }) => {
    // 1. GET / открывает публичный лендинг (200, URL остаётся /, видна CTA-кнопка).
    await page.setViewportSize({ width: 1440, height: 900 });
    const landingRes = await page.goto('/');
    expect(landingRes?.status()).toBe(200);
    expect(new URL(page.url()).pathname).toBe('/');

    const ctaButton = page.getByRole('button', { name: 'Открыть живое демо в 1 клик' });
    await expect(ctaButton).toBeVisible();
    await expect(page.locator('body')).toContainText('170 тестовых клиентов уже загружены');

    // 2. Проверка отсутствия горизонтального переполнения на desktop 1440×900 и mobile 390×844.
    await assertNoHorizontalOverflow(page);

    await page.setViewportSize({ width: 390, height: 844 });
    await assertNoHorizontalOverflow(page);
    await expect(ctaButton).toBeVisible();

    await page.setViewportSize({ width: 1440, height: 900 });

    // 3. Гигиена браузера: 0 ошибок страницы/консоли (до намеренного 422), 0 CSP-нарушений и 0 внешних сетевых запросов.
    expect(runtimeMonitor.pageErrors, 'Expected strictly 0 unhandled pageerror events').toEqual([]);
    expect(runtimeMonitor.consoleErrors, 'Expected strictly 0 console.error entries before intentional 422').toEqual([]);
    expect(runtimeMonitor.cspViolations, 'Expected strictly 0 CSP violations').toEqual([]);

    // 4. HTMX-поток формы обратной связи (POST /feedback): слишком короткое сообщение -> 422, валидное -> 200.
    const roleField = page.getByRole('textbox', { name: /Роль или контакт/ });
    const messageField = page.getByRole('textbox', { name: 'Сообщение' });
    const submitFeedbackBtn = page.getByRole('button', { name: 'Отправить отзыв' });
    const feedbackResult = page.locator('#feedback-result');

    // Пробелы обходят клиентский minlength="3", чтобы дойти до серверной валидации TrimSpace("ок") -> 422.
    await messageField.fill('  ок  ');
    const shortFeedbackPromise = page.waitForResponse(
      (res) => new URL(res.url()).pathname === '/feedback' && res.request().method() === 'POST',
    );
    await submitFeedbackBtn.click();
    const shortFeedbackRes = await shortFeedbackPromise;
    expect(shortFeedbackRes.status()).toBe(422);
    await expect(feedbackResult).toBeVisible();
    await expect(feedbackResult).toContainText('Сообщение должно содержать от 3 до 2000 символов.');

    await roleField.fill('Тестовый оператор');
    await messageField.fill('Понятная очередь рисков, удобно смотреть потери в рублях.');
    const validFeedbackPromise = page.waitForResponse(
      (res) => new URL(res.url()).pathname === '/feedback' && res.request().method() === 'POST',
    );
    await submitFeedbackBtn.click();
    const validFeedbackRes = await validFeedbackPromise;
    expect(validFeedbackRes.status()).toBe(200);
    await expect(feedbackResult).toBeVisible();
    await expect(feedbackResult).toContainText('Спасибо! Отзыв сохранён.');

    // 5. Клик «Открыть живое демо в 1 клик» (POST /demo/start) -> прямой редирект на /queue с предзагруженными клиентами.
    const demoStartPromise = page.waitForResponse(
      (res) => new URL(res.url()).pathname === '/demo/start' && res.request().method() === 'POST',
    );
    await ctaButton.click();
    const demoStartRes = await demoStartPromise;
    expect(demoStartRes.status()).toBe(303);
    await expect(page).toHaveURL(/\/queue$/);

    const queueTable = page.locator('#queue-table');
    await expect(queueTable).toBeVisible();
    await expect(queueTable).toContainText('ООО «СеверЛогистик»');
    await expect(queueTable).toContainText('24 460,00 ₽');

    // 6. Демо-баннер сохраняет точный текст и ссылки на /landing и /landing#feedback.
    const demoBanner = page.locator('.demo-banner');
    await expect(demoBanner).toBeVisible();
    await expect(demoBanner).toContainText(
      'Включён демо-режим: используются тестовые данные, загрузка произвольных CSV отключена.',
    );
    const bannerNav = demoBanner.getByRole('navigation', { name: 'Ссылки проекта' });
    await expect(bannerNav.getByRole('link', { name: 'О проекте' })).toHaveAttribute('href', '/landing');
    await expect(bannerNav.getByRole('link', { name: 'Оставить отзыв' })).toHaveAttribute(
      'href',
      '/landing#feedback',
    );

    // 6.1. Авторизованный пользователь на /landing видит самостоятельную страницу без app-shell/sider/header и с кнопкой «В очередь».
    await page.goto('/landing');
    await expect(page.locator('.landing-topbar')).toContainText('В очередь');
    await expect(page.locator('.ant-app-shell')).toHaveCount(0);
    await expect(page.locator('.ant-sider')).toHaveCount(0);
    await expect(page.locator('.ant-header')).toHaveCount(0);

    // 7. Перейти на /import, нажать «Сбросить демо» -> 200, восстановлен снимок 1, на /queue всё ещё есть ООО «СеверЛогистик».
    await page.goto('/import');
    await expect(page).toHaveURL(/\/import$/);

    const resetPromise = page.waitForResponse(
      (res) => new URL(res.url()).pathname === '/demo/reset' && res.request().method() === 'POST',
    );
    await page.getByRole('button', { name: 'Сбросить демо' }).click();
    const resetRes = await resetPromise;
    expect(resetRes.status()).toBe(200);

    const importResult = page.locator('#import-result');
    await expect(importResult).toBeVisible();
    await expect(importResult).toContainText('снимок 1');

    await page.getByRole('navigation', { name: 'Разделы' }).getByRole('link', { name: 'Очередь' }).click();
    await expect(page).toHaveURL(/\/queue$/);
    await expect(queueTable).toContainText('ООО «СеверЛогистик»');
    await expect(queueTable).toContainText('24 460,00 ₽');

    // Финальная гигиена браузера: допускается только ожидаемая запись браузера о намеренном HTTP 422 на POST /feedback.
    expect(runtimeMonitor.pageErrors, 'Expected strictly 0 unhandled pageerror events').toEqual([]);
    const unexpectedConsoleErrors = runtimeMonitor.consoleErrors.filter(
      (msg) => msg !== 'Failed to load resource: the server responded with a status of 422 (Unprocessable Entity)',
    );
    expect(unexpectedConsoleErrors, 'Expected strictly 0 unexpected console.error entries').toEqual([]);
    expect(runtimeMonitor.consoleErrors.length).toBeLessThanOrEqual(1);
    expect(runtimeMonitor.cspViolations, 'Expected strictly 0 CSP violations').toEqual([]);
    expect(runtimeMonitor.requests.length).toBeGreaterThan(0);

    const externalRequests = runtimeMonitor.requests.filter((req) => {
      const parsed = new URL(req.url);
      if (parsed.protocol === 'data:' || parsed.protocol === 'blob:') {
        return false;
      }
      return parsed.hostname !== '127.0.0.1' && parsed.hostname !== 'localhost';
    });
    expect(externalRequests, 'Expected strictly 0 external network requests').toEqual([]);
  });
});
