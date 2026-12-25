package domain

import (
	"bytes"
	"encoding/csv"
	"errors"
	"io"
	"math"
	"sort"
	"strings"
	"time"
	"unicode/utf8"

	"golang.org/x/text/encoding/charmap"
)

// CSVParseOptions configures CSV parsing behavior.
type CSVParseOptions struct {
	PriceUnit PriceUnit
	Currency  string
}

const (
	colAccountID   = "account_id"
	colServiceID   = "service_id"
	colPrice       = "price"
	colExpiresAt   = "expires_at"
	colStatus      = "status"
	colEmail       = "email"
	colPhone       = "phone"
	colDisplayName = "display_name"
	colBalance     = "balance"
	colPlanName    = "plan_name"
	colPaymentTerm = "payment_term"
	colCreatedAt   = "created_at"
	colAutoProlong = "auto_prolong"
)

var requiredColumns = []string{
	colAccountID,
	colServiceID,
	colPrice,
	colExpiresAt,
	colStatus,
}

var headerSynonyms = map[string]string{
	// account_id
	"accountid":  colAccountID,
	"clientid":   colAccountID,
	"userid":     colAccountID,
	"idклиента":  colAccountID,
	"кодклиента": colAccountID,
	"клиентid":   colAccountID,

	// service_id
	"serviceid": colServiceID,
	"itemid":    colServiceID,
	"idуслуги":  colServiceID,
	"кодуслуги": colServiceID,
	"услугаid":  colServiceID,

	// price
	"price":     colPrice,
	"cost":      colPrice,
	"amount":    colPrice,
	"цена":      colPrice,
	"стоимость": colPrice,
	"сумма":     colPrice,

	// expires_at
	"expiresat":     colExpiresAt,
	"expiredate":    colExpiresAt,
	"validuntil":    colExpiresAt,
	"датаокончания": colExpiresAt,
	"действуетдо":   colExpiresAt,
	"окончание":     colExpiresAt,

	// status
	"status":        colStatus,
	"state":         colStatus,
	"servicestatus": colStatus,
	"статус":        colStatus,
	"состояние":     colStatus,

	// email
	"email":   colEmail,
	"почта":   colEmail,
	"элпочта": colEmail,

	// phone
	"phone":         colPhone,
	"tel":           colPhone,
	"telephone":     colPhone,
	"телефон":       colPhone,
	"номертелефона": colPhone,
	"мобтелефон":    colPhone,

	// display_name
	"displayname": colDisplayName,
	"name":        colDisplayName,
	"clientname":  colDisplayName,
	"accountname": colDisplayName,
	"имя":         colDisplayName,
	"клиент":      colDisplayName,
	"компания":    colDisplayName,

	// balance
	"balance":       colBalance,
	"баланс":        colBalance,
	"текущийбаланс": colBalance,

	// plan_name
	"planname":       colPlanName,
	"tariff":         colPlanName,
	"product":        colPlanName,
	"pricelist":      colPlanName,
	"тариф":          colPlanName,
	"тарифныйплан":   colPlanName,
	"услуга":         colPlanName,
	"названиеуслуги": colPlanName,

	// payment_term
	"paymentterm": colPaymentTerm,
	"period":      colPaymentTerm,
	"cycle":       colPaymentTerm,
	"период":      colPaymentTerm,
	"срок":        colPaymentTerm,

	// created_at
	"createdat":    colCreatedAt,
	"opendate":     colCreatedAt,
	"regdate":      colCreatedAt,
	"датасоздания": colCreatedAt,
	"датаоткрытия": colCreatedAt,

	// auto_prolong
	"autoprolong":   colAutoProlong,
	"autorenew":     colAutoProlong,
	"автопродление": colAutoProlong,
}

var clientHeaderSynonyms = map[string]string{
	// account_id
	"accountid":  colAccountID,
	"clientid":   colAccountID,
	"userid":     colAccountID,
	"id":         colAccountID,
	"idклиента":  colAccountID,
	"кодклиента": colAccountID,
	"клиентid":   colAccountID,

	// display_name
	"displayname": colDisplayName,
	"name":        colDisplayName,
	"clientname":  colDisplayName,
	"accountname": colDisplayName,
	"название":    colDisplayName,
	"фио":         colDisplayName,
	"имя":         colDisplayName,
	"клиент":      colDisplayName,
	"компания":    colDisplayName,

	// email
	"email":   colEmail,
	"почта":   colEmail,
	"элпочта": colEmail,

	// phone
	"phone":         colPhone,
	"tel":           colPhone,
	"telephone":     colPhone,
	"телефон":       colPhone,
	"номертелефона": colPhone,
	"мобтелефон":    colPhone,

	// balance
	"balance":       colBalance,
	"баланс":        colBalance,
	"текущийбаланс": colBalance,
}

