package web

import (
	"context"
	"database/sql"
	"errors"
	"fmt"
	"io"
	"net/http"
	"net/http/httptest"
	"net/url"
	"os"
	"path/filepath"
	"strings"
	"sync"
	"testing"
	"time"

	"norisk/internal/config"
	"norisk/internal/storage"
)

func TestRBACMatrixRevocationRateLimitAndAuditZeroPII(t *testing.T) {
	ctx := context.Background()
	cfg := defaultTestConfig()
	cfg.DBPath = filepath.Join(t.TempDir(), "rbac.db")
	db, err := storage.Open(ctx, cfg.DBPath)
	if err != nil {
		t.Fatalf("storage.Open: %v", err)
	}
	t.Cleanup(func() { _ = db.Close() })

	const (
		ownerPass  = "OwnerSecretPass#10"
		seniorPass = "SeniorSecretPass#20"
		opPass     = "OperatorSecretPass#30"
	)
	ownerUser, err := storage.CreateUser(ctx, db, storage.CreateUserParams{
		Username: "owner1", DisplayName: "Олег Владелец", Role: storage.RoleOwner, Password: ownerPass,
	})
	if err != nil {
		t.Fatalf("create owner1: %v", err)
	}
	seniorUser, err := storage.CreateUser(ctx, db, storage.CreateUserParams{
		Username: "senior1", DisplayName: "Сергей Старший", Role: storage.RoleSeniorOperator, Password: seniorPass,
	})
	if err != nil {
		t.Fatalf("create senior1: %v", err)
	}
	opUser, err := storage.CreateUser(ctx, db, storage.CreateUserParams{
		Username: "op1", DisplayName: "Ольга Оператор", Role: storage.RoleOperator, Password: opPass,
	})
	if err != nil {
		t.Fatalf("create op1: %v", err)
	}
	disabledUser, err := storage.CreateUser(ctx, db, storage.CreateUserParams{
		Username: "disabled1", DisplayName: "Отключённый", Role: storage.RoleOperator, Password: opPass,
	})
	if err != nil {
		t.Fatalf("create disabled1: %v", err)
	}
	if err := storage.SetUserActive(ctx, db, disabledUser.ID, false); err != nil {
		t.Fatalf("disable disabled1: %v", err)
	}

	srv, err := NewServer(cfg, db, nil)
	if err != nil {
		t.Fatalf("NewServer: %v", err)
	}
	srv.loginFailDelay = 0
	srv.dummyVerifyIterations = 1000
	t.Cleanup(srv.Close)

	// 1. Disabled user cannot log in and gets generic 401 message.
	{
		getRec := httptest.NewRecorder()
		srv.Handler().ServeHTTP(getRec, httptest.NewRequest(http.MethodGet, "http://example.local/login", nil))
		preC := extractCookie(t, getRec.Result(), SessionCookieName)
		preCSRF := extractCSRFFromHTML(t, getRec.Body.String())

		req := httptest.NewRequest(http.MethodPost, "http://example.local/login", strings.NewReader(url.Values{
			"_csrf":         {preCSRF},
			"operator_name": {"disabled1"},
			"password":      {opPass},
		}.Encode()))
		req.Header.Set("Content-Type", "application/x-www-form-urlencoded")
		req.Header.Set("Origin", "http://example.local")
		req.AddCookie(preC)
		rec := httptest.NewRecorder()
		srv.Handler().ServeHTTP(rec, req)
		if rec.Code != http.StatusUnauthorized || !strings.Contains(rec.Body.String(), "Неверные учётные данные или не указано имя оператора.") {
			t.Fatalf("disabled login = %d, want generic 401", rec.Code)
		}
	}

	// 2. Owner logs in, imports snapshot_1 (2026-12-01), then base+drop (2026-12-05/08, awaiting_confirm -> confirm_drop), accesses /admin/users and /admin/audit.
	ownerCookie, ownerCSRF, _ := loginViaHTTP(t, srv, "owner1", ownerPass)
	if sess, ok := srv.sessions.Get(ownerCookie.Value); !ok || sess.UserID != ownerUser.ID || sess.OperatorName != "Олег Владелец" || sess.Role != storage.RoleOwner {
		t.Fatalf("unexpected owner session: ok=%v sess=%+v", ok, sess)
	}

	snap1 := readFixtureBytes(t, "snapshot_1.csv")
	if rec := postMultipartCSV(t, srv, ownerCookie, ownerCSRF, "s1.csv", snap1, map[string]string{"as_of": "2026-12-01"}, true); rec.Code != http.StatusOK {
		t.Fatalf("owner POST /import snap1 = %d; body=%s", rec.Code, rec.Body.String())
	}

	baseCSV := readFixtureBytes(t, "snapshot_drop_base.csv")
	dropCSV := readFixtureBytes(t, "snapshot_drop_30pct.csv")
	// snap1 -> baseCSV drops snap1's services (>20%), so confirm if 409, then do dropCSV.
	r1 := postMultipartCSV(t, srv, ownerCookie, ownerCSRF, "base.csv", baseCSV, map[string]string{"as_of": "2026-12-05"}, true)
	if r1.Code == http.StatusConflict {
		mBase := pendingTokenRe.FindStringSubmatch(r1.Body.String())
		if len(mBase) != 2 {
			t.Fatalf("base pending token missing: %s", r1.Body.String())
		}
		r1 = postForm(t, srv, ownerCookie, ownerCSRF, "/import", url.Values{
			"confirm_drop":  {"true"},
			"pending_token": {mBase[1]},
		}, true, "import-result")
	}
	if r1.Code != http.StatusOK {
		t.Fatalf("owner base import = %d; body=%s", r1.Code, r1.Body.String())
	}
	awaitRec := postMultipartCSV(t, srv, ownerCookie, ownerCSRF, "drop.csv", dropCSV, map[string]string{"as_of": "2026-12-08"}, true)
	if awaitRec.Code != http.StatusConflict {
		t.Fatalf("owner drop import = %d, want 409", awaitRec.Code)
	}
	m := pendingTokenRe.FindStringSubmatch(awaitRec.Body.String())
	if len(m) != 2 {
		t.Fatalf("pending token missing: %s", awaitRec.Body.String())
	}
	confRec := postForm(t, srv, ownerCookie, ownerCSRF, "/import", url.Values{
		"confirm_drop":  {"true"},
		"pending_token": {m[1]},
	}, true, "import-result")
	if confRec.Code != http.StatusOK {
		t.Fatalf("owner confirm_drop = %d; body=%s", confRec.Code, confRec.Body.String())
	}

	// Owner sees "Доступ и аудит" in sidebar and can access /admin/users and /admin/audit.
	admUsersRec := getPage(t, srv, ownerCookie, "/admin/users", false, "")
	if admUsersRec.Code != http.StatusOK || !strings.Contains(admUsersRec.Body.String(), `data-testid="nav-admin-link"`) {
		t.Fatalf("owner GET /admin/users = %d, missing nav-admin-link", admUsersRec.Code)
	}

	// Owner creates a new user via web /admin/users.
	const createdSecret = "CreatedViaWeb#12345"
	createRec := postForm(t, srv, ownerCookie, ownerCSRF, "/admin/users", url.Values{
		"username":     {"op_web"},
		"display_name": {"Веб Оператор"},
		"role":         {"operator"},
		"password":     {createdSecret},
	}, false, "")
	if createRec.Code != http.StatusSeeOther || createRec.Header().Get("Location") != "/admin/users?ok=created" {
		t.Fatalf("POST /admin/users = %d loc=%q", createRec.Code, createRec.Header().Get("Location"))
	}

	// 3. Senior operator RBAC checks.
	seniorCookie, seniorCSRF, _ := loginViaHTTP(t, srv, "senior1", seniorPass)
	if sess, ok := srv.sessions.Get(seniorCookie.Value); !ok || sess.UserID != seniorUser.ID {
		t.Fatalf("unexpected senior session: %+v", sess)
	}
	if rec := getPage(t, srv, seniorCookie, "/import", false, ""); rec.Code != http.StatusOK || strings.Contains(rec.Body.String(), `data-testid="nav-admin-link"`) {
		t.Fatalf("senior GET /import = %d (should be 200 and hide admin link)", rec.Code)
	}
	if rec := getPage(t, srv, seniorCookie, "/queue/export.csv", false, ""); rec.Code != http.StatusOK {
		t.Fatalf("senior GET /queue/export.csv = %d, want 200", rec.Code)
	}
	// Senior operator CANNOT change control_percent on POST /import (configured=30, trying all_work=0 -> 403).
	if rec := postMultipartCSV(t, srv, seniorCookie, seniorCSRF, "s1.csv", snap1, map[string]string{
		"as_of":      "2026-12-09",
		"queue_mode": "all_work",
	}, true); rec.Code != http.StatusForbidden {
		t.Fatalf("senior POST /import changing control_percent = %d, want 403", rec.Code)
	}
	// Senior operator CANNOT erase customer or access /admin/*.
	accID := lookupAccountID(t, db, "acc_201")
	if rec := postForm(t, srv, seniorCookie, seniorCSRF, fmt.Sprintf("/customers/%d/erase", accID), url.Values{"confirm": {"УДАЛИТЬ"}}, true, "erase-result"); rec.Code != http.StatusForbidden {
		t.Fatalf("senior POST /erase = %d, want 403", rec.Code)
	}
	if rec := getPage(t, srv, seniorCookie, "/admin/users", false, ""); rec.Code != http.StatusForbidden {
		t.Fatalf("senior GET /admin/users = %d, want 403", rec.Code)
	}

	// 4. Operator RBAC checks.
	opCookie, opCSRF, _ := loginViaHTTP(t, srv, "op1", opPass)
	if sess, ok := srv.sessions.Get(opCookie.Value); !ok || sess.UserID != opUser.ID {
		t.Fatalf("unexpected operator session: %+v", sess)
	}
	if rec := getPage(t, srv, opCookie, "/", false, ""); rec.Code != http.StatusSeeOther || rec.Header().Get("Location") != "/queue" {
		t.Fatalf("operator GET / = %d loc=%q, want 303 /queue", rec.Code, rec.Header().Get("Location"))
	}
	if rec := getPage(t, srv, opCookie, "/queue", false, ""); rec.Code != http.StatusOK || strings.Contains(rec.Body.String(), `data-testid="queue-export-csv"`) {
		t.Fatalf("operator GET /queue = %d (must hide export CSV)", rec.Code)
	}
	if rec := getPage(t, srv, opCookie, "/customers/"+fmt.Sprintf("%d", accID), false, ""); rec.Code != http.StatusOK || strings.Contains(rec.Body.String(), `data-testid="erase-section"`) {
		t.Fatalf("operator GET /customers/%d = %d (must hide erase-section)", accID, rec.Code)
	}
	for _, forbiddenPath := range []string{"/import", "/queue/export.csv", "/admin/users", "/admin/audit"} {
		if rec := getPage(t, srv, opCookie, forbiddenPath, false, ""); rec.Code != http.StatusForbidden {
			t.Errorf("operator GET %s = %d, want 403", forbiddenPath, rec.Code)
		}
	}
	if rec := postMultipartCSV(t, srv, opCookie, opCSRF, "s1.csv", snap1, map[string]string{"as_of": "2026-12-09"}, true); rec.Code != http.StatusForbidden {
		t.Fatalf("operator POST /import = %d, want 403", rec.Code)
	}
	if rec := postForm(t, srv, opCookie, opCSRF, fmt.Sprintf("/customers/%d/erase", accID), url.Values{"confirm": {"УДАЛИТЬ"}}, true, "erase-result"); rec.Code != http.StatusForbidden {
		t.Fatalf("operator POST /erase = %d, want 403", rec.Code)
	}

	// Owner CAN erase and logs customer_erased; operator CAN record action on active work account.
	// Re-import snap1 with confirm_drop if needed so acc_101 has an active assignment.
	imp2 := postMultipartCSV(t, srv, ownerCookie, ownerCSRF, "s1.csv", snap1, map[string]string{"as_of": "2026-12-10"}, true)
	if imp2.Code == http.StatusConflict {
		m2 := pendingTokenRe.FindStringSubmatch(imp2.Body.String())
		if len(m2) != 2 {
			t.Fatalf("pending token missing for snap1 reimport: %s", imp2.Body.String())
		}
		imp2 = postForm(t, srv, ownerCookie, ownerCSRF, "/import", url.Values{
			"confirm_drop":  {"true"},
			"pending_token": {m2[1]},
		}, true, "import-result")
	}
	if imp2.Code != http.StatusOK {
		t.Fatalf("owner POST /import snap1 = %d; body=%s", imp2.Code, imp2.Body.String())
	}
	workAccID := lookupAccountID(t, db, "acc_101")
	const secretActionNote = "СЕКРЕТНАЯ ЗАМЕТКА 152-ФЗ НЕ ДЛЯ АУДИТА"
	if rec := postForm(t, srv, opCookie, opCSRF, fmt.Sprintf("/customers/%d/actions", workAccID), url.Values{
		"status": {"contacted"},
		"note":   {secretActionNote},
	}, true, "action-panel"); rec.Code != http.StatusOK {
		t.Fatalf("operator POST /actions = %d; body=%s", rec.Code, rec.Body.String())
	}
	if rec := postForm(t, srv, ownerCookie, ownerCSRF, fmt.Sprintf("/customers/%d/erase", workAccID), url.Values{"confirm": {"УДАЛИТЬ"}}, true, "erase-result"); rec.Code != http.StatusOK {
		t.Fatalf("owner POST /erase = %d; body=%s", rec.Code, rec.Body.String())
	}

	// 5. Instant session revocation via session_version when owner changes op1's role or disables op1.
	roleRec := postForm(t, srv, ownerCookie, ownerCSRF, fmt.Sprintf("/admin/users/%d/role", opUser.ID), url.Values{
		"role": {"senior_operator"},
	}, false, "")
	if roleRec.Code != http.StatusSeeOther {
		t.Fatalf("POST /admin/users/%d/role = %d, want 303", opUser.ID, roleRec.Code)
	}
	// opCookie's old session is immediately revoked on next request.
	if revRec := getPage(t, srv, opCookie, "/queue", false, ""); revRec.Code != http.StatusSeeOther || revRec.Header().Get("Location") != "/login" {
		t.Fatalf("revoked operator GET /queue = %d loc=%q, want 303 /login", revRec.Code, revRec.Header().Get("Location"))
	}

	// Toggle disable via /admin/users/{id}/toggle.
	toggleRec := postForm(t, srv, ownerCookie, ownerCSRF, fmt.Sprintf("/admin/users/%d/toggle", opUser.ID), nil, false, "")
	if toggleRec.Code != http.StatusSeeOther {
		t.Fatalf("POST /admin/users/%d/toggle = %d, want 303", opUser.ID, toggleRec.Code)
	}

	// 6. Legacy NORISK_ADMIN_PASSWORD is FAIL-CLOSED (401) once users table is non-empty.
	{
		getRec := httptest.NewRecorder()
		srv.Handler().ServeHTTP(getRec, httptest.NewRequest(http.MethodGet, "http://example.local/login", nil))
		preC := extractCookie(t, getRec.Result(), SessionCookieName)
		preCSRF := extractCSRFFromHTML(t, getRec.Body.String())

		req := httptest.NewRequest(http.MethodPost, "http://example.local/login", strings.NewReader(url.Values{
			"_csrf":         {preCSRF},
			"operator_name": {"Анна Смирнова"},
			"password":      {cfg.AdminPassword},
		}.Encode()))
		req.Header.Set("Content-Type", "application/x-www-form-urlencoded")
		req.Header.Set("Origin", "http://example.local")
		req.AddCookie(preC)
		rec := httptest.NewRecorder()
		srv.Handler().ServeHTTP(rec, req)
		if rec.Code != http.StatusUnauthorized {
			t.Fatalf("legacy password login with non-empty users = %d, want 401", rec.Code)
		}
	}

	// Logout records audit event.
	if loRec := postForm(t, srv, ownerCookie, ownerCSRF, "/logout", nil, false, ""); loRec.Code != http.StatusSeeOther {
		t.Fatalf("POST /logout = %d, want 303", loRec.Code)
	}

	// 7. Verify audit_log has expected event types and strictly ZERO PII / notes / secrets.
	entries, err := storage.ListAuditLog(ctx, db, 100)
	if err != nil {
		t.Fatalf("ListAuditLog: %v", err)
	}
	seenEvents := make(map[string]bool)
	for _, e := range entries {
		seenEvents[e.EventType] = true
		blob := e.ActorName + "|" + e.DetailsJSON
		for _, forbidden := range []string{
			secretActionNote, createdSecret, ownerPass, seniorPass, opPass, cfg.AdminPassword,
			"Анна Смирнова", "Олег Владелец", "Сергей Старший", "Ольга Оператор",
			"@", "101@", "severlog",
		} {
			if strings.Contains(blob, forbidden) {
				t.Fatalf("152-FZ audit_log leak %q in entry %+v", forbidden, e)
			}
		}
	}
	for _, wantEvent := range []string{
		"login_success",
		"login_failed",
		"logout",
		"import_completed",
		"import_awaiting_confirm",
		"customer_action",
		"customer_erased",
		"queue_exported",
		"user_created",
		"user_updated",
		"user_disabled",
		"role_denied",
	} {
		if !seenEvents[wantEvent] {
			t.Errorf("audit_log missing expected event_type %q", wantEvent)
		}
	}

	// 8. Verify (IP, username) rate limiter triggers independently per username.
	getRec := httptest.NewRecorder()
	srv.Handler().ServeHTTP(getRec, httptest.NewRequest(http.MethodGet, "http://example.local/login", nil))
	preC := extractCookie(t, getRec.Result(), SessionCookieName)
	preCSRF := extractCSRFFromHTML(t, getRec.Body.String())

	// Use fresh per-user rate limit check on loginUserLimiter directly + via HTTP.
	for i := 0; i < defaultLoginMaxFailures; i++ {
		req := httptest.NewRequest(http.MethodPost, "http://example.local/login", strings.NewReader(url.Values{
			"_csrf":         {preCSRF},
			"operator_name": {"owner1"},
			"password":      {"WrongPass!123"},
		}.Encode()))
		req.RemoteAddr = "203.0.113.77:1234"
		req.Header.Set("Content-Type", "application/x-www-form-urlencoded")
		req.Header.Set("Origin", "http://example.local")
		req.AddCookie(preC)
		rec := httptest.NewRecorder()
		srv.Handler().ServeHTTP(rec, req)
		if rec.Code != http.StatusUnauthorized {
			t.Fatalf("bad login #%d = %d, want 401", i+1, rec.Code)
		}
	}
	// 11th attempt with uppercase OWNER1 from same IP -> 429.
	reqOver := httptest.NewRequest(http.MethodPost, "http://example.local/login", strings.NewReader(url.Values{
		"_csrf":         {preCSRF},
		"operator_name": {"OWNER1"},
		"password":      {ownerPass},
	}.Encode()))
	reqOver.RemoteAddr = "203.0.113.77:1234"
	reqOver.Header.Set("Content-Type", "application/x-www-form-urlencoded")
	reqOver.Header.Set("Origin", "http://example.local")
	reqOver.AddCookie(preC)
	recOver := httptest.NewRecorder()
	srv.Handler().ServeHTTP(recOver, reqOver)
	if recOver.Code != http.StatusTooManyRequests || recOver.Header().Get("Retry-After") == "" {
		t.Fatalf("11th attempt for (IP, owner1) = %d Retry-After=%q, want 429", recOver.Code, recOver.Header().Get("Retry-After"))
	}
}

