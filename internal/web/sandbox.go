package web

import (
	"bytes"
	"container/list"
	"context"
	"database/sql"
	"errors"
	"fmt"
	"io"
	"log/slog"
	"os"
	"path/filepath"
	"strings"
	"sync"
	"time"

	"norisk/internal/config"
	"norisk/internal/domain"
	"norisk/internal/ingest"
	"norisk/internal/storage"
	webassets "norisk/web"
)

const (
	sandboxTplEmpty   = "empty"
	sandboxTplAB7030  = "ab_70_30"
	sandboxTplAllWork = "all_work"

	defaultSandboxCleanupTick = 60 * time.Second
	defaultMaxSandboxesPerIP  = 10
	sandboxWaitTimeout        = 5 * time.Second
)

var (
	ErrSandboxNotFound       = errors.New("sandbox not found")
	ErrSandboxLimitReached   = errors.New("sandbox capacity reached")
	ErrSandboxIPLimitReached = errors.New("sandbox per-IP capacity reached")
	ErrSandboxBusy           = errors.New("sandbox temporarily busy")
)

type sandboxEntry struct {
	id           string
	path         string
	templateName string
	ownerIP      string
	lastAccess   time.Time
	deleted      bool
	opMu         sync.Mutex
}

type openSandboxItem struct {
	id      string
	db      *sql.DB
	inUse   int
	opening bool
}

// SandboxManager manages isolated per-session SQLite demo sandboxes with
// reference template cloning, bounded LRU open connection pooling, read-only
// fallback on capacity overflow, and background TTL cleanup.
type SandboxManager struct {
	baseDir        string
	templatesDir   string
	tempDirOwned   bool
	maxSandboxes   int
	maxPerIP       int
	ttl            time.Duration
	maxOpenPool    int
	defaultCtrlPct int
	logger         *slog.Logger

	mu        sync.Mutex
	cond      *sync.Cond
	sandboxes map[string]*sandboxEntry
	openPool  map[string]*list.Element
	openOrder *list.List

	roMu     sync.Mutex
	roDBs    map[string]*sql.DB
	roClosed bool

	now       func() time.Time
	stopCh    chan struct{}
	doneCh    chan struct{}
	closeOnce sync.Once
	closed    bool
}

func newSandboxManager(ctx context.Context, cfg config.Config, logger *slog.Logger) (*SandboxManager, error) {
	if logger == nil {
		logger = slog.Default()
	}

	var baseDir string
	var tempOwned bool
	trimmedDB := strings.TrimSpace(cfg.DBPath)
	if trimmedDB == "" || trimmedDB == ":memory:" || strings.HasPrefix(trimmedDB, "file::memory:") || strings.Contains(trimmedDB, "mode=memory") {
		tmp, err := os.MkdirTemp("", "norisk-sandboxes-*")
		if err != nil {
			return nil, fmt.Errorf("create temp sandbox dir: %w", err)
		}
		baseDir = tmp
		tempOwned = true
	} else {
		baseDir = filepath.Join(filepath.Dir(trimmedDB), "sandboxes")
	}

	baseDir = filepath.Clean(baseDir)
	templatesDir := filepath.Join(baseDir, "templates")
	if err := os.MkdirAll(templatesDir, 0o750); err != nil {
		if tempOwned {
			_ = os.RemoveAll(baseDir)
		}
		return nil, fmt.Errorf("create sandbox templates dir: %w", err)
	}

	maxSandboxes := cfg.DemoMaxSandboxes
	if maxSandboxes < 1 {
		maxSandboxes = config.DefaultDemoMaxSandboxes
	}
	ttl := cfg.DemoSandboxTTL
	if ttl <= 0 {
		ttl = config.DefaultDemoSandboxTTL
	}
	maxOpenPool := cfg.DemoSandboxOpenPool
	if maxOpenPool < 2 {
		maxOpenPool = config.DefaultDemoSandboxOpenPool
	}
	defaultCtrlPct := cfg.ControlPercent
	if defaultCtrlPct <= 0 {
		defaultCtrlPct = config.DefaultControlPercent
	}

	m := &SandboxManager{
		baseDir:        baseDir,
		templatesDir:   templatesDir,
		tempDirOwned:   tempOwned,
		maxSandboxes:   maxSandboxes,
		maxPerIP:       defaultMaxSandboxesPerIP,
		ttl:            ttl,
		maxOpenPool:    maxOpenPool,
		defaultCtrlPct: defaultCtrlPct,
		logger:         logger,
		sandboxes:      make(map[string]*sandboxEntry),
		openPool:       make(map[string]*list.Element),
		openOrder:      list.New(),
		roDBs:          make(map[string]*sql.DB),
		now:            func() time.Time { return time.Now().UTC() },
		stopCh:         make(chan struct{}),
		doneCh:         make(chan struct{}),
	}
	m.cond = sync.NewCond(&m.mu)

	if err := m.cleanupOrphanedFiles(); err != nil {
		m.cleanupDirOnInitFail()
		return nil, err
	}
	if err := m.prepareTemplates(ctx, cfg); err != nil {
		m.cleanupDirOnInitFail()
		return nil, err
	}

	m.startCleanup(defaultSandboxCleanupTick)
	return m, nil
}