var statusDictionary = map[string]string{
	"active":        ServiceStatusActive,
	"enabled":       ServiceStatusActive,
	"ok":            ServiceStatusActive,
	"активна":       ServiceStatusActive,
	"активен":       ServiceStatusActive,
	"работает":      ServiceStatusActive,
	"действует":     ServiceStatusActive,
	"suspended":      ServiceStatusSuspended,
	"stopped":        ServiceStatusSuspended,
	"stopping":       ServiceStatusSuspended,
	"paused":         ServiceStatusSuspended,
	"остановлена":    ServiceStatusSuspended,
	"останавливается": ServiceStatusSuspended,
	"приостановлена": ServiceStatusSuspended,
	"заблокирована":  ServiceStatusSuspended,
	"cancelled":      ServiceStatusCancelled,
	"canceled":       ServiceStatusCancelled,
	"отменена":       ServiceStatusCancelled,
	"отменён":        ServiceStatusCancelled,
	"отменен":        ServiceStatusCancelled,
	"deleted":        ServiceStatusDeleted,
	"deleting":       ServiceStatusDeleted,
	"removed":        ServiceStatusDeleted,
	"terminated":     ServiceStatusDeleted,
	"удалена":        ServiceStatusDeleted,
	"удаляется":      ServiceStatusDeleted,
	"удалён":         ServiceStatusDeleted,
	"удален":         ServiceStatusDeleted,
}

var ignoredStatusDictionary = map[string]struct{}{
	"ordered":          {},
	"processing":       {},
	"pending":          {},
	"in_progress":      {},
	"awaiting_payment": {},
	"unpaid":           {},
	"заказана":         {},
	"заказан":          {},
	"обрабатывается":   {},
	"в обработке":      {},
	"ожидает оплаты":   {},
	"создается":        {},
	"создаётся":        {},
	"настраивается":    {},
}

var paymentTermDictionary = map[string]string{
	"hour":      PaymentTermHour,
	"hourly":    PaymentTermHour,
	"час":       PaymentTermHour,
	"day":       PaymentTermDay,
	"daily":     PaymentTermDay,
	"день":      PaymentTermDay,
	"week":      PaymentTermWeek,
	"weekly":    PaymentTermWeek,
	"неделя":    PaymentTermWeek,
	"month":     PaymentTermMonth,
	"monthly":   PaymentTermMonth,
	"месяц":     PaymentTermMonth,
	"quarter":   PaymentTermQuarter,
	"quarterly": PaymentTermQuarter,
	"квартал":   PaymentTermQuarter,
	"half_year": PaymentTermHalfYear,
	"halfyear":  PaymentTermHalfYear,
	"полугодие": PaymentTermHalfYear,
	"year":      PaymentTermYear,
	"yearly":    PaymentTermYear,
	"annual":    PaymentTermYear,
	"год":       PaymentTermYear,
	"other":     PaymentTermOther,
	"другое":    PaymentTermOther,
}

var dateLayouts = []string{
	time.RFC3339Nano,
	time.RFC3339,
	"2006-01-02 15:04:05",
	"2006-01-02T15:04:05",
	"2006-01-02",
	"02.01.2006 15:04:05",
	"02.01.2006",
}