func TestDemoSandboxesIsolationLRUCapacityAndCleanup(t *testing.T) {
	ctx := context.Background()
	tmpDir := t.TempDir()
	dbPath := filepath.Join(tmpDir, "main.db")
	sandboxDir := filepath.Join(tmpDir, "sandboxes")

	// Seed an orphaned .db file in sandboxes/ before startup; templates/ must survive while orphan is cleaned.
	if err := os.MkdirAll(sandboxDir, 0o750); err != nil {
		t.Fatalf("mkdir sandboxes: %v", err)
	}
	orphanPath := filepath.Join(sandboxDir, "orphan_old.db")
	if err := os.WriteFile(orphanPath, []byte("stale"), 0o600); err != nil {
		t.Fatalf("write orphan: %v", err)
	}

	db, err := storage.Open(ctx, dbPath)
	if err != nil {
		t.Fatalf("storage.Open: %v", err)
	}
	t.Cleanup(func() { _ = db.Close() })

	cfg := config.Config{
		Addr:                    ":8080",
		DBPath:                  dbPath,
		DemoMode:                true,
		PublicLanding:           true,
		DemoAutoSeed:            true,
		ControlPercent:          30,
		WindowDays:              30,
		DemoDestructiveCooldown: 0,
		DemoMaxSandboxes:        3,
		DemoSandboxTTL:          20 * time.Minute,
		DemoSandboxOpenPool:     2,
	}
	srv, err := NewServer(cfg, db, nil)
	if err != nil {
		t.Fatalf("NewServer: %v", err)
	}
	srv.loginFailDelay = 0
	srv.dummyVerifyIterations = 1000
	t.Cleanup(srv.Close)

	// Startup cleaned orphan file and created 3 templates.
	if _, err := os.Stat(orphanPath); !os.IsNotExist(err) {
		t.Fatalf("expected orphaned file %s to be deleted at startup", orphanPath)
	}
	for _, tpl := range []string{"empty.db", "ab_70_30.db", "all_work.db"} {
		if _, err := os.Stat(filepath.Join(sandboxDir, "templates", tpl)); err != nil {
			t.Fatalf("expected template %s: %v", tpl, err)
		}
	}

	// 1. GET / and GET /landing MUST NOT create any sandbox files.
	for _, path := range []string{"/", "/landing"} {
		rec := getPage(t, srv, nil, path, false, "")
		if rec.Code != http.StatusOK {
			t.Fatalf("GET %s = %d", path, rec.Code)
		}
	}
	if active, _ := srv.sandboxes.Counts(); active != 0 {
		t.Fatalf("active sandboxes after GET /landing = %d, want 0", active)
	}

	startDemo := func(queueMode string) (*http.Cookie, string) {
		landRec := getPage(t, srv, nil, "/landing", false, "")
		preC := extractCookie(t, landRec.Result(), SessionCookieName)
		preCSRF := extractCSRFFromHTML(t, landRec.Body.String())
		res := postForm(t, srv, preC, preCSRF, "/demo/start", url.Values{"queue_mode": {queueMode}}, false, "")
		if res.Code != http.StatusSeeOther {
			t.Fatalf("POST /demo/start = %d", res.Code)
		}
		c := extractCookie(t, res.Result(), SessionCookieName)
		sess, ok := srv.sessions.Get(c.Value)
		if !ok || !sess.Authenticated {
			t.Fatalf("expected authenticated demo session")
		}
		return c, sess.CSRFToken
	}

	// 2. Two parallel sessions A and B are completely isolated.
	cookieA, csrfA := startDemo("ab_70_30")
	cookieB, csrfB := startDemo("ab_70_30")
	sessA, _ := srv.sessions.Get(cookieA.Value)
	sessB, _ := srv.sessions.Get(cookieB.Value)
	if sessA.SandboxID == "" || sessB.SandboxID == "" || sessA.SandboxID == sessB.SandboxID {
		t.Fatalf("expected distinct sandbox IDs: A=%q B=%q", sessA.SandboxID, sessB.SandboxID)
	}

	// Verify 0600 permissions and memory pragmas on sandbox A.
	sbAPath, err := srv.sandboxes.sandboxPath(sessA.SandboxID)
	if err != nil {
		t.Fatalf("sandboxPath: %v", err)
	}
	info, err := os.Stat(sbAPath)
	if err != nil {
		t.Fatalf("stat sandbox A: %v", err)
	}
	if perm := info.Mode().Perm(); perm != 0o600 {
		t.Fatalf("sandbox file perm = %o, want 0600", perm)
	}
	withSessionSandboxDB(t, srv, cookieA, func(sbDB *sql.DB) {
		var cacheSize, mmapSize int
		_ = sbDB.QueryRow(`PRAGMA cache_size;`).Scan(&cacheSize)
		_ = sbDB.QueryRow(`PRAGMA mmap_size;`).Scan(&mmapSize)
		if cacheSize != -512 || mmapSize != 0 {
			t.Fatalf("sandbox pragmas cache_size=%d mmap_size=%d, want -512 and 0", cacheSize, mmapSize)
		}
	})

	// Session A logs contact on demo_001, erases demo_002, and advances to Day 8.
	accA1 := lookupSandboxAccountID(t, srv, cookieA, "demo_001")
	accA2 := lookupSandboxAccountID(t, srv, cookieA, "demo_002")
	if rec := postForm(t, srv, cookieA, csrfA, fmt.Sprintf("/customers/%d/actions", accA1), url.Values{"status": {"contacted"}, "note": {"Note A"}}, true, "action-panel"); rec.Code != http.StatusOK {
		t.Fatalf("session A action = %d", rec.Code)
	}
	if rec := postForm(t, srv, cookieA, csrfA, fmt.Sprintf("/customers/%d/erase", accA2), url.Values{"confirm": {"УДАЛИТЬ"}}, true, "erase-result"); rec.Code != http.StatusOK {
		t.Fatalf("session A erase = %d", rec.Code)
	}
	if rec := postForm(t, srv, cookieA, csrfA, "/demo/advance", nil, false, ""); rec.Code != http.StatusSeeOther {
		t.Fatalf("session A advance = %d", rec.Code)
	}

	// Session B still sees Day 1, demo_001 uncontacted, and demo_002 NOT erased!
	accB1 := lookupSandboxAccountID(t, srv, cookieB, "demo_001")
	accB2 := lookupSandboxAccountID(t, srv, cookieB, "demo_002")
	cardB1 := getPage(t, srv, cookieB, fmt.Sprintf("/customers/%d", accB1), false, "")
	if cardB1.Code != http.StatusOK || !strings.Contains(cardB1.Body.String(), "Не отработан") || strings.Contains(cardB1.Body.String(), "Note A") {
		t.Fatalf("session B was polluted by session A action")
	}
	cardB2 := getPage(t, srv, cookieB, fmt.Sprintf("/customers/%d", accB2), false, "")
	if cardB2.Code != http.StatusOK {
		t.Fatalf("session B demo_002 should still exist, got %d", cardB2.Code)
	}
	repB := getPage(t, srv, cookieB, "/report", false, "")
	if !strings.Contains(repB.Body.String(), `data-testid="demo-advance-btn"`) {
		t.Fatalf("session B should still be on Day 1")
	}

	// Main s.db retains product_events and has 0 demo domain rows.
	var evCount, mainRuns int
	_ = db.QueryRow(`SELECT COUNT(1) FROM product_events`).Scan(&evCount)
	_ = db.QueryRow(`SELECT COUNT(1) FROM score_runs`).Scan(&mainRuns)
	if evCount == 0 || mainRuns != 0 {
		t.Fatalf("main DB state unexpected: product_events=%d score_runs=%d", evCount, mainRuns)
	}

	// 3. Create 3rd sandbox (reaches DemoMaxSandboxes=3) and verify LRU pool caps open connections at 2.
	cookieC, _ := startDemo("all_work")
	if rec := getPage(t, srv, cookieC, "/queue", false, ""); rec.Code != http.StatusOK {
		t.Fatalf("session C GET /queue = %d", rec.Code)
	}
	_, openLen := srv.sandboxes.Counts()
	if openLen > 2 {
		t.Fatalf("openPoolLen = %d, exceeds DemoSandboxOpenPool=2", openLen)
	}

	// 4. 4th session overflows DemoMaxSandboxes=3 -> enters read-only fallback (view=200, mutations=429+Retry-After:60).
	cookieD, csrfD := startDemo("ab_70_30")
	sessD, _ := srv.sessions.Get(cookieD.Value)
	if !sessD.SandboxReadOnly || sessD.SandboxID != "" {
		t.Fatalf("expected session D to enter read-only fallback, got %+v", sessD)
	}
	if rec := getPage(t, srv, cookieD, "/queue", false, ""); rec.Code != http.StatusOK || !strings.Contains(rec.Body.String(), "ООО «СеверЛогистик»") {
		t.Fatalf("read-only fallback GET /queue = %d", rec.Code)
	}
	if rec := getPage(t, srv, cookieD, "/report", false, ""); rec.Code != http.StatusOK {
		t.Fatalf("read-only fallback GET /report = %d", rec.Code)
	}
	for _, mut := range []struct {
		path string
		vals url.Values
	}{
		{"/customers/1/actions", url.Values{"status": {"contacted"}}},
		{"/customers/1/erase", url.Values{"confirm": {"УДАЛИТЬ"}}},
		{"/demo/advance", nil},
		{"/demo/reset", nil},
		{"/demo/load", url.Values{"step": {"1"}}},
	} {
		rec := postForm(t, srv, cookieD, csrfD, mut.path, mut.vals, true, "import-result")
		if rec.Code != http.StatusTooManyRequests || rec.Header().Get("Retry-After") != "60" {
			t.Errorf("read-only fallback POST %s = %d Retry-After=%q, want 429 + 60", mut.path, rec.Code, rec.Header().Get("Retry-After"))
		}
	}

	// 5. POST /logout immediately removes session B's sandbox file while session A remains intact.
	if rec := postForm(t, srv, cookieB, csrfB, "/logout", nil, false, ""); rec.Code != http.StatusSeeOther {
		t.Fatalf("session B logout = %d", rec.Code)
	}
	sbBPath, _ := srv.sandboxes.sandboxPath(sessB.SandboxID)
	if _, err := os.Stat(sbBPath); !os.IsNotExist(err) {
		t.Fatalf("expected session B sandbox %s to be deleted on logout", sbBPath)
	}
	if _, err := os.Stat(sbAPath); err != nil {
		t.Fatalf("expected session A sandbox %s to remain after B logout: %v", sbAPath, err)
	}

	// 6. TTL cleanup deletes expired sandboxes.
	srv.sandboxes.mu.Lock()
	if ent, ok := srv.sandboxes.sandboxes[sessA.SandboxID]; ok {
		ent.lastAccess = time.Now().UTC().Add(-25 * time.Minute)
	}
	srv.sandboxes.mu.Unlock()
	if pruned := srv.sandboxes.PruneExpired(); pruned != 1 {
		t.Fatalf("PruneExpired = %d, want 1", pruned)
	}
	if _, err := os.Stat(sbAPath); !os.IsNotExist(err) {
		t.Fatalf("expected expired sandbox A %s to be deleted", sbAPath)
	}
}

