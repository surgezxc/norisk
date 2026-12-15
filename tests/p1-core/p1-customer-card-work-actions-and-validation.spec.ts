// spec: specs/norisk-mvp.plan.md
// seed: tests/seed.spec.ts

import {
  test,
  expect,
  loginAsOperator,
  importCsvSnapshot,
  DEFAULT_OPERATOR_NAME,
} from '../fixtures';

test.describe('Главный сквозной сценарий P1 (обычный режим, snapshot_1.csv → snapshot_2.csv)', () => {
  test('p1-customer-card-work-actions-and-validation', async ({ page }) => {
    // Предусловие: авторизация и загрузка snapshot_1.csv (2026-12-01).
    await loginAsOperator(page);
    const importRes = await importCsvSnapshot(page, 'snapshot_1.csv', '2026-12-01');
    expect(importRes.status()).toBe(200);

    await page.goto('/queue');
    const alphaQueueRow = page.locator('tbody tr', { hasText: 'acc_101' });
    const epsilonQueueRow = page.locator('tbody tr', { hasText: 'acc_105' });
    await expect(alphaQueueRow).toContainText('Не отработан');
    await expect(epsilonQueueRow).toContainText('Не отработан');

    const epsilonHref = await epsilonQueueRow
      .getByRole('link', { name: 'Эпсилон', exact: true })
      .getAttribute('href');
    expect(epsilonHref).toBeTruthy();

    // 1. На /queue кликнуть по ООО Альфа (acc_101), чтобы открыть карточку клиента.
    await alphaQueueRow.getByRole('link', { name: 'ООО Альфа', exact: true }).click();
    await expect(page).toHaveURL(/\/customers\/\d+/);

    await expect(page.locator('main')).toContainText('Рабочая (work)');
    await expect(page.getByRole('heading', { name: 'ООО Альфа', level: 1 })).toBeVisible();
    await expect(page.locator('main')).toContainText('ID: acc_101');
    await expect(page.locator('main')).toContainText('Email: alpha@example.test');
    await expect(page.locator('main')).toContainText('Баланс: 0,00 ₽');
    await expect(page.locator('main')).toContainText('75 / 100');
    await expect(page.locator('main')).toContainText('3 750,00 ₽');
    await expect(page.locator('main')).toContainText('01.12.2026');

    const serviceRow = page
      .getByRole('region', { name: 'Таблица услуг клиента' })
      .locator('tbody tr')
      .first();
    await expect(serviceRow).toContainText('VPS Pro');
    await expect(serviceRow).toContainText('srv_1001');
    await expect(serviceRow).toContainText('Активна');
    await expect(serviceRow).toContainText('5 000,00 ₽');
    await expect(serviceRow).toContainText('04.12.2026');
    await expect(serviceRow).toContainText('Выкл');
    await expect(serviceRow.locator('td').nth(5)).toHaveText('75');
    await expect(serviceRow.locator('td').nth(6)).toHaveText('3 750,00 ₽');

    const draftText = page.locator('#draft-text');
    await expect(draftText).toBeVisible();
    await expect(draftText).toHaveAttribute('readonly', '');
    await expect(draftText).toHaveValue(/Здравствуйте, ООО Альфа!/);
    await expect(draftText).toHaveValue(/VPS Pro/);
    await expect(draftText).toHaveValue(/04\.12\.2026/);
    await expect(draftText).toHaveValue(/5 000,00 ₽/);
    await expect(draftText).toHaveValue(/Обратили внимание, что автопродление услуги сейчас отключено\./);

    const actionPanel = page.locator('#action-panel');
    await expect(actionPanel).toContainText('Не отработан');
    await expect(actionPanel).toContainText('Действий по этому клиенту пока нет.');

    // 2. Нажать кнопку «Скопировать черновик и отметить contacted».
    const contactedResPromise = page.waitForResponse(
      (res) => /\/customers\/\d+\/actions$/.test(new URL(res.url()).pathname) && res.request().method() === 'POST',
    );
    await actionPanel
      .getByRole('button', { name: 'Скопировать черновик и отметить contacted' })
      .click();
    const contactedRes = await contactedResPromise;
    expect(contactedRes.status()).toBe(200);

    const copyStatus = page
      .getByRole('complementary', { name: 'Рабочая панель оператора' })
      .getByRole('status');
    await expect(copyStatus).toBeVisible();
    await expect(copyStatus).toContainText(/Скопировано в буфер обмена|скопируй/i);

    await expect(actionPanel).toContainText('Статус: Связались');
    const nextInQueueLink = actionPanel.getByRole('link', { name: 'Следующий в очереди →' });
    await expect(nextInQueueLink).toBeVisible();
    await expect(nextInQueueLink).toHaveAttribute('href', epsilonHref!);

    const historyItems = actionPanel.getByRole('listitem');
    await expect(historyItems).toHaveCount(1);
    await expect(historyItems.first()).toContainText('Связались');
    await expect(historyItems.first()).toContainText(`Оператор: ${DEFAULT_OPERATOR_NAME}`);
    await expect(historyItems.first()).toContainText('Риск: 75');

    // 3. Нажать кнопку «Отменить отметку (undone)».
    const undoneResPromise = page.waitForResponse(
      (res) => /\/customers\/\d+\/actions$/.test(new URL(res.url()).pathname) && res.request().method() === 'POST',
    );
    await actionPanel.getByRole('button', { name: 'Отменить отметку (undone)' }).click();
    const undoneRes = await undoneResPromise;
    expect(undoneRes.status()).toBe(200);

    await expect(actionPanel).toContainText('Статус: Не отработан');
    await expect(historyItems).toHaveCount(2);
    await expect(historyItems.first()).toContainText('Отменено');
    await expect(historyItems.first()).toContainText(`Оператор: ${DEFAULT_OPERATOR_NAME}`);
    await expect(historyItems.first()).toContainText('Риск: 75');

    // 4. Проверить обработку ошибки слишком длинной заметки (> 1000 символов).
    const noteInput = actionPanel.getByRole('textbox', { name: 'Заметка к контакту (опционально)' });
    await noteInput.evaluate((el) => el.removeAttribute('maxlength'));
    await noteInput.fill('А'.repeat(1001));

    const tooLongResPromise = page.waitForResponse(
      (res) => /\/customers\/\d+\/actions$/.test(new URL(res.url()).pathname) && res.request().method() === 'POST',
    );
    await actionPanel.getByRole('button', { name: 'Отметить contacted с заметкой' }).click();
    const tooLongRes = await tooLongResPromise;
    expect(tooLongRes.status()).toBe(400);

    const actionAlert = actionPanel.getByRole('alert');
    await expect(actionAlert).toBeVisible();
    await expect(actionAlert).toHaveText('Заметка слишком длинная (максимум 1000 символов).');
    await expect(actionPanel).toContainText('Статус: Не отработан');
    await expect(
      actionPanel.getByRole('button', { name: 'Скопировать черновик и отметить contacted' }),
    ).toBeVisible();
    await expect(actionPanel.getByRole('button', { name: 'Пропустить (skipped)' })).toBeVisible();
    await expect(
      actionPanel.getByRole('button', { name: 'Отменить отметку (undone)' }),
    ).toBeVisible();
    await expect(
      actionPanel.getByRole('button', { name: 'Отметить contacted с заметкой' }),
    ).toBeVisible();
    await expect(
      actionPanel.getByRole('textbox', { name: 'Заметка к контакту (опционально)' }),
    ).toBeVisible();
    await expect(actionPanel.getByRole('link', { name: 'Следующий в очереди →' })).toBeVisible();
    await expect(historyItems).toHaveCount(2);

    // 5. Ввести валидную заметку и нажать «Отметить contacted с заметкой».
    await actionPanel
      .getByRole('textbox', { name: 'Заметка к контакту (опционально)' })
      .fill('Отправили счёт в тикет #42');
    const noteSuccessResPromise = page.waitForResponse(
      (res) => /\/customers\/\d+\/actions$/.test(new URL(res.url()).pathname) && res.request().method() === 'POST',
    );
    await actionPanel.getByRole('button', { name: 'Отметить contacted с заметкой' }).click();
    const noteSuccessRes = await noteSuccessResPromise;
    expect(noteSuccessRes.status()).toBe(200);

    await expect(actionPanel).toContainText('Статус: Связались');
    await expect(historyItems).toHaveCount(3);
    await expect(historyItems.first()).toContainText('Отправили счёт в тикет #42');

    // 6. Вернуться на /queue и нажать «Пропустить» в строке Эпсилон (acc_105).
    await page.getByRole('link', { name: 'Вернуться в очередь' }).click();
    await expect(page).toHaveURL(/\/queue/);

    const marker = await page.evaluate(() => {
      (window as unknown as { __noFullReloadMarker?: string }).__noFullReloadMarker = 'alive';
      return 'alive';
    });
    expect(marker).toBe('alive');

    const skipResPromise = page.waitForResponse(
      (res) => /\/customers\/\d+\/actions$/.test(new URL(res.url()).pathname) && res.request().method() === 'POST',
    );
    await page.getByRole('button', { name: 'Пропустить Эпсилон' }).click();
    const skipRes = await skipResPromise;
    expect(skipRes.status()).toBe(200);

    const updatedEpsilonRow = page.locator('tbody tr', { hasText: 'acc_105' });
    await expect(updatedEpsilonRow).toContainText('Пропущен');
    const stillAlive = await page.evaluate(
      () => (window as unknown as { __noFullReloadMarker?: string }).__noFullReloadMarker,
    );
    expect(stillAlive).toBe('alive');

    const updatedAlphaRow = page.locator('tbody tr', { hasText: 'acc_101' });
    await expect(updatedAlphaRow).toContainText('Связались');
  });
});