// ParseCSV validates and parses a billing CSV snapshot according to docs/csv-contract.md.
// Validation errors never include raw cell values (152-FZ).
func ParseCSV(r io.Reader, opts CSVParseOptions) (*ParsedSnapshot, error) {
	if opts.PriceUnit == "" {
		opts.PriceUnit = PriceUnitRub
	}
	if opts.PriceUnit != PriceUnitRub && opts.PriceUnit != PriceUnitMinor {
		return nil, &ValidationError{Errors: []FieldError{{
			Row:     0,
			Field:   "unit",
			Code:    "invalid_unit",
			Message: "неподдерживаемая единица стоимости",
		}}}
	}
	if opts.Currency == "" {
		opts.Currency = DefaultCurrency
	}

	raw, err := io.ReadAll(io.LimitReader(r, MaxCSVSizeBytes+1))
	if err != nil {
		return nil, err
	}
	if len(raw) > MaxCSVSizeBytes {
		return nil, &ValidationError{Errors: []FieldError{{
			Row:     0,
			Field:   "file",
			Code:    "file_too_large",
			Message: "размер файла превышает лимит 20 МБ",
		}}}
	}
	if len(bytes.TrimSpace(raw)) == 0 {
		return nil, &ValidationError{Errors: []FieldError{{
			Row:     0,
			Field:   "file",
			Code:    "empty_file",
			Message: "файл CSV пуст",
		}}}
	}

	raw, detectedCP1251, err := decodeToUTF8(raw)
	if err != nil {
		return nil, &ValidationError{Errors: []FieldError{{
			Row:     0,
			Field:   "file",
			Code:    "invalid_encoding",
			Message: "не удалось декодировать файл как UTF-8 или Windows-1251",
		}}}
	}

	// Normalize CRLF/CR to LF in a single pass for deterministic line tracking.
	raw = normalizeLineEndings(raw)

	delim := detectDelimiter(raw)

	reader := csv.NewReader(bytes.NewReader(raw))
	reader.Comma = delim
	reader.FieldsPerRecord = -1
	reader.LazyQuotes = false

	valErr := &ValidationError{}
	addErr := func(row int, field, code, msg string) {
		if len(valErr.Errors) >= MaxValidationErrors {
			valErr.Truncated = true
			return
		}
		valErr.Errors = append(valErr.Errors, FieldError{
			Row:     row,
			Field:   field,
			Code:    code,
			Message: msg,
		})
	}

	// Read first non-empty line as header.
	var header []string
	var headerRow int
	for {
		rec, rErr := reader.Read()
		if errors.Is(rErr, io.EOF) {
			addErr(0, "file", "empty_file", "файл CSV не содержит заголовка")
			return nil, valErr
		}
		if rErr != nil {
			rowNum := csvErrLine(rErr)
			addErr(rowNum, "file", "csv_syntax_error", "синтаксическая ошибка CSV")
			return nil, valErr
		}
		if isEmptyRecord(rec) {
			continue
		}
		header = rec
		headerRow, _ = reader.FieldPos(0)
		break
	}
	if len(header) > MaxCSVColumns {
		addErr(headerRow, "file", "too_many_columns", "число колонок превышает лимит 256")
		return nil, valErr
	}

	colIndex := make(map[string]int, len(header))
	for i, h := range header {
		norm := normalizeHeader(h)
		if norm == "" {
			continue
		}
		canon, ok := headerSynonyms[norm]
		if !ok {
			continue
		}
		if _, exists := colIndex[canon]; exists {
			addErr(headerRow, canon, "duplicate_column", "дублирующаяся колонка в заголовке")
			continue
		}
		colIndex[canon] = i
	}

	recognizedList := formatRecognizedColumns(colIndex)
	for _, req := range requiredColumns {
		if _, ok := colIndex[req]; !ok {
			addErr(headerRow, req, "missing_column", "отсутствует обязательная колонка (распознаны: "+recognizedList+")")
		}
	}
	if len(valErr.Errors) > 0 {
		return nil, valErr
	}

	headerLen := len(header)
	seenServices := make(map[string]struct{})
	accountsByID := make(map[string]*ParsedAccount)
	servicesByID := make(map[string]ParsedService)
	totalRecords := 0
	dataRows := 0
	skippedOrderRows := 0

	getCell := func(rec []string, col string) string {
		idx, ok := colIndex[col]
		if !ok || idx >= len(rec) {
			return ""
		}
		return rec[idx]
	}

	for {
		rec, rErr := reader.Read()
		if errors.Is(rErr, io.EOF) {
			break
		}
		if rErr != nil {
			rowNum := csvErrLine(rErr)
			addErr(rowNum, "row", "csv_syntax_error", "синтаксическая ошибка CSV в строке")
			if len(valErr.Errors) >= MaxValidationErrors {
				break
			}
			continue
		}
		totalRecords++
		if totalRecords > MaxTotalCSVRecords {
			rowNum, _ := reader.FieldPos(0)
			addErr(rowNum, "file", "too_many_rows", "превышен лимит в 150 000 строк файла")
			break
		}
		if isEmptyRecord(rec) {
			continue
		}

		rowNum, _ := reader.FieldPos(0)
		if len(rec) != headerLen {
			addErr(rowNum, "row", "invalid_column_count", "число колонок в строке не совпадает с заголовком")
			continue
		}

		statusRaw := strings.ToLower(trimSpaces(getCell(rec, colStatus)))
		if _, ignored := ignoredStatusDictionary[statusRaw]; ignored {
			skippedOrderRows++
			continue
		}

		dataRows++
		if dataRows > MaxCSVRows {
			addErr(rowNum, "file", "too_many_rows", "превышен лимит в 100 000 строк")
			break
		}

		rowValid := true

		accountID := trimSpaces(getCell(rec, colAccountID))
		if accountID == "" {
			addErr(rowNum, colAccountID, "required", "отсутствует обязательный идентификатор клиента")
			rowValid = false
		} else if utf8.RuneCountInString(accountID) > 128 {
			addErr(rowNum, colAccountID, "too_long", "идентификатор клиента длиннее 128 символов")
			rowValid = false
		}

		serviceID := trimSpaces(getCell(rec, colServiceID))
		if serviceID == "" {
			addErr(rowNum, colServiceID, "required", "отсутствует обязательный идентификатор услуги")
			rowValid = false
		} else if utf8.RuneCountInString(serviceID) > 128 {
			addErr(rowNum, colServiceID, "too_long", "идентификатор услуги длиннее 128 символов")
			rowValid = false
		} else if _, dup := seenServices[serviceID]; dup {
			addErr(rowNum, colServiceID, "duplicate_service_id", "дубликат идентификатора услуги в файле")
			rowValid = false
		} else {
			seenServices[serviceID] = struct{}{}
		}

		priceRaw := getCell(rec, colPrice)
		priceMinor, priceCode, priceMsg := parseMoneyField(priceRaw, opts.PriceUnit, false, true)
		if priceCode != "" {
			addErr(rowNum, colPrice, priceCode, priceMsg)
			rowValid = false
		}

		expiresRaw := trimSpaces(getCell(rec, colExpiresAt))
		var expiresAt time.Time
		if expiresRaw == "" {
			addErr(rowNum, colExpiresAt, "required", "отсутствует обязательная дата окончания услуги")
			rowValid = false
		} else {
			parsedTime, tErr := parseFlexibleDate(expiresRaw)
			if tErr != nil {
				addErr(rowNum, colExpiresAt, "invalid_date", "некорректный формат даты окончания услуги")
				rowValid = false
			} else {
				expiresAt = parsedTime
			}
		}

		status := ""
		if statusRaw == "" {
			addErr(rowNum, colStatus, "required", "отсутствует обязательный статус услуги")
			rowValid = false
		} else if mapped, ok := statusDictionary[statusRaw]; ok {
			status = mapped
		} else {
			addErr(rowNum, colStatus, "invalid_status", "неизвестный статус услуги")
			rowValid = false
		}

		var emailPtr *string
		if _, has := colIndex[colEmail]; has {
			v := trimSpaces(getCell(rec, colEmail))
			if v != "" {
				if utf8.RuneCountInString(v) > 320 {
					addErr(rowNum, colEmail, "too_long", "значение email длиннее 320 символов")
					rowValid = false
				} else {
					emailPtr = &v
				}
			}
		}

		var phonePtr *string
		if _, has := colIndex[colPhone]; has {
			v := trimSpaces(getCell(rec, colPhone))
			if v != "" {
				if utf8.RuneCountInString(v) > 64 {
					addErr(rowNum, colPhone, "too_long", "номер телефона длиннее 64 символов")
					rowValid = false
				} else {
					phonePtr = &v
				}
			}
		}

		var displayNamePtr *string
		if _, has := colIndex[colDisplayName]; has {
			v := trimSpaces(getCell(rec, colDisplayName))
			if v != "" {
				if utf8.RuneCountInString(v) > 200 {
					addErr(rowNum, colDisplayName, "too_long", "имя клиента длиннее 200 символов")
					rowValid = false
				} else {
					displayNamePtr = &v
				}
			}
		}

		var balancePtr *int64
		if _, has := colIndex[colBalance]; has {
			balRaw := getCell(rec, colBalance)
			if stripNumberSpaces(balRaw) != "" {
				balVal, balCode, balMsg := parseMoneyField(balRaw, opts.PriceUnit, true, false)
				if balCode != "" {
					addErr(rowNum, colBalance, balCode, balMsg)
					rowValid = false
				} else {
					balancePtr = &balVal
				}
			}
		}

		planName := ""
		if _, has := colIndex[colPlanName]; has {
			v := trimSpaces(getCell(rec, colPlanName))
			if utf8.RuneCountInString(v) > 200 {
				addErr(rowNum, colPlanName, "too_long", "название тарифа длиннее 200 символов")
				rowValid = false
			} else {
				planName = v
			}
		}

		paymentTerm := PaymentTermMonth
		if _, has := colIndex[colPaymentTerm]; has {
			paymentTerm = normalizePaymentTerm(getCell(rec, colPaymentTerm))
		}

		var createdAtPtr *time.Time
		if _, has := colIndex[colCreatedAt]; has {
			v := trimSpaces(getCell(rec, colCreatedAt))
			if v != "" {
				parsedTime, tErr := parseFlexibleDate(v)
				if tErr != nil {
					addErr(rowNum, colCreatedAt, "invalid_date", "некорректный формат даты создания услуги")
					rowValid = false
				} else {
					createdAtPtr = &parsedTime
				}
			}
		}

		var autoProlongPtr *bool
		if _, has := colIndex[colAutoProlong]; has {
			v := strings.ToLower(trimSpaces(getCell(rec, colAutoProlong)))
			if v != "" {
				parsedBool, ok := parseAutoProlong(v)
				if !ok {
					addErr(rowNum, colAutoProlong, "invalid_bool", "некорректное значение флага автопродления")
					rowValid = false
				} else {
					autoProlongPtr = &parsedBool
				}
			}
		}

		if !rowValid {
			continue
		}

		acc, exists := accountsByID[accountID]
		if !exists {
			acc = &ParsedAccount{
				ExternalID:   accountID,
				DisplayName:  displayNamePtr,
				Email:        emailPtr,
				Phone:        phonePtr,
				BalanceMinor: balancePtr,
				Currency:     opts.Currency,
			}
			accountsByID[accountID] = acc
		} else {
			if !mergeOptionalStringPtr(&acc.Email, emailPtr) {
				addErr(rowNum, colEmail, "account_field_conflict", "значение email различается в строках одного клиента")
				continue
			}
			if !mergeOptionalStringPtr(&acc.Phone, phonePtr) {
				addErr(rowNum, colPhone, "account_field_conflict", "номер телефона различается в строках одного клиента")
				continue
			}
			if !mergeOptionalStringPtr(&acc.DisplayName, displayNamePtr) {
				addErr(rowNum, colDisplayName, "account_field_conflict", "имя клиента различается в строках одного клиента")
				continue
			}
			if !mergeOptionalInt64Ptr(&acc.BalanceMinor, balancePtr) {
				addErr(rowNum, colBalance, "account_field_conflict", "баланс различается в строках одного клиента")
				continue
			}
		}

		svc := ParsedService{
			AccountExternalID: accountID,
			ExternalID:        serviceID,
			PlanName:          planName,
			PriceMinor:        priceMinor,
			PaymentTerm:       paymentTerm,
			Status:            status,
			CreatedAt:         createdAtPtr,
			ExpiresAt:         expiresAt,
			AutoProlong:       autoProlongPtr,
		}
		acc.Services = append(acc.Services, svc)
		servicesByID[serviceID] = svc
	}

	if (dataRows == 0 || (len(servicesByID) == 0 && skippedOrderRows > 0)) && len(valErr.Errors) == 0 {
		addErr(headerRow, "file", "empty_data", "файл CSV не содержит строк данных")
	}

	if len(valErr.Errors) > 0 {
		return nil, valErr
	}

	accounts := make([]ParsedAccount, 0, len(accountsByID))
	for _, acc := range accountsByID {
		sort.Slice(acc.Services, func(i, j int) bool {
			return acc.Services[i].ExternalID < acc.Services[j].ExternalID
		})
		accounts = append(accounts, *acc)
	}
	sort.Slice(accounts, func(i, j int) bool {
		return accounts[i].ExternalID < accounts[j].ExternalID
	})

	return &ParsedSnapshot{
		Accounts:         accounts,
		ServicesByID:     servicesByID,
		RowCount:         dataRows,
		SkippedOrderRows: skippedOrderRows,
		Delimiter:        delim,
		DetectedCP1251:   detectedCP1251,
	}, nil
}

