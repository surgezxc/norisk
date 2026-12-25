(function () {
  'use strict';

  function parseNonNegative(inputEl, fallback, maxVal) {
    if (!inputEl) return fallback;
    var raw = String(inputEl.value || '').replace(',', '.').trim();
    if (raw === '') return 0;
    var num = Number(raw);
    if (!Number.isFinite(num) || num < 0) return 0;
    if (typeof maxVal === 'number' && num > maxVal) return maxVal;
    return num;
  }

  function formatRub(amount) {
    var rounded = Math.round(amount);
    return rounded.toLocaleString('ru-RU') + ' ₽';
  }

  function initCalculator() {
    var root = document.getElementById('calculator');
    if (!root) return;

    var clientsEl = document.getElementById('calc-clients');
    var avgMrrEl = document.getElementById('calc-avg-mrr');
    var churnPctEl = document.getElementById('calc-churn-pct');
    var silentShareEl = document.getElementById('calc-silent-share-pct');

    var monthlyLossEl = root.querySelector('[data-testid="calc-monthly-loss"]');
    var annualLossEl = root.querySelector('[data-testid="calc-annual-loss"]');
    var addressableRiskEl = root.querySelector('[data-testid="calc-addressable-risk"]');
    var addressableAnnualEl = root.querySelector('[data-testid="calc-addressable-annual"]');
    var retentionRangeEl = root.querySelector('[data-testid="calc-retention-range"]');
    var retentionAnnualEl = root.querySelector('[data-testid="calc-retention-annual-range"]');

    function recalculate() {
      var clients = parseNonNegative(clientsEl, 800, 10000000);
      var avgMrr = parseNonNegative(avgMrrEl, 1200, 100000000);
      var churnPct = parseNonNegative(churnPctEl, 4, 100);
      var silentSharePct = parseNonNegative(silentShareEl, 50, 100);

      var monthlyLoss = clients * avgMrr * (churnPct / 100);
      var annualLoss = monthlyLoss * 12;
      var addressableMonthly = monthlyLoss * (silentSharePct / 100);
      var addressableAnnual = addressableMonthly * 12;

      var retainMinMonthly = addressableMonthly * 0.10;
      var retainMaxMonthly = addressableMonthly * 0.25;
      var retainMinAnnual = addressableAnnual * 0.10;
      var retainMaxAnnual = addressableAnnual * 0.25;

      if (monthlyLossEl) {
        monthlyLossEl.textContent = formatRub(monthlyLoss) + '/мес';
      }
      if (annualLossEl) {
        annualLossEl.textContent = formatRub(annualLoss) + '/год';
      }
      if (addressableRiskEl) {
        addressableRiskEl.textContent = formatRub(addressableMonthly) + '/мес';
      }
      if (addressableAnnualEl) {
        addressableAnnualEl.textContent = formatRub(addressableAnnual) + '/год при текущей доле «тихого» оттока';
      }
      if (retentionRangeEl) {
        retentionRangeEl.textContent = formatRub(retainMinMonthly) + ' – ' + formatRub(retainMaxMonthly) + '/мес';
      }
      if (retentionAnnualEl) {
        retentionAnnualEl.textContent = formatRub(retainMinAnnual) + ' – ' + formatRub(retainMaxAnnual) + '/год (10–25% от адресуемого риска)';
      }
    }

    var inputs = [clientsEl, avgMrrEl, churnPctEl, silentShareEl];
    for (var i = 0; i < inputs.length; i++) {
      if (inputs[i]) {
        inputs[i].addEventListener('input', recalculate);
        inputs[i].addEventListener('change', recalculate);
      }
    }

    recalculate();
  }

  if (document.readyState === 'loading') {
    document.addEventListener('DOMContentLoaded', initCalculator);
  } else {
    initCalculator();
  }
})();