func (m *SandboxManager) cleanupDirOnInitFail() {
	if m.tempDirOwned {
		_ = os.RemoveAll(m.baseDir)
	}
}

func (m *SandboxManager) cleanupOrphanedFiles() error {
	entries, err := os.ReadDir(m.baseDir)
	if err != nil {
		return fmt.Errorf("read sandbox base dir: %w", err)
	}
	for _, ent := range entries {
		if ent.IsDir() {
			continue
		}
		name := ent.Name()
		if strings.HasSuffix(name, ".db") || strings.HasSuffix(name, ".db-wal") || strings.HasSuffix(name, ".db-shm") || strings.HasSuffix(name, ".db-journal") || strings.HasSuffix(name, ".db.tmp") {
			p := filepath.Join(m.baseDir, name)
			_ = os.Remove(p)
		}
	}
	return nil
}

func (m *SandboxManager) prepareTemplates(ctx context.Context, cfg config.Config) error {
	rawSnap1, err := webassets.FS.ReadFile("demo/snapshot_1.csv")
	if err != nil {
		return fmt.Errorf("read demo/snapshot_1.csv for sandbox templates: %w", err)
	}

	specs := []struct {
		name           string
		seedDay1       bool
		controlPercent int
	}{
		{name: sandboxTplEmpty, seedDay1: false, controlPercent: m.defaultCtrlPct},
		{name: sandboxTplAB7030, seedDay1: true, controlPercent: m.defaultCtrlPct},
		{name: sandboxTplAllWork, seedDay1: true, controlPercent: 0},
	}

	for _, sp := range specs {
		finalPath := filepath.Join(m.templatesDir, sp.name+".db")
		tmpPath := filepath.Join(m.templatesDir, sp.name+".db.tmp")
		_ = os.Remove(tmpPath)
		_ = os.Remove(tmpPath + "-wal")
		_ = os.Remove(tmpPath + "-shm")

		db, err := storage.Open(ctx, tmpPath)
		if err != nil {
			return fmt.Errorf("open template %s: %w", sp.name, err)
		}
		if err := storage.SetControlPercent(ctx, db, sp.controlPercent); err != nil {
			_ = db.Close()
			return fmt.Errorf("set control_percent for template %s: %w", sp.name, err)
		}
		if sp.seedDay1 {
			pending := ingest.NewPendingStore(ingest.DefaultPendingTTL)
			imp := ingest.NewImporter(db, ingest.Options{
				ControlPercent: sp.controlPercent,
				MinLossMinor:   cfg.MinLossMinor(),
				VIPLossMinor:   cfg.VIPLossMinor(),
				WindowDays:     cfg.WindowDays,
				Currency:       domain.DefaultCurrency,
				ScoringPreset:  cfg.ScoringPreset,
			}, pending)
			cp := sp.controlPercent
			res, impErr := imp.ImportCSV(ctx, ingest.ImportRequest{
				Reader:         bytes.NewReader(rawSnap1),
				Source:         domain.RunSourceDemo,
				AsOf:           demoSnap1AsOf,
				PriceUnit:      domain.PriceUnitRub,
				SessionID:      "template-" + sp.name,
				ConfirmDrop:    false,
				ControlPercent: &cp,
			})
			pending.Close()
			if impErr != nil || res.Status != domain.RunStatusCompleted {
				_ = db.Close()
				return fmt.Errorf("seed template %s: status=%s err=%v", sp.name, res.Status, impErr)
			}
		}

		// Flush WAL into the single .db file and switch to DELETE journal mode so cloning
		// a single file is self-contained and read-only fallback opens cleanly without -shm.
		_, _ = db.ExecContext(ctx, "PRAGMA wal_checkpoint(TRUNCATE);")
		_, _ = db.ExecContext(ctx, "PRAGMA journal_mode = DELETE;")
		if err := db.Close(); err != nil {
			return fmt.Errorf("close template %s: %w", sp.name, err)
		}
		_ = os.Remove(tmpPath + "-wal")
		_ = os.Remove(tmpPath + "-shm")

		if err := os.Chmod(tmpPath, 0o600); err != nil {
			return fmt.Errorf("chmod template %s: %w", sp.name, err)
		}
		if err := os.Rename(tmpPath, finalPath); err != nil {
			return fmt.Errorf("rename template %s: %w", sp.name, err)
		}
	}
	return nil
}