// ParseSplitCSV parses separate services.csv and clients.csv exports (BILLmanager 6 two-file flow)
// and merges client attributes by account_id, giving clients.csv priority as the master directory.
func ParseSplitCSV(servicesReader, clientsReader io.Reader, opts CSVParseOptions) (*ParsedSnapshot, error) {
	if clientsReader == nil {
		return ParseCSV(servicesReader, opts)
	}

	snap, err := ParseCSV(servicesReader, opts)
	if err != nil {
		return nil, err
	}

	clients, clientsCP1251, err := parseClientsCSV(clientsReader, opts)
	if err != nil {
		return nil, err
	}
	if clientsCP1251 {
		snap.DetectedCP1251 = true
	}

	for i := range snap.Accounts {
		acc := &snap.Accounts[i]
		cm, ok := clients[acc.ExternalID]
		if !ok {
			continue
		}
		if cm.DisplayName != nil {
			acc.DisplayName = cm.DisplayName
		}
		if cm.Email != nil {
			acc.Email = cm.Email
		}
		if cm.Phone != nil {
			acc.Phone = cm.Phone
		}
		if cm.BalanceMinor != nil {
			acc.BalanceMinor = cm.BalanceMinor
		}
	}
	return snap, nil
}

type clientMeta struct {
	DisplayName  *string
	Email        *string
	Phone        *string
	BalanceMinor *int64
}

