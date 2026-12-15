// spec: specs/norisk-mvp.plan.md
// seed: tests/seed.spec.ts

import { test, expect } from '../fixtures';

test.describe('Интерактивный демо-режим (NORISK_DEMO_MODE=true)', () => {
  test.use({ noriskMode: 'demo' });

  test('demo-mode-one-click-login-and-full-60s-cycle', async ({ page }) => {
    // 1. Открыть корневой URL /.
    await page.goto('/');
    await expect(page).toHaveURL(/\/login$/);

    await expect(page.locator('body')).toContainText(
      'Включён демо-режим (NORISK_DEMO_MODE=true): используются синтетические данные, загрузка произвольных CSV отключена.',
    );
    await expect(page.locator('body')).toContainText('Войти в демо в 1 клик');
    await expect(page.getByRole('textbox', { name: 'Имя оператора' })).toHaveValue('Демо-оператор');
    await expect(page.getByRole('textbox', { name: 'Пароль' })).toHaveCount(0);
    await expect(page.getByRole('button', { name: 'Войти в демо' })).toBeVisible();

    // 2. Нажать «Войти в демо» (вход в 1 клик).
    await page.getByRole('button', { name: 'Войти в демо' }).click();
    await expect(page).toHaveURL(/\/import$/);

    const banner = page.getByRole('banner');
    await expect(banner).toContainText('DEMO');
    await expect(banner).toContainText('Оператор: Демо-оператор');

    await expect(page.locator('input[type="file"]')).toHaveCount(0);
    await expect(page.locator('main')).toContainText(
      '152-ФЗ · Демо-режим: загрузка произвольных CSV с реальными ПДн отключена.',
    );
    await expect(
      page.getByRole('button', { name: '1. Загрузить демо-снимок 1 (День 1)' }),
    ).toBeVisible();
    await expect(
      page.getByRole('button', { name: '2. Загрузить демо-снимок 2 (День 8)' }),
    ).toBeVisible();
    await expect(page.getByRole('button', { name: 'Сбросить демо' })).toBeVisible();
    const templateLink = page.getByRole('link', { name: 'Скачать шаблон CSV' });
    await expect(templateLink).toBeVisible();
    await expect(templateLink).toHaveAttribute('href', '/demo/template.csv');

    // 3. Проверить скачивание шаблона CSV по /demo/template.csv в авторизованной сессии.
    const templateRes = await page.request.get('/demo/template.csv');
    expect(templateRes.status()).toBe(200);
    expect(templateRes.headers()['content-type']).toContain('text/csv; charset=utf-8');
    const csvLines = (await templateRes.text()).trim().split(/\r?\n/);
    expect(csvLines[0]).toBe(
      'account_id,service_id,display_name,email,balance,plan_name,price,payment_term,status,created_at,expires_at,auto_prolong',
    );
    expect(csvLines.length).toBeGreaterThanOrEqual(2);
    expect(csvLines[1]).toContain('@example.');

    // 4. Нажать «1. Загрузить демо-снимок 1 (День 1)».
    const load1Promise = page.waitForResponse(
      (res) => new URL(res.url()).pathname === '/demo/load' && res.request().method() === 'POST',
    );
    await page.getByRole('button', { name: '1. Загрузить демо-снимок 1 (День 1)' }).click();
    expect((await load1Promise).status()).toBe(200);

    const importResult = page.locator('#import-result');
    await expect(importResult).toContainText('01.12.2026');
    await expect(importResult).toContainText('Клиентов: 5 (оценено: 4, без оценки: 1)');
    await expect(importResult).toContainText('Новые назначения: work — 2, control — 1');
    await expect(importResult).toContainText('События diff: продлено — 0, ушло — 0');

    const historyRow = page
      .getByRole('region', { name: 'История последних прогонов импорта' })
      .locator('tbody tr')
      .first();
    await expect(historyRow).toContainText('Демо');
    await expect(historyRow).toContainText('Завершён');

    // 5. Перейти по «Перейти в очередь →», пропустить acc_105 и отметить contacted для acc_101.
    await importResult.getByRole('link', { name: 'Перейти в очередь →' }).click();
    await expect(page).toHaveURL(/\/queue/);

    const skipPromise = page.waitForResponse(
      (res) => /\/customers\/\d+\/actions$/.test(new URL(res.url()).pathname) && res.request().method() === 'POST',
    );
    await page.getByRole('button', { name: 'Пропустить Эпсилон' }).click();
    expect((await skipPromise).status()).toBe(200);
    await expect(page.locator('tbody tr', { hasText: 'acc_105' })).toContainText('Пропущен');

    await page.getByRole('link', { name: 'ООО Альфа', exact: true }).click();
    await expect(page).toHaveURL(/\/customers\/\d+/);

    const contactedPromise = page.waitForResponse(
      (res) => /\/customers\/\d+\/actions$/.test(new URL(res.url()).pathname) && res.request().method() === 'POST',
    );
    await page
      .getByRole('button', { name: 'Скопировать черновик и отметить contacted' })
      .click();
    expect((await contactedPromise).status()).toBe(200);

    const actionPanel = page.locator('#action-panel');
    await expect(actionPanel).toContainText('Статус: Связались');
    await expect(actionPanel.getByRole('listitem').first()).toContainText('Оператор: Демо-оператор');
    await expect(actionPanel.getByRole('listitem').first()).toContainText('Риск: 75');

    // 6. Перейти в «Импорт» (/import) и нажать «2. Загрузить демо-снимок 2 (День 8)».
    await page.getByRole('navigation', { name: 'Разделы' }).getByRole('link', { name: 'Импорт' }).click();
    await expect(page).toHaveURL(/\/import$/);

    const load2Promise = page.waitForResponse(
      (res) => new URL(res.url()).pathname === '/demo/load' && res.request().method() === 'POST',
    );
    await page.getByRole('button', { name: '2. Загрузить демо-снимок 2 (День 8)' }).click();
    expect((await load2Promise).status()).toBe(200);

    await expect(importResult).toContainText('08.12.2026');
    await expect(importResult).toContainText('Клиентов: 5 (оценено: 3, без оценки: 2)');
    await expect(importResult).toContainText('События diff: продлено — 2, ушло — 2');

    // 7. Перейти по «Открыть отчёт →» на /report.
    await importResult.getByRole('link', { name: 'Открыть отчёт →' }).click();
    await expect(page).toHaveURL(/\/report$/);

    const reportBody = page.locator('#report-body');
    await expect(reportBody.getByRole('status')).toContainText('Внимание: предварительный результат');
    await expect(reportBody.getByRole('status')).toContainText('менее 20 клиентов с исходами');
    await expect(reportBody.getByText('+50.0 п.п.')).toHaveCount(2);

    const mainTable = page.getByRole('region', { name: 'Сравнение рабочей и контрольной групп' });
    await expect(
      mainTable.locator('tbody tr', { hasText: 'Рабочая (work, ITT)' }).locator('td'),
    ).toHaveText(['2', '2', '1', '0', '1', '50.0%', '50.0%', '9 000,00 ₽', '0 (0 усл.)']);
    await expect(
      mainTable.locator('tbody tr', { hasText: 'Контрольная (control)' }).locator('td'),
    ).toHaveText(['1', '1', '0', '1', '0', '0.0%', '0.0%', '0,00 ₽', '0 (0 усл.)']);

    // 8. Вернуться на /import и нажать «Сбросить демо».
    await page.getByRole('navigation', { name: 'Разделы' }).getByRole('link', { name: 'Импорт' }).click();
    await expect(page).toHaveURL(/\/import$/);

    const resetPromise = page.waitForResponse(
      (res) => new URL(res.url()).pathname === '/demo/reset' && res.request().method() === 'POST',
    );
    await page.getByRole('button', { name: 'Сбросить демо' }).click();
    const resetRes = await resetPromise;
    expect([200, 303]).toContain(resetRes.status());

    await expect(page.locator('main')).toContainText(
      'Демо-данные очищены. Нажмите «1. Загрузить демо-снимок 1 (День 1)», чтобы начать сценарий заново.',
    );
    await expect(page.locator('main')).toContainText('Загруженных снимков пока нет');

    // Проверить чистую БД на /queue и /report.
    await page.goto('/queue');
    await expect(page.locator('#queue-table tbody tr')).toHaveCount(0);

    await page.goto('/report');
    await expect(page.locator('main')).toContainText('Нет завершённых снимков для расчёта отчёта');
    await expect(
      page.getByRole('region', { name: 'Сравнение рабочей и контрольной групп' }),
    ).toHaveCount(0);
  });
});