func (m *SandboxManager) startCleanup(interval time.Duration) {
	if interval <= 0 {
		interval = defaultSandboxCleanupTick
	}
	ticker := time.NewTicker(interval)
	go func() {
		defer ticker.Stop()
		defer close(m.doneCh)
		for {
			select {
			case <-m.stopCh:
				return
			case <-ticker.C:
				m.PruneExpired()
			}
		}
	}()
}

// Close stops background cleanup, closes all pooled and read-only connections, and removes temporary directories.
func (m *SandboxManager) Close() {
	if m == nil {
		return
	}
	m.closeOnce.Do(func() {
		close(m.stopCh)
		<-m.doneCh

		m.mu.Lock()
		m.closed = true
		for elem := m.openOrder.Front(); elem != nil; elem = elem.Next() {
			item := elem.Value.(*openSandboxItem)
			if item.db != nil {
				_ = item.db.Close()
			}
		}
		clear(m.openPool)
		m.openOrder.Init()
		for id, ent := range m.sandboxes {
			removeDBFiles(ent.path)
			delete(m.sandboxes, id)
		}
		m.cond.Broadcast()
		m.mu.Unlock()

		m.roMu.Lock()
		m.roClosed = true
		for name, db := range m.roDBs {
			if db != nil {
				_ = db.Close()
			}
			delete(m.roDBs, name)
		}
		m.roMu.Unlock()

		if m.tempDirOwned {
			_ = os.RemoveAll(m.baseDir)
		}
	})
}

func isValidSandboxID(id string) bool {
	if len(id) != 32 {
		return false
	}
	for i := 0; i < len(id); i++ {
		c := id[i]
		if !((c >= '0' && c <= '9') || (c >= 'a' && c <= 'f')) {
			return false
		}
	}
	return true
}

func isValidTemplateName(name string) bool {
	switch name {
	case sandboxTplEmpty, sandboxTplAB7030, sandboxTplAllWork:
		return true
	default:
		return false
	}
}

func (m *SandboxManager) sandboxPath(id string) (string, error) {
	if !isValidSandboxID(id) {
		return "", fmt.Errorf("invalid sandbox id")
	}
	cleanBase := filepath.Clean(m.baseDir)
	p := filepath.Clean(filepath.Join(cleanBase, id+".db"))
	if filepath.Dir(p) != cleanBase {
		return "", fmt.Errorf("invalid sandbox path")
	}
	return p, nil
}

func (m *SandboxManager) templatePath(templateName string) (string, error) {
	if !isValidTemplateName(templateName) {
		return "", fmt.Errorf("invalid sandbox template %q", templateName)
	}
	return filepath.Join(m.templatesDir, templateName+".db"), nil
}

// LockOp acquires the per-sandbox operation mutex outside m.mu and returns an unlock callback.
// Callers MUST acquire LockOp BEFORE AcquireDB or ResetSandbox (never after AcquireDB) to prevent AB-BA deadlocks.
func (m *SandboxManager) LockOp(sandboxID string) func() {
	if m == nil || !isValidSandboxID(sandboxID) {
		return func() {}
	}
	m.mu.Lock()
	entry, ok := m.sandboxes[sandboxID]
	if !ok || entry.deleted {
		m.mu.Unlock()
		return func() {}
	}
	m.mu.Unlock()
	entry.opMu.Lock()
	return entry.opMu.Unlock
}

// Exists reports whether sandboxID is currently active and not deleted.
func (m *SandboxManager) Exists(sandboxID string) bool {
	if m == nil || !isValidSandboxID(sandboxID) {
		return false
	}
	m.mu.Lock()
	defer m.mu.Unlock()
	if m.closed {
		return false
	}
	ent, ok := m.sandboxes[sandboxID]
	return ok && !ent.deleted
}