func parseClientsCSV(r io.Reader, opts CSVParseOptions) (map[string]clientMeta, bool, error) {
	limited := io.LimitReader(r, MaxCSVSizeBytes+1)
	raw, err := io.ReadAll(limited)
	if err != nil {
		return nil, false, err
	}
	if len(raw) > MaxCSVSizeBytes {
		return nil, false, &ValidationError{
			Errors: []FieldError{{
				Row:     0,
				Field:   "clients_file",
				Code:    "file_too_large",
				Message: "файл клиентов превышает максимально допустимый размер 20 МБ",
			}},
		}
	}

	raw, detectedCP1251, err := decodeToUTF8(raw)
	if err != nil {
		return nil, false, &ValidationError{Errors: []FieldError{{
			Row:     0,
			Field:   "clients_file",
			Code:    "invalid_encoding",
			Message: "не удалось декодировать файл клиентов как UTF-8 или Windows-1251",
		}}}
	}
	raw = normalizeLineEndings(raw)

	delim := detectDelimiter(raw)
	reader := csv.NewReader(bytes.NewReader(raw))
	reader.Comma = delim
	reader.FieldsPerRecord = -1
	reader.LazyQuotes = false

	valErr := &ValidationError{}
	addErr := func(row int, field, code, msg string) {
		if len(valErr.Errors) >= MaxValidationErrors {
			valErr.Truncated = true
			return
		}
		valErr.Errors = append(valErr.Errors, FieldError{
			Row:     row,
			Field:   field,
			Code:    code,
			Message: msg,
		})
	}

	var header []string
	var headerRow int
	for {
		rec, rErr := reader.Read()
		if errors.Is(rErr, io.EOF) {
			addErr(0, "clients_file", "empty_file", "файл клиентов CSV не содержит заголовка")
			return nil, detectedCP1251, valErr
		}
		if rErr != nil {
			addErr(csvErrLine(rErr), "clients_file", "csv_syntax_error", "синтаксическая ошибка CSV в файле клиентов")
			return nil, detectedCP1251, valErr
		}
		if isEmptyRecord(rec) {
			continue
		}
		header = rec
		headerRow, _ = reader.FieldPos(0)
		break
	}
	if len(header) > MaxCSVColumns {
		addErr(headerRow, "clients_file", "too_many_columns", "число колонок превышает лимит 256")
		return nil, detectedCP1251, valErr
	}

	colIndex := make(map[string]int, len(header))
	for i, h := range header {
		norm := normalizeHeader(h)
		if norm == "" {
			continue
		}
		canon, ok := clientHeaderSynonyms[norm]
		if !ok {
			continue
		}
		if _, exists := colIndex[canon]; exists {
			addErr(headerRow, canon, "duplicate_column", "дублирующаяся колонка в файле клиентов")
			continue
		}
		colIndex[canon] = i
	}
	if _, ok := colIndex[colAccountID]; !ok {
		recognizedList := formatRecognizedColumns(colIndex)
		addErr(headerRow, colAccountID, "missing_column", "в файле клиентов отсутствует обязательная колонка account_id (распознаны: "+recognizedList+")")
		return nil, detectedCP1251, valErr
	}

	getCell := func(rec []string, col string) string {
		idx, ok := colIndex[col]
		if !ok || idx >= len(rec) {
			return ""
		}
		return rec[idx]
	}

	out := make(map[string]clientMeta)
	headerLen := len(header)
	totalRecords := 0
	dataRows := 0
	for {
		rec, rErr := reader.Read()
		if errors.Is(rErr, io.EOF) {
			break
		}
		if rErr != nil {
			addErr(csvErrLine(rErr), "clients_file", "csv_syntax_error", "синтаксическая ошибка CSV в файле клиентов")
			if len(valErr.Errors) >= MaxValidationErrors {
				break
			}
			continue
		}
		totalRecords++
		if totalRecords > MaxTotalCSVRecords {
			rowNum, _ := reader.FieldPos(0)
			addErr(rowNum, "clients_file", "too_many_rows", "превышен лимит в 150 000 строк файла")
			break
		}
		if isEmptyRecord(rec) {
			continue
		}
		rowNum, _ := reader.FieldPos(0)
		dataRows++
		if dataRows > MaxCSVRows {
			addErr(rowNum, "clients_file", "too_many_rows", "превышен лимит в 100 000 строк в файле клиентов")
			break
		}
		if len(rec) != headerLen {
			addErr(rowNum, "clients_file", "invalid_column_count", "число колонок в файле клиентов не совпадает с заголовком")
			continue
		}

		rowValid := true
		accountID := trimSpaces(getCell(rec, colAccountID))
		if accountID == "" {
			addErr(rowNum, colAccountID, "required", "отсутствует обязательный идентификатор клиента")
			rowValid = false
		} else if utf8.RuneCountInString(accountID) > 128 {
			addErr(rowNum, colAccountID, "too_long", "идентификатор клиента длиннее 128 символов")
			rowValid = false
		}

		var displayNamePtr *string
		if _, has := colIndex[colDisplayName]; has {
			v := trimSpaces(getCell(rec, colDisplayName))
			if v != "" {
				if utf8.RuneCountInString(v) > 200 {
					addErr(rowNum, colDisplayName, "too_long", "имя клиента длиннее 200 символов")
					rowValid = false
				} else {
					displayNamePtr = &v
				}
			}
		}

		var emailPtr *string
		if _, has := colIndex[colEmail]; has {
			v := trimSpaces(getCell(rec, colEmail))
			if v != "" {
				if utf8.RuneCountInString(v) > 320 {
					addErr(rowNum, colEmail, "too_long", "значение email длиннее 320 символов")
					rowValid = false
				} else {
					emailPtr = &v
				}
			}
		}

		var phonePtr *string
		if _, has := colIndex[colPhone]; has {
			v := trimSpaces(getCell(rec, colPhone))
			if v != "" {
				if utf8.RuneCountInString(v) > 64 {
					addErr(rowNum, colPhone, "too_long", "номер телефона длиннее 64 символов")
					rowValid = false
				} else {
					phonePtr = &v
				}
			}
		}

		var balancePtr *int64
		if _, has := colIndex[colBalance]; has {
			balRaw := getCell(rec, colBalance)
			if stripNumberSpaces(balRaw) != "" {
				balVal, balCode, balMsg := parseMoneyField(balRaw, opts.PriceUnit, true, false)
				if balCode != "" {
					addErr(rowNum, colBalance, balCode, balMsg)
					rowValid = false
				} else {
					balancePtr = &balVal
				}
			}
		}

		if !rowValid {
			continue
		}

		cm := clientMeta{
			DisplayName:  displayNamePtr,
			Email:        emailPtr,
			Phone:        phonePtr,
			BalanceMinor: balancePtr,
		}
		if prev, exists := out[accountID]; exists {
			if !mergeOptionalStringPtr(&prev.Email, cm.Email) {
				addErr(rowNum, colEmail, "account_field_conflict", "значение email различается в файле клиентов")
				continue
			}
			if !mergeOptionalStringPtr(&prev.Phone, cm.Phone) {
				addErr(rowNum, colPhone, "account_field_conflict", "номер телефона различается в файле клиентов")
				continue
			}
			if !mergeOptionalStringPtr(&prev.DisplayName, cm.DisplayName) {
				addErr(rowNum, colDisplayName, "account_field_conflict", "имя клиента различается в файле клиентов")
				continue
			}
			if !mergeOptionalInt64Ptr(&prev.BalanceMinor, cm.BalanceMinor) {
				addErr(rowNum, colBalance, "account_field_conflict", "баланс различается в файле клиентов")
				continue
			}
			out[accountID] = prev
		} else {
			out[accountID] = cm
		}
	}

	if len(valErr.Errors) > 0 {
		return nil, detectedCP1251, valErr
	}
	return out, detectedCP1251, nil
}

