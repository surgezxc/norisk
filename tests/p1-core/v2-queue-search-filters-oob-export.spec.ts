// spec: specs/norisk-v2-audit-improvements.plan.md
// seed: tests/seed.spec.ts

import { test, expect, loginAsOperator, importCsvSnapshot } from '../fixtures';

async function importInlineCsv(
  page: import('@playwright/test').Page,
  fileName: string,
  csvContent: string,
  asOf: string,
): Promise<void> {
  await page.goto('/import');
  await page.locator('#csv-file').setInputFiles({
    name: fileName,
    mimeType: 'text/csv',
    buffer: Buffer.from(csvContent, 'utf8'),
  });
  await page.getByLabel('Дата среза (опционально)').fill(asOf);
  const resPromise = page.waitForResponse(
    (res) => new URL(res.url()).pathname === '/import' && res.request().method() === 'POST',
  );
  await page.getByTestId('csv-upload-submit').click();
  expect((await resPromise).status()).toBe(200);
}

test.describe('Рабочий пульт /queue: поиск, сигналы, OOB-пропуск и экспорт CSV', () => {
  test.describe('Поиск (кириллица + ё) и быстрые фильтры сигналов', () => {
    test.use({ noriskEnv: { NORISK_VIP_LOSS_RUB: '3000' } });

    test('queue-search-cyrillic-yo-and-quick-signals', async ({ page, runtimeMonitor }) => {
      await loginAsOperator(page);

      const csv = [
        'account_id,service_id,display_name,email,phone,price,expires_at,status,balance,auto_prolong',
        'acc-vip,srv-v1,"ООО «Артём-Хост»",artem@example.test,+7 911 555-01-01,10000.00,2026-12-03,active,0,0',
        'acc-exp3,srv-e1,"ИП Вектор",vector@example.test,+7 922 777-02-02,3500.00,2026-12-04,active,0,0',
        'acc-susp,srv-s1,"ЗАО Облако",oblako@example.test,+7 933 888-03-03,1500.00,2026-12-10,suspended,0,0',
      ].join('\n');
      await importInlineCsv(page, 'signals.csv', csv, '2026-12-01');

      // 1. Открыть /queue и проверить отображение сроков окончания в строках.
      await page.goto('/queue');
      await expect(page.getByTestId('queue-expires-acc-vip')).toContainText('03.12.2026');
      await expect(page.getByTestId('queue-expires-acc-exp3')).toContainText('04.12.2026');
      await expect(page.getByTestId('queue-expires-acc-susp')).toContainText('10.12.2026');

      const searchInput = page.getByTestId('queue-search-input');
      const searchSubmit = page.getByTestId('queue-search-submit');

      // 2. Поиск кириллицей с «ё», с заменой на «е» и в разном регистре.
      for (const query of ['Артём', 'артем', 'АРТЁМ']) {
        const resPromise = page.waitForResponse(
          (res) => new URL(res.url()).pathname === '/queue' && res.request().method() === 'GET',
        );
        await searchInput.fill(query);
        await searchSubmit.click();
        expect((await resPromise).status()).toBe(200);

        await expect(page).toHaveURL(/q=/);
        await expect(page.getByTestId('queue-row-acc-vip')).toBeVisible();
        await expect(page.getByTestId('queue-row-acc-exp3')).toHaveCount(0);
        await expect(page.getByTestId('queue-row-acc-susp')).toHaveCount(0);
      }

      // 3. Поиск по external_id, email и фрагменту телефона.
      const idSearchRes = page.waitForResponse((res) => new URL(res.url()).pathname === '/queue');
      await searchInput.fill('acc-exp3');
      await searchSubmit.click();
      expect((await idSearchRes).status()).toBe(200);
      await expect(page.getByTestId('queue-row-acc-exp3')).toBeVisible();
      await expect(page.locator('#queue-table tbody tr')).toHaveCount(1);

      const emailSearchRes = page.waitForResponse((res) => new URL(res.url()).pathname === '/queue');
      await searchInput.fill('oblako@example.test');
      await searchSubmit.click();
      expect((await emailSearchRes).status()).toBe(200);
      await expect(page.getByTestId('queue-row-acc-susp')).toBeVisible();
      await expect(page.locator('#queue-table tbody tr')).toHaveCount(1);

      const phoneSearchRes = page.waitForResponse((res) => new URL(res.url()).pathname === '/queue');
      await searchInput.fill('922 777');
      await searchSubmit.click();
      expect((await phoneSearchRes).status()).toBe(200);
      await expect(page.getByTestId('queue-row-acc-exp3')).toBeVisible();
      await expect(page.locator('#queue-table tbody tr')).toHaveCount(1);

      // 4. Спецсимволы (%, _, ') и несуществующая строка -> 200 OK + пустое состояние.
      for (const special of ['%', '_', "'", 'неттакогоклиента']) {
        const resPromise = page.waitForResponse((res) => new URL(res.url()).pathname === '/queue');
        await searchInput.fill(special);
        await searchSubmit.click();
        expect((await resPromise).status()).toBe(200);
        await expect(page.getByTestId('queue-empty')).toBeVisible();
        await expect(page.getByTestId('queue-empty')).toContainText('Нет клиентов по текущему фильтру');
      }

      // 5. Сбросить поиск и проверить быстрые фильтры signal.
      await page.getByTestId('queue-filter-reset').click();
      await expect(page.locator('#queue-table tbody tr')).toHaveCount(3);

      const suspPromise = page.waitForResponse((res) => new URL(res.url()).pathname === '/queue');
      await page.getByTestId('signal-suspended').click();
      expect((await suspPromise).status()).toBe(200);
      await expect(page).toHaveURL(/signal=suspended/);
      await expect(page.getByTestId('queue-row-acc-susp')).toBeVisible();
      await expect(page.locator('#queue-table tbody tr')).toHaveCount(1);

      const exp3Promise = page.waitForResponse((res) => new URL(res.url()).pathname === '/queue');
      await page.getByTestId('signal-expiring-3d').click();
      expect((await exp3Promise).status()).toBe(200);
      await expect(page).toHaveURL(/signal=expiring_3d/);
      await expect(page.getByTestId('queue-row-acc-vip')).toBeVisible();
      await expect(page.getByTestId('queue-row-acc-exp3')).toBeVisible();
      await expect(page.getByTestId('queue-row-acc-susp')).toHaveCount(0);

      const vipPromise = page.waitForResponse((res) => new URL(res.url()).pathname === '/queue');
      await page.getByTestId('signal-vip').click();
      expect((await vipPromise).status()).toBe(200);
      await expect(page).toHaveURL(/signal=vip/);
      await expect(page.getByTestId('queue-row-acc-vip')).toBeVisible();
      await expect(page.getByTestId('queue-row-acc-vip')).toContainText('VIP-клиенты');
      await expect(page.locator('#queue-table tbody tr')).toHaveCount(1);

      // 6. Комбинация signal=expiring_3d + q=Вектор + смена сортировки.
      await page.getByTestId('signal-expiring-3d').click();
      await expect(page).toHaveURL(/signal=expiring_3d/);

      const comboSearch = page.waitForResponse((res) => new URL(res.url()).pathname === '/queue');
      await page.getByTestId('queue-search-input').fill('Вектор');
      await page.getByTestId('queue-search-submit').click();
      expect((await comboSearch).status()).toBe(200);
      await expect(page).toHaveURL(/signal=expiring_3d/);
      await expect(page).toHaveURL(/q=/);
      await expect(page.getByTestId('queue-row-acc-exp3')).toBeVisible();
      await expect(page.locator('#queue-table tbody tr')).toHaveCount(1);

      const sortPromise = page.waitForResponse((res) => new URL(res.url()).pathname === '/queue');
      await page.getByTestId('queue-sort-select').selectOption('risk_desc');
      expect((await sortPromise).status()).toBe(200);
      await expect(page).toHaveURL(/signal=expiring_3d/);
      await expect(page).toHaveURL(/sort=risk_desc/);
      await expect(page.getByTestId('queue-row-acc-exp3')).toBeVisible();

      expect(runtimeMonitor.consoleErrors).toEqual([]);
    });
  });

  test('queue-quick-skip-oob-and-status-toggle', async ({ page, runtimeMonitor }) => {
    await loginAsOperator(page);
    const snapRes = await importCsvSnapshot(page, 'snapshot_1.csv', '2026-12-01');
    expect(snapRes.status()).toBe(200);

    // 1. Открыть /queue?tab=work&status=pending.
    await page.goto('/queue?tab=work&status=pending');
    await expect(page.locator('#queue-table tbody tr')).toHaveCount(2);
    await expect(page.getByTestId('queue-row-acc_101')).toBeVisible();
    await expect(page.getByTestId('queue-row-acc_102')).toBeVisible();

    const kpiStrip = page.locator('#queue-kpi-strip');
    await expect(kpiStrip).toContainText('Осталось отработать');
    await expect(kpiStrip).toContainText('из 2 в работе · отработано 0');

    const startWorkBtn = page.getByTestId('start-work-btn');
    await expect(startWorkBtn).toBeVisible();
    const acc101Href = await page.getByTestId('customer-link-acc_101').getAttribute('href');
    const acc102Href = await page.getByTestId('customer-link-acc_102').getAttribute('href');
    const acc101ID = acc101Href!.match(/\/customers\/(\d+)/)![1];
    const acc102ID = acc102Href!.match(/\/customers\/(\d+)/)![1];
    await expect(startWorkBtn).toHaveAttribute('href', new RegExp(`/customers/${acc101ID}\\b`));

    const sidebarBadge = page.locator('#sidebar-queue-badge .ant-menu-badge');
    await expect(sidebarBadge).toHaveText('2');

    // Ставим маркер в window, чтобы гарантировать отсутствие полной перезагрузки.
    await page.evaluate(() => {
      (window as unknown as { __noFullReload?: string }).__noFullReload = 'kept';
    });

    // 2. Быстрый «Пропустить» по первой строке (acc_101) -> OOB-обновление.
    const skip1Promise = page.waitForResponse(
      (res) => /\/customers\/\d+\/actions$/.test(new URL(res.url()).pathname) && res.request().method() === 'POST',
    );
    await page.getByTestId('quick-skip-acc_101').click();
    expect((await skip1Promise).status()).toBe(200);

    await expect(page.getByTestId('queue-row-acc_101')).toHaveCount(0);
    await expect(page.getByTestId('queue-row-acc_102')).toBeVisible();
    await expect(kpiStrip).toContainText('из 2 в работе · отработано 1');
    await expect(startWorkBtn).toHaveAttribute('href', new RegExp(`/customers/${acc102ID}\\b`));
    await expect(sidebarBadge).toHaveText('1');
    expect(
      await page.evaluate(() => (window as unknown as { __noFullReload?: string }).__noFullReload),
    ).toBe('kept');

    // 3. Быстрый «Пропустить» по второй строке (acc_102) -> 0 pending, CTA и бейдж исчезают.
    const skip2Promise = page.waitForResponse(
      (res) => /\/customers\/\d+\/actions$/.test(new URL(res.url()).pathname) && res.request().method() === 'POST',
    );
    await page.getByTestId('quick-skip-acc_102').click();
    expect((await skip2Promise).status()).toBe(200);

    await expect(page.getByTestId('queue-empty')).toBeVisible();
    await expect(kpiStrip).toContainText('из 2 в работе · отработано 2');
    await expect(page.getByTestId('start-work-btn')).toHaveCount(0);
    await expect(sidebarBadge).toHaveCount(0);

    // 4. Переключиться на status=all -> видны обе строки со статусом «Пропущен» и кнопкой «Отменить».
    await page
      .getByRole('group', { name: 'Фильтр по статусу' })
      .getByRole('link', { name: 'Все', exact: true })
      .click();
    await expect(page).toHaveURL(/status=all/);
    await expect(page.getByTestId('queue-row-acc_101')).toHaveClass(/row-handled/);
    await expect(page.getByTestId('queue-row-acc_101')).toContainText('Пропущен');
    await expect(page.getByTestId('quick-undo-acc_101')).toBeVisible();
    await expect(page.getByTestId('quick-undo-acc_102')).toBeVisible();

    // 5. Нажать «Отменить» у acc_101 -> возврат в «Не отработан», обновление KPI, CTA и бейджа.
    const undoPromise = page.waitForResponse(
      (res) => /\/customers\/\d+\/actions$/.test(new URL(res.url()).pathname) && res.request().method() === 'POST',
    );
    await page.getByTestId('quick-undo-acc_101').click();
    expect((await undoPromise).status()).toBe(200);

    await expect(page.getByTestId('queue-row-acc_101')).toContainText('Не отработан');
    await expect(page.getByTestId('quick-skip-acc_101')).toBeVisible();
    await expect(kpiStrip).toContainText('из 2 в работе · отработано 1');
    await expect(page.getByTestId('start-work-btn')).toHaveAttribute(
      'href',
      new RegExp(`/customers/${acc101ID}\\b`),
    );
    await expect(sidebarBadge).toHaveText('1');

    expect(runtimeMonitor.consoleErrors).toEqual([]);
  });

  test('queue-export-csv-bom-and-formula-injection', async ({ page, runtimeMonitor }) => {
    await loginAsOperator(page);

    const csv = [
      'account_id,service_id,display_name,email,phone,plan_name,price,expires_at,status,balance,auto_prolong',
      'acc_inj1,srv_i1,"=CMD|\'/C calc\'!A0",inj1@example.test,+7 900 111-22-33,"VPS 1",15000.00,2026-12-02,active,0,0',
      'acc_inj2,srv_i2,"@evil_macro",inj2@example.test,+7 900 222-33-44,"VPS 2",4500.00,2026-12-03,active,0,0',
      'acc_inj3,srv_i3,"+SUM(1,2)",inj3@example.test,+7 900 444-55-66,"VPS 3",3500.00,2026-12-03,active,0,0',
      'acc_inj4,srv_i4,"-2+3",inj4@example.test,+7 900 555-66-77,"VPS 4",2500.00,2026-12-03,active,0,0',
      'acc_normal,srv_n1,"ООО «Безопасный»",safe@example.test,+7 900 333-44-55,"VPS Safe",1500.00,2026-12-03,active,0,0',
    ].join('\n');

    await page.goto('/import');
    await page.locator('#csv-file').setInputFiles({
      name: 'export_inj.csv',
      mimeType: 'text/csv',
      buffer: Buffer.from(csv, 'utf8'),
    });
    await page.getByLabel('Дата среза (опционально)').fill('2026-12-01');
    await page.getByTestId('import-queue-mode').getByText('Все в работу (без контроля)').click();
    await expect(page.getByTestId('import-mode-all-work')).toBeChecked();
    const impPromise = page.waitForResponse(
      (res) => new URL(res.url()).pathname === '/import' && res.request().method() === 'POST',
    );
    await page.getByTestId('csv-upload-submit').click();
    expect((await impPromise).status()).toBe(200);

    // 1. Обезличить acc_normal через 152-ФЗ.
    await page.goto('/queue');
    await page.getByTestId('customer-link-acc_normal').click();
    await expect(page).toHaveURL(/\/customers\/\d+/);
    await page.getByTestId('erase-confirm-input').fill('УДАЛИТЬ');
    await page.getByTestId('erase-submit').click();
    await expect(page).toHaveURL(/\/queue\?erased=1/);

    // 2. Проверить экспорт CSV всей рабочей очереди.
    await page.goto('/queue?tab=work');
    const exportHref = await page.getByTestId('queue-export-csv').getAttribute('href');
    expect(exportHref).toBeTruthy();

    const exportRes = await page.request.get(exportHref!);
    expect(exportRes.status()).toBe(200);
    expect(exportRes.headers()['content-type']).toContain('text/csv');
    expect(exportRes.headers()['content-disposition']).toMatch(/\.csv/);

    const rawBytes = await exportRes.body();
    expect(rawBytes[0]).toBe(0xef);
    expect(rawBytes[1]).toBe(0xbb);
    expect(rawBytes[2]).toBe(0xbf);

    const csvText = rawBytes.subarray(3).toString('utf8');
    expect(csvText).not.toContain('acc_normal');
    expect(csvText).not.toContain('Безопасный');
    expect(csvText).toContain("'=CMD|'/C calc'!A0");
    expect(csvText).toContain("'@evil_macro");
    expect(csvText).toContain("'+SUM(1,2)");
    expect(csvText).toContain("'-2+3");

    // 3. Применить фильтр q=evil_macro и проверить отфильтрованный экспорт CSV.
    const filterRes = page.waitForResponse((res) => new URL(res.url()).pathname === '/queue');
    await page.getByTestId('queue-search-input').fill('evil_macro');
    await page.getByTestId('queue-search-submit').click();
    expect((await filterRes).status()).toBe(200);

    const filteredHref = await page.getByTestId('queue-export-csv').getAttribute('href');
    expect(filteredHref).toContain('q=evil_macro');

    const filteredExportRes = await page.request.get(filteredHref!);
    expect(filteredExportRes.status()).toBe(200);
    const filteredText = (await filteredExportRes.body()).subarray(3).toString('utf8');
    expect(filteredText).toContain('acc_inj2');
    expect(filteredText).not.toContain('acc_inj1');

    expect(runtimeMonitor.consoleErrors).toEqual([]);
  });
});
