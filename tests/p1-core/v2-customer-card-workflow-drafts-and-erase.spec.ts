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

test.describe('Карточка клиента /customers/{id}: контакты, черновик, reason_tag, конвейер и 152-ФЗ', () => {
  test.describe('Контакты, ссылка в BILLmanager и копирование в буфер обмена', () => {
    test.use({
      noriskEnv: {
        NORISK_BILLING_ACCOUNT_URL:
          'https://billing.example.test/billmgr?func=client.edit&id={account_id}',
      },
    });

    test('customer-card-contacts-billing-link-and-clipboard', async ({ page, runtimeMonitor }) => {
      await loginAsOperator(page);
      const csv = [
        'account_id,service_id,display_name,email,phone,plan_name,price,expires_at,status,balance,auto_prolong',
        'acc_101,srv_1001,"ООО Альфа",alpha@example.test,+7 900 123-45-67,"VPS Pro",5000.00,2026-12-03,active,0,0',
      ].join('\n');
      await importInlineCsv(page, 'contacts.csv', csv, '2026-12-01');

      await page.goto('/queue');
      await page.getByTestId('customer-link-acc_101').click();
      await expect(page).toHaveURL(/\/customers\/\d+/);

      // 1. Кликабельные ссылки tel:, mailto: и кнопка BILLmanager.
      const telLink = page.locator('a[href^="tel:"]');
      await expect(telLink).toBeVisible();
      await expect(telLink).toHaveAttribute(
        'href',
        /^tel:\+?7(?:[\s-]|%20)*900(?:[\s-]|%20)*123(?:[\s-]|%20)*45(?:[\s-]|%20)*67$/,
      );
      await expect(telLink).toContainText('+7 900 123-45-67');

      const emailLink = page.locator('a[href="mailto:alpha@example.test"]');
      await expect(emailLink).toBeVisible();
      await expect(emailLink).toContainText('alpha@example.test');

      const billingLink = page.getByTestId('billing-account-link');
      await expect(billingLink).toBeVisible();
      await expect(billingLink).toHaveAttribute(
        'href',
        'https://billing.example.test/billmgr?func=client.edit&id=acc_101',
      );
      await expect(billingLink).toHaveAttribute('target', '_blank');
      await expect(billingLink).toHaveAttribute('rel', 'noopener noreferrer');

      // 2. Копирование телефона/email (#meta-copy-status) и черновика (#copy-status).
      await page.getByRole('button', { name: 'Скопировать телефон' }).click();
      await expect(page.locator('#meta-copy-status')).toContainText('Скопировано в буфер обмена');

      await page.getByRole('button', { name: 'Скопировать email' }).click();
      await expect(page.locator('#meta-copy-status')).toContainText('Скопировано в буфер обмена');

      await page.getByTestId('draft-section').getByRole('button', { name: 'Копировать' }).click();
      await expect(page.getByTestId('copy-status')).toContainText('Скопировано в буфер обмена');

      expect(runtimeMonitor.consoleErrors).toEqual([]);
    });
  });

  test('customer-draft-mode-switch-edit-and-mailto-sync', async ({ page, runtimeMonitor }) => {
    await loginAsOperator(page);
    const csv = [
      'account_id,service_id,display_name,email,phone,plan_name,price,expires_at,status,balance,auto_prolong',
      'acc_101,srv_1001,"ООО Альфа",alpha@example.test,+7 900 123-45-67,"VPS Pro",5000.00,2026-12-03,active,0,0',
    ].join('\n');
    await importInlineCsv(page, 'drafts.csv', csv, '2026-12-01');

    await page.goto('/queue');
    await page.getByTestId('customer-link-acc_101').click();
    await expect(page).toHaveURL(/\/customers\/\d+/);

    // 1. Поле черновика редактируемое, присутствуют оба таба формата.
    const draftSection = page.getByTestId('draft-section');
    const draftText = draftSection.getByTestId('draft-text');
    const shortTab = draftSection.getByTestId('draft-tab-short');
    const emailTab = draftSection.getByTestId('draft-tab-email');
    const mailtoLink = draftSection.getByTestId('mailto-draft-link');

    await expect(draftText).toBeVisible();
    await expect(draftText).toBeEditable();
    await expect(draftText).not.toHaveAttribute('readonly', '');
    await expect(shortTab).toBeVisible();
    await expect(emailTab).toBeVisible();
    await expect(emailTab).toHaveAttribute('aria-pressed', 'true');

    const initialEmailDraft = await draftText.inputValue();
    expect(initialEmailDraft).toContain('VPS Pro');

    // 2. Переключение на «Короткий (тикет / чат)» и обратно на «Письмо (email)» + синхронизация mailto.
    await shortTab.click();
    await expect(shortTab).toHaveAttribute('aria-pressed', 'true');
    await expect(emailTab).toHaveAttribute('aria-pressed', 'false');

    const shortDraft = await draftText.inputValue();
    expect(shortDraft.length).toBeGreaterThan(20);
    expect(shortDraft).not.toBe(initialEmailDraft);

    const shortMailtoHref = await mailtoLink.getAttribute('href');
    expect(shortMailtoHref).toBeTruthy();
    expect(new URL(shortMailtoHref!).searchParams.get('body')).toBe(shortDraft);

    await emailTab.click();
    await expect(emailTab).toHaveAttribute('aria-pressed', 'true');
    expect(await draftText.inputValue()).toBe(initialEmailDraft);
    const emailMailtoHref = await mailtoLink.getAttribute('href');
    expect(new URL(emailMailtoHref!).searchParams.get('body')).toBe(initialEmailDraft);

    // 3. Ручное редактирование #draft-text синхронно обновляет mailto: body=.
    const customLine = 'Спецпредложение: скидка 10% при оплате до пятницы.';
    const editedDraft = `${initialEmailDraft}\n${customLine}`;
    await draftText.fill(editedDraft);

    await expect(draftText).toHaveValue(editedDraft);
    const syncedHref = await mailtoLink.getAttribute('href');
    expect(syncedHref).toBeTruthy();
    expect(new URL(syncedHref!).searchParams.get('body')).toContain(customLine);

    expect(runtimeMonitor.consoleErrors).toEqual([]);
  });

  test('customer-unified-action-form-reason-tag-and-pipeline', async ({ page, runtimeMonitor }) => {
    await loginAsOperator(page);
    const snapRes = await importCsvSnapshot(page, 'snapshot_1.csv', '2026-12-01');
    expect(snapRes.status()).toBe(200);

    await page.goto('/queue?tab=work&status=pending&min_loss=100&sort=risk_desc');
    await page.getByTestId('customer-link-acc_101').click();
    await expect(page).toHaveURL(/\/customers\/\d+/);
    const acc101Path = new URL(page.url()).pathname;

    // 1. Ссылка «Вернуться в очередь» сохраняет контекст параметров.
    const backLink = page.getByRole('link', { name: 'Вернуться в очередь' });
    const backHref = await backLink.getAttribute('href');
    expect(backHref).toContain('tab=work');
    expect(backHref).toContain('status=pending');
    expect(backHref).toContain('min_loss=100');
    expect(backHref).toContain('sort=risk_desc');

    // 2. reason_tag=price + note + «Пропустить».
    const actionPanel = page.locator('#action-panel');
    await actionPanel.getByTestId('action-reason-tag').selectOption('price');
    await actionPanel
      .getByRole('textbox', { name: 'Заметка к контакту (опционально)' })
      .fill('Клиент сравнивает тариф с другим хостингом');

    const skipPromise = page.waitForResponse(
      (res) => /\/customers\/\d+\/actions$/.test(new URL(res.url()).pathname) && res.request().method() === 'POST',
    );
    await actionPanel.getByTestId('mark-skipped-btn').click();
    expect((await skipPromise).status()).toBe(200);

    await expect(actionPanel.getByTestId('current-action-status')).toHaveText('Пропущен');
    const history = actionPanel.getByTestId('action-history');
    await expect(history).toContainText('Пропущен');
    await expect(history).toContainText('Причина: Цена / дорого');
    await expect(history).toContainText('Клиент сравнивает тариф с другим хостингом');

    // 3. «Отменить отметку» -> возврат в «Не отработан».
    const undoPromise = page.waitForResponse(
      (res) => /\/customers\/\d+\/actions$/.test(new URL(res.url()).pathname) && res.request().method() === 'POST',
    );
    await actionPanel.getByTestId('mark-undone-btn').click();
    expect((await undoPromise).status()).toBe(200);

    await expect(actionPanel.getByTestId('current-action-status')).toHaveText('Не отработан');
    await expect(history.getByRole('listitem').first()).toContainText('Отменено');

    // 4. Негативный кейс: невалидный reason_tag -> 400 Bad Request, форма и история целы.
    await actionPanel.getByTestId('action-reason-tag').evaluate((el) => {
      const sel = el as HTMLSelectElement;
      const opt = document.createElement('option');
      opt.value = 'invalid_tag';
      opt.text = 'Invalid Tag';
      sel.appendChild(opt);
      sel.value = 'invalid_tag';
    });

    const badTagPromise = page.waitForResponse(
      (res) => /\/customers\/\d+\/actions$/.test(new URL(res.url()).pathname) && res.request().method() === 'POST',
    );
    await actionPanel.getByTestId('mark-contacted-btn').click();
    expect((await badTagPromise).status()).toBe(400);

    await expect(actionPanel.getByTestId('action-error')).toHaveText('Недопустимый тег причины.');
    await expect(actionPanel.getByTestId('mark-contacted-btn')).toBeVisible();
    await expect(actionPanel.getByTestId('mark-skipped-btn')).toBeVisible();
    await expect(history.getByRole('listitem')).toHaveCount(2);

    // 5. «Отметить и к следующему →» с will_renew и заметкой -> переход на acc_102 с сохранением контекста.
    await actionPanel.getByTestId('action-reason-tag').selectOption('will_renew');
    await actionPanel
      .getByRole('textbox', { name: 'Заметка к контакту (опционально)' })
      .fill('Оплатит до конца недели');

    const nextPipelinePromise = page.waitForResponse(
      (res) => /\/customers\/\d+\/actions/.test(new URL(res.url()).pathname) && res.request().method() === 'POST',
    );
    await actionPanel.getByTestId('mark-contacted-next-btn').click();
    expect((await nextPipelinePromise).status()).toBe(200);

    await expect(page).not.toHaveURL(new RegExp(`${acc101Path}(?:\\?|$)`));
    await expect(page).toHaveURL(/\/customers\/\d+/);
    await expect(page.locator('main')).toContainText('ID: acc_102');

    const nextBackHref = await page.getByRole('link', { name: 'Вернуться в очередь' }).getAttribute('href');
    expect(nextBackHref).toContain('min_loss=100');
    expect(nextBackHref).toContain('sort=risk_desc');

    // 6. Вернуться в карточку acc_101 и проверить историю действий.
    await page.goto(acc101Path);
    const latestHistoryItem = page.locator('#action-panel').getByTestId('action-history').getByRole('listitem').first();
    await expect(latestHistoryItem).toContainText('Связались');
    await expect(latestHistoryItem).toContainText('Причина: Планирует продлить');
    await expect(latestHistoryItem).toContainText('Оплатит до конца недели');

    const unexpectedConsoleErrors = runtimeMonitor.consoleErrors.filter(
      (msg) => !msg.includes('status of 400'),
    );
    expect(unexpectedConsoleErrors).toEqual([]);
  });

  test('customer-loyalty-factor-and-snapshot-2-score-consistency', async ({ page, runtimeMonitor }) => {
    await loginAsOperator(page);

    // Последовательность из 4 снимков (3 продления подряд за 120 дней без уходов).
    // Баланс покрывает платёж и created_at > 90 дн., поэтому среди факторов риска
    // остаются только expiring_soon, auto_prolong_off и модификатор лояльности -10 (топ-3).
    const snapshots: Array<{ asOf: string; expiresAt: string }> = [
      { asOf: '2026-09-05', expiresAt: '2026-09-06' },
      { asOf: '2026-10-05', expiresAt: '2026-10-06' },
      { asOf: '2026-11-05', expiresAt: '2026-11-06' },
      { asOf: '2026-12-04', expiresAt: '2026-12-06' },
    ];

    for (let i = 0; i < snapshots.length; i++) {
      const s = snapshots[i];
      const csv = [
        'account_id,service_id,display_name,email,plan_name,price,payment_term,created_at,expires_at,status,balance,auto_prolong',
        `acc_loyal,srv_l1,"ООО Лояльный",loyal@example.test,"VPS Pro",5000.00,month,2025-01-01,${s.expiresAt},active,20000.00,0`,
      ].join('\n');
      await importInlineCsv(page, `loyal_${i + 1}.csv`, csv, s.asOf);
      await expect(page.locator('#import-result')).toContainText(`Снимок #${i + 1} успешно загружен`);
      if (i > 0) {
        await expect(page.locator('#import-result')).toContainText('продлено — 1, ушло — 0');
      }
    }

    // 2. Найти acc_loyal в очереди (/queue work или low_risk) и зафиксировать score.
    await page.goto('/queue');
    let loyalRow = page.getByTestId('queue-row-acc_loyal');
    if ((await loyalRow.count()) === 0) {
      await page.goto('/queue?tab=low_risk');
      loyalRow = page.getByTestId('queue-row-acc_loyal');
    }
    await expect(loyalRow).toBeVisible();

    const queueScoreText = (await loyalRow.locator('.risk-score-num').innerText()).trim();
    const queueScore = Number.parseInt(queueScoreText, 10);
    expect(Number.isFinite(queueScore)).toBe(true);

    // 3. Открыть карточку acc_loyal: оценка строго совпадает, фактор -10 без "+-10".
    await page.getByTestId('customer-link-acc_loyal').click();
    await expect(page).toHaveURL(/\/customers\/\d+/);

    await expect(page.getByTestId('customer-risk-score')).toContainText(`${queueScore} / 100`);

    const topFactors = page.getByTestId('top-factors');
    await expect(topFactors).toBeVisible();
    await expect(topFactors).not.toContainText('+-10');

    const loyalFactorItem = topFactors.locator('.factor-item', {
      hasText: 'регулярно продлевает услуги',
    });
    await expect(loyalFactorItem).toBeVisible();
    await expect(loyalFactorItem.locator('.factor-points')).toHaveText('-10');

    expect(runtimeMonitor.consoleErrors).toEqual([]);
  });

  test('customer-152fz-erase-udali-clears-phone', async ({ page, runtimeMonitor }) => {
    await loginAsOperator(page);

    const snap1 = [
      'account_id,service_id,display_name,email,phone,plan_name,price,expires_at,status,balance,auto_prolong',
      'acc_101,srv_1001,"ООО Альфа",alpha@example.test,+7 900 555-44-33,"VPS Pro",5000.00,2026-12-03,active,0,0',
      'acc_102,srv_1002,"ИП Бета",beta@example.test,+7 900 777-88-99,"VPS Basic",2000.00,2026-12-04,active,0,0',
    ].join('\n');
    await importInlineCsv(page, 'erase_snap1.csv', snap1, '2026-12-01');

    // Отметить acc_101 contacted с reason_tag=price и ПДн-заметкой.
    await page.goto('/queue');
    await page.getByTestId('customer-link-acc_101').click();
    await expect(page).toHaveURL(/\/customers\/\d+/);
    const alphaCustomerPath = new URL(page.url()).pathname;

    await page.getByTestId('action-reason-tag').selectOption('price');
    await page
      .getByRole('textbox', { name: 'Заметка к контакту (опционально)' })
      .fill('Тестовая ПДн заметка');
    const actionPromise = page.waitForResponse(
      (res) => /\/customers\/\d+\/actions$/.test(new URL(res.url()).pathname) && res.request().method() === 'POST',
    );
    await page.getByTestId('mark-contacted-btn').click();
    expect((await actionPromise).status()).toBe(200);

    // Снимок 2: acc_101 ушёл (deleted), acc_102 продлил.
    const snap2 = [
      'account_id,service_id,display_name,email,phone,plan_name,price,expires_at,status,balance,auto_prolong',
      'acc_101,srv_1001,"ООО Альфа",alpha@example.test,+7 900 555-44-33,"VPS Pro",5000.00,2026-12-03,deleted,0,0',
      'acc_102,srv_1002,"ИП Бета",beta@example.test,+7 900 777-88-99,"VPS Basic",2000.00,2027-01-04,active,0,0',
    ].join('\n');
    await importInlineCsv(page, 'erase_snap2.csv', snap2, '2026-12-08');

    // 1. Открыть карточку acc_101.
    await page.goto(alphaCustomerPath);
    await expect(page.getByRole('heading', { name: 'ООО Альфа', level: 1 })).toBeVisible();

    // 2. Ввести неверное слово DELETE -> 400 Bad Request.
    const eraseInput = page.getByTestId('erase-confirm-input');
    const eraseBtn = page.getByTestId('erase-submit');
    await eraseInput.fill('DELETE');

    const badErasePromise = page.waitForResponse(
      (res) => new URL(res.url()).pathname === `${alphaCustomerPath}/erase` && res.request().method() === 'POST',
    );
    await eraseBtn.click();
    expect((await badErasePromise).status()).toBe(400);
    await expect(page.locator('#erase-result')).toHaveText(
      'Для подтверждения обезличивания введите ровно УДАЛИТЬ.',
    );

    // 3. Ввести УДАЛИТЬ -> редирект на /queue?erased=1.
    await eraseInput.fill('УДАЛИТЬ');
    await eraseBtn.click();
    await expect(page).toHaveURL(/\/queue\?erased=1$/);
    await expect(page.getByTestId('erased-flash')).toContainText('Обезличивание по 152-ФЗ выполнено');

    // 4. Прямой URL /customers/{id} возвращает 404 и 0 вхождений ПДн.
    const erasedRes = await page.goto(alphaCustomerPath);
    expect(erasedRes?.status()).toBe(404);
    await expect(page.getByRole('heading', { name: 'Клиент не найден', level: 1 })).toBeVisible();

    const { bodyText, docHtml } = await page.evaluate(() => ({
      bodyText: document.body.innerText,
      docHtml: document.documentElement.innerHTML,
    }));
    for (const pii of [
      'ООО Альфа',
      'alpha@example.test',
      '+7 900 555-44-33',
      'acc_101',
      'Тестовая ПДн заметка',
    ]) {
      expect(bodyText).not.toContain(pii);
      expect(docHtml).not.toContain(pii);
    }

    // 5. Поиск по телефону на /queue и CSV-экспорт не содержат обезличенного клиента.
    await page.goto('/queue?q=555-44-33');
    await expect(page.locator('#queue-table')).not.toContainText('ООО Альфа');
    await expect(page.locator('#queue-table')).not.toContainText('acc_101');

    const exportRes = await page.request.get('/queue/export.csv?tab=work');
    expect(exportRes.status()).toBe(200);
    const exportCsv = (await exportRes.body()).subarray(3).toString('utf8');
    expect(exportCsv).not.toContain('acc_101');
    expect(exportCsv).not.toContain('555-44-33');

    // 6. На /report агрегаты и причина «Цена / дорого» сохранены без ПДн.
    await page.goto('/report?window=30&min_loss=0');
    const reasonTable = page.getByTestId('reason-breakdown-table');
    await expect(reasonTable).toBeVisible();
    await expect(reasonTable).toContainText('Цена / дорого');
    await expect(page.locator('main')).not.toContainText('ООО Альфа');
    await expect(page.locator('main')).not.toContainText('Тестовая ПДн заметка');

    const unexpectedConsoleErrors = runtimeMonitor.consoleErrors.filter(
      (msg) => !msg.includes('status of 400') && !msg.includes('status of 404'),
    );
    expect(unexpectedConsoleErrors).toEqual([]);
  });
});