// ParseMinorUnits parses a monetary string into exact integer minor units without floating-point math.
func ParseMinorUnits(raw string, unit PriceUnit, allowNegative bool) (int64, error) {
	val, code, msg := parseMoneyField(raw, unit, allowNegative, true)
	if code != "" {
		return 0, errors.New(msg)
	}
	return val, nil
}

func parseMoneyField(raw string, unit PriceUnit, allowNegative bool, required bool) (int64, string, string) {
	cleaned := stripNumberSpaces(raw)
	if cleaned == "" {
		if required {
			return 0, "required", "отсутствует обязательное числовое значение"
		}
		return 0, "", ""
	}

	neg := false
	switch cleaned[0] {
	case '-':
		neg = true
		cleaned = cleaned[1:]
	case '+':
		cleaned = cleaned[1:]
	}
	cleaned = stripCurrencyAffixes(cleaned)
	if cleaned == "" {
		return 0, "invalid_number", "некорректное числовое значение"
	}
	if neg && !allowNegative {
		return 0, "negative_value", "значение не может быть отрицательным"
	}

	cleaned = strings.ReplaceAll(cleaned, ",", ".")
	if strings.Count(cleaned, ".") > 1 {
		return 0, "invalid_number", "некорректное числовое значение"
	}

	intPart := cleaned
	fracPart := ""
	if dotIdx := strings.IndexByte(cleaned, '.'); dotIdx >= 0 {
		intPart = cleaned[:dotIdx]
		fracPart = cleaned[dotIdx+1:]
	}
	if intPart == "" && fracPart == "" {
		return 0, "invalid_number", "некорректное числовое значение"
	}

	for i := 0; i < len(intPart); i++ {
		if intPart[i] < '0' || intPart[i] > '9' {
			return 0, "invalid_number", "некорректное числовое значение"
		}
	}
	for i := 0; i < len(fracPart); i++ {
		if fracPart[i] < '0' || fracPart[i] > '9' {
			return 0, "invalid_number", "некорректное числовое значение"
		}
	}

	if unit == PriceUnitMinor {
		if fracPart != "" {
			for i := 0; i < len(fracPart); i++ {
				if fracPart[i] != '0' {
					return 0, "invalid_number", "для копеек дробная часть не допускается"
				}
			}
		}
		var abs uint64
		for i := 0; i < len(intPart); i++ {
			d := uint64(intPart[i] - '0')
			if abs > (math.MaxInt64-d)/10 {
				return 0, "number_overflow", "числовое значение слишком велико"
			}
			abs = abs*10 + d
		}
		if neg {
			return -int64(abs), "", ""
		}
		return int64(abs), "", ""
	}

	// PriceUnitRub: exact base-10 conversion to minor units (100 kopeks per ruble).
	var whole uint64
	for i := 0; i < len(intPart); i++ {
		d := uint64(intPart[i] - '0')
		if whole > (math.MaxInt64/100-d)/10 {
			return 0, "number_overflow", "числовое значение слишком велико"
		}
		whole = whole*10 + d
	}

	var frac uint64
	switch len(fracPart) {
	case 0:
		frac = 0
	case 1:
		frac = uint64(fracPart[0]-'0') * 10
	default:
		frac = uint64(fracPart[0]-'0')*10 + uint64(fracPart[1]-'0')
		if len(fracPart) > 2 && fracPart[2] >= '5' {
			frac++
			if frac == 100 {
				frac = 0
				if whole >= math.MaxInt64/100 {
					return 0, "number_overflow", "числовое значение слишком велико"
				}
				whole++
			}
		}
	}

	if whole > (math.MaxInt64-frac)/100 {
		return 0, "number_overflow", "числовое значение слишком велико"
	}
	total := whole*100 + frac
	if neg {
		return -int64(total), "", ""
	}
	return int64(total), "", ""
}