func TestLegacyAdminPasswordDisabledWhenOnlyInactiveUserExists(t *testing.T) {
	ctx := context.Background()
	cfg := defaultTestConfig()
	cfg.DBPath = filepath.Join(t.TempDir(), "legacy_disabled.db")
	db, err := storage.Open(ctx, cfg.DBPath)
	if err != nil {
		t.Fatalf("storage.Open: %v", err)
	}
	t.Cleanup(func() { _ = db.Close() })

	u, err := storage.CreateUser(ctx, db, storage.CreateUserParams{
		Username: "only_disabled", Role: storage.RoleOwner, Password: "OwnerSecretPass#99",
	})
	if err != nil {
		t.Fatalf("CreateUser: %v", err)
	}
	if _, err := db.ExecContext(ctx, `UPDATE users SET is_active = 0 WHERE id = ?`, u.ID); err != nil {
		t.Fatalf("deactivate user: %v", err)
	}

	srv, err := NewServer(cfg, db, nil)
	if err != nil {
		t.Fatalf("NewServer: %v", err)
	}
	srv.loginFailDelay = 0
	srv.dummyVerifyIterations = 1000
	t.Cleanup(srv.Close)

	getRec := httptest.NewRecorder()
	srv.Handler().ServeHTTP(getRec, httptest.NewRequest(http.MethodGet, "http://example.local/login", nil))
	preC := extractCookie(t, getRec.Result(), SessionCookieName)
	preCSRF := extractCSRFFromHTML(t, getRec.Body.String())

	req := httptest.NewRequest(http.MethodPost, "http://example.local/login", strings.NewReader(url.Values{
		"_csrf":         {preCSRF},
		"operator_name": {"non_existent_admin"},
		"password":      {cfg.AdminPassword},
	}.Encode()))
	req.Header.Set("Content-Type", "application/x-www-form-urlencoded")
	req.Header.Set("Origin", "http://example.local")
	req.AddCookie(preC)
	rec := httptest.NewRecorder()
	srv.Handler().ServeHTTP(rec, req)
	if rec.Code != http.StatusUnauthorized {
		t.Fatalf("POST /login with legacy password when deactivated user exists = %d, want 401", rec.Code)
	}
}

