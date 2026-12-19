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
    await expect(importResult).toContainText('Клиентов: 40 (оценено: 38, без оценки: 2)');
    await expect(importResult).toContainText('Новые назначения: work — 7, control — 3');
    await expect(importResult).toContainText('События diff: продлено — 0, ушло — 0');

    const historyRow = page
      .getByRole('region', { name: 'История последних прогонов импорта' })
      .locator('tbody tr')
      .first();
    await expect(historyRow).toContainText('Демо');
    await expect(historyRow).toContainText('Завершён');

    // 5. Перейти по «Перейти в очередь →», проверить вкладку «Низкий риск (< 70)», пропустить demo_002 и отметить contacted для demo_001.
    await importResult.getByRole('link', { name: 'Перейти в очередь →' }).click();
    await expect(page).toHaveURL(/\/queue/);

    const tabsNav = page.getByRole('navigation', { name: 'Вкладки очереди' });
    await expect(tabsNav.getByRole('link', { name: 'Рабочая очередь 7' })).toBeVisible();
    await expect(tabsNav.getByRole('link', { name: 'Контроль (только чтение) 3' })).toBeVisible();
    await expect(tabsNav.getByRole('link', { name: 'Низкий риск (< 70) 28' })).toBeVisible();
    await expect(tabsNav.getByRole('link', { name: 'Без оценки 2' })).toBeVisible();

    await tabsNav.getByRole('link', { name: 'Низкий риск (< 70) 28' }).click();
    await expect(page).toHaveURL(/tab=low_risk/);
    await expect(page.locator('#queue-table')).toContainText('ООО «СибСтрой»');
    await expect(page.locator('#queue-table')).toContainText('ООО «УралТех»');
    await expect(page.locator('#queue-table tbody tr').first().getByRole('button')).toHaveCount(0);

    await tabsNav.getByRole('link', { name: 'Рабочая очередь 7' }).click();
    await expect(page).toHaveURL(/tab=work/);

    const skipPromise = page.waitForResponse(
      (res) => /\/customers\/\d+\/actions$/.test(new URL(res.url()).pathname) && res.request().method() === 'POST',
    );
    await page.getByRole('button', { name: 'Пропустить АО «ТехноПромСнаб»' }).click();
    expect((await skipPromise).status()).toBe(200);
    await expect(page.locator('tbody tr', { hasText: 'demo_002' })).toContainText('Пропущен');

    await page.getByRole('link', { name: 'ООО «СеверЛогистик»', exact: true }).click();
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
    await expect(actionPanel.getByRole('listitem').first()).toContainText('Риск: 74');

    // 6. Перейти в «Импорт» (/import) и нажать «2. Загрузить демо-снимок 2 (День 8)».
    await page.getByRole('navigation', { name: 'Разделы' }).getByRole('link', { name: 'Импорт' }).click();
    await expect(page).toHaveURL(/\/import$/);

    const load2Promise = page.waitForResponse(
      (res) => new URL(res.url()).pathname === '/demo/load' && res.request().method() === 'POST',
    );
    await page.getByRole('button', { name: '2. Загрузить демо-снимок 2 (День 8)' }).click();
    expect((await load2Promise).status()).toBe(200);

    await expect(importResult).toContainText('08.12.2026');
    await expect(importResult).toContainText('Клиентов: 40 (оценено: 35, без оценки: 5)');
    await expect(importResult).toContainText('Новые назначения: work — 0, control — 0');

    // 7. Перейти по «Открыть отчёт →» на /report.
    await importResult.getByRole('link', { name: 'Открыть отчёт →' }).click();
    await expect(page).toHaveURL(/\/report$/);

    const reportBody = page.locator('#report-body');
    await expect(reportBody.getByRole('status')).toContainText('Внимание: предварительный результат');
    await expect(reportBody.getByRole('status')).toContainText('менее 20 клиентов с исходами');
    await expect(reportBody.getByText('+33.3 п.п.')).toHaveCount(1);

    const mainTable = page.getByRole('region', { name: 'Сравнение рабочей и контрольной групп' });
    await expect(
      mainTable.locator('tbody tr', { hasText: 'Рабочая (work, ITT)' }).locator('td'),
    ).toHaveText(['7', '6', '4', '1', '1', '66.7%', '57.1%', '67 100,00 ₽', '1 (1 усл.)']);
    await expect(
      mainTable.locator('tbody tr', { hasText: 'Контрольная (control)' }).locator('td'),
    ).toHaveText(['3', '3', '1', '2', '0', '33.3%', '33.3%', '950,00 ₽', '0 (0 усл.)']);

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
