(function () {
  'use strict';

  const statusTimers = new WeakMap();
  const buttonTimers = new WeakMap();
  let lastStatusMessage = '';

  function legacyCopy(text, sourceEl) {
    const previousFocus = document.activeElement;
    if (sourceEl && typeof sourceEl.select === 'function' && sourceEl.tagName === 'TEXTAREA') {
      try {
        sourceEl.focus({ preventScroll: true });
        sourceEl.select();
        if (typeof sourceEl.setSelectionRange === 'function') {
          sourceEl.setSelectionRange(0, text.length);
        }
        if (document.execCommand('copy')) {
          return true;
        }
      } catch (_) {
        // Fallback to detached offscreen textarea below.
      } finally {
        if (previousFocus && typeof previousFocus.focus === 'function') {
          previousFocus.focus({ preventScroll: true });
        }
      }
    }

    const field = document.createElement('textarea');
    field.value = text;
    field.setAttribute('readonly', '');
    field.className = 'clipboard-fallback-field';
    document.body.append(field);
    field.select();
    if (typeof field.setSelectionRange === 'function') {
      field.setSelectionRange(0, text.length);
    }
    try {
      return document.execCommand('copy');
    } catch (_) {
      return false;
    } finally {
      field.remove();
      if (previousFocus && typeof previousFocus.focus === 'function') {
        previousFocus.focus({ preventScroll: true });
      }
    }
  }

  function markButtonCopied(button, ok) {
    if (!button || !ok) return;
    clearTimeout(buttonTimers.get(button));
    button.dataset.copied = 'true';
    buttonTimers.set(
      button,
      setTimeout(function () {
        delete button.dataset.copied;
      }, 2200)
    );
  }

  function showCopyStatus(statusEl, ok) {
    if (!statusEl) return;
    clearTimeout(statusTimers.get(statusEl));

    let message = ok
      ? 'Скопировано в буфер обмена'
      : 'Выделите и скопируйте текст вручную (Ctrl+C / Cmd+C)';
    if (message === lastStatusMessage) {
      message += '\u00A0';
    }
    lastStatusMessage = message;

    statusEl.dataset.state = ok ? 'ok' : 'error';
    statusEl.textContent = message;

    statusTimers.set(
      statusEl,
      setTimeout(function () {
        statusEl.textContent = '';
        delete statusEl.dataset.state;
      }, 4500)
    );
  }

  function copyText(text, button, statusEl, sourceEl) {
    if (!text) return;

    if (navigator.clipboard && window.isSecureContext && typeof navigator.clipboard.writeText === 'function') {
      navigator.clipboard.writeText(text).then(
        function () {
          markButtonCopied(button, true);
          showCopyStatus(statusEl, true);
        },
        function () {
          const fallbackOK = legacyCopy(text, sourceEl);
          markButtonCopied(button, fallbackOK);
          showCopyStatus(statusEl, fallbackOK);
        }
      );
      return;
    }

    const ok = legacyCopy(text, sourceEl);
    markButtonCopied(button, ok);
    showCopyStatus(statusEl, ok);
  }

  function copyFromTarget(button) {
    const targetId = button.getAttribute('data-copy-target');
    if (!targetId) return;
    const target = document.getElementById(targetId);
    if (!target) return;

    const statusId = button.getAttribute('data-copy-status');
    const statusEl = statusId ? document.getElementById(statusId) : null;
    const text = target.matches('input, textarea') ? target.value : (target.textContent || '').trim();
    copyText(text, button, statusEl, target);
  }

  function copyFromValue(button) {
    const value = (button.getAttribute('data-copy-value') || '').trim();
    if (!value) return;
    const statusId = button.getAttribute('data-copy-status');
    const statusEl = statusId ? document.getElementById(statusId) : null;
    copyText(value, button, statusEl, null);
  }

  function syncMailtoDraftLink(textarea) {
    if (!textarea) return;
    const container = textarea.closest('[data-testid="draft-section"]') || document;
    const mailtoLink = container.querySelector('[data-testid="mailto-draft-link"]');
    if (!mailtoLink) return;

    let email = (mailtoLink.getAttribute('data-mailto-email') || '').trim();
    if (!email) {
      const currentHref = mailtoLink.getAttribute('href') || '';
      if (currentHref.startsWith('mailto:')) {
        const qIdx = currentHref.indexOf('?');
        const rawAddr = qIdx >= 0 ? currentHref.slice(7, qIdx) : currentHref.slice(7);
        try {
          email = decodeURIComponent(rawAddr).trim();
        } catch (_) {
          email = rawAddr.trim();
        }
      }
    }
    if (!email) return;

    const params = new URLSearchParams();
    params.set('subject', 'Продление услуг');
    params.set('body', textarea.value);
    const query = params.toString().replace(/\+/g, '%20');
    mailtoLink.setAttribute('href', 'mailto:' + encodeURIComponent(email) + '?' + query);
  }

  function switchDraftVariant(button) {
    const variant = button.getAttribute('data-draft-variant');
    if (variant !== 'short' && variant !== 'email') return;
    const container = button.closest('[data-testid="draft-section"]');
    if (!container) return;
    const textarea = container.querySelector('#draft-text') || document.getElementById('draft-text');
    if (!textarea) return;

    const attrName = variant === 'short' ? 'data-draft-short' : 'data-draft-email';
    const nextText = container.getAttribute(attrName);
    if (nextText === null) return;

    textarea.value = nextText;
    container.querySelectorAll('[data-draft-variant]').forEach(function (tabBtn) {
      const isCurrent = tabBtn.getAttribute('data-draft-variant') === variant;
      tabBtn.setAttribute('aria-pressed', isCurrent ? 'true' : 'false');
    });
    syncMailtoDraftLink(textarea);
  }

  function formatFileSize(bytes) {
    if (bytes < 1024) return bytes + ' Б';
    if (bytes < 1024 * 1024) return (bytes / 1024).toFixed(1) + ' КБ';
    return (bytes / (1024 * 1024)).toFixed(2) + ' МБ';
  }

  function updateFileMeta(input) {
    const metaId = input.getAttribute('data-file-meta');
    const zone = input.closest('[data-dropzone]');
    const hasFile = Boolean(input.files && input.files.length > 0);
    if (zone) {
      zone.classList.toggle('has-file', hasFile);
    }
    if (!metaId) return;
    const metaEl = document.getElementById(metaId);
    if (!metaEl) return;

    if (hasFile) {
      const f = input.files[0];
      metaEl.textContent = 'Выбран файл: ' + f.name + ' (' + formatFileSize(f.size) + ')';
    } else {
      metaEl.textContent = '';
    }
  }

  const INTERACTIVE_ROW_SELECTOR =
    'a, button, input, select, textarea, label, form, .table-actions, [role="button"], [role="link"]';

  function isSafeRelativeHref(href) {
    if (typeof href !== 'string' || !href.startsWith('/') || href.startsWith('//') || href.includes('\\')) {
      return false;
    }
    try {
      return new URL(href, window.location.origin).origin === window.location.origin;
    } catch (_) {
      return false;
    }
  }

  // Non-blocking click handler: never prevents default or stops HTMX hx-post.
  document.addEventListener('click', function (event) {
    if (!(event.target instanceof Element)) return;

    const copyBtn = event.target.closest('[data-copy-target]');
    if (copyBtn) {
      try {
        copyFromTarget(copyBtn);
      } catch (_) {
        // Never block subsequent form submit / hx-post on clipboard errors.
      }
      return;
    }

    const copyValBtn = event.target.closest('[data-copy-value]');
    if (copyValBtn) {
      try {
        copyFromValue(copyValBtn);
      } catch (_) {
        // Never block click flow on clipboard errors.
      }
      return;
    }

    const draftBtn = event.target.closest('[data-draft-variant]');
    if (draftBtn) {
      switchDraftVariant(draftBtn);
      return;
    }

    const pwdToggle = event.target.closest('[data-toggle-password]');
    if (pwdToggle) {
      const inputId = pwdToggle.getAttribute('data-toggle-password');
      const input = inputId ? document.getElementById(inputId) : null;
      if (!input) return;
      const reveal = input.type === 'password';
      input.type = reveal ? 'text' : 'password';
      pwdToggle.setAttribute('aria-pressed', reveal ? 'true' : 'false');
      pwdToggle.setAttribute('aria-label', reveal ? 'Скрыть пароль' : 'Показать пароль');
      pwdToggle.textContent = reveal ? 'Скрыть' : 'Показать';
      input.focus();
      return;
    }

    if (event.defaultPrevented || event.button !== 0 || event.shiftKey || event.altKey) return;
    const row = event.target.closest('tr[data-href]');
    if (!row) return;
    if (event.target.closest(INTERACTIVE_ROW_SELECTOR)) return;

    const selection = window.getSelection ? window.getSelection() : null;
    if (selection && selection.toString().trim() !== '') return;

    const href = row.getAttribute('data-href');
    if (!isSafeRelativeHref(href)) return;

    if (event.metaKey || event.ctrlKey) {
      window.open(href, '_blank', 'noopener');
    } else {
      window.location.assign(href);
    }
  });

  // Middle-click opens full-row customer link in a new tab without interfering with interactive controls.
  document.addEventListener('auxclick', function (event) {
    if (!(event.target instanceof Element)) return;
    if (event.defaultPrevented || event.button !== 1) return;
    const row = event.target.closest('tr[data-href]');
    if (!row) return;
    if (event.target.closest(INTERACTIVE_ROW_SELECTOR)) return;

    const href = row.getAttribute('data-href');
    if (!isSafeRelativeHref(href)) return;

    event.preventDefault();
    window.open(href, '_blank', 'noopener');
  });

  function syncAllFileInputs() {
    document.querySelectorAll('input[type="file"][data-file-meta]').forEach(function (input) {
      updateFileMeta(input);
    });
  }

  // Keep mailto draft link synchronized when operator edits the draft text manually.
  document.addEventListener('input', function (event) {
    if (!(event.target instanceof Element)) return;
    if (event.target.id === 'draft-text') {
      syncMailtoDraftLink(event.target);
    }
  });

  // Progressive enhancement for CSV file input metadata display.
  document.addEventListener('change', function (event) {
    const input = event.target.closest('input[type="file"][data-file-meta]');
    if (!input) return;
    updateFileMeta(input);
  });

  window.addEventListener('pageshow', syncAllFileInputs);

  document.addEventListener('reset', function (event) {
    const form = event.target;
    if (!form || typeof form.querySelectorAll !== 'function') return;
    const inputs = form.querySelectorAll('input[type="file"][data-file-meta]');
    if (!inputs.length) return;
    setTimeout(function () {
      inputs.forEach(function (input) {
        updateFileMeta(input);
      });
    }, 0);
  });

  // Progressive drag-and-drop highlight & assignment for CSV dropzone.
  document.addEventListener('dragover', function (event) {
    const zone = event.target.closest('[data-dropzone]');
    if (!zone) return;
    event.preventDefault();
    zone.classList.add('is-dragover');
  });

  document.addEventListener('dragleave', function (event) {
    const zone = event.target.closest('[data-dropzone]');
    if (!zone || zone.contains(event.relatedTarget)) return;
    zone.classList.remove('is-dragover');
  });

  document.addEventListener('drop', function (event) {
    const zone = event.target.closest('[data-dropzone]');
    if (!zone) return;
    event.preventDefault();
    zone.classList.remove('is-dragover');
    const input = zone.querySelector('input[type="file"]');
    if (!input || !event.dataTransfer || !event.dataTransfer.files || event.dataTransfer.files.length === 0) {
      return;
    }
    try {
      const files = event.dataTransfer.files;
      if (!input.multiple && files.length > 1 && typeof DataTransfer === 'function') {
        const dt = new DataTransfer();
        dt.items.add(files[0]);
        input.files = dt.files;
      } else {
        input.files = files;
      }
      updateFileMeta(input);
    } catch (_) {
      // Ignore browsers disallowing programmatic FileList assignment.
    }
  });

  // Keyboard focus restoration across HTMX outerHTML swaps (#queue-table, #report-body, #action-panel).
  const FOCUS_RESTORE_TARGETS = {
    'queue-table': true,
    'report-body': true,
    'action-panel': true,
  };
  let pendingFocus = null;

  function escapeAttrValue(val) {
    if (typeof CSS !== 'undefined' && typeof CSS.escape === 'function') {
      return CSS.escape(val);
    }
    return String(val).replace(/["\\]/g, '\\$&');
  }

  function capturePendingFocus(target) {
    if (!target || !target.id || !FOCUS_RESTORE_TARGETS[target.id]) return;
    const active = document.activeElement;
    if (!(active instanceof HTMLElement) || active === document.body) return;
    if (!target.contains(active)) return;

    const record = {
      targetId: target.id,
      id: active.id || '',
      testId: active.getAttribute('data-testid') || '',
      name: active.getAttribute('name') || '',
      href: active.tagName === 'A' ? active.getAttribute('href') || '' : '',
      selectionStart: null,
      selectionEnd: null,
    };

    if (
      active instanceof HTMLInputElement &&
      (active.type === 'search' || active.type === 'text' || active.type === 'tel' || active.type === 'email')
    ) {
      try {
        record.selectionStart = active.selectionStart;
        record.selectionEnd = active.selectionEnd;
      } catch (_) {
        // Ignore input types disallowing selectionStart.
      }
    }
    pendingFocus = record;
  }

  function restorePendingFocus(targetId) {
    if (!pendingFocus || pendingFocus.targetId !== targetId) return;
    const state = pendingFocus;
    pendingFocus = null;

    const container = document.getElementById(state.targetId);
    if (!container) return;

    let nextEl = null;
    if (state.id) {
      const byId = document.getElementById(state.id);
      if (byId && container.contains(byId)) {
        nextEl = byId;
      }
    }
    if (!nextEl && state.testId) {
      nextEl = container.querySelector('[data-testid="' + escapeAttrValue(state.testId) + '"]');
    }
    if (!nextEl && state.href) {
      nextEl = container.querySelector('a[href="' + escapeAttrValue(state.href) + '"]');
    }
    if (!nextEl && state.name) {
      nextEl = container.querySelector('[name="' + escapeAttrValue(state.name) + '"]');
    }

    if (nextEl instanceof HTMLElement && !nextEl.hasAttribute('disabled')) {
      nextEl.focus({ preventScroll: true });
      if (
        nextEl instanceof HTMLInputElement &&
        state.selectionStart !== null &&
        state.selectionEnd !== null &&
        typeof nextEl.setSelectionRange === 'function'
      ) {
        try {
          nextEl.setSelectionRange(state.selectionStart, state.selectionEnd);
        } catch (_) {
          // Ignore selection restoration errors.
        }
      }
    }
  }

  // Global HTMX resilience: redirect on expired session (401) and surface unexpected 403/5xx/network errors.
  function setGlobalError(message) {
    const slot = document.getElementById('htmx-global-error');
    if (!slot) return;
    slot.textContent = '';
    if (!message) return;
    const box = document.createElement('div');
    box.className = 'alert-error';
    box.textContent = message;
    slot.append(box);
  }

  document.addEventListener('htmx:beforeRequest', function (event) {
    setGlobalError('');
    const target = event.detail && event.detail.target;
    capturePendingFocus(target);
  });

  document.addEventListener('htmx:beforeSwap', function (event) {
    const target = event.detail && event.detail.target;
    if (!pendingFocus) {
      capturePendingFocus(target);
    }
  });

  document.addEventListener('htmx:responseError', function (event) {
    pendingFocus = null;
    const status = event.detail && event.detail.xhr ? event.detail.xhr.status : 0;
    if (status === 401) {
      window.location.assign('/login');
      return;
    }
    if (status === 403) {
      setGlobalError('Запрос отклонён (403). Обновите страницу и повторите действие.');
      return;
    }
    if (status === 404) {
      setGlobalError('Запрошенный объект не найден (404). Обновите страницу.');
      return;
    }
    if (status === 429) {
      setGlobalError('Слишком много запросов (429). Повторите попытку чуть позже.');
      return;
    }
    if (status >= 400 && status < 500) {
      setGlobalError('Запрос не выполнен (' + status + '). Обновите страницу и повторите попытку.');
      return;
    }
    if (status >= 500) {
      setGlobalError('Ошибка сервера при выполнении запроса. Повторите попытку чуть позже.');
    }
  });

  document.addEventListener('htmx:sendError', function () {
    pendingFocus = null;
    setGlobalError('Нет связи с сервером NoRisk. Проверьте локальное подключение и повторите попытку.');
  });

  // Ensure swapped #import-result errors/guardrails are visible if scrolled down,
  // and restore keyboard focus for swapped outerHTML regions.
  document.addEventListener('htmx:afterSwap', function (event) {
    const target = event.detail && event.detail.target;
    if (!target) return;
    if (target.id === 'import-result') {
      const rect = target.getBoundingClientRect();
      if (rect.top < 64 || rect.top > window.innerHeight - 80) {
        const reduced = window.matchMedia && window.matchMedia('(prefers-reduced-motion: reduce)').matches;
        target.scrollIntoView({ behavior: reduced ? 'auto' : 'smooth', block: 'nearest' });
      }
      return;
    }
    if (target.id && FOCUS_RESTORE_TARGETS[target.id]) {
      restorePendingFocus(target.id);
    }
  });

  document.addEventListener('htmx:afterSettle', function (event) {
    const target = event.detail && event.detail.target;
    if (target && target.id && FOCUS_RESTORE_TARGETS[target.id]) {
      restorePendingFocus(target.id);
    }
  });

  // Accessible form validation sync (:user-invalid <-> aria-invalid + aria-describedby).
  const supportsUserInvalid = typeof CSS !== 'undefined' && typeof CSS.supports === 'function' && CSS.supports('selector(:user-invalid)');
  const interactedFields = new WeakSet();

  function linkFieldError(el, shown) {
    const errorId = el.getAttribute('data-error');
    if (!errorId) return;
    const ids = (el.getAttribute('aria-describedby') || '')
      .split(/\s+/)
      .filter(function (id) { return id && id !== errorId; });
    if (shown) ids.push(errorId);
    if (ids.length) el.setAttribute('aria-describedby', ids.join(' '));
    else el.removeAttribute('aria-describedby');
  }

  function syncFieldValidation(el, forceInvalid) {
    if (!(el instanceof Element) || !el.hasAttribute('data-error') || !el.validity) return;
    const invalid = forceInvalid
      ? !el.validity.valid
      : supportsUserInvalid
        ? el.matches(':user-invalid')
        : interactedFields.has(el) && !el.validity.valid;
    el.setAttribute('aria-invalid', invalid ? 'true' : 'false');
    linkFieldError(el, invalid);
  }

  document.querySelectorAll('[data-error]').forEach(function (el) {
    if (!el.hasAttribute('aria-invalid')) el.setAttribute('aria-invalid', 'false');
  });

  document.addEventListener('blur', function (event) {
    if (!(event.target instanceof Element) || !event.target.hasAttribute('data-error')) return;
    interactedFields.add(event.target);
    syncFieldValidation(event.target, false);
  }, true);

  document.addEventListener('input', function (event) {
    if (!(event.target instanceof Element) || !event.target.hasAttribute('data-error')) return;
    if (event.target.getAttribute('aria-invalid') === 'true' || interactedFields.has(event.target)) {
      syncFieldValidation(event.target, false);
    }
  });

  document.addEventListener('change', function (event) {
    if (!(event.target instanceof Element) || !event.target.hasAttribute('data-error')) return;
    interactedFields.add(event.target);
    syncFieldValidation(event.target, false);
  });

  document.addEventListener('invalid', function (event) {
    if (!(event.target instanceof Element) || !event.target.hasAttribute('data-error')) return;
    interactedFields.add(event.target);
    syncFieldValidation(event.target, true);
  }, true);
})();