// CreateSandbox clones templateName into a new isolated sandbox file (0600) and registers it.
// Returns ErrSandboxLimitReached when active sandboxes >= DemoMaxSandboxes.
func (m *SandboxManager) CreateSandbox(templateName string) (string, error) {
	return m.CreateSandboxForIP(templateName, "")
}

// CreateSandboxForIP clones templateName with both global capacity and per-IP active sandbox limits.
func (m *SandboxManager) CreateSandboxForIP(templateName, ownerIP string) (string, error) {
	tplPath, err := m.templatePath(templateName)
	if err != nil {
		return "", err
	}

	id, err := randomHexToken(16)
	if err != nil {
		return "", err
	}
	dstPath, err := m.sandboxPath(id)
	if err != nil {
		return "", err
	}

	m.mu.Lock()
	if m.closed {
		m.mu.Unlock()
		return "", errors.New("sandbox manager closed")
	}
	if ownerIP != "" && m.maxPerIP > 0 {
		ipCount := 0
		for _, ent := range m.sandboxes {
			if !ent.deleted && ent.ownerIP == ownerIP {
				ipCount++
			}
		}
		if ipCount >= m.maxPerIP {
			m.mu.Unlock()
			return "", ErrSandboxIPLimitReached
		}
	}
	if len(m.sandboxes) >= m.maxSandboxes {
		m.mu.Unlock()
		return "", ErrSandboxLimitReached
	}
	// Reserve slot before cloning file so concurrent requests respect DemoMaxSandboxes strictly.
	entry := &sandboxEntry{
		id:           id,
		path:         dstPath,
		templateName: templateName,
		ownerIP:      ownerIP,
		lastAccess:   m.now(),
	}
	m.sandboxes[id] = entry
	m.mu.Unlock()

	if err := copyFileAtomic(tplPath, dstPath, 0o600); err != nil {
		m.mu.Lock()
		delete(m.sandboxes, id)
		m.mu.Unlock()
		return "", fmt.Errorf("clone sandbox template %s: %w", templateName, err)
	}
	return id, nil
}

// AcquireDB returns an open *sql.DB for sandboxID from the LRU pool and a release callback
// that MUST be called when the request finishes using the DB.
func (m *SandboxManager) AcquireDB(ctx context.Context, sandboxID string) (*sql.DB, func(), error) {
	if !isValidSandboxID(sandboxID) {
		return nil, nil, ErrSandboxNotFound
	}
	if ctx == nil {
		ctx = context.Background()
	}
	waitCtx, cancel := context.WithTimeout(ctx, sandboxWaitTimeout)
	defer cancel()

	stopWake := context.AfterFunc(waitCtx, func() {
		m.mu.Lock()
		m.cond.Broadcast()
		m.mu.Unlock()
	})
	defer stopWake()

	m.mu.Lock()
	for {
		if m.closed {
			m.mu.Unlock()
			return nil, nil, errors.New("sandbox manager closed")
		}
		entry, ok := m.sandboxes[sandboxID]
		if !ok || entry.deleted {
			m.mu.Unlock()
			return nil, nil, ErrSandboxNotFound
		}
		entry.lastAccess = m.now()

		if elem, exists := m.openPool[sandboxID]; exists {
			item := elem.Value.(*openSandboxItem)
			if item.opening {
				if waitCtx.Err() != nil {
					m.mu.Unlock()
					return nil, nil, ErrSandboxBusy
				}
				m.cond.Wait()
				continue
			}
			item.inUse++
			m.openOrder.MoveToBack(elem)
			db := item.db
			m.mu.Unlock()
			return db, m.releaseFunc(sandboxID), nil
		}

		m.evictIdlePoolEntriesLocked(m.maxOpenPool - 1)
		if len(m.openPool) >= m.maxOpenPool {
			if waitCtx.Err() != nil {
				m.mu.Unlock()
				return nil, nil, ErrSandboxBusy
			}
			m.cond.Wait()
			continue
		}

		item := &openSandboxItem{
			id:      sandboxID,
			inUse:   1,
			opening: true,
		}
		elem := m.openOrder.PushBack(item)
		m.openPool[sandboxID] = elem
		dbPath := entry.path
		m.mu.Unlock()

		db, err := storage.OpenSandbox(ctx, dbPath)

		m.mu.Lock()
		if err != nil {
			m.openOrder.Remove(elem)
			delete(m.openPool, sandboxID)
			m.cond.Broadcast()
			m.mu.Unlock()
			return nil, nil, err
		}
		if m.closed {
			m.openOrder.Remove(elem)
			delete(m.openPool, sandboxID)
			m.cond.Broadcast()
			m.mu.Unlock()
			_ = db.Close()
			return nil, nil, errors.New("sandbox manager closed")
		}
		item.db = db
		item.opening = false
		m.cond.Broadcast()
		m.mu.Unlock()
		return db, m.releaseFunc(sandboxID), nil
	}
}

