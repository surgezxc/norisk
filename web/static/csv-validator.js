(function () {
  'use strict';

  var MAX_SIZE_BYTES = 20 * 1024 * 1024;
  var MAX_COLUMNS = 256;
  var MAX_DATA_ROWS = 100000;
  var MAX_TOTAL_RECORDS = 150000;
  var MAX_VALIDATION_ERRORS = 100;

  var REQUIRED_COLUMNS = [
    'account_id',
    'service_id',
    'price',
    'expires_at',
    'status'
  ];

  var HEADER_SYNONYMS = {
    accountid: 'account_id',
    clientid: 'account_id',
    userid: 'account_id',
    'idклиента': 'account_id',
    'кодклиента': 'account_id',
    'клиентid': 'account_id',

    serviceid: 'service_id',
    itemid: 'service_id',
    'idуслуги': 'service_id',
    'кодуслуги': 'service_id',
    'услугаid': 'service_id',

    price: 'price',
    cost: 'price',
    amount: 'price',
    'цена': 'price',
    'стоимость': 'price',
    'сумма': 'price',

    expiresat: 'expires_at',
    expiredate: 'expires_at',
    validuntil: 'expires_at',
    'датаокончания': 'expires_at',
    'действуетдо': 'expires_at',
    'окончание': 'expires_at',

    status: 'status',
    state: 'status',
    servicestatus: 'status',
    'статус': 'status',
    'состояние': 'status',

    email: 'email',
    'почта': 'email',
    'элпочта': 'email',

    phone: 'phone',
    tel: 'phone',
    telephone: 'phone',
    'телефон': 'phone',
    'номертелефона': 'phone',
    'мобтелефон': 'phone',

    displayname: 'display_name',
    name: 'display_name',
    clientname: 'display_name',
    accountname: 'display_name',
    'имя': 'display_name',
    'клиент': 'display_name',
    'компания': 'display_name',

    balance: 'balance',
    'баланс': 'balance',
    'текущийбаланс': 'balance',

    planname: 'plan_name',
    tariff: 'plan_name',
    product: 'plan_name',
    pricelist: 'plan_name',
    'тариф': 'plan_name',
    'тарифныйплан': 'plan_name',
    'услуга': 'plan_name',
    'названиеуслуги': 'plan_name',

    paymentterm: 'payment_term',
    period: 'payment_term',
    cycle: 'payment_term',
    'период': 'payment_term',
    'срок': 'payment_term',

    createdat: 'created_at',
    opendate: 'created_at',
    regdate: 'created_at',
    'датасоздания': 'created_at',
    'датаоткрытия': 'created_at',

    autoprolong: 'auto_prolong',
    autorenew: 'auto_prolong',
    'автопродление': 'auto_prolong'
  };

  var CLIENT_HEADER_SYNONYMS = {
    accountid: 'account_id',
    clientid: 'account_id',
    userid: 'account_id',
    id: 'account_id',
    'idклиента': 'account_id',
    'кодклиента': 'account_id',
    'клиентid': 'account_id',

    displayname: 'display_name',
    name: 'display_name',
    clientname: 'display_name',
    accountname: 'display_name',
    'название': 'display_name',
    'фио': 'display_name',
    'имя': 'display_name',
    'клиент': 'display_name',
    'компания': 'display_name',

    email: 'email',
    'почта': 'email',
    'элпочта': 'email',

    phone: 'phone',
    tel: 'phone',
    telephone: 'phone',
    'телефон': 'phone',
    'номертелефона': 'phone',
    'мобтелефон': 'phone',

    balance: 'balance',
    'баланс': 'balance',
    'текущийбаланс': 'balance'
  };

  var STATUS_DICTIONARY = {
    active: 'active',
    enabled: 'active',
    ok: 'active',
    'активна': 'active',
    'активен': 'active',
    'работает': 'active',
    'действует': 'active',

    suspended: 'suspended',
    stopped: 'suspended',
    stopping: 'suspended',
    paused: 'suspended',
    'остановлена': 'suspended',
    'останавливается': 'suspended',
    'приостановлена': 'suspended',
    'заблокирована': 'suspended',

    cancelled: 'cancelled',
    canceled: 'cancelled',
    'отменена': 'cancelled',
    'отменён': 'cancelled',
    'отменен': 'cancelled',

    deleted: 'deleted',
    deleting: 'deleted',
    removed: 'deleted',
    terminated: 'deleted',
    'удалена': 'deleted',
    'удаляется': 'deleted',
    'удалён': 'deleted',
    'удален': 'deleted'
  };

  var IGNORED_STATUSES = {
    ordered: true,
    processing: true,
    pending: true,
    in_progress: true,
    awaiting_payment: true,
    unpaid: true,
    'заказана': true,
    'заказан': true,
    'обрабатывается': true,
    'в обработке': true,
    'ожидает оплаты': true,
    'создается': true,
    'создаётся': true,
    'настраивается': true
  };

  var CURRENCY_AFFIXES = [
    'руб.',
    'руб',
    'rub',
    'rur',
    'usd',
    'eur',
    '₽',
    '$',
    '€'
  ];

  function trimSpaces(s) {
    return String(s || '').replace(/^[\s\u00A0\u202F]+|[\s\u00A0\u202F]+$/g, '');
  }

  function stripNumberSpaces(s) {
    return String(s || '').replace(/[\s\u00A0\u202F]+/g, '');
  }

  function runeLength(s) {
    var count = 0;
    for (var i = 0; i < s.length; i++) {
      var code = s.charCodeAt(i);
      if (code >= 0xD800 && code <= 0xDBFF && i + 1 < s.length) {
        var next = s.charCodeAt(i + 1);
        if (next >= 0xDC00 && next <= 0xDFFF) {
          i++;
        }
      }
      count++;
    }
    return count;
  }

  function normalizeHeader(s) {
    return trimSpaces(s).toLowerCase().replace(/[\s\u00A0\u202F_-]+/g, '');
  }

  function decodeBuffer(arrayBuffer) {
    var bytes = new Uint8Array(arrayBuffer);
    var hasBOM = bytes.length >= 3 && bytes[0] === 0xEF && bytes[1] === 0xBB && bytes[2] === 0xBF;
    var payload = hasBOM ? bytes.subarray(3) : bytes;
    var encoding = 'UTF-8';
    var text;

    try {
      var utf8Decoder = new TextDecoder('utf-8', { fatal: true });
      text = utf8Decoder.decode(payload);
    } catch (_) {
      var cp1251Decoder = new TextDecoder('windows-1251');
      text = cp1251Decoder.decode(payload);
      encoding = 'Windows-1251';
    }

    if (text.length > 0 && text.charCodeAt(0) === 0xFEFF) {
      text = text.slice(1);
    }
    text = text.replace(/\r\n/g, '\n').replace(/\r/g, '\n');

    return {
      text: text,
      encoding: encoding,
      hadBOM: hasBOM
    };
  }

  function detectDelimiter(text) {
    var lines = text.split('\n');
    for (var i = 0; i < lines.length; i++) {
      var trimmed = trimSpaces(lines[i]);
      if (trimmed === '') continue;
      var commas = 0;
      var semis = 0;
      var inQuotes = false;
      for (var j = 0; j < trimmed.length; j++) {
        var ch = trimmed.charAt(j);
        if (ch === '"') {
          inQuotes = !inQuotes;
        } else if (!inQuotes) {
          if (ch === ',') commas++;
          else if (ch === ';') semis++;
        }
      }
      return semis > commas ? ';' : ',';
    }
    return ',';
  }

  function isEmptyRecord(rec) {
    for (var i = 0; i < rec.length; i++) {
      if (trimSpaces(rec[i]) !== '') return false;
    }
    return true;
  }

  function parseCSVRecords(text, delim) {
    var records = [];
    var len = text.length;
    var i = 0;
    var lineNum = 1;

    while (i < len) {
      var rowStartLine = lineNum;
      var fields = [];
      var syntaxError = false;

      while (true) {
        if (i < len && text.charAt(i) === '"') {
          i++;
          var quotedVal = '';
          var closed = false;
          while (i < len) {
            var qch = text.charAt(i);
            if (qch === '"') {
              if (i + 1 < len && text.charAt(i + 1) === '"') {
                quotedVal += '"';
                i += 2;
              } else {
                i++;
                closed = true;
                break;
              }
            } else {
              if (qch === '\n') lineNum++;
              quotedVal += qch;
              i++;
            }
          }
          if (!closed) {
            syntaxError = true;
          }
          fields.push(quotedVal);
          if (i < len) {
            var after = text.charAt(i);
            if (after === delim) {
              i++;
              if (i === len) {
                fields.push('');
                break;
              }
              continue;
            } else if (after === '\n') {
              lineNum++;
              i++;
              break;
            } else {
              syntaxError = true;
              while (i < len && text.charAt(i) !== '\n') {
                i++;
              }
              if (i < len && text.charAt(i) === '\n') {
                lineNum++;
                i++;
              }
              break;
            }
          } else {
            break;
          }
        } else {
          var start = i;
          while (i < len) {
            var ch = text.charAt(i);
            if (ch === delim || ch === '\n') break;
            if (ch === '"') {
              syntaxError = true;
            }
            i++;
          }
          fields.push(text.slice(start, i));
          if (i < len && text.charAt(i) === delim) {
            i++;
            if (i === len) {
              fields.push('');
              break;
            }
            continue;
          }
          if (i < len && text.charAt(i) === '\n') {
            lineNum++;
            i++;
          }
          break;
        }
      }

      records.push({
        line: rowStartLine,
        fields: fields,
        syntaxError: syntaxError
      });

      if (records.length > MAX_TOTAL_RECORDS + 5) {
        break;
      }
    }

    return records;
  }

  function stripCurrencyAffixes(s) {
    var lower = s.toLowerCase();
    for (var i = 0; i < CURRENCY_AFFIXES.length; i++) {
      var af = CURRENCY_AFFIXES[i];
      if (lower.length >= af.length && lower.slice(lower.length - af.length) === af) {
        s = s.slice(0, s.length - af.length);
        lower = s.toLowerCase();
        break;
      }
    }
    for (var j = 0; j < CURRENCY_AFFIXES.length; j++) {
      var afp = CURRENCY_AFFIXES[j];
      if (lower.length >= afp.length && lower.slice(0, afp.length) === afp) {
        s = s.slice(afp.length);
        break;
      }
    }
    return s;
  }

  function parseMoneyField(raw, unit, allowNegative, required) {
    var cleaned = stripNumberSpaces(raw);
    if (cleaned === '') {
      if (required) {
        return { ok: false, code: 'required', message: 'отсутствует обязательное числовое значение' };
      }
      return { ok: true, empty: true, normalized: '' };
    }

    var neg = false;
    if (cleaned.charAt(0) === '-') {
      neg = true;
      cleaned = cleaned.slice(1);
    } else if (cleaned.charAt(0) === '+') {
      cleaned = cleaned.slice(1);
    }

    cleaned = stripCurrencyAffixes(cleaned);
    if (cleaned === '') {
      return { ok: false, code: 'invalid_number', message: 'некорректное числовое значение' };
    }
    if (neg && !allowNegative) {
      return { ok: false, code: 'negative_value', message: 'значение не может быть отрицательным' };
    }

    cleaned = cleaned.replace(/,/g, '.');
    var parts = cleaned.split('.');
    if (parts.length > 2) {
      return { ok: false, code: 'invalid_number', message: 'некорректное числовое значение' };
    }

    var intPart = parts[0];
    var fracPart = parts.length === 2 ? parts[1] : '';
    if (intPart === '' && fracPart === '') {
      return { ok: false, code: 'invalid_number', message: 'некорректное числовое значение' };
    }
    if ((intPart !== '' && !/^\d+$/.test(intPart)) || (fracPart !== '' && !/^\d+$/.test(fracPart))) {
      return { ok: false, code: 'invalid_number', message: 'некорректное числовое значение' };
    }

    if (unit === 'minor' && fracPart !== '' && !/^0+$/.test(fracPart)) {
      return { ok: false, code: 'invalid_number', message: 'для копеек дробная часть не допускается' };
    }

    if (intPart.length > 15) {
      return { ok: false, code: 'number_overflow', message: 'числовое значение слишком велико' };
    }

    var normInt = (intPart || '0').replace(/^0+/, '') || '0';
    var normFrac = (fracPart + '00').slice(0, 2);
    var sign = neg && (normInt !== '0' || normFrac !== '00') ? '-' : '';
    return { ok: true, empty: false, normalized: sign + normInt + '.' + normFrac };
  }

  function isValidCalendarDate(year, month, day, hour, minute, second) {
    if (year < 1970 || year > 2100) return false;
    if (month < 1 || month > 12) return false;
    if (day < 1 || day > 31) return false;
    if (hour < 0 || hour > 23 || minute < 0 || minute > 59 || second < 0 || second > 59) return false;
    var dt = new Date(Date.UTC(year, month - 1, day, hour, minute, second));
    return (
      dt.getUTCFullYear() === year &&
      dt.getUTCMonth() === month - 1 &&
      dt.getUTCDate() === day
    );
  }

  function parseFlexibleDate(raw) {
    var s = trimSpaces(raw);
    if (s === '') return false;

    var mISO = /^(\d{4})-(\d{2})-(\d{2})(?:[T ](\d{2}):(\d{2}):(\d{2})(?:\.\d+)?(?:Z|[+-]\d{2}:\d{2})?)?$/.exec(s);
    if (mISO) {
      return isValidCalendarDate(
        Number(mISO[1]),
        Number(mISO[2]),
        Number(mISO[3]),
        mISO[4] ? Number(mISO[4]) : 0,
        mISO[5] ? Number(mISO[5]) : 0,
        mISO[6] ? Number(mISO[6]) : 0
      );
    }

    var mRU = /^(\d{2})\.(\d{2})\.(\d{4})(?: (\d{2}):(\d{2}):(\d{2}))?$/.exec(s);
    if (mRU) {
      return isValidCalendarDate(
        Number(mRU[3]),
        Number(mRU[2]),
        Number(mRU[1]),
        mRU[4] ? Number(mRU[4]) : 0,
        mRU[5] ? Number(mRU[5]) : 0,
        mRU[6] ? Number(mRU[6]) : 0
      );
    }

    return false;
  }

  function parseAutoProlong(val) {
    switch (val) {
      case '1':
      case 'true':
      case 'yes':
      case 'да':
      case 'вкл':
      case 'on':
      case '0':
      case 'false':
      case 'no':
      case 'нет':
      case 'выкл':
      case 'off':
        return true;
      default:
        return false;
    }
  }

  function formatRecognizedColumns(colIndex) {
    var keys = Object.keys(colIndex).sort();
    return keys.length > 0 ? keys.join(', ') : 'нет';
  }

  function formatFileSize(bytes) {
    if (bytes < 1024) return bytes + ' Б';
    if (bytes < 1024 * 1024) return (bytes / 1024).toFixed(1) + ' КБ';
    return (bytes / (1024 * 1024)).toFixed(2) + ' МБ';
  }

  async function validateServicesCSV(file, unit) {
    var errors = [];
    var truncated = false;

    function addErr(row, field, code, message) {
      if (errors.length >= MAX_VALIDATION_ERRORS) {
        truncated = true;
        return;
      }
      errors.push({
        row: row,
        field: field,
        code: code,
        message: message
      });
    }

    if (file.size > MAX_SIZE_BYTES) {
      addErr(0, 'file', 'file_too_large', 'размер файла превышает лимит 20 МБ');
      return {
        valid: false,
        errors: errors,
        truncated: false,
        summary: { fileSize: file.size }
      };
    }

    if (file.size === 0) {
      addErr(0, 'file', 'empty_file', 'файл CSV пуст');
      return {
        valid: false,
        errors: errors,
        truncated: false,
        summary: { fileSize: 0 }
      };
    }

    var buffer = await file.arrayBuffer();
    var decoded = decodeBuffer(buffer);
    if (trimSpaces(decoded.text) === '') {
      addErr(0, 'file', 'empty_file', 'файл CSV пуст');
      return {
        valid: false,
        errors: errors,
        truncated: false,
        summary: { fileSize: file.size, encoding: decoded.encoding, hadBOM: decoded.hadBOM }
      };
    }

    var delim = detectDelimiter(decoded.text);
    var records = parseCSVRecords(decoded.text, delim);

    var headerRec = null;
    var headerIdx = -1;
    for (var i = 0; i < records.length; i++) {
      if (records[i].syntaxError) {
        addErr(records[i].line, 'file', 'csv_syntax_error', 'синтаксическая ошибка CSV в заголовке');
        return {
          valid: false,
          errors: errors,
          truncated: false,
          summary: { fileSize: file.size, encoding: decoded.encoding, hadBOM: decoded.hadBOM, delimiter: delim }
        };
      }
      if (!isEmptyRecord(records[i].fields)) {
        headerRec = records[i];
        headerIdx = i;
        break;
      }
    }

    if (!headerRec) {
      addErr(0, 'file', 'empty_file', 'файл CSV не содержит заголовка');
      return {
        valid: false,
        errors: errors,
        truncated: false,
        summary: { fileSize: file.size, encoding: decoded.encoding, hadBOM: decoded.hadBOM, delimiter: delim }
      };
    }

    var header = headerRec.fields;
    var headerRow = headerRec.line;
    if (header.length > MAX_COLUMNS) {
      addErr(headerRow, 'file', 'too_many_columns', 'число колонок превышает лимит 256');
      return {
        valid: false,
        errors: errors,
        truncated: false,
        summary: {
          fileSize: file.size,
          encoding: decoded.encoding,
          hadBOM: decoded.hadBOM,
          delimiter: delim,
          columnCount: header.length
        }
      };
    }

    var colIndex = {};
    for (var h = 0; h < header.length; h++) {
      var norm = normalizeHeader(header[h]);
      if (norm === '') continue;
      var canon = HEADER_SYNONYMS[norm];
      if (!canon) continue;
      if (Object.prototype.hasOwnProperty.call(colIndex, canon)) {
        addErr(headerRow, canon, 'duplicate_column', 'дублирующаяся колонка в заголовке');
        continue;
      }
      colIndex[canon] = h;
    }

    var recognizedList = formatRecognizedColumns(colIndex);
    for (var r = 0; r < REQUIRED_COLUMNS.length; r++) {
      var reqCol = REQUIRED_COLUMNS[r];
      if (!Object.prototype.hasOwnProperty.call(colIndex, reqCol)) {
        addErr(
          headerRow,
          reqCol,
          'missing_column',
          'отсутствует обязательная колонка (распознаны: ' + recognizedList + ')'
        );
      }
    }

    if (errors.length > 0) {
      return {
        valid: false,
        errors: errors,
        truncated: truncated,
        summary: {
          fileSize: file.size,
          encoding: decoded.encoding,
          hadBOM: decoded.hadBOM,
          delimiter: delim,
          columnCount: header.length,
          recognizedColumns: Object.keys(colIndex).sort()
        }
      };
    }

    function getCell(fields, col) {
      var idx = colIndex[col];
      if (typeof idx !== 'number' || idx >= fields.length) return '';
      return fields[idx];
    }

    var headerLen = header.length;
    var seenServices = new Set();
    var accountsMap = new Map();
    var totalRecords = 0;
    var dataRows = 0;
    var validServiceRows = 0;
    var skippedOrderRows = 0;
    var hasBalanceValue = false;
    var hasAutoProlongValue = false;

    for (var recIdx = headerIdx + 1; recIdx < records.length; recIdx++) {
      var rec = records[recIdx];
      if (rec.syntaxError) {
        addErr(rec.line, 'row', 'csv_syntax_error', 'синтаксическая ошибка CSV в строке');
        if (errors.length >= MAX_VALIDATION_ERRORS) break;
        continue;
      }

      totalRecords++;
      if (totalRecords > MAX_TOTAL_RECORDS) {
        addErr(rec.line, 'file', 'too_many_rows', 'превышен лимит в 150 000 строк файла');
        break;
      }

      if (isEmptyRecord(rec.fields)) {
        continue;
      }

      var rowNum = rec.line;
      if (rec.fields.length !== headerLen) {
        addErr(rowNum, 'row', 'invalid_column_count', 'число колонок в строке не совпадает с заголовком');
        continue;
      }

      var statusRaw = trimSpaces(getCell(rec.fields, 'status')).toLowerCase();
      if (Object.prototype.hasOwnProperty.call(IGNORED_STATUSES, statusRaw)) {
        skippedOrderRows++;
        continue;
      }

      dataRows++;
      if (dataRows > MAX_DATA_ROWS) {
        addErr(rowNum, 'file', 'too_many_rows', 'превышен лимит в 100 000 строк');
        break;
      }

      var rowValid = true;
      var accountID = trimSpaces(getCell(rec.fields, 'account_id'));
      if (accountID === '') {
        addErr(rowNum, 'account_id', 'required', 'отсутствует обязательный идентификатор клиента');
        rowValid = false;
      } else if (runeLength(accountID) > 128) {
        addErr(rowNum, 'account_id', 'too_long', 'идентификатор клиента длиннее 128 символов');
        rowValid = false;
      }

      var serviceID = trimSpaces(getCell(rec.fields, 'service_id'));
      if (serviceID === '') {
        addErr(rowNum, 'service_id', 'required', 'отсутствует обязательный идентификатор услуги');
        rowValid = false;
      } else if (runeLength(serviceID) > 128) {
        addErr(rowNum, 'service_id', 'too_long', 'идентификатор услуги длиннее 128 символов');
        rowValid = false;
      } else if (seenServices.has(serviceID)) {
        addErr(rowNum, 'service_id', 'duplicate_service_id', 'дубликат идентификатора услуги в файле');
        rowValid = false;
      } else {
        seenServices.add(serviceID);
      }

      var priceParsed = parseMoneyField(getCell(rec.fields, 'price'), unit, false, true);
      if (!priceParsed.ok) {
        addErr(rowNum, 'price', priceParsed.code, priceParsed.message);
        rowValid = false;
      }

      var expiresRaw = trimSpaces(getCell(rec.fields, 'expires_at'));
      if (expiresRaw === '') {
        addErr(rowNum, 'expires_at', 'required', 'отсутствует обязательная дата окончания услуги');
        rowValid = false;
      } else if (!parseFlexibleDate(expiresRaw)) {
        addErr(rowNum, 'expires_at', 'invalid_date', 'некорректный формат даты окончания услуги');
        rowValid = false;
      }

      if (statusRaw === '') {
        addErr(rowNum, 'status', 'required', 'отсутствует обязательный статус услуги');
        rowValid = false;
      } else if (!Object.prototype.hasOwnProperty.call(STATUS_DICTIONARY, statusRaw)) {
        addErr(rowNum, 'status', 'invalid_status', 'неизвестный статус услуги');
        rowValid = false;
      }

      var emailVal = null;
      if (Object.prototype.hasOwnProperty.call(colIndex, 'email')) {
        var ev = trimSpaces(getCell(rec.fields, 'email'));
        if (ev !== '') {
          if (runeLength(ev) > 320) {
            addErr(rowNum, 'email', 'too_long', 'значение email длиннее 320 символов');
            rowValid = false;
          } else {
            emailVal = ev;
          }
        }
      }

      var phoneVal = null;
      if (Object.prototype.hasOwnProperty.call(colIndex, 'phone')) {
        var pv = trimSpaces(getCell(rec.fields, 'phone'));
        if (pv !== '') {
          if (runeLength(pv) > 64) {
            addErr(rowNum, 'phone', 'too_long', 'номер телефона длиннее 64 символов');
            rowValid = false;
          } else {
            phoneVal = pv;
          }
        }
      }

      var nameVal = null;
      if (Object.prototype.hasOwnProperty.call(colIndex, 'display_name')) {
        var nv = trimSpaces(getCell(rec.fields, 'display_name'));
        if (nv !== '') {
          if (runeLength(nv) > 200) {
            addErr(rowNum, 'display_name', 'too_long', 'имя клиента длиннее 200 символов');
            rowValid = false;
          } else {
            nameVal = nv;
          }
        }
      }

      var balVal = null;
      if (Object.prototype.hasOwnProperty.call(colIndex, 'balance')) {
        var balRaw = getCell(rec.fields, 'balance');
        if (stripNumberSpaces(balRaw) !== '') {
          var balParsed = parseMoneyField(balRaw, unit, true, false);
          if (!balParsed.ok) {
            addErr(rowNum, 'balance', balParsed.code, balParsed.message);
            rowValid = false;
          } else {
            balVal = balParsed.normalized;
            hasBalanceValue = true;
          }
        }
      }

      if (Object.prototype.hasOwnProperty.call(colIndex, 'plan_name')) {
        var planRaw = trimSpaces(getCell(rec.fields, 'plan_name'));
        if (runeLength(planRaw) > 200) {
          addErr(rowNum, 'plan_name', 'too_long', 'название тарифа длиннее 200 символов');
          rowValid = false;
        }
      }

      if (Object.prototype.hasOwnProperty.call(colIndex, 'created_at')) {
        var createdRaw = trimSpaces(getCell(rec.fields, 'created_at'));
        if (createdRaw !== '' && !parseFlexibleDate(createdRaw)) {
          addErr(rowNum, 'created_at', 'invalid_date', 'некорректный формат даты создания услуги');
          rowValid = false;
        }
      }

      if (Object.prototype.hasOwnProperty.call(colIndex, 'auto_prolong')) {
        var apRaw = trimSpaces(getCell(rec.fields, 'auto_prolong')).toLowerCase();
        if (apRaw !== '') {
          if (!parseAutoProlong(apRaw)) {
            addErr(rowNum, 'auto_prolong', 'invalid_bool', 'некорректное значение флага автопродления');
            rowValid = false;
          } else {
            hasAutoProlongValue = true;
          }
        }
      }

      if (!rowValid) {
        continue;
      }

      var existing = accountsMap.get(accountID);
      if (!existing) {
        accountsMap.set(accountID, {
          email: emailVal,
          phone: phoneVal,
          display_name: nameVal,
          balance: balVal
        });
      } else {
        if (emailVal !== null) {
          if (existing.email === null) existing.email = emailVal;
          else if (existing.email !== emailVal) {
            addErr(rowNum, 'email', 'account_field_conflict', 'значение email различается в строках одного клиента');
            continue;
          }
        }
        if (phoneVal !== null) {
          if (existing.phone === null) existing.phone = phoneVal;
          else if (existing.phone !== phoneVal) {
            addErr(rowNum, 'phone', 'account_field_conflict', 'номер телефона различается в строках одного клиента');
            continue;
          }
        }
        if (nameVal !== null) {
          if (existing.display_name === null) existing.display_name = nameVal;
          else if (existing.display_name !== nameVal) {
            addErr(rowNum, 'display_name', 'account_field_conflict', 'имя клиента различается в строках одного клиента');
            continue;
          }
        }
        if (balVal !== null) {
          if (existing.balance === null) existing.balance = balVal;
          else if (existing.balance !== balVal) {
            addErr(rowNum, 'balance', 'account_field_conflict', 'баланс различается в строках одного клиента');
            continue;
          }
        }
      }

      validServiceRows++;
    }

    if ((dataRows === 0 || (validServiceRows === 0 && skippedOrderRows > 0)) && errors.length === 0) {
      addErr(headerRow, 'file', 'empty_data', 'файл CSV не содержит строк данных');
    }

    var datesAndStatusOnly = !hasBalanceValue && !hasAutoProlongValue;

    return {
      valid: errors.length === 0,
      errors: errors,
      truncated: truncated,
      summary: {
        fileSize: file.size,
        encoding: decoded.encoding,
        hadBOM: decoded.hadBOM,
        delimiter: delim,
        columnCount: headerLen,
        recognizedColumns: Object.keys(colIndex).sort(),
        dataRows: dataRows,
        validServices: validServiceRows,
        accountsCount: accountsMap.size,
        skippedOrderRows: skippedOrderRows,
        datesAndStatusOnly: datesAndStatusOnly,
        hasBalanceValue: hasBalanceValue,
        hasAutoProlongValue: hasAutoProlongValue
      }
    };
  }

  async function validateClientsCSV(file, unit) {
    var errors = [];
    var truncated = false;

    function addErr(row, field, code, message) {
      if (errors.length >= MAX_VALIDATION_ERRORS) {
        truncated = true;
        return;
      }
      errors.push({
        row: row,
        field: field,
        code: code,
        message: message
      });
    }

    if (file.size > MAX_SIZE_BYTES) {
      addErr(0, 'clients_file', 'file_too_large', 'файл клиентов превышает лимит 20 МБ');
      return { valid: false, errors: errors, truncated: false, clientsCount: 0, hasBalanceValue: false };
    }
    if (file.size === 0) {
      addErr(0, 'clients_file', 'empty_file', 'файл клиентов CSV пуст');
      return { valid: false, errors: errors, truncated: false, clientsCount: 0, hasBalanceValue: false };
    }

    var buffer = await file.arrayBuffer();
    var decoded = decodeBuffer(buffer);
    if (trimSpaces(decoded.text) === '') {
      addErr(0, 'clients_file', 'empty_file', 'файл клиентов CSV пуст');
      return { valid: false, errors: errors, truncated: false, clientsCount: 0, hasBalanceValue: false };
    }

    var delim = detectDelimiter(decoded.text);
    var records = parseCSVRecords(decoded.text, delim);

    var headerRec = null;
    var headerIdx = -1;
    for (var i = 0; i < records.length; i++) {
      if (records[i].syntaxError) {
        addErr(records[i].line, 'clients_file', 'csv_syntax_error', 'синтаксическая ошибка CSV в файле клиентов');
        return { valid: false, errors: errors, truncated: false, clientsCount: 0, hasBalanceValue: false };
      }
      if (!isEmptyRecord(records[i].fields)) {
        headerRec = records[i];
        headerIdx = i;
        break;
      }
    }

    if (!headerRec) {
      addErr(0, 'clients_file', 'empty_file', 'файл клиентов CSV не содержит заголовка');
      return { valid: false, errors: errors, truncated: false, clientsCount: 0, hasBalanceValue: false };
    }

    var header = headerRec.fields;
    var headerRow = headerRec.line;
    if (header.length > MAX_COLUMNS) {
      addErr(headerRow, 'clients_file', 'too_many_columns', 'число колонок в файле клиентов превышает лимит 256');
      return { valid: false, errors: errors, truncated: false, clientsCount: 0, hasBalanceValue: false };
    }

    var colIndex = {};
    for (var h = 0; h < header.length; h++) {
      var norm = normalizeHeader(header[h]);
      if (norm === '') continue;
      var canon = CLIENT_HEADER_SYNONYMS[norm];
      if (!canon) continue;
      if (Object.prototype.hasOwnProperty.call(colIndex, canon)) {
        addErr(headerRow, canon, 'duplicate_column', 'дублирующаяся колонка в файле клиентов');
        continue;
      }
      colIndex[canon] = h;
    }

    if (!Object.prototype.hasOwnProperty.call(colIndex, 'account_id')) {
      addErr(
        headerRow,
        'account_id',
        'missing_column',
        'в файле клиентов отсутствует обязательная колонка account_id (распознаны: ' + formatRecognizedColumns(colIndex) + ')'
      );
      return { valid: false, errors: errors, truncated: truncated, clientsCount: 0, hasBalanceValue: false };
    }

    function getCell(fields, col) {
      var idx = colIndex[col];
      if (typeof idx !== 'number' || idx >= fields.length) return '';
      return fields[idx];
    }

    var headerLen = header.length;
    var totalRecords = 0;
    var dataRows = 0;
    var clientsMap = new Map();
    var hasBalanceValue = false;

    for (var recIdx = headerIdx + 1; recIdx < records.length; recIdx++) {
      var rec = records[recIdx];
      if (rec.syntaxError) {
        addErr(rec.line, 'clients_file', 'csv_syntax_error', 'синтаксическая ошибка CSV в файле клиентов');
        if (errors.length >= MAX_VALIDATION_ERRORS) break;
        continue;
      }
      totalRecords++;
      if (totalRecords > MAX_TOTAL_RECORDS) {
        addErr(rec.line, 'clients_file', 'too_many_rows', 'превышен лимит в 150 000 строк файла');
        break;
      }
      if (isEmptyRecord(rec.fields)) continue;

      var rowNum = rec.line;
      dataRows++;
      if (dataRows > MAX_DATA_ROWS) {
        addErr(rowNum, 'clients_file', 'too_many_rows', 'превышен лимит в 100 000 строк в файле клиентов');
        break;
      }
      if (rec.fields.length !== headerLen) {
        addErr(rowNum, 'clients_file', 'invalid_column_count', 'число колонок в файле клиентов не совпадает с заголовком');
        continue;
      }

      var rowValid = true;
      var accountID = trimSpaces(getCell(rec.fields, 'account_id'));
      if (accountID === '') {
        addErr(rowNum, 'account_id', 'required', 'отсутствует обязательный идентификатор клиента');
        rowValid = false;
      } else if (runeLength(accountID) > 128) {
        addErr(rowNum, 'account_id', 'too_long', 'идентификатор клиента длиннее 128 символов');
        rowValid = false;
      }

      var nameVal = null;
      if (Object.prototype.hasOwnProperty.call(colIndex, 'display_name')) {
        var nv = trimSpaces(getCell(rec.fields, 'display_name'));
        if (nv !== '') {
          if (runeLength(nv) > 200) {
            addErr(rowNum, 'display_name', 'too_long', 'имя клиента длиннее 200 символов');
            rowValid = false;
          } else {
            nameVal = nv;
          }
        }
      }

      var emailVal = null;
      if (Object.prototype.hasOwnProperty.call(colIndex, 'email')) {
        var ev = trimSpaces(getCell(rec.fields, 'email'));
        if (ev !== '') {
          if (runeLength(ev) > 320) {
            addErr(rowNum, 'email', 'too_long', 'значение email длиннее 320 символов');
            rowValid = false;
          } else {
            emailVal = ev;
          }
        }
      }

      var phoneVal = null;
      if (Object.prototype.hasOwnProperty.call(colIndex, 'phone')) {
        var pv = trimSpaces(getCell(rec.fields, 'phone'));
        if (pv !== '') {
          if (runeLength(pv) > 64) {
            addErr(rowNum, 'phone', 'too_long', 'номер телефона длиннее 64 символов');
            rowValid = false;
          } else {
            phoneVal = pv;
          }
        }
      }

      var balVal = null;
      if (Object.prototype.hasOwnProperty.call(colIndex, 'balance')) {
        var balRaw = getCell(rec.fields, 'balance');
        if (stripNumberSpaces(balRaw) !== '') {
          var balParsed = parseMoneyField(balRaw, unit, true, false);
          if (!balParsed.ok) {
            addErr(rowNum, 'balance', balParsed.code, balParsed.message);
            rowValid = false;
          } else {
            balVal = balParsed.normalized;
            hasBalanceValue = true;
          }
        }
      }

      if (!rowValid) continue;

      var prev = clientsMap.get(accountID);
      if (!prev) {
        clientsMap.set(accountID, {
          display_name: nameVal,
          email: emailVal,
          phone: phoneVal,
          balance: balVal
        });
      } else {
        if (emailVal !== null) {
          if (prev.email === null) prev.email = emailVal;
          else if (prev.email !== emailVal) {
            addErr(rowNum, 'email', 'account_field_conflict', 'значение email различается в файле клиентов');
            continue;
          }
        }
        if (phoneVal !== null) {
          if (prev.phone === null) prev.phone = phoneVal;
          else if (prev.phone !== phoneVal) {
            addErr(rowNum, 'phone', 'account_field_conflict', 'номер телефона различается в файле клиентов');
            continue;
          }
        }
        if (nameVal !== null) {
          if (prev.display_name === null) prev.display_name = nameVal;
          else if (prev.display_name !== nameVal) {
            addErr(rowNum, 'display_name', 'account_field_conflict', 'имя клиента различается в файле клиентов');
            continue;
          }
        }
        if (balVal !== null) {
          if (prev.balance === null) prev.balance = balVal;
          else if (prev.balance !== balVal) {
            addErr(rowNum, 'balance', 'account_field_conflict', 'баланс различается в файле клиентов');
            continue;
          }
        }
      }
    }

    return {
      valid: errors.length === 0,
      errors: errors,
      truncated: truncated,
      clientsCount: clientsMap.size,
      hasBalanceValue: hasBalanceValue,
      encoding: decoded.encoding,
      delimiter: delim
    };
  }

  function clearChildren(el) {
    while (el.firstChild) {
      el.removeChild(el.firstChild);
    }
  }

  function appendSummaryItem(listEl, label, value) {
    var row = document.createElement('div');
    row.className = 'legal-requisites-row';
    var dt = document.createElement('dt');
    dt.textContent = label;
    var dd = document.createElement('dd');
    dd.className = 'tabular-nums';
    dd.textContent = value;
    row.appendChild(dt);
    row.appendChild(dd);
    listEl.appendChild(row);
  }

  function renderValidationResult(elements, servicesRes, clientsRes) {
    var resultsWrap = elements.resultsWrap;
    var statusEl = elements.statusEl;
    var summaryEl = elements.summaryEl;
    var errorsTableBody = elements.errorsTableBody;
    var errorsWrap = elements.errorsWrap;

    resultsWrap.hidden = false;

    var allErrors = servicesRes.errors.slice();
    var anyTruncated = servicesRes.truncated;
    if (clientsRes && clientsRes.errors.length > 0) {
      for (var i = 0; i < clientsRes.errors.length; i++) {
        if (allErrors.length >= MAX_VALIDATION_ERRORS) {
          anyTruncated = true;
          break;
        }
        allErrors.push(clientsRes.errors[i]);
      }
      if (clientsRes.truncated) anyTruncated = true;
    }

    clearChildren(statusEl);
    var statusTitle = document.createElement('div');
    statusTitle.className = 'alert-title';
    var statusDesc = document.createElement('p');
    statusDesc.className = 'mb-0';

    var datesAndStatusOnly = servicesRes.summary.datesAndStatusOnly && !(clientsRes && clientsRes.hasBalanceValue);

    if (allErrors.length === 0) {
      statusEl.className = 'alert-success';
      statusTitle.textContent = 'Файл готов к импорту в NoRisk';
      statusDesc.textContent = datesAndStatusOnly
        ? 'Ошибок не найдено. Определён 5-колоночный режим «Только сроки и статусы» (без баланса и автопродления).'
        : 'Ошибок не найдено. Все обязательные поля и форматы проверены локально в браузере.';
    } else {
      statusEl.className = 'alert-error';
      statusTitle.textContent = 'Найдены ошибки формата (' + allErrors.length + (anyTruncated ? '+' : '') + ')';
      statusDesc.textContent = anyTruncated
        ? 'Показаны первые ' + MAX_VALIDATION_ERRORS + ' ошибок. Исправьте файл по списку ниже и проверьте повторно (данные не покидали браузер).'
        : 'Исправьте строки из таблицы ниже и повторите проверку (данные не покидали браузер).';
    }
    statusEl.appendChild(statusTitle);
    statusEl.appendChild(statusDesc);

    clearChildren(summaryEl);
    var s = servicesRes.summary;
    var summaryList = document.createElement('dl');
    summaryList.className = 'legal-requisites-list';

    if (typeof s.fileSize === 'number') {
      appendSummaryItem(summaryList, 'Размер файла', formatFileSize(s.fileSize));
    }
    if (s.encoding) {
      appendSummaryItem(summaryList, 'Кодировка', s.encoding + (s.hadBOM ? ' (UTF-8 BOM удалён)' : ''));
    }
    if (s.delimiter) {
      appendSummaryItem(summaryList, 'Разделитель', s.delimiter === ';' ? 'Точка с запятой (;)' : 'Запятая (,)');
    }
    if (typeof s.dataRows === 'number') {
      appendSummaryItem(summaryList, 'Строк услуг', String(s.dataRows));
    }
    if (typeof s.accountsCount === 'number') {
      appendSummaryItem(summaryList, 'Уникальных клиентов', String(s.accountsCount));
    }
    if (typeof s.skippedOrderRows === 'number' && s.skippedOrderRows > 0) {
      appendSummaryItem(summaryList, 'Пропущено промежуточных заказов', String(s.skippedOrderRows));
    }
    if (typeof s.datesAndStatusOnly === 'boolean') {
      appendSummaryItem(
        summaryList,
        'Режим скоринга',
        datesAndStatusOnly ? 'Только сроки и статусы (5-колоночный режим)' : 'Полный скоринг (с балансом или автопродлением)'
      );
    }
    if (s.recognizedColumns && s.recognizedColumns.length > 0) {
      appendSummaryItem(summaryList, 'Распознанные колонки', s.recognizedColumns.join(', '));
    }
    if (clientsRes) {
      appendSummaryItem(
        summaryList,
        'Доп. файл клиентов (clients.csv)',
        clientsRes.valid
          ? 'Корректен (' + clientsRes.clientsCount + ' клиентов, ' + (clientsRes.encoding || 'UTF-8') + ')'
          : 'Обнаружены ошибки'
      );
    }
    summaryEl.appendChild(summaryList);

    clearChildren(errorsTableBody);
    if (allErrors.length === 0) {
      errorsWrap.hidden = true;
    } else {
      errorsWrap.hidden = false;
      for (var k = 0; k < allErrors.length; k++) {
        var err = allErrors[k];
        var tr = document.createElement('tr');

        var tdRow = document.createElement('td');
        tdRow.className = 'tabular-nums';
        tdRow.textContent = err.row > 0 ? String(err.row) : '—';

        var tdField = document.createElement('td');
        var codeField = document.createElement('code');
        codeField.textContent = err.field;
        tdField.appendChild(codeField);

        var tdCode = document.createElement('td');
        var codeErr = document.createElement('code');
        codeErr.textContent = err.code;
        tdCode.appendChild(codeErr);

        var tdMsg = document.createElement('td');
        tdMsg.textContent = err.message;

        tr.appendChild(tdRow);
        tr.appendChild(tdField);
        tr.appendChild(tdCode);
        tr.appendChild(tdMsg);
        errorsTableBody.appendChild(tr);
      }
    }
  }

  function renderLoadingState(elements) {
    elements.resultsWrap.hidden = false;
    elements.errorsWrap.hidden = true;
    clearChildren(elements.errorsTableBody);
    clearChildren(elements.summaryEl);
    clearChildren(elements.statusEl);
    elements.statusEl.className = 'csv-status-loading';

    var row = document.createElement('div');
    row.className = 'csv-loading-row';
    var spinner = document.createElement('span');
    spinner.className = 'csv-loading-spinner';
    spinner.setAttribute('aria-hidden', 'true');
    var label = document.createElement('span');
    label.textContent = 'Проверяем CSV…';
    row.appendChild(spinner);
    row.appendChild(label);
    elements.statusEl.appendChild(row);
  }

  function initCSVValidator() {
    var root = document.getElementById('csv-validator-app');
    if (!root) return;

    var fileInput = document.getElementById('csv-check-file');
    var clientsInput = document.getElementById('clients-csv-check-file');
    var unitSelect = document.getElementById('csv-check-unit');
    var clearBtn = document.getElementById('csv-clear-btn');
    var dropzone = root.querySelector('[data-dropzone]');
    var fileMetaEl = document.getElementById('csv-check-file-meta');
    var clientsMetaEl = document.getElementById('clients-csv-check-meta');

    var elements = {
      resultsWrap: document.getElementById('csv-results-wrap'),
      statusEl: root.querySelector('[data-testid="csv-validation-status"]'),
      summaryEl: root.querySelector('[data-testid="csv-summary"]'),
      errorsWrap: document.getElementById('csv-errors-wrap'),
      errorsTableBody: root.querySelector('[data-testid="csv-errors-table"] tbody')
    };

    if (!fileInput || !elements.resultsWrap || !elements.statusEl || !elements.summaryEl || !elements.errorsTableBody) {
      return;
    }

    var validationSeq = 0;

    function syncClearButton() {
      if (!clearBtn) return;
      var hasServicesFile = Boolean(fileInput.files && fileInput.files.length > 0);
      var hasClientsFile = Boolean(clientsInput && clientsInput.files && clientsInput.files.length > 0);
      clearBtn.hidden = !hasServicesFile && !hasClientsFile;
    }

    function clearSelectedFiles() {
      validationSeq++;
      fileInput.value = '';
      if (clientsInput) {
        clientsInput.value = '';
      }
      if (dropzone) {
        dropzone.classList.remove('has-file');
      }
      if (fileMetaEl) {
        fileMetaEl.textContent = '';
      }
      if (clientsMetaEl) {
        clientsMetaEl.textContent = '';
      }
      clearChildren(elements.statusEl);
      elements.statusEl.className = '';
      clearChildren(elements.summaryEl);
      clearChildren(elements.errorsTableBody);
      elements.errorsWrap.hidden = true;
      elements.resultsWrap.hidden = true;
      syncClearButton();
      fileInput.focus({ preventScroll: true });
    }

    async function runValidation() {
      var seq = ++validationSeq;
      var hasServicesFile = Boolean(fileInput.files && fileInput.files.length > 0);
      if (dropzone) {
        dropzone.classList.toggle('has-file', hasServicesFile);
      }
      if (fileMetaEl) {
        if (hasServicesFile) {
          var f = fileInput.files[0];
          fileMetaEl.textContent = 'Выбран файл: ' + f.name + ' (' + formatFileSize(f.size) + ')';
        } else {
          fileMetaEl.textContent = '';
        }
      }
      if (clientsMetaEl) {
        if (clientsInput && clientsInput.files && clientsInput.files.length > 0) {
          var cf = clientsInput.files[0];
          clientsMetaEl.textContent = 'Выбран файл клиентов: ' + cf.name + ' (' + formatFileSize(cf.size) + ')';
        } else {
          clientsMetaEl.textContent = '';
        }
      }
      syncClearButton();

      if (!hasServicesFile) {
        elements.resultsWrap.hidden = true;
        return;
      }

      renderLoadingState(elements);

      var unit = unitSelect && unitSelect.value === 'minor' ? 'minor' : 'rub';
      try {
        var servicesRes = await validateServicesCSV(fileInput.files[0], unit);
        if (seq !== validationSeq) return;
        var clientsRes = null;
        if (clientsInput && clientsInput.files && clientsInput.files.length > 0) {
          clientsRes = await validateClientsCSV(clientsInput.files[0], unit);
          if (seq !== validationSeq) return;
        }
        renderValidationResult(elements, servicesRes, clientsRes);
      } catch (_) {
        if (seq !== validationSeq) return;
        renderValidationResult(elements, {
          valid: false,
          errors: [{ row: 0, field: 'file', code: 'read_error', message: 'не удалось прочитать файл в браузере' }],
          truncated: false,
          summary: {}
        }, null);
      }
    }

    fileInput.addEventListener('change', runValidation);
    if (dropzone) {
      dropzone.addEventListener('drop', function () {
        setTimeout(runValidation, 0);
      });
    }
    if (clientsInput) {
      clientsInput.addEventListener('change', runValidation);
    }
    if (unitSelect) {
      unitSelect.addEventListener('change', runValidation);
    }
    if (clearBtn) {
      clearBtn.addEventListener('click', clearSelectedFiles);
    }
    syncClearButton();
  }

  if (document.readyState === 'loading') {
    document.addEventListener('DOMContentLoaded', initCSVValidator);
  } else {
    initCSVValidator();
  }
})();