func parseFlexibleDate(raw string) (time.Time, error) {
	for _, layout := range dateLayouts {
		if t, err := time.Parse(layout, raw); err == nil {
			return t.UTC().Truncate(time.Second), nil
		}
	}
	return time.Time{}, errors.New("invalid date")
}

func parseAutoProlong(v string) (bool, bool) {
	switch v {
	case "1", "true", "yes", "да", "вкл", "on":
		return true, true
	case "0", "false", "no", "нет", "выкл", "off":
		return false, true
	default:
		return false, false
	}
}

func detectDelimiter(raw []byte) rune {
	for len(raw) > 0 {
		var line []byte
		if idx := bytes.IndexByte(raw, '\n'); idx >= 0 {
			line = raw[:idx]
			raw = raw[idx+1:]
		} else {
			line = raw
			raw = nil
		}
		trimmed := bytes.TrimSpace(line)
		if len(trimmed) == 0 {
			continue
		}
		var commas, semis int
		inQuotes := false
		for i := 0; i < len(trimmed); i++ {
			switch trimmed[i] {
			case '"':
				inQuotes = !inQuotes
			case ',':
				if !inQuotes {
					commas++
				}
			case ';':
				if !inQuotes {
					semis++
				}
			}
		}
		if semis > commas {
			return ';'
		}
		return ','
	}
	return ','
}