func (m *SandboxManager) releaseFunc(sandboxID string) func() {
	var once sync.Once
	return func() {
		once.Do(func() {
			m.mu.Lock()
			defer m.mu.Unlock()
			if elem, ok := m.openPool[sandboxID]; ok {
				item := elem.Value.(*openSandboxItem)
				if item.inUse > 0 {
					item.inUse--
				}
				entry, exists := m.sandboxes[sandboxID]
				if item.inUse == 0 && (!exists || entry.deleted) {
					m.openOrder.Remove(elem)
					delete(m.openPool, sandboxID)
					if item.db != nil {
						_ = item.db.Close()
					}
					if exists && entry.deleted {
						delete(m.sandboxes, sandboxID)
						removeDBFiles(entry.path)
					}
				}
			}
			m.evictIdlePoolEntriesLocked(m.maxOpenPool)
			m.cond.Broadcast()
		})
	}
}

func (m *SandboxManager) evictIdlePoolEntriesLocked(maxAllowed int) {
	if maxAllowed < 0 {
		maxAllowed = 0
	}
	for len(m.openPool) > maxAllowed {
		evicted := false
		for elem := m.openOrder.Front(); elem != nil; elem = elem.Next() {
			item := elem.Value.(*openSandboxItem)
			if item.inUse == 0 && !item.opening {
				m.openOrder.Remove(elem)
				delete(m.openPool, item.id)
				if item.db != nil {
					_ = item.db.Close()
				}
				evicted = true
				break
			}
		}
		if !evicted {
			break
		}
	}
}

// ResetSandbox replaces sandboxID's SQLite file with a fresh clone of templateName.
func (m *SandboxManager) ResetSandbox(ctx context.Context, sandboxID, templateName string) error {
	if !isValidSandboxID(sandboxID) {
		return ErrSandboxNotFound
	}
	tplPath, err := m.templatePath(templateName)
	if err != nil {
		return err
	}

	m.mu.Lock()
	defer m.mu.Unlock()

	if m.closed {
		return errors.New("sandbox manager closed")
	}
	entry, ok := m.sandboxes[sandboxID]
	if !ok || entry.deleted {
		return ErrSandboxNotFound
	}
	if err := m.closeAndRemoveFromPoolLocked(ctx, sandboxID); err != nil {
		return err
	}
	// Re-check after closeAndRemoveFromPoolLocked because m.cond.Wait() temporarily released m.mu.
	if m.closed {
		return errors.New("sandbox manager closed")
	}
	entry, ok = m.sandboxes[sandboxID]
	if !ok || entry.deleted {
		return ErrSandboxNotFound
	}

	removeWALFiles(entry.path)
	if err := copyFileAtomic(tplPath, entry.path, 0o600); err != nil {
		return fmt.Errorf("reset sandbox clone %s: %w", templateName, err)
	}
	entry.templateName = templateName
	entry.lastAccess = m.now()
	return nil
}

// Delete closes any pooled connection and removes sandboxID's files from disk.
func (m *SandboxManager) Delete(sandboxID string) {
	if m == nil || !isValidSandboxID(sandboxID) {
		return
	}
	m.mu.Lock()
	defer m.mu.Unlock()

	entry, ok := m.sandboxes[sandboxID]
	if !ok {
		return
	}
	entry.deleted = true
	if err := m.closeAndRemoveFromPoolLocked(context.Background(), sandboxID); err != nil {
		// In-use handler timed out; releaseFunc will finalize cleanup when inUse hits 0.
		return
	}
	delete(m.sandboxes, sandboxID)
	removeDBFiles(entry.path)
}