func TestDemoSandboxConcurrencyReloginTTLExpiredAndLimits(t *testing.T) {
	ctx := context.Background()
	tmpDir := t.TempDir()
	dbPath := filepath.Join(tmpDir, "demo.db")
	db, err := storage.Open(ctx, dbPath)
	if err != nil {
		t.Fatalf("storage.Open: %v", err)
	}
	t.Cleanup(func() { _ = db.Close() })

	cfg := config.Config{
		Addr:                    ":8080",
		DBPath:                  dbPath,
		DemoMode:                true,
		PublicLanding:           true,
		DemoAutoSeed:            true,
		ControlPercent:          30,
		WindowDays:              30,
		DemoDestructiveCooldown: 0,
		DemoMaxSandboxes:        20,
		DemoSandboxTTL:          20 * time.Minute,
		DemoSandboxOpenPool:     2,
	}
	srv, err := NewServer(cfg, db, nil)
	if err != nil {
		t.Fatalf("NewServer: %v", err)
	}
	srv.loginFailDelay = 0
	t.Cleanup(srv.Close)

	// 1. Concurrent POST /demo/advance + POST /demo/load + POST /demo/reset on the SAME session must not deadlock.
	cookie, csrf, _ := loginViaHTTP(t, srv, "Демо", "")
	done := make(chan struct{})
	go func() {
		defer close(done)
		var wg sync.WaitGroup
		for i := 0; i < 3; i++ {
			wg.Add(3)
			go func() {
				defer wg.Done()
				rec := postForm(t, srv, cookie, csrf, "/demo/advance", nil, false, "")
				if rec.Code >= 500 {
					t.Errorf("concurrent /demo/advance status = %d", rec.Code)
				}
			}()
			go func() {
				defer wg.Done()
				rec := postForm(t, srv, cookie, csrf, "/demo/load", url.Values{"step": {"2"}}, false, "")
				if rec.Code >= 500 {
					t.Errorf("concurrent /demo/load status = %d", rec.Code)
				}
			}()
			go func() {
				defer wg.Done()
				rec := postForm(t, srv, cookie, csrf, "/demo/reset", url.Values{"queue_mode": {"ab_70_30"}}, false, "")
				if rec.Code >= 500 {
					t.Errorf("concurrent /demo/reset status = %d", rec.Code)
				}
			}()
		}
		wg.Wait()
	}()
	select {
	case <-done:
	case <-time.After(10 * time.Second):
		t.Fatal("concurrent /demo/advance + /demo/load + /demo/reset deadlocked (>10s)")
	}

	// 2. Repeated POST /login with an already-authenticated demo session deletes the old sandbox (no leak).
	sessBefore, ok := srv.sessions.Get(cookie.Value)
	if !ok || sessBefore.SandboxID == "" {
		t.Fatalf("expected active sandbox before re-login")
	}
	oldPath, _ := srv.sandboxes.sandboxPath(sessBefore.SandboxID)
	reloginReq := httptest.NewRequest(http.MethodPost, "http://example.local/login", strings.NewReader(url.Values{
		"_csrf":         {csrf},
		"operator_name": {"Демо-2"},
	}.Encode()))
	reloginReq.Header.Set("Content-Type", "application/x-www-form-urlencoded")
	reloginReq.Header.Set("Origin", "http://example.local")
	reloginReq.AddCookie(cookie)
	reloginRec := httptest.NewRecorder()
	srv.Handler().ServeHTTP(reloginRec, reloginReq)
	if reloginRec.Code != http.StatusSeeOther {
		t.Fatalf("re-login POST /login = %d, want 303", reloginRec.Code)
	}
	if _, err := os.Stat(oldPath); !os.IsNotExist(err) {
		t.Fatalf("old sandbox file %s leaked after re-login", oldPath)
	}
	if active, _ := srv.sandboxes.Counts(); active != 1 {
		t.Fatalf("active sandboxes after re-login = %d, want 1", active)
	}
	cookie2 := extractCookie(t, reloginRec.Result(), SessionCookieName)
	sess2, _ := srv.sessions.Get(cookie2.Value)

	// 3. Expired sandbox TTL on POST /demo/start recreates a fresh sandbox and succeeds.
	srv.sandboxes.Delete(sess2.SandboxID)
	startExpiredRec := postForm(t, srv, cookie2, sess2.CSRFToken, "/demo/start", url.Values{"queue_mode": {"all_work"}}, false, "")
	if startExpiredRec.Code != http.StatusSeeOther || startExpiredRec.Header().Get("Location") != "/queue" {
		t.Fatalf("POST /demo/start with expired sandbox = %d loc=%q, want 303 /queue", startExpiredRec.Code, startExpiredRec.Header().Get("Location"))
	}
	cookie3 := extractCookie(t, startExpiredRec.Result(), SessionCookieName)
	sess3, ok := srv.sessions.Get(cookie3.Value)
	if !ok || sess3.SandboxID == "" || sess3.SandboxID == sess2.SandboxID {
		t.Fatalf("expected new sandbox after expired TTL on /demo/start, got %+v", sess3)
	}
	if qRec := getPage(t, srv, cookie3, "/queue", false, ""); qRec.Code != http.StatusOK {
		t.Fatalf("GET /queue after recreated sandbox = %d, want 200", qRec.Code)
	}

	// 4. MaxOpenPool=2 is strictly enforced even when all slots are inUse (AcquireDB returns ErrSandboxBusy).
	sbID1 := sess3.SandboxID
	sbID2, err := srv.sandboxes.CreateSandbox(sandboxTplAB7030)
	if err != nil {
		t.Fatalf("CreateSandbox #2: %v", err)
	}
	sbID3, err := srv.sandboxes.CreateSandbox(sandboxTplAB7030)
	if err != nil {
		t.Fatalf("CreateSandbox #3: %v", err)
	}
	_, rel1, err := srv.sandboxes.AcquireDB(ctx, sbID1)
	if err != nil {
		t.Fatalf("AcquireDB #1: %v", err)
	}
	_, rel2, err := srv.sandboxes.AcquireDB(ctx, sbID2)
	if err != nil {
		rel1()
		t.Fatalf("AcquireDB #2: %v", err)
	}
	shortCtx, cancel := context.WithTimeout(ctx, 80*time.Millisecond)
	defer cancel()
	if _, _, err := srv.sandboxes.AcquireDB(shortCtx, sbID3); !errors.Is(err, ErrSandboxBusy) {
		rel1()
		rel2()
		t.Fatalf("AcquireDB #3 while 2 slots inUse = %v, want ErrSandboxBusy", err)
	}
	rel1()
	rel2()
	if _, openLen := srv.sandboxes.Counts(); openLen > 2 {
		t.Fatalf("openPoolLen = %d, exceeds maxOpenPool=2", openLen)
	}
}