func normalizeHeader(s string) string {
	s = strings.ToLower(strings.TrimSpace(s))
	var b strings.Builder
	b.Grow(len(s))
	for _, r := range s {
		switch r {
		case ' ', '\t', '\u00A0', '\u202F', '_', '-':
			continue
		default:
			b.WriteRune(r)
		}
	}
	return b.String()
}

func trimSpaces(s string) string {
	return strings.Trim(s, " \t\r\n\u00A0\u202F")
}

func stripNumberSpaces(s string) string {
	var b strings.Builder
	b.Grow(len(s))
	for _, r := range s {
		switch r {
		case ' ', '\t', '\r', '\n', '\u00A0', '\u202F':
			continue
		default:
			b.WriteRune(r)
		}
	}
	return b.String()
}

func isEmptyRecord(rec []string) bool {
	for _, cell := range rec {
		if trimSpaces(cell) != "" {
			return false
		}
	}
	return true
}

func csvErrLine(err error) int {
	var pe *csv.ParseError
	if errors.As(err, &pe) {
		return pe.Line
	}
	return 0
}

func mergeOptionalStringPtr(dst **string, src *string) bool {
	if src == nil {
		return true
	}
	if *dst == nil {
		*dst = src
		return true
	}
	return **dst == *src
}

func mergeOptionalInt64Ptr(dst **int64, src *int64) bool {
	if src == nil {
		return true
	}
	if *dst == nil {
		*dst = src
		return true
	}
	return **dst == *src
}

func normalizePaymentTerm(raw string) string {
	v := strings.ToLower(trimSpaces(raw))
	if v == "" {
		return PaymentTermMonth
	}
	v = strings.Join(strings.Fields(strings.ReplaceAll(v, "\u00A0", " ")), " ")
	if mapped, ok := paymentTermDictionary[v]; ok {
		return mapped
	}
	switch v {
	case "1 месяц", "месячный", "ежемесячно", "30 дней":
		return PaymentTermMonth
	case "3 месяца", "ежеквартально":
		return PaymentTermQuarter
	case "6 месяцев":
		return PaymentTermHalfYear
	case "12 месяцев", "1 год", "ежегодно", "раз в год":
		return PaymentTermYear
	case "7 дней", "1 неделя":
		return PaymentTermWeek
	case "1 день", "ежедневно":
		return PaymentTermDay
	case "1 час", "почасовой":
		return PaymentTermHour
	default:
		return PaymentTermOther
	}
}

func formatRecognizedColumns(colIndex map[string]int) string {
	if len(colIndex) == 0 {
		return "нет"
	}
	recognized := make([]string, 0, len(colIndex))
	for k := range colIndex {
		recognized = append(recognized, k)
	}
	sort.Strings(recognized)
	return strings.Join(recognized, ", ")
}

func normalizeLineEndings(raw []byte) []byte {
	if bytes.IndexByte(raw, '\r') < 0 {
		return raw
	}
	out := make([]byte, 0, len(raw))
	for i := 0; i < len(raw); i++ {
		if raw[i] == '\r' {
			if i+1 < len(raw) && raw[i+1] == '\n' {
				i++
			}
			out = append(out, '\n')
		} else {
			out = append(out, raw[i])
		}
	}
	return out
}

var currencyAffixes = []string{
	"руб.", "руб", "rub", "rur", "usd", "eur", "₽", "$", "€",
}

func decodeToUTF8(raw []byte) ([]byte, bool, error) {
	raw = bytes.TrimPrefix(raw, []byte{0xEF, 0xBB, 0xBF})
	if utf8.Valid(raw) {
		return raw, false, nil
	}
	decoded, err := charmap.Windows1251.NewDecoder().Bytes(raw)
	if err != nil {
		return nil, false, err
	}
	return decoded, true, nil
}

func stripCurrencyAffixes(s string) string {
	for _, af := range currencyAffixes {
		if trimmed, ok := trimSuffixCaseFold(s, af); ok {
			s = trimmed
			break
		}
	}
	for _, af := range currencyAffixes {
		if trimmed, ok := trimPrefixCaseFold(s, af); ok {
			s = trimmed
			break
		}
	}
	return s
}

func trimSuffixCaseFold(s, suffix string) (string, bool) {
	suffixRunes := utf8.RuneCountInString(suffix)
	runes := []rune(s)
	if len(runes) < suffixRunes {
		return s, false
	}
	if strings.EqualFold(string(runes[len(runes)-suffixRunes:]), suffix) {
		return string(runes[:len(runes)-suffixRunes]), true
	}
	return s, false
}

func trimPrefixCaseFold(s, prefix string) (string, bool) {
	prefixRunes := utf8.RuneCountInString(prefix)
	runes := []rune(s)
	if len(runes) < prefixRunes {
		return s, false
	}
	if strings.EqualFold(string(runes[:prefixRunes]), prefix) {
		return string(runes[prefixRunes:]), true
	}
	return s, false
}