func (m *SandboxManager) closeAndRemoveFromPoolLocked(ctx context.Context, sandboxID string) error {
	if ctx == nil {
		ctx = context.Background()
	}
	waitCtx, cancel := context.WithTimeout(ctx, sandboxWaitTimeout)
	defer cancel()

	stopWake := context.AfterFunc(waitCtx, func() {
		m.mu.Lock()
		m.cond.Broadcast()
		m.mu.Unlock()
	})
	defer stopWake()

	for {
		elem, ok := m.openPool[sandboxID]
		if !ok {
			return nil
		}
		item := elem.Value.(*openSandboxItem)
		if (item.inUse > 0 || item.opening) && !m.closed {
			if waitCtx.Err() != nil {
				return ErrSandboxBusy
			}
			m.cond.Wait()
			continue
		}
		m.openOrder.Remove(elem)
		delete(m.openPool, sandboxID)
		if item.db != nil {
			_ = item.db.Close()
		}
		return nil
	}
}

// PruneExpired closes and removes all sandboxes whose lastAccess is older than ttl.
func (m *SandboxManager) PruneExpired() int {
	if m == nil {
		return 0
	}
	m.mu.Lock()
	defer m.mu.Unlock()

	if m.closed {
		return 0
	}
	now := m.now()
	removed := 0
	for id, entry := range m.sandboxes {
		if now.Sub(entry.lastAccess) < m.ttl {
			continue
		}
		if elem, ok := m.openPool[id]; ok {
			item := elem.Value.(*openSandboxItem)
			if item.inUse > 0 {
				continue
			}
			m.openOrder.Remove(elem)
			delete(m.openPool, id)
			if item.db != nil {
				_ = item.db.Close()
			}
		}
		delete(m.sandboxes, id)
		removeDBFiles(entry.path)
		removed++
	}
	return removed
}

// ReadOnlyDB returns a shared read-only *sql.DB pointing to the requested reference template.
func (m *SandboxManager) ReadOnlyDB(ctx context.Context, templateName string) (*sql.DB, error) {
	if !isValidTemplateName(templateName) {
		templateName = sandboxTplAB7030
	}
	tplPath, err := m.templatePath(templateName)
	if err != nil {
		return nil, err
	}

	m.roMu.Lock()
	defer m.roMu.Unlock()

	if m.roClosed {
		return nil, errors.New("sandbox manager closed")
	}
	if db, ok := m.roDBs[templateName]; ok && db != nil {
		return db, nil
	}
	db, err := storage.OpenReadOnly(ctx, tplPath)
	if err != nil {
		return nil, err
	}
	m.roDBs[templateName] = db
	return db, nil
}

// Counts returns active sandboxes and open pooled DB connections (useful for diagnostics & tests).
func (m *SandboxManager) Counts() (activeSandboxes, openPoolLen int) {
	if m == nil {
		return 0, 0
	}
	m.mu.Lock()
	defer m.mu.Unlock()
	return len(m.sandboxes), len(m.openPool)
}

func (m *SandboxManager) sandboxTemplateName(sandboxID string) string {
	if m == nil || !isValidSandboxID(sandboxID) {
		return ""
	}
	m.mu.Lock()
	defer m.mu.Unlock()
	if ent, ok := m.sandboxes[sandboxID]; ok {
		return ent.templateName
	}
	return ""
}

func templateNameForDemo(autoSeed bool, controlPercent int) string {
	if !autoSeed {
		return sandboxTplEmpty
	}
	if controlPercent == 0 {
		return sandboxTplAllWork
	}
	return sandboxTplAB7030
}

func copyFileAtomic(srcPath, dstPath string, mode os.FileMode) error {
	src, err := os.Open(srcPath)
	if err != nil {
		return err
	}
	defer func() { _ = src.Close() }()

	tmpPath := dstPath + ".tmp"
	dst, err := os.OpenFile(tmpPath, os.O_CREATE|os.O_WRONLY|os.O_TRUNC, mode)
	if err != nil {
		return err
	}
	if _, err := io.Copy(dst, src); err != nil {
		_ = dst.Close()
		_ = os.Remove(tmpPath)
		return err
	}
	if err := dst.Close(); err != nil {
		_ = os.Remove(tmpPath)
		return err
	}
	if err := os.Chmod(tmpPath, mode); err != nil {
		_ = os.Remove(tmpPath)
		return err
	}
	if err := os.Rename(tmpPath, dstPath); err != nil {
		_ = os.Remove(tmpPath)
		return err
	}
	return nil
}

func removeWALFiles(dbPath string) {
	_ = os.Remove(dbPath + "-wal")
	_ = os.Remove(dbPath + "-shm")
	_ = os.Remove(dbPath + "-journal")
}

func removeDBFiles(dbPath string) {
	_ = os.Remove(dbPath)
	removeWALFiles(dbPath)
}
