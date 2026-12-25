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
    const betaQueueRow = page.locator('tbody tr', { hasText: 'acc_102' });
    await expect(alphaQueueRow).toContainText('Не отработан');
    await expect(betaQueueRow).toContainText('Не отработан');

    const betaHref = await betaQueueRow
      .getByRole('link', { name: 'ИП Бета', exact: true })
      .getAttribute('href');
    expect(betaHref).toBeTruthy();

    // 1. На /queue кликнуть по ООО Альфа (acc_101), чтобы открыть карточку клиента.
    await alphaQueueRow.getByRole('link', { name: 'ООО Альфа', exact: true }).click();
    await expect(page).toHaveURL(/\/customers\/\d+/);

    await expect(page.locator('main')).toContainText('Рабочая группа');
    await expect(page.getByRole('heading', { name: 'ООО Альфа', level: 1 })).toBeVisible();
    await expect(page.locator('main')).toContainText('ID: acc_101');
    await expect(page.locator('main')).toContainText('Email: alpha@example.test');
    await expect(page.locator('main')).toContainText('Баланс: 0,00 ₽');
    await expect(page.locator('main')).toContainText('78 / 100');
    await expect(page.locator('main')).toContainText('1 961,68 ₽');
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
    await expect(serviceRow.locator('td').nth(5)).toHaveText('78');
    await expect(serviceRow.locator('td').nth(6)).toHaveText('1 961,68 ₽');

    const draftText = page.locator('#draft-text');
    await expect(draftText).toBeVisible();
    await expect(draftText).toBeEditable();
    await expect(draftText).not.toHaveAttribute('readonly', '');
    await expect(page.getByTestId('draft-tab-short')).toHaveAttribute('aria-pressed', 'false');
    await expect(page.getByTestId('draft-tab-email')).toHaveAttribute('aria-pressed', 'true');
    await expect(draftText).toHaveValue(/Здравствуйте! Пишем по аккаунту ООО Альфа\./);
    await expect(draftText).toHaveValue(/VPS Pro/);
    await expect(draftText).toHaveValue(/04\.12\.2026/);
    await expect(draftText).toHaveValue(/5 000,00 ₽/);
    await expect(draftText).toHaveValue(/отключено автопродление\./);

    const actionPanel = page.locator('#action-panel');
    await expect(actionPanel).toContainText('Не отработан');
    await expect(actionPanel).toContainText('Действий по этому клиенту пока нет.');

    const mailtoLink = page.getByTestId('mailto-draft-link');
    await expect(mailtoLink).toBeVisible();
    await expect(mailtoLink).toHaveAttribute('href', /^mailto:alpha@example\.test\?subject=.*&body=/);

    // 2. Нажать кнопку «Отметить контакт».
    const contactedResPromise = page.waitForResponse(
      (res) => /\/customers\/\d+\/actions$/.test(new URL(res.url()).pathname) && res.request().method() === 'POST',
    );
    await actionPanel
      .getByRole('button', { name: 'Отметить контакт' })
      .click();
    const contactedRes = await contactedResPromise;
    expect(contactedRes.status()).toBe(200);

    await expect(actionPanel).toContainText('Статус: Связались');
    const nextInQueueLink = actionPanel.getByRole('link', { name: 'Следующий в очереди →' });
    await expect(nextInQueueLink).toBeVisible();
    await expect(nextInQueueLink).toHaveAttribute('href', betaHref!);

    const historyItems = actionPanel.getByRole('listitem');
    await expect(historyItems).toHaveCount(1);
    await expect(historyItems.first()).toContainText('Связались');
    await expect(historyItems.first()).toContainText(`Оператор: ${DEFAULT_OPERATOR_NAME}`);
    await expect(historyItems.first()).toContainText('Риск: 78');

    // 3. Нажать кнопку «Отменить отметку».
    const undoneResPromise = page.waitForResponse(
      (res) => /\/customers\/\d+\/actions$/.test(new URL(res.url()).pathname) && res.request().method() === 'POST',
    );
    await actionPanel.getByRole('button', { name: 'Отменить отметку' }).click();
    const undoneRes = await undoneResPromise;
    expect(undoneRes.status()).toBe(200);

    await expect(actionPanel).toContainText('Статус: Не отработан');
    await expect(historyItems).toHaveCount(2);
    await expect(historyItems.first()).toContainText('Отменено');
    await expect(historyItems.first()).toContainText(`Оператор: ${DEFAULT_OPERATOR_NAME}`);
    await expect(historyItems.first()).toContainText('Риск: 78');

    // 4. Проверить обработку ошибки слишком длинной заметки (> 1000 символов).
    const noteInput = actionPanel.getByRole('textbox', { name: 'Заметка к контакту (опционально)' });
    await noteInput.evaluate((el) => el.removeAttribute('maxlength'));
    await noteInput.fill('А'.repeat(1001));

    const tooLongResPromise = page.waitForResponse(
      (res) => /\/customers\/\d+\/actions$/.test(new URL(res.url()).pathname) && res.request().method() === 'POST',
    );
    await actionPanel.getByRole('button', { name: 'Отметить контакт' }).click();
    const tooLongRes = await tooLongResPromise;
    expect(tooLongRes.status()).toBe(400);

    const actionAlert = actionPanel.getByRole('alert');
    await expect(actionAlert).toBeVisible();
    await expect(actionAlert).toHaveText('Заметка слишком длинная (максимум 1000 символов).');
    await expect(actionPanel).toContainText('Статус: Не отработан');
    await expect(
      actionPanel.getByRole('button', { name: 'Отметить контакт' }),
    ).toBeVisible();
    await expect(actionPanel.getByRole('button', { name: 'Пропустить' })).toBeVisible();
    await expect(
      actionPanel.getByRole('button', { name: 'Отменить отметку' }),
    ).toHaveCount(0);
    await expect(
      actionPanel.getByRole('textbox', { name: 'Заметка к контакту (опционально)' }),
    ).toBeVisible();
    await expect(actionPanel.getByRole('link', { name: 'Следующий в очереди →' })).toBeVisible();
    await expect(historyItems).toHaveCount(2);

    // 5. Ввести валидную заметку и нажать «Отметить контакт».
    await actionPanel
      .getByRole('textbox', { name: 'Заметка к контакту (опционально)' })
      .fill('Отправили счёт в тикет #42');
    const noteSuccessResPromise = page.waitForResponse(
      (res) => /\/customers\/\d+\/actions$/.test(new URL(res.url()).pathname) && res.request().method() === 'POST',
    );
    await actionPanel.getByRole('button', { name: 'Отметить контакт' }).click();
    const noteSuccessRes = await noteSuccessResPromise;
    expect(noteSuccessRes.status()).toBe(200);

    await expect(actionPanel).toContainText('Статус: Связались');
    await expect(historyItems).toHaveCount(3);
    await expect(historyItems.first()).toContainText('Отправили счёт в тикет #42');

    // 6. Вернуться на /queue и нажать «Пропустить» в строке ИП Бета (acc_102).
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
    await page.getByRole('button', { name: 'Пропустить ИП Бета' }).click();
    const skipRes = await skipResPromise;
    expect(skipRes.status()).toBe(200);

    const updatedBetaRow = page.locator('tbody tr', { hasText: 'acc_102' });
    await expect(updatedBetaRow).toContainText('Пропущен');
    const stillAlive = await page.evaluate(
      () => (window as unknown as { __noFullReloadMarker?: string }).__noFullReloadMarker,
    );
    expect(stillAlive).toBe('alive');

    const updatedAlphaRow = page.locator('tbody tr', { hasText: 'acc_101' });
    await expect(updatedAlphaRow).toContainText('Связались');
  });
});