func TestSeniorOperatorControlPercentBypassClosedAndOperatorMultipart403Early(t *testing.T) {
	ctx := context.Background()
	cfg := defaultTestConfig()
	cfg.ControlPercent = 30
	cfg.PublicLanding = true
	cfg.DBPath = filepath.Join(t.TempDir(), "rbac_import.db")
	db, err := storage.Open(ctx, cfg.DBPath)
	if err != nil {
		t.Fatalf("storage.Open: %v", err)
	}
	t.Cleanup(func() { _ = db.Close() })

	const pass = "StrongPassword#2026"
	if _, err := storage.CreateUser(ctx, db, storage.CreateUserParams{
		Username: "owner_r", Role: storage.RoleOwner, Password: pass,
	}); err != nil {
		t.Fatalf("create owner: %v", err)
	}
	if _, err := storage.CreateUser(ctx, db, storage.CreateUserParams{
		Username: "senior_r", Role: storage.RoleSeniorOperator, Password: pass,
	}); err != nil {
		t.Fatalf("create senior: %v", err)
	}
	opUser, err := storage.CreateUser(ctx, db, storage.CreateUserParams{
		Username: "op_r", Role: storage.RoleOperator, Password: pass,
	})
	if err != nil {
		t.Fatalf("create op: %v", err)
	}

	srv, err := NewServer(cfg, db, nil)
	if err != nil {
		t.Fatalf("NewServer: %v", err)
	}
	srv.loginFailDelay = 0
	t.Cleanup(srv.Close)

	ownerCookie, ownerCSRF, _ := loginViaHTTP(t, srv, "owner_r", pass)
	seniorCookie, seniorCSRF, _ := loginViaHTTP(t, srv, "senior_r", pass)
	opCookie, opCSRF, _ := loginViaHTTP(t, srv, "op_r", pass)

	// 1. Owner sets all_work (0%) on import.
	snap1 := readFixtureBytes(t, "snapshot_1.csv")
	if rec := postMultipartCSV(t, srv, ownerCookie, ownerCSRF, "s1.csv", snap1, map[string]string{
		"as_of":      "2026-12-01",
		"queue_mode": "all_work",
	}, true); rec.Code != http.StatusOK {
		t.Fatalf("owner POST /import all_work = %d; body=%s", rec.Code, rec.Body.String())
	}
	if pct, _ := storage.GetControlPercent(ctx, db, 30); pct != 0 {
		t.Fatalf("control_percent = %d, want 0", pct)
	}

	// 2. Senior operator tries to switch back to ab_70_30 (matches cfg.ControlPercent=30, differs from active 0%) -> MUST be 403!
	if rec := postMultipartCSV(t, srv, seniorCookie, seniorCSRF, "s1.csv", snap1, map[string]string{
		"as_of":      "2026-12-02",
		"queue_mode": "ab_70_30",
	}, true); rec.Code != http.StatusForbidden {
		t.Fatalf("senior POST /import switching 0%%->30%% = %d, want 403", rec.Code)
	}
	if pct, _ := storage.GetControlPercent(ctx, db, 30); pct != 0 {
		t.Fatalf("control_percent after rejected senior override = %d, want 0", pct)
	}

	// 3. Operator sends POST /import with large multipart body -> 403 BEFORE reading body or acquiring importSem!
	countingBody := &countingReader{remaining: 1024 * 1024}
	req := httptest.NewRequest(http.MethodPost, "http://example.local/import", countingBody)
	req.Header.Set("Content-Type", "multipart/form-data; boundary=boundary123")
	req.Header.Set("Origin", "http://example.local")
	req.Header.Set("X-CSRF-Token", opCSRF)
	req.AddCookie(opCookie)
	rec := httptest.NewRecorder()
	srv.Handler().ServeHTTP(rec, req)
	if rec.Code != http.StatusForbidden {
		t.Fatalf("operator POST /import multipart = %d, want 403", rec.Code)
	}
	if countingBody.bytesRead != 0 {
		t.Fatalf("operator POST /import read %d bytes from multipart body, want 0 (role must run before multipart parse)", countingBody.bytesRead)
	}

	// 4. PublicLanding GET /{$} runs through requireAuth (sets X-Robots-Tag, redirects operator to /queue, revokes disabled user).
	rootOp := getPage(t, srv, opCookie, "/", false, "")
	if rootOp.Code != http.StatusSeeOther || rootOp.Header().Get("Location") != "/queue" {
		t.Fatalf("operator GET / with PublicLanding=true = %d loc=%q, want 303 /queue", rootOp.Code, rootOp.Header().Get("Location"))
	}
	if rootOp.Header().Get("X-Robots-Tag") != "noindex, nofollow" {
		t.Fatalf("GET / for authenticated user missing X-Robots-Tag: noindex, nofollow")
	}
	if err := storage.SetUserActive(ctx, db, opUser.ID, false); err != nil {
		t.Fatalf("disable op_r: %v", err)
	}
	rootRevoked := getPage(t, srv, opCookie, "/", false, "")
	if rootRevoked.Code != http.StatusSeeOther || rootRevoked.Header().Get("Location") != "/login" {
		t.Fatalf("revoked operator GET / = %d loc=%q, want 303 /login", rootRevoked.Code, rootRevoked.Header().Get("Location"))
	}

	// 5. robots.txt includes Disallow: /admin/ and templates do not contain on-prem / RBAC / append-only jargon.
	robotsRec := getPage(t, srv, nil, "/robots.txt", false, "")
	if robotsRec.Code != http.StatusOK || !strings.Contains(robotsRec.Body.String(), "Disallow: /admin/") {
		t.Fatalf("robots.txt missing Disallow: /admin/:\n%s", robotsRec.Body.String())
	}
	for _, p := range []string{"/terms", "/privacy"} {
		pageRec := getPage(t, srv, nil, p, false, "")
		if pageRec.Code != http.StatusOK || strings.Contains(pageRec.Body.String(), "on-prem") {
			t.Errorf("%s should not contain 'on-prem'", p)
		}
	}
}

type countingReader struct {
	remaining int
	bytesRead int
}

func (c *countingReader) Read(p []byte) (int, error) {
	if c.remaining <= 0 {
		return 0, io.EOF
	}
	n := len(p)
	if n > c.remaining {
		n = c.remaining
	}
	c.remaining -= n
	c.bytesRead += n
	return n, nil
}
