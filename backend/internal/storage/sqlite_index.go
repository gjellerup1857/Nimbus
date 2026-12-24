package storage

import (
	"bytes"
	"database/sql"
	"encoding/json"
	"fmt"
	"log"
	"os"
	"path/filepath"
	"regexp"
	"sort"
	"strconv"
	"strings"
	"sync"
	"sync/atomic"
	"time"

	"github.com/google/uuid"
	_ "modernc.org/sqlite"
	"nraft.do/backend/internal/model"
)

const (
	// CurrentIndexSchemaVersion 嵌入式工作區 SQLite 索引版本；遞增時自動觸發無痛遷移或自癒重建
	CurrentIndexSchemaVersion = 3
	// StandaloneTaskBlockID 獨立任務文件在 tasks_idx 中固定的虛擬 block_id
	StandaloneTaskBlockID = "__doc__"

	defaultWorkspaceIndexIdleTTL       = 10 * time.Minute
	defaultWorkspaceIndexSweepInterval = 2 * time.Minute
	defaultWorkspaceIndexMaxOpen       = 16
	sqlInPushdownThreshold             = 500
)

var (
	sqliteMagicHeader         = []byte("SQLite format 3\x00")
	sqliteAttachmentIDPattern = regexp.MustCompile(`att-[0-9a-fA-F]{8,64}`)
)

// TaskQueryFilter 定義可下推至 SQLite 的任務篩選條件（供 QueryTasksFiltered 使用）
type TaskQueryFilter struct {
	Statuses      []string
	ExcludeDone   bool
	AllowedDocIDs map[string]bool
	OwnerEmail    string
	Limit         int
}

// DocGraphMetaRow 供 GraphHandler 讀取的輕量文檔屬性摘要（免除每次請求全掃磁碟 docs/*.json）
type DocGraphMetaRow struct {
	DocID       string
	IsTask      bool
	IsSubDoc    bool
	ParentDocID string
	DeletedAt   int64
	SubDocIDs   []string
	UpdatedAt   int64
}

// WorkspaceIndex 封裝單一工作區的嵌入式無 CGO SQLite 索引實例
type WorkspaceIndex struct {
	dataDir string
	wsID    string
	dbPath  string

	lastAccessNs atomic.Int64

	mu            sync.Mutex
	db            *sql.DB
	fileInfo      os.FileInfo
	lastKnownSize int64
	fts5Available bool
	v3Indexed     bool
}

var (
	wsIndexRegistryMu  sync.Mutex
	wsIndexRegistry    = make(map[string]*WorkspaceIndex)
	wsIndexSweeperOnce sync.Once
	wsIndexMaxOpen     = defaultWorkspaceIndexMaxOpen
)

func (idx *WorkspaceIndex) touch() {
	idx.lastAccessNs.Store(time.Now().UnixNano())
}

func startWorkspaceIndexSweeper() {
	wsIndexSweeperOnce.Do(func() {
		go func() {
			ticker := time.NewTicker(defaultWorkspaceIndexSweepInterval)
			defer ticker.Stop()
			for range ticker.C {
				SweepIdleWorkspaceIndexes(defaultWorkspaceIndexIdleTTL)
			}
		}()
	})
}

// SweepIdleWorkspaceIndexes 掃描並關閉超過 idleTTL 未存取的工作區 SQLite 連線句柄以釋放 FD 與記憶體
func SweepIdleWorkspaceIndexes(idleTTL time.Duration) int {
	if idleTTL <= 0 {
		idleTTL = defaultWorkspaceIndexIdleTTL
	}
	now := time.Now()
	var candidates []*WorkspaceIndex

	wsIndexRegistryMu.Lock()
	for _, idx := range wsIndexRegistry {
		lastNs := idx.lastAccessNs.Load()
		if lastNs > 0 && now.Sub(time.Unix(0, lastNs)) >= idleTTL {
			candidates = append(candidates, idx)
		}
	}
	wsIndexRegistryMu.Unlock()

	closedCount := 0
	for _, idx := range candidates {
		if idx.closeConnectionIfIdle(now, idleTTL) {
			closedCount++
		}
	}
	return closedCount
}

func evictLRUWorkspaceIndexesIfNeeded(excludeKey string) {
	wsIndexRegistryMu.Lock()
	maxOpen := wsIndexMaxOpen
	if maxOpen <= 0 {
		maxOpen = defaultWorkspaceIndexMaxOpen
	}
	if len(wsIndexRegistry) <= maxOpen {
		wsIndexRegistryMu.Unlock()
		return
	}

	type entry struct {
		key    string
		idx    *WorkspaceIndex
		lastNs int64
	}
	candidates := make([]entry, 0, len(wsIndexRegistry))
	for k, idx := range wsIndexRegistry {
		if k == excludeKey {
			continue
		}
		candidates = append(candidates, entry{key: k, idx: idx, lastNs: idx.lastAccessNs.Load()})
	}
	sort.Slice(candidates, func(i, j int) bool {
		return candidates[i].lastNs < candidates[j].lastNs
	})

	overflow := len(wsIndexRegistry) - maxOpen
	toClose := make([]*WorkspaceIndex, 0, overflow)
	for i := 0; i < len(candidates) && len(toClose) < overflow; i++ {
		delete(wsIndexRegistry, candidates[i].key)
		toClose = append(toClose, candidates[i].idx)
	}
	wsIndexRegistryMu.Unlock()

	for _, idx := range toClose {
		idx.Close()
	}
}

func wsIndexKey(dataDir, wsID string) string {
	return filepath.Clean(dataDir) + "::" + wsID
}

// GetWorkspaceIndex 取得並確保指定工作區的嵌入式 index.sqlite 可用；
// 若檔案不存在、遭外部刪除/毀損或 schema_version 過舊，會自動刪除壞檔並依 docs/*.json 與 meta.json 自癒重建。
func GetWorkspaceIndex(dataDir, wsID string) (*WorkspaceIndex, error) {
	if strings.TrimSpace(dataDir) == "" || strings.TrimSpace(wsID) == "" {
		return nil, fmt.Errorf("invalid dataDir or workspaceId")
	}
	startWorkspaceIndexSweeper()
	key := wsIndexKey(dataDir, wsID)

	wsIndexRegistryMu.Lock()
	idx, ok := wsIndexRegistry[key]
	if !ok {
		idx = &WorkspaceIndex{
			dataDir: filepath.Clean(dataDir),
			wsID:    wsID,
			dbPath:  filepath.Join(dataDir, "workspaces", wsID, "index.sqlite"),
		}
		wsIndexRegistry[key] = idx
	}
	idx.touch()
	needEvict := len(wsIndexRegistry) > wsIndexMaxOpen
	wsIndexRegistryMu.Unlock()

	if needEvict {
		evictLRUWorkspaceIndexesIfNeeded(key)
	}

	if err := idx.ensureReady(); err != nil {
		return nil, err
	}
	idx.touch()
	return idx, nil
}

// CloseWorkspaceIndex 關閉並移出指定工作區的索引快取（供測試清理或工作區移除使用）
func CloseWorkspaceIndex(dataDir, wsID string) {
	key := wsIndexKey(dataDir, wsID)
	wsIndexRegistryMu.Lock()
	idx, ok := wsIndexRegistry[key]
	if ok {
		delete(wsIndexRegistry, key)
	}
	wsIndexRegistryMu.Unlock()

	if ok && idx != nil {
		idx.Close()
	}
}

// CloseAllWorkspaceIndexes 優雅關閉所有已開啟的 SQLite 連線
func CloseAllWorkspaceIndexes() {
	wsIndexRegistryMu.Lock()
	all := make([]*WorkspaceIndex, 0, len(wsIndexRegistry))
	for k, idx := range wsIndexRegistry {
		all = append(all, idx)
		delete(wsIndexRegistry, k)
	}
	wsIndexRegistryMu.Unlock()

	for _, idx := range all {
		idx.Close()
	}
}

// Close 關閉底層 SQLite 連線
func (idx *WorkspaceIndex) Close() {
	idx.mu.Lock()
	defer idx.mu.Unlock()
	if idx.db != nil {
		_ = idx.db.Close()
		idx.db = nil
		idx.fileInfo = nil
		idx.lastKnownSize = 0
		idx.fts5Available = false
		idx.v3Indexed = false
	}
}

func (idx *WorkspaceIndex) closeConnectionIfIdle(now time.Time, idleTTL time.Duration) bool {
	idx.mu.Lock()
	defer idx.mu.Unlock()
	if idx.db == nil {
		return false
	}
	lastNs := idx.lastAccessNs.Load()
	if lastNs > 0 && now.Sub(time.Unix(0, lastNs)) < idleTTL {
		return false
	}
	_ = idx.db.Close()
	idx.db = nil
	idx.fileInfo = nil
	idx.lastKnownSize = 0
	idx.fts5Available = false
	idx.v3Indexed = false
	return true
}

func hasValidSQLiteHeader(path string) bool {
	f, err := os.Open(path)
	if err != nil {
		return false
	}
	defer f.Close()
	var header [16]byte
	n, err := f.Read(header[:])
	if err != nil || n < len(sqliteMagicHeader) {
		return false
	}
	return bytes.Equal(header[:len(sqliteMagicHeader)], sqliteMagicHeader)
}

func isSQLiteRecoverableErr(err error) bool {
	if err == nil {
		return false
	}
	msg := strings.ToLower(err.Error())
	return strings.Contains(msg, "not a database") ||
		strings.Contains(msg, "malformed") ||
		strings.Contains(msg, "corrupt") ||
		strings.Contains(msg, "no such table") ||
		strings.Contains(msg, "file is encrypted") ||
		strings.Contains(msg, "disk i/o error")
}

func removeSQLiteFiles(dbPath string) {
	_ = os.Remove(dbPath)
	_ = os.Remove(dbPath + "-wal")
	_ = os.Remove(dbPath + "-shm")
	_ = os.Remove(dbPath + "-journal")
}

func (idx *WorkspaceIndex) ensureReady() error {
	idx.mu.Lock()
	defer idx.mu.Unlock()
	return idx.ensureReadyLocked()
}

func (idx *WorkspaceIndex) ensureReadyLocked() error {
	// 若已有快取連線，僅以單次 os.Stat 檢查底層檔案 inode 與尺寸（免除熱路徑重複 os.Open(16B)/Read/Close）
	if idx.db != nil {
		fi, statErr := os.Stat(idx.dbPath)
		if statErr == nil && idx.fileInfo != nil && os.SameFile(fi, idx.fileInfo) {
			sz := fi.Size()
			if sz >= int64(len(sqliteMagicHeader)) {
				if idx.lastKnownSize == 0 || sz >= idx.lastKnownSize {
					if sz > idx.lastKnownSize {
						idx.lastKnownSize = sz
					}
					return nil
				}
				// 檔案尺寸縮小（可能為外部原地覆寫短垃圾檔），補做 16B 標頭檢查
				if hasValidSQLiteHeader(idx.dbPath) {
					idx.lastKnownSize = sz
					return nil
				}
			}
		}
		_ = idx.db.Close()
		idx.db = nil
		idx.fileInfo = nil
		idx.lastKnownSize = 0
		idx.fts5Available = false
		idx.v3Indexed = false
	}

	return idx.openOrRebuildLocked()
}

func (idx *WorkspaceIndex) reopenSelfHealLocked() error {
	if idx.db != nil {
		_ = idx.db.Close()
		idx.db = nil
		idx.fileInfo = nil
		idx.lastKnownSize = 0
		idx.fts5Available = false
		idx.v3Indexed = false
	}
	removeSQLiteFiles(idx.dbPath)
	return idx.openOrRebuildLocked()
}

func (idx *WorkspaceIndex) openOrRebuildLocked() error {
	wsDir := filepath.Dir(idx.dbPath)
	if err := os.MkdirAll(wsDir, 0755); err != nil {
		return fmt.Errorf("create workspace dir failed: %w", err)
	}

	needRebuild := false
	if _, err := os.Stat(idx.dbPath); os.IsNotExist(err) {
		needRebuild = true
	} else if !hasValidSQLiteHeader(idx.dbPath) {
		log.Printf("[SQLiteIndex] 偵測到 %s 標頭損壞，將刪除並自動自癒重建", idx.dbPath)
		removeSQLiteFiles(idx.dbPath)
		needRebuild = true
	}

	if !needRebuild {
		db, err := openSQLiteDB(idx.dbPath)
		if err != nil {
			log.Printf("[SQLiteIndex] 開啟 %s 失敗 (%v)，將刪除並自動自癒重建", idx.dbPath, err)
			removeSQLiteFiles(idx.dbPath)
			needRebuild = true
		} else {
			healthy, schemaVer, reason := checkSQLiteHealth(db)
			if !healthy {
				log.Printf("[SQLiteIndex] %s 健康檢查未通過 (%s)，將刪除並自動自癒重建", idx.dbPath, reason)
				_ = db.Close()
				removeSQLiteFiles(idx.dbPath)
				needRebuild = true
			} else {
				if err := ensureOptionalSQLiteTables(db); err != nil {
					log.Printf("[SQLiteIndex] %s 補齊擴充表失敗 (%v)，將刪除並自動自癒重建", idx.dbPath, err)
					_ = db.Close()
					removeSQLiteFiles(idx.dbPath)
					needRebuild = true
				} else {
					ftsReady := ensureFTS5Table(db)
					idx.db = db
					idx.fts5Available = ftsReady
					idx.v3Indexed = true
					if fi, statErr := os.Stat(idx.dbPath); statErr == nil {
						idx.fileInfo = fi
						idx.lastKnownSize = fi.Size()
					}
					if schemaVer < CurrentIndexSchemaVersion {
						if migErr := idx.migrateV2ToV3Locked(); migErr != nil {
							log.Printf("[SQLiteIndex] %s 原地升級 v%d->v%d 失敗 (%v)，改走完整自癒重建", idx.dbPath, schemaVer, CurrentIndexSchemaVersion, migErr)
							_ = db.Close()
							idx.db = nil
							idx.fileInfo = nil
							idx.lastKnownSize = 0
							idx.fts5Available = false
							idx.v3Indexed = false
							removeSQLiteFiles(idx.dbPath)
							needRebuild = true
						}
					}
					if !needRebuild {
						_ = idx.hydrateUserRemindersFromDiskIfEmptyLocked()
						return nil
					}
				}
			}
		}
	}

	// 建立全新資料庫並從磁碟 docs/*.json 與 meta.json 自癒重建
	removeSQLiteFiles(idx.dbPath)
	db, err := openSQLiteDB(idx.dbPath)
	if err != nil {
		return fmt.Errorf("open fresh sqlite failed: %w", err)
	}
	ftsReady, err := initSQLiteSchema(db)
	if err != nil {
		_ = db.Close()
		removeSQLiteFiles(idx.dbPath)
		return fmt.Errorf("init sqlite schema failed: %w", err)
	}
	idx.db = db
	idx.fts5Available = ftsReady
	idx.v3Indexed = true
	if fi, statErr := os.Stat(idx.dbPath); statErr == nil {
		idx.fileInfo = fi
		idx.lastKnownSize = fi.Size()
	}

	if err := idx.rebuildFromDiskLocked(); err != nil {
		log.Printf("[SQLiteIndex] 重建工作區 %s 索引時發生警告: %v", idx.wsID, err)
	}
	if fi, statErr := os.Stat(idx.dbPath); statErr == nil {
		idx.fileInfo = fi
		idx.lastKnownSize = fi.Size()
	}
	return nil
}

func openSQLiteDB(dbPath string) (*sql.DB, error) {
	db, err := sql.Open("sqlite", dbPath)
	if err != nil {
		return nil, err
	}
	// 每工作區單連線序列化存取，搭配 WAL 與 busy_timeout 徹底避免 SQLITE_BUSY 與競態
	db.SetMaxOpenConns(1)
	db.SetMaxIdleConns(1)

	pragmas := []string{
		"PRAGMA journal_mode = WAL;",
		"PRAGMA synchronous = NORMAL;",
		"PRAGMA busy_timeout = 5000;",
		"PRAGMA temp_store = MEMORY;",
		"PRAGMA cache_size = -8000;",
		"PRAGMA mmap_size = 33554432;",
		"PRAGMA journal_size_limit = 67108864;",
	}
	for _, p := range pragmas {
		if _, err := db.Exec(p); err != nil {
			_ = db.Close()
			return nil, fmt.Errorf("exec %s failed: %w", p, err)
		}
	}
	return db, nil
}

func checkSQLiteHealth(db *sql.DB) (bool, int, string) {
	var checkRes string
	if err := db.QueryRow("PRAGMA quick_check;").Scan(&checkRes); err != nil {
		return false, 0, fmt.Sprintf("quick_check error: %v", err)
	}
	if strings.ToLower(strings.TrimSpace(checkRes)) != "ok" {
		return false, 0, fmt.Sprintf("quick_check=%s", checkRes)
	}

	var verStr string
	if err := db.QueryRow("SELECT value FROM schema_meta WHERE key = 'schema_version';").Scan(&verStr); err != nil {
		return false, 0, fmt.Sprintf("missing schema_version: %v", err)
	}
	ver, err := strconv.Atoi(strings.TrimSpace(verStr))
	if err != nil || ver < 2 || ver > CurrentIndexSchemaVersion {
		return false, ver, fmt.Sprintf("schema_version mismatch: got=%q want=%d", verStr, CurrentIndexSchemaVersion)
	}

	// 驗證核心資料表皆存在
	requiredTables := []string{"tasks_idx", "daily_notes_idx", "date_mentions_idx", "notifications", "notification_reads", "doc_graph_meta"}
	if ver >= 3 {
		requiredTables = append(requiredTables, "sub_doc_refs", "doc_attachments_idx")
	}
	for _, tbl := range requiredTables {
		var name string
		if err := db.QueryRow("SELECT name FROM sqlite_master WHERE type='table' AND name=?;", tbl).Scan(&name); err != nil || name != tbl {
			return false, ver, fmt.Sprintf("missing table %s", tbl)
		}
	}
	return true, ver, ""
}

func ensureFTS5Table(db *sql.DB) bool {
	_, err := db.Exec(`CREATE VIRTUAL TABLE IF NOT EXISTS docs_fts USING fts5(
		doc_id UNINDEXED,
		title,
		content,
		tags,
		tokenize='trigram'
	);`)
	if err != nil {
		log.Printf("[SQLiteIndex] 建立 docs_fts FTS5 虛擬表失敗，將降級為呼叫端掃描: %v", err)
		return false
	}
	return true
}

func initSQLiteSchema(db *sql.DB) (bool, error) {
	stmts := []string{
		`CREATE TABLE IF NOT EXISTS schema_meta (
			key   TEXT PRIMARY KEY,
			value TEXT NOT NULL
		);`,
		`CREATE TABLE IF NOT EXISTS tasks_idx (
			task_key       TEXT PRIMARY KEY,
			doc_id         TEXT NOT NULL,
			block_id       TEXT NOT NULL,
			is_standalone  INTEGER NOT NULL,
			doc_title      TEXT NOT NULL,
			content        TEXT NOT NULL,
			status         TEXT NOT NULL,
			scheduled_iso  TEXT NOT NULL DEFAULT '',
			due_iso        TEXT NOT NULL DEFAULT '',
			reminder_at    INTEGER NOT NULL DEFAULT 0,
			reminded_at    INTEGER NOT NULL DEFAULT 0,
			category       TEXT NOT NULL DEFAULT '',
			flag           INTEGER NOT NULL DEFAULT 0,
			source_doc_id  TEXT NOT NULL DEFAULT '',
			owner_email    TEXT NOT NULL DEFAULT '',
			updated_at     INTEGER NOT NULL
		);`,
		`CREATE INDEX IF NOT EXISTS idx_tasks_sched ON tasks_idx(scheduled_iso, status);`,
		`CREATE INDEX IF NOT EXISTS idx_tasks_due ON tasks_idx(due_iso, status);`,
		`CREATE INDEX IF NOT EXISTS idx_tasks_rem ON tasks_idx(reminder_at, reminded_at);`,
		`CREATE INDEX IF NOT EXISTS idx_tasks_doc ON tasks_idx(doc_id);`,
		`CREATE INDEX IF NOT EXISTS idx_tasks_status_updated ON tasks_idx(status, updated_at DESC, task_key ASC);`,
		`CREATE INDEX IF NOT EXISTS idx_tasks_updated ON tasks_idx(updated_at DESC, task_key ASC);`,
		`CREATE INDEX IF NOT EXISTS idx_tasks_owner_status ON tasks_idx(owner_email, status);`,
		`CREATE TABLE IF NOT EXISTS daily_notes_idx (
			daily_date TEXT PRIMARY KEY,
			doc_id     TEXT NOT NULL UNIQUE,
			title      TEXT NOT NULL,
			updated_at INTEGER NOT NULL
		);`,
		`CREATE TABLE IF NOT EXISTS date_mentions_idx (
			target_date   TEXT NOT NULL,
			source_doc_id TEXT NOT NULL,
			block_id      TEXT NOT NULL,
			snippet       TEXT NOT NULL,
			PRIMARY KEY (target_date, source_doc_id, block_id)
		);`,
		`CREATE TABLE IF NOT EXISTS notifications (
			id         TEXT PRIMARY KEY,
			user_email TEXT NOT NULL,
			kind       TEXT NOT NULL,
			doc_id     TEXT NOT NULL DEFAULT '',
			block_id   TEXT NOT NULL DEFAULT '',
			actor      TEXT NOT NULL DEFAULT '',
			payload    TEXT NOT NULL,
			read_at    INTEGER NOT NULL DEFAULT 0,
			created_at INTEGER NOT NULL
		);`,
		`CREATE INDEX IF NOT EXISTS idx_notif_user_read ON notifications(user_email, read_at, created_at);`,
		`CREATE INDEX IF NOT EXISTS idx_notif_kind_doc ON notifications(kind, doc_id);`,
		`CREATE INDEX IF NOT EXISTS idx_notif_created ON notifications(created_at DESC, id ASC);`,
		`CREATE TABLE IF NOT EXISTS notification_reads (
			notification_id TEXT NOT NULL,
			user_email      TEXT NOT NULL,
			read_at         INTEGER NOT NULL,
			PRIMARY KEY (notification_id, user_email)
		);`,
		`CREATE INDEX IF NOT EXISTS idx_notif_reads_user ON notification_reads(user_email, notification_id);`,
		`CREATE TABLE IF NOT EXISTS doc_graph_meta (
			doc_id           TEXT PRIMARY KEY,
			is_task          INTEGER NOT NULL DEFAULT 0,
			is_sub_doc       INTEGER NOT NULL DEFAULT 0,
			parent_doc_id    TEXT NOT NULL DEFAULT '',
			deleted_at       INTEGER NOT NULL DEFAULT 0,
			sub_doc_ids_json TEXT NOT NULL DEFAULT '[]',
			updated_at       INTEGER NOT NULL DEFAULT 0
		);`,
		`CREATE INDEX IF NOT EXISTS idx_doc_graph_deleted ON doc_graph_meta(deleted_at, is_sub_doc, parent_doc_id);`,
	}
	for _, stmt := range stmts {
		if _, err := db.Exec(stmt); err != nil {
			return false, err
		}
	}
	if err := ensureOptionalSQLiteTables(db); err != nil {
		return false, err
	}
	ftsReady := ensureFTS5Table(db)
	_, err := db.Exec(
		`INSERT OR REPLACE INTO schema_meta(key, value) VALUES('schema_version', ?);`,
		strconv.Itoa(CurrentIndexSchemaVersion),
	)
	return ftsReady, err
}

func ensureOptionalSQLiteTables(db *sql.DB) error {
	optionalStmts := []string{
		`CREATE INDEX IF NOT EXISTS idx_tasks_status_updated ON tasks_idx(status, updated_at DESC, task_key ASC);`,
		`CREATE INDEX IF NOT EXISTS idx_tasks_updated ON tasks_idx(updated_at DESC, task_key ASC);`,
		`CREATE INDEX IF NOT EXISTS idx_tasks_owner_status ON tasks_idx(owner_email, status);`,
		`CREATE INDEX IF NOT EXISTS idx_notif_kind_doc ON notifications(kind, doc_id);`,
		`CREATE INDEX IF NOT EXISTS idx_notif_created ON notifications(created_at DESC, id ASC);`,
		`CREATE INDEX IF NOT EXISTS idx_doc_graph_deleted ON doc_graph_meta(deleted_at, is_sub_doc, parent_doc_id);`,
		`CREATE TABLE IF NOT EXISTS sub_doc_refs (
			sub_doc_id    TEXT NOT NULL,
			parent_doc_id TEXT NOT NULL,
			PRIMARY KEY (sub_doc_id, parent_doc_id)
		);`,
		`CREATE INDEX IF NOT EXISTS idx_sub_doc_refs_sub ON sub_doc_refs(sub_doc_id);`,
		`CREATE INDEX IF NOT EXISTS idx_sub_doc_refs_parent ON sub_doc_refs(parent_doc_id);`,
		`CREATE TABLE IF NOT EXISTS doc_attachments_idx (
			att_id TEXT NOT NULL,
			doc_id TEXT NOT NULL,
			PRIMARY KEY (att_id, doc_id)
		);`,
		`CREATE INDEX IF NOT EXISTS idx_doc_attachments_doc ON doc_attachments_idx(doc_id);`,
		`CREATE INDEX IF NOT EXISTS idx_doc_attachments_att ON doc_attachments_idx(att_id);`,
		`CREATE TABLE IF NOT EXISTS block_reminders_idx (
			reminder_key TEXT PRIMARY KEY,
			doc_id       TEXT NOT NULL,
			block_id     TEXT NOT NULL,
			doc_title    TEXT NOT NULL,
			label        TEXT NOT NULL,
			reminder_at  INTEGER NOT NULL DEFAULT 0,
			reminded_at  INTEGER NOT NULL DEFAULT 0,
			owner_email  TEXT NOT NULL DEFAULT '',
			updated_at   INTEGER NOT NULL DEFAULT 0
		);`,
		`CREATE INDEX IF NOT EXISTS idx_block_rem_due ON block_reminders_idx(reminder_at, reminded_at);`,
		`CREATE INDEX IF NOT EXISTS idx_block_rem_doc ON block_reminders_idx(doc_id);`,
		`CREATE TABLE IF NOT EXISTS user_reminders (
			id          TEXT PRIMARY KEY,
			title       TEXT NOT NULL,
			preset      TEXT NOT NULL DEFAULT 'later',
			reminder_at INTEGER NOT NULL DEFAULT 0,
			reminded_at INTEGER NOT NULL DEFAULT 0,
			resolved_at INTEGER NOT NULL DEFAULT 0,
			doc_id      TEXT NOT NULL DEFAULT '',
			block_id    TEXT NOT NULL DEFAULT '',
			doc_title   TEXT NOT NULL DEFAULT '',
			owner_email TEXT NOT NULL DEFAULT '',
			created_at  INTEGER NOT NULL DEFAULT 0,
			updated_at  INTEGER NOT NULL DEFAULT 0
		);`,
		`CREATE INDEX IF NOT EXISTS idx_user_rem_owner ON user_reminders(owner_email, resolved_at, reminder_at);`,
		`CREATE INDEX IF NOT EXISTS idx_user_rem_due ON user_reminders(resolved_at, reminder_at, reminded_at);`,
	}
	for _, stmt := range optionalStmts {
		if _, err := db.Exec(stmt); err != nil {
			return err
		}
	}
	return nil
}

func (idx *WorkspaceIndex) remindersFilePath() string {
	return filepath.Join(filepath.Dir(idx.dbPath), "reminders.json")
}

func (idx *WorkspaceIndex) hydrateUserRemindersFromDiskIfEmptyLocked() error {
	if idx.db == nil {
		return nil
	}
	var count int
	if err := idx.db.QueryRow(`SELECT COUNT(*) FROM user_reminders;`).Scan(&count); err != nil || count > 0 {
		return err
	}
	var diskReminders []model.ReminderItem
	if err := ReadJSON(idx.remindersFilePath(), &diskReminders); err != nil || len(diskReminders) == 0 {
		return nil
	}
	tx, err := idx.db.Begin()
	if err != nil {
		return err
	}
	for _, r := range diskReminders {
		if strings.TrimSpace(r.ID) == "" || strings.TrimSpace(r.Title) == "" {
			continue
		}
		if _, err := tx.Exec(
			`INSERT OR REPLACE INTO user_reminders(
				id, title, preset, reminder_at, reminded_at, resolved_at, doc_id, block_id, doc_title, owner_email, created_at, updated_at
			) VALUES(?, ?, ?, ?, ?, ?, ?, ?, ?, ?, ?, ?);`,
			r.ID, r.Title, r.Preset, r.ReminderAt, r.RemindedAt, r.ResolvedAt,
			r.DocID, r.BlockID, r.DocTitle, strings.ToLower(strings.TrimSpace(r.OwnerEmail)), r.CreatedAt, r.UpdatedAt,
		); err != nil {
			_ = tx.Rollback()
			return err
		}
	}
	return tx.Commit()
}

func (idx *WorkspaceIndex) persistUserRemindersLocked() error {
	if idx.db == nil {
		return nil
	}
	rows, err := idx.db.Query(
		`SELECT id, title, preset, reminder_at, reminded_at, resolved_at, doc_id, block_id, doc_title, owner_email, created_at, updated_at
		 FROM user_reminders
		 ORDER BY created_at DESC, id ASC;`,
	)
	if err != nil {
		return err
	}
	defer rows.Close()

	list := make([]model.ReminderItem, 0)
	for rows.Next() {
		var r model.ReminderItem
		if scanErr := rows.Scan(
			&r.ID, &r.Title, &r.Preset, &r.ReminderAt, &r.RemindedAt, &r.ResolvedAt,
			&r.DocID, &r.BlockID, &r.DocTitle, &r.OwnerEmail, &r.CreatedAt, &r.UpdatedAt,
		); scanErr != nil {
			return scanErr
		}
		r.Source = "custom"
		list = append(list, r)
	}
	if err := rows.Err(); err != nil {
		return err
	}
	return WriteJSONAtomic(idx.remindersFilePath(), list)
}

func (idx *WorkspaceIndex) migrateV2ToV3Locked() error {
	wsDir := filepath.Join(idx.dataDir, "workspaces", idx.wsID)
	metaPath := filepath.Join(wsDir, "meta.json")
	var meta model.WorkspaceMeta
	hasMeta := ReadJSON(metaPath, &meta) == nil

	tx, err := idx.db.Begin()
	if err != nil {
		return err
	}
	defer func() {
		if err != nil {
			_ = tx.Rollback()
		}
	}()

	for _, table := range []string{"sub_doc_refs", "doc_attachments_idx"} {
		if _, err = tx.Exec("DELETE FROM " + table); err != nil {
			return err
		}
	}
	if idx.fts5Available {
		if _, err = tx.Exec("DELETE FROM docs_fts"); err != nil {
			return err
		}
	}

	docsDir := filepath.Join(wsDir, "docs")
	entries, readDirErr := os.ReadDir(docsDir)
	if readDirErr != nil && !os.IsNotExist(readDirErr) {
		err = readDirErr
		return err
	}

	for _, e := range entries {
		if e.IsDir() || !strings.HasSuffix(e.Name(), ".json") {
			continue
		}
		docID := strings.TrimSuffix(e.Name(), ".json")
		var doc model.Document
		if readErr := ReadJSON(filepath.Join(docsDir, e.Name()), &doc); readErr != nil {
			continue
		}
		if doc.ID == "" {
			doc.ID = docID
		}
		if hasMeta && meta.DocMeta != nil {
			if summary, ok := meta.DocMeta[doc.ID]; ok {
				if doc.DeletedAt == 0 && summary.DeletedAt > 0 {
					doc.DeletedAt = summary.DeletedAt
				}
			}
		}
		if err = syncDocV3AuxiliaryIndexesTx(tx, doc, idx.fts5Available); err != nil {
			return err
		}
	}

	if _, err = tx.Exec(
		`INSERT OR REPLACE INTO schema_meta(key, value) VALUES('schema_version', ?);`,
		strconv.Itoa(CurrentIndexSchemaVersion),
	); err != nil {
		return err
	}
	if err = tx.Commit(); err != nil {
		return err
	}
	if fi, statErr := os.Stat(idx.dbPath); statErr == nil {
		idx.fileInfo = fi
		idx.lastKnownSize = fi.Size()
	}
	return nil
}

func (idx *WorkspaceIndex) rebuildFromDiskLocked() error {
	wsDir := filepath.Join(idx.dataDir, "workspaces", idx.wsID)
	metaPath := filepath.Join(wsDir, "meta.json")
	var meta model.WorkspaceMeta
	hasMeta := ReadJSON(metaPath, &meta) == nil

	docsDir := filepath.Join(wsDir, "docs")
	entries, err := os.ReadDir(docsDir)
	if err != nil {
		if os.IsNotExist(err) {
			return nil
		}
		return err
	}

	tx, err := idx.db.Begin()
	if err != nil {
		return err
	}
	defer func() {
		if err != nil {
			_ = tx.Rollback()
		}
	}()

	for _, table := range []string{"tasks_idx", "daily_notes_idx", "date_mentions_idx", "doc_graph_meta", "block_reminders_idx", "sub_doc_refs", "doc_attachments_idx"} {
		if _, err = tx.Exec("DELETE FROM " + table); err != nil {
			return err
		}
	}
	if idx.fts5Available {
		if _, err = tx.Exec("DELETE FROM docs_fts"); err != nil {
			return err
		}
	}

	wsOwner := strings.ToLower(strings.TrimSpace(meta.OwnerEmail))
	for _, e := range entries {
		if e.IsDir() || !strings.HasSuffix(e.Name(), ".json") {
			continue
		}
		docID := strings.TrimSuffix(e.Name(), ".json")
		var doc model.Document
		if readErr := ReadJSON(filepath.Join(docsDir, e.Name()), &doc); readErr != nil {
			continue
		}
		if doc.ID == "" {
			doc.ID = docID
		}
		if hasMeta && meta.DocMeta != nil {
			if summary, ok := meta.DocMeta[doc.ID]; ok {
				if doc.DeletedAt == 0 && summary.DeletedAt > 0 {
					doc.DeletedAt = summary.DeletedAt
				}
				if !doc.IsTask && summary.IsTask {
					doc.IsTask = true
				}
				if !doc.IsSubDoc && summary.IsSubDoc {
					doc.IsSubDoc = true
				}
				if strings.TrimSpace(doc.ParentDocID) == "" && strings.TrimSpace(summary.ParentDocID) != "" {
					doc.ParentDocID = summary.ParentDocID
				}
			}
		}
		if err = upsertDocTx(tx, doc, wsOwner, idx.fts5Available); err != nil {
			return err
		}
	}

	if err = tx.Commit(); err != nil {
		return err
	}
	_, _ = idx.db.Exec(`INSERT OR REPLACE INTO schema_meta(key, value) VALUES('comments_backfilled_v1', '1');`)
	_ = idx.hydrateUserRemindersFromDiskIfEmptyLocked()
	return nil
}

// RebuildFromDisk 強制依磁碟 docs/*.json 與 meta.json 重建索引（供維護或測試呼叫）
func (idx *WorkspaceIndex) RebuildFromDisk() error {
	idx.touch()
	idx.mu.Lock()
	defer idx.mu.Unlock()
	if err := idx.ensureReadyLocked(); err != nil {
		return err
	}
	return idx.rebuildFromDiskLocked()
}

// NormalizeTaskStatus 正規化任務狀態字串
func NormalizeTaskStatus(raw string, checked, canceled bool) string {
	switch strings.ToLower(strings.TrimSpace(raw)) {
	case "todo", "in_progress", "done", "canceled":
		return strings.ToLower(strings.TrimSpace(raw))
	}
	if canceled {
		return "canceled"
	}
	if checked {
		return "done"
	}
	return "todo"
}

func extractMetaString(meta map[string]interface{}, keys ...string) string {
	if meta == nil {
		return ""
	}
	for _, k := range keys {
		if v, ok := meta[k].(string); ok && strings.TrimSpace(v) != "" {
			return strings.TrimSpace(v)
		}
	}
	return ""
}

func extractMetaBool(meta map[string]interface{}, keys ...string) bool {
	if meta == nil {
		return false
	}
	for _, k := range keys {
		if v, ok := meta[k].(bool); ok {
			return v
		}
	}
	return false
}

func extractMetaInt64(meta map[string]interface{}, keys ...string) int64 {
	if meta == nil {
		return 0
	}
	for _, k := range keys {
		raw, ok := meta[k]
		if !ok || raw == nil {
			continue
		}
		switch v := raw.(type) {
		case float64:
			if v > 0 {
				return int64(v)
			}
		case int64:
			if v > 0 {
				return v
			}
		case int:
			if v > 0 {
				return int64(v)
			}
		case json.Number:
			if n, err := v.Int64(); err == nil && n > 0 {
				return n
			}
		case string:
			if n, err := strconv.ParseInt(strings.TrimSpace(v), 10, 64); err == nil && n > 0 {
				return n
			}
		}
	}
	return 0
}

func extractSubDocIDsFromBlocks(doc model.Document) []string {
	seen := make(map[string]bool)
	var ids []string
	for _, blk := range doc.Blocks {
		if blk.Meta == nil {
			continue
		}
		grp, _ := blk.Meta["group"].(string)
		if blk.Type != "card" && blk.Type != "page" && blk.Type != "todo" && grp != "card" && grp != "page" {
			continue
		}
		subID, _ := blk.Meta["subDocId"].(string)
		subID = strings.TrimSpace(subID)
		if subID == "" {
			if altID, ok := blk.Meta["childDocId"].(string); ok {
				subID = strings.TrimSpace(altID)
			}
		}
		if subID == "" || subID == doc.ID || strings.ContainsAny(subID, "/\\:") || strings.Contains(subID, "..") || seen[subID] {
			continue
		}
		seen[subID] = true
		ids = append(ids, subID)
	}
	return ids
}

func isSafeIndexAttachmentID(id string) bool {
	if !strings.HasPrefix(id, "att-") {
		return false
	}
	hexPart := id[len("att-"):]
	if len(hexPart) < 8 || len(hexPart) > 64 {
		return false
	}
	for i := 0; i < len(hexPart); i++ {
		c := hexPart[i]
		isHex := (c >= '0' && c <= '9') || (c >= 'a' && c <= 'f') || (c >= 'A' && c <= 'F')
		if !isHex {
			return false
		}
	}
	return true
}

func collectIndexAttachmentIDsFromAny(v interface{}, seen map[string]struct{}) {
	switch val := v.(type) {
	case string:
		if !strings.Contains(val, "att-") {
			return
		}
		for _, m := range sqliteAttachmentIDPattern.FindAllString(val, -1) {
			if isSafeIndexAttachmentID(m) {
				seen[m] = struct{}{}
			}
		}
	case map[string]interface{}:
		for _, item := range val {
			collectIndexAttachmentIDsFromAny(item, seen)
		}
	case []interface{}:
		for _, item := range val {
			collectIndexAttachmentIDsFromAny(item, seen)
		}
	}
}

func extractDocAttachmentIDsForIndex(doc model.Document) []string {
	seen := make(map[string]struct{})
	collectIndexAttachmentIDsFromAny(doc.CoverImage, seen)
	collectIndexAttachmentIDsFromAny(doc.CoverURL, seen)
	for _, blk := range doc.Blocks {
		collectIndexAttachmentIDsFromAny(blk.Content, seen)
		if blk.Meta != nil {
			collectIndexAttachmentIDsFromAny(blk.Meta, seen)
		}
	}
	if len(seen) == 0 {
		return nil
	}
	out := make([]string, 0, len(seen))
	for id := range seen {
		out = append(out, id)
	}
	return out
}

func appendKanbanTextToBuilder(b *strings.Builder, blk model.Block) {
	if blk.Meta != nil {
		if t, ok := blk.Meta["title"].(string); ok && strings.TrimSpace(t) != "" {
			b.WriteString(strings.TrimSpace(t))
			b.WriteByte('\n')
		}
		if rawCols, ok := blk.Meta["columns"].([]interface{}); ok {
			for _, rawCol := range rawCols {
				colMap, ok := rawCol.(map[string]interface{})
				if !ok {
					continue
				}
				if colTitle, ok := colMap["title"].(string); ok && strings.TrimSpace(colTitle) != "" {
					b.WriteString(strings.TrimSpace(colTitle))
					b.WriteByte(' ')
				}
				if rawCards, ok := colMap["cards"].([]interface{}); ok {
					for _, rawCard := range rawCards {
						cardMap, ok := rawCard.(map[string]interface{})
						if !ok {
							continue
						}
						if ct, ok := cardMap["title"].(string); ok && strings.TrimSpace(ct) != "" {
							b.WriteString(strings.TrimSpace(ct))
							b.WriteByte(' ')
						}
						if tag, ok := cardMap["tag"].(string); ok && strings.TrimSpace(tag) != "" {
							b.WriteString(strings.TrimPrefix(strings.TrimSpace(tag), "#"))
							b.WriteByte(' ')
						}
						if desc, ok := cardMap["description"].(string); ok && strings.TrimSpace(desc) != "" {
							b.WriteString(strings.TrimSpace(desc))
							b.WriteByte('\n')
						}
					}
				}
			}
		}
	}
	if strings.TrimSpace(blk.Content) != "" {
		b.WriteString(strings.TrimSpace(blk.Content))
		b.WriteByte('\n')
	}
}

func extractDocFTSText(doc model.Document) (title, content, tags string) {
	title = strings.TrimSpace(doc.Title)

	if len(doc.Tags) > 0 {
		var tb strings.Builder
		for i, tag := range doc.Tags {
			clean := strings.TrimSpace(strings.TrimPrefix(strings.TrimSpace(tag), "#"))
			if clean == "" {
				continue
			}
			if i > 0 && tb.Len() > 0 {
				tb.WriteByte(' ')
			}
			tb.WriteString(clean)
		}
		tags = tb.String()
	}

	if len(doc.Blocks) == 0 {
		return title, "", tags
	}
	var cb strings.Builder
	for _, blk := range doc.Blocks {
		switch blk.Type {
		case "kanban":
			appendKanbanTextToBuilder(&cb, blk)
		case "link":
			if blk.Meta != nil {
				if t, ok := blk.Meta["linkTitle"].(string); ok && strings.TrimSpace(t) != "" {
					cb.WriteString(strings.TrimSpace(t))
					cb.WriteByte(' ')
				}
				if d, ok := blk.Meta["linkDescription"].(string); ok && strings.TrimSpace(d) != "" {
					cb.WriteString(strings.TrimSpace(d))
					cb.WriteByte(' ')
				}
				if u, ok := blk.Meta["url"].(string); ok && strings.TrimSpace(u) != "" {
					cb.WriteString(strings.TrimSpace(u))
					cb.WriteByte('\n')
				}
			}
			if strings.TrimSpace(blk.Content) != "" {
				cb.WriteString(strings.TrimSpace(blk.Content))
				cb.WriteByte('\n')
			}
		default:
			if strings.TrimSpace(blk.Content) != "" {
				cb.WriteString(blk.Content)
				cb.WriteByte('\n')
			}
		}
	}
	return title, strings.TrimSpace(cb.String()), tags
}

func syncDocV3AuxiliaryIndexesTx(tx *sql.Tx, doc model.Document, fts5Available bool) error {
	// 1. 維護附件反查表（含軟刪文件，避免垃圾桶檔案還原時附件遭誤清；僅永久刪除時移除）
	if _, err := tx.Exec(`DELETE FROM doc_attachments_idx WHERE doc_id = ?;`, doc.ID); err != nil {
		return err
	}
	attIDs := extractDocAttachmentIDsForIndex(doc)
	for _, attID := range attIDs {
		if _, err := tx.Exec(
			`INSERT OR IGNORE INTO doc_attachments_idx(att_id, doc_id) VALUES(?, ?);`,
			attID, doc.ID,
		); err != nil {
			return err
		}
	}

	// 2. 維護子文件反查表（僅索引未軟刪之活躍父文件）
	if _, err := tx.Exec(`DELETE FROM sub_doc_refs WHERE parent_doc_id = ?;`, doc.ID); err != nil {
		return err
	}
	if doc.DeletedAt == 0 {
		subIDs := extractSubDocIDsFromBlocks(doc)
		for _, subID := range subIDs {
			if _, err := tx.Exec(
				`INSERT OR IGNORE INTO sub_doc_refs(sub_doc_id, parent_doc_id) VALUES(?, ?);`,
				subID, doc.ID,
			); err != nil {
				return err
			}
		}
	}

	// 3. 維護 FTS5 全文索引（僅索引未軟刪之活躍文件）
	if fts5Available {
		if _, err := tx.Exec(`DELETE FROM docs_fts WHERE doc_id = ?;`, doc.ID); err != nil {
			return err
		}
		if doc.DeletedAt == 0 {
			title, content, tags := extractDocFTSText(doc)
			if _, err := tx.Exec(
				`INSERT INTO docs_fts(doc_id, title, content, tags) VALUES(?, ?, ?, ?);`,
				doc.ID, title, content, tags,
			); err != nil {
				return err
			}
		}
	}
	return nil
}

// ExtractTasksFromDocument 從單篇文檔萃取統一任務項目（獨立任務為 __doc__，普通筆記為內嵌 todo 區塊）
func ExtractTasksFromDocument(doc model.Document, fallbackOwnerEmail string) []model.UnifiedTaskItem {
	if doc.ID == "" || doc.DeletedAt > 0 {
		return nil
	}
	baseMs := DocBaseTimestampMs(doc)
	owner := strings.ToLower(strings.TrimSpace(doc.OwnerEmail))
	if owner == "" {
		owner = strings.ToLower(strings.TrimSpace(fallbackOwnerEmail))
	}
	updatedAt := NormalizeTimestampMs(doc.UpdatedAt, baseMs)
	title := strings.TrimSpace(doc.Title)
	if title == "" {
		title = "未命名文件"
	}

	if doc.IsTask {
		status := NormalizeTaskStatus(doc.TaskStatus, doc.TaskChecked, doc.TaskCanceled)
		schedISO := ResolveDeterministicISO(doc.TaskScheduledISO, baseMs)
		if schedISO == "" {
			schedISO = ResolveDeterministicISO(doc.TaskSchedule, baseMs)
		}
		dueISO := ResolveDeterministicISO(doc.TaskDueISO, baseMs)
		if dueISO == "" {
			dueISO = ResolveDeterministicISO(doc.TaskDueDate, baseMs)
		}
		remAt := doc.TaskReminderAt
		if remAt > 0 {
			remAt = NormalizeTimestampMs(remAt, 0)
		} else if strings.TrimSpace(doc.TaskReminder) != "" {
			remAt = ParseReminderTimestampMs(doc.TaskReminder)
		}
		content := title
		if content == "未命名文件" {
			for _, blk := range doc.Blocks {
				if c := strings.TrimSpace(blk.Content); c != "" {
					content = c
					break
				}
			}
		}
		return []model.UnifiedTaskItem{
			{
				TaskKey:      doc.ID + "::" + StandaloneTaskBlockID,
				DocID:        doc.ID,
				BlockID:      StandaloneTaskBlockID,
				IsStandalone: true,
				DocTitle:     title,
				Content:      content,
				Status:       status,
				ScheduledISO: schedISO,
				DueISO:       dueISO,
				ReminderAt:   remAt,
				Flag:         doc.TaskFlag,
				Category:     strings.TrimSpace(doc.TaskCategory),
				SourceDocID:  strings.TrimSpace(doc.SourceDocID),
				OwnerEmail:   owner,
				UpdatedAt:    updatedAt,
			},
		}
	}

	var tasks []model.UnifiedTaskItem
	seenBlocks := make(map[string]bool)
	for _, blk := range doc.Blocks {
		if blk.Type != "todo" || strings.TrimSpace(blk.ID) == "" || seenBlocks[blk.ID] {
			continue
		}
		content := strings.TrimSpace(blk.Content)
		schedISO := ResolveDeterministicISO(extractMetaString(blk.Meta, "taskScheduledIso", "scheduledIso"), baseMs)
		if schedISO == "" {
			schedISO = ResolveDeterministicISO(extractMetaString(blk.Meta, "taskSchedule", "schedule"), baseMs)
		}
		dueISO := ResolveDeterministicISO(extractMetaString(blk.Meta, "taskDueIso", "dueIso"), baseMs)
		if dueISO == "" {
			dueISO = ResolveDeterministicISO(extractMetaString(blk.Meta, "taskDueDate", "dueDate"), baseMs)
		}
		remAt := extractMetaInt64(blk.Meta, "taskReminderAt", "reminderAt")
		if remAt > 0 {
			remAt = NormalizeTimestampMs(remAt, 0)
		} else if remStr := extractMetaString(blk.Meta, "taskReminder", "reminder"); remStr != "" {
			remAt = ParseReminderTimestampMs(remStr)
		}
		flag := extractMetaBool(blk.Meta, "flag", "taskFlag")
		category := extractMetaString(blk.Meta, "category", "taskCategory")

		// 略過無文字且無任何排程/提醒/旗標的空佔位 todo 行
		if content == "" && schedISO == "" && dueISO == "" && remAt == 0 && !flag {
			continue
		}

		seenBlocks[blk.ID] = true
		checked := extractMetaBool(blk.Meta, "checked", "taskChecked")
		canceled := extractMetaBool(blk.Meta, "canceled", "taskCanceled")
		status := NormalizeTaskStatus(extractMetaString(blk.Meta, "taskStatus", "status"), checked, canceled)

		tasks = append(tasks, model.UnifiedTaskItem{
			TaskKey:      doc.ID + "::" + blk.ID,
			DocID:        doc.ID,
			BlockID:      blk.ID,
			IsStandalone: false,
			DocTitle:     title,
			Content:      content,
			Status:       status,
			ScheduledISO: schedISO,
			DueISO:       dueISO,
			ReminderAt:   remAt,
			Flag:         flag,
			Category:     category,
			SourceDocID:  doc.ID,
			OwnerEmail:   owner,
			UpdatedAt:    updatedAt,
		})
	}
	return tasks
}

type existingReminderState struct {
	reminderAt int64
	remindedAt int64
}

// CommentNotificationID 回傳文件區塊評論對應的確定性通知 ID
func CommentNotificationID(docID, blockID, commentID string) string {
	return fmt.Sprintf("cmtnotif::%s::%s::%s", docID, blockID, commentID)
}

func syncDocCommentsToNotificationsTx(tx *sql.Tx, doc model.Document, docTitle, blockOwner string) error {
	if doc.DeletedAt > 0 {
		_, _ = tx.Exec(`DELETE FROM notification_reads WHERE notification_id IN (SELECT id FROM notifications WHERE kind = 'comment' AND doc_id = ?);`, doc.ID)
		_, _ = tx.Exec(`DELETE FROM notifications WHERE kind = 'comment' AND doc_id = ?;`, doc.ID)
		return nil
	}

	type commentNotifRow struct {
		id            string
		blockID       string
		author        string
		payload       string
		initialReadAt int64
		createdAt     int64
	}

	var toUpsert []commentNotifRow
	var activeIDs map[string]struct{}
	docUpdatedAt := NormalizeTimestampMs(doc.UpdatedAt, 0)

	for _, blk := range doc.Blocks {
		if strings.TrimSpace(blk.ID) == "" || blk.Meta == nil {
			continue
		}
		rawComments, ok := blk.Meta["comments"]
		if !ok || rawComments == nil {
			continue
		}
		arr, ok := rawComments.([]interface{})
		if !ok || len(arr) == 0 {
			continue
		}
		for _, entry := range arr {
			m, ok := entry.(map[string]interface{})
			if !ok {
				continue
			}
			cmtID := extractMetaString(m, "id")
			content := extractMetaString(m, "content")
			if cmtID == "" || content == "" {
				continue
			}
			quote := extractMetaString(m, "quote")
			author := extractMetaString(m, "author")
			if author == "" {
				author = "使用者"
			}
			createdAt := extractMetaInt64(m, "createdAt")
			if createdAt <= 0 {
				createdAt = docUpdatedAt
			}
			if createdAt <= 0 {
				createdAt = 1
			}
			resolvedAt := extractMetaInt64(m, "resolvedAt")

			notifID := CommentNotificationID(doc.ID, blk.ID, cmtID)
			if activeIDs == nil {
				activeIDs = make(map[string]struct{})
			}
			activeIDs[notifID] = struct{}{}

			payloadObj := map[string]interface{}{
				"commentId":  cmtID,
				"author":     author,
				"content":    content,
				"quote":      quote,
				"docTitle":   docTitle,
				"blockType":  blk.Type,
				"resolvedAt": resolvedAt,
				"title":      fmt.Sprintf("%s 發表了評論", author),
				"message":    content,
			}
			payloadBytes, _ := json.Marshal(payloadObj)
			initialReadAt := int64(0)
			if resolvedAt > 0 {
				initialReadAt = resolvedAt
			}
			toUpsert = append(toUpsert, commentNotifRow{
				id:            notifID,
				blockID:       blk.ID,
				author:        author,
				payload:       string(payloadBytes),
				initialReadAt: initialReadAt,
				createdAt:     createdAt,
			})
		}
	}

	// 無評論快速路徑：直接以複合索引 idx_notif_kind_doc 清理舊評論通知（零額外 SELECT）
	if len(toUpsert) == 0 {
		_, _ = tx.Exec(`DELETE FROM notification_reads WHERE notification_id IN (SELECT id FROM notifications WHERE kind = 'comment' AND doc_id = ?);`, doc.ID)
		_, _ = tx.Exec(`DELETE FROM notifications WHERE kind = 'comment' AND doc_id = ?;`, doc.ID)
		return nil
	}

	// 單語句 Upsert 取代 N+1 SELECT+INSERT/UPDATE（未解決評論絕不覆蓋既讀狀態，已解決時若尚未已讀才標為 resolvedAt）
	upsertStmt, err := tx.Prepare(
		`INSERT INTO notifications(id, user_email, kind, doc_id, block_id, actor, payload, read_at, created_at)
		 VALUES(?, ?, 'comment', ?, ?, ?, ?, ?, ?)
		 ON CONFLICT(id) DO UPDATE SET
		   actor   = excluded.actor,
		   payload = excluded.payload,
		   read_at = CASE WHEN excluded.read_at > 0 AND notifications.read_at = 0 THEN excluded.read_at ELSE notifications.read_at END;`,
	)
	if err != nil {
		return err
	}
	defer upsertStmt.Close()

	for _, row := range toUpsert {
		if _, err := upsertStmt.Exec(
			row.id, blockOwner, doc.ID, row.blockID, row.author, row.payload, row.initialReadAt, row.createdAt,
		); err != nil {
			return err
		}
	}

	// 清除該文件內已被刪除的舊評論通知（走 idx_notif_kind_doc 索引，批次刪除）
	existingRows, qErr := tx.Query(`SELECT id FROM notifications WHERE kind = 'comment' AND doc_id = ?;`, doc.ID)
	if qErr == nil {
		var staleIDs []string
		for existingRows.Next() {
			var eid string
			if scanErr := existingRows.Scan(&eid); scanErr == nil {
				if _, keep := activeIDs[eid]; !keep {
					staleIDs = append(staleIDs, eid)
				}
			}
		}
		_ = existingRows.Close()
		if len(staleIDs) > 0 {
			const batchSize = 200
			for start := 0; start < len(staleIDs); start += batchSize {
				end := start + batchSize
				if end > len(staleIDs) {
					end = len(staleIDs)
				}
				chunk := staleIDs[start:end]
				placeholders := make([]string, len(chunk))
				args := make([]interface{}, len(chunk))
				for i, sid := range chunk {
					placeholders[i] = "?"
					args[i] = sid
				}
				inClause := strings.Join(placeholders, ",")
				_, _ = tx.Exec(`DELETE FROM notification_reads WHERE notification_id IN (`+inClause+`);`, args...)
				_, _ = tx.Exec(`DELETE FROM notifications WHERE id IN (`+inClause+`);`, args...)
			}
		}
	}
	return nil
}

// EnsureCommentsBackfilled 一次性將磁碟上既有文件的歷史評論同步進 notifications 表（冪等、不重複掃描）
func (idx *WorkspaceIndex) EnsureCommentsBackfilled() error {
	idx.touch()
	idx.mu.Lock()
	defer idx.mu.Unlock()
	if err := idx.ensureReadyLocked(); err != nil {
		return err
	}
	var marker string
	if err := idx.db.QueryRow(`SELECT value FROM schema_meta WHERE key = 'comments_backfilled_v1';`).Scan(&marker); err == nil && marker == "1" {
		return nil
	}

	wsDir := filepath.Dir(idx.dbPath)
	var meta model.WorkspaceMeta
	_ = ReadJSON(filepath.Join(wsDir, "meta.json"), &meta)
	wsOwner := strings.ToLower(strings.TrimSpace(meta.OwnerEmail))

	docsDir := filepath.Join(wsDir, "docs")
	entries, err := os.ReadDir(docsDir)
	if err != nil {
		if os.IsNotExist(err) {
			_, _ = idx.db.Exec(`INSERT OR REPLACE INTO schema_meta(key, value) VALUES('comments_backfilled_v1', '1');`)
			return nil
		}
		return err
	}

	tx, err := idx.db.Begin()
	if err != nil {
		return err
	}
	defer func() {
		if err != nil {
			_ = tx.Rollback()
		}
	}()

	for _, e := range entries {
		if e.IsDir() || !strings.HasSuffix(e.Name(), ".json") {
			continue
		}
		docID := strings.TrimSuffix(e.Name(), ".json")
		var doc model.Document
		if readErr := ReadJSON(filepath.Join(docsDir, e.Name()), &doc); readErr != nil {
			continue
		}
		if doc.ID == "" {
			doc.ID = docID
		}
		if doc.DeletedAt > 0 {
			continue
		}
		if meta.DocMeta != nil {
			if summary, ok := meta.DocMeta[doc.ID]; ok && summary.DeletedAt > 0 {
				continue
			}
		}
		docTitle := strings.TrimSpace(doc.Title)
		if docTitle == "" {
			docTitle = "無標題頁面"
		}
		blockOwner := strings.ToLower(strings.TrimSpace(doc.OwnerEmail))
		if blockOwner == "" {
			blockOwner = wsOwner
		}
		if err = syncDocCommentsToNotificationsTx(tx, doc, docTitle, blockOwner); err != nil {
			return err
		}
	}
	if _, err = tx.Exec(`INSERT OR REPLACE INTO schema_meta(key, value) VALUES('comments_backfilled_v1', '1');`); err != nil {
		return err
	}
	err = tx.Commit()
	return err
}

func upsertDocTx(tx *sql.Tx, doc model.Document, fallbackOwnerEmail string, fts5Available bool) error {
	if strings.TrimSpace(doc.ID) == "" {
		return nil
	}

	// 1. 維護 doc_graph_meta（供 GraphHandler 毫秒查詢，不掃磁碟）
	subIDs := extractSubDocIDsFromBlocks(doc)
	subIDsBytes, _ := json.Marshal(subIDs)
	if _, err := tx.Exec(
		`INSERT OR REPLACE INTO doc_graph_meta(doc_id, is_task, is_sub_doc, parent_doc_id, deleted_at, sub_doc_ids_json, updated_at)
		 VALUES(?, ?, ?, ?, ?, ?, ?);`,
		doc.ID,
		boolToInt(doc.IsTask),
		boolToInt(doc.IsSubDoc),
		strings.TrimSpace(doc.ParentDocID),
		NormalizeTimestampMs(doc.DeletedAt, 0),
		string(subIDsBytes),
		NormalizeTimestampMs(doc.UpdatedAt, 0),
	); err != nil {
		return err
	}

	// 1.5 維護 v3 反查與全文索引表（doc_attachments_idx / sub_doc_refs / docs_fts）
	if err := syncDocV3AuxiliaryIndexesTx(tx, doc, fts5Available); err != nil {
		return err
	}

	// 2. 先保留該文件既有任務的 reminded_at（避免普通存檔導致已觸發過的提醒重複發送）
	prevReminders := make(map[string]existingReminderState)
	rows, err := tx.Query(`SELECT task_key, reminder_at, reminded_at FROM tasks_idx WHERE doc_id = ?;`, doc.ID)
	if err == nil {
		for rows.Next() {
			var tk string
			var rAt, rdAt int64
			if scanErr := rows.Scan(&tk, &rAt, &rdAt); scanErr == nil {
				prevReminders[tk] = existingReminderState{reminderAt: rAt, remindedAt: rdAt}
			}
		}
		_ = rows.Close()
	}

	if _, err := tx.Exec(`DELETE FROM tasks_idx WHERE doc_id = ?;`, doc.ID); err != nil {
		return err
	}
	prevBlockReminders := make(map[string]existingReminderState)
	if bRows, bErr := tx.Query(`SELECT reminder_key, reminder_at, reminded_at FROM block_reminders_idx WHERE doc_id = ?;`, doc.ID); bErr == nil {
		for bRows.Next() {
			var rk string
			var rAt, rdAt int64
			if scanErr := bRows.Scan(&rk, &rAt, &rdAt); scanErr == nil {
				prevBlockReminders[rk] = existingReminderState{reminderAt: rAt, remindedAt: rdAt}
			}
		}
		_ = bRows.Close()
	}
	_, _ = tx.Exec(`DELETE FROM block_reminders_idx WHERE doc_id = ?;`, doc.ID)
	if _, err := tx.Exec(`DELETE FROM daily_notes_idx WHERE doc_id = ?;`, doc.ID); err != nil {
		return err
	}
	if _, err := tx.Exec(`DELETE FROM date_mentions_idx WHERE source_doc_id = ?;`, doc.ID); err != nil {
		return err
	}

	docTitle := strings.TrimSpace(doc.Title)
	if docTitle == "" {
		docTitle = "無標題頁面"
	}
	blockOwner := strings.ToLower(strings.TrimSpace(doc.OwnerEmail))
	if blockOwner == "" {
		blockOwner = strings.ToLower(strings.TrimSpace(fallbackOwnerEmail))
	}

	// 同步文件區塊／連結卡片評論至站內通知活動紀錄（軟刪除文件則清理該文件評論通知）
	if err := syncDocCommentsToNotificationsTx(tx, doc, docTitle, blockOwner); err != nil {
		return err
	}

	// 軟刪除文件不進活躍任務/每日筆記/日期提及索引
	if doc.DeletedAt > 0 {
		return nil
	}

	// 3.5 寫入非 todo 區塊（連結卡片、子頁卡片等）的到期提醒索引
	docUpdatedAt := NormalizeTimestampMs(doc.UpdatedAt, 0)
	for _, blk := range doc.Blocks {
		if blk.Type == "todo" || strings.TrimSpace(blk.ID) == "" || blk.Meta == nil {
			continue
		}
		remAt := extractMetaInt64(blk.Meta, "reminderAt", "taskReminderAt")
		if remAt > 0 {
			remAt = NormalizeTimestampMs(remAt, 0)
		} else if remStr := extractMetaString(blk.Meta, "reminder", "taskReminder"); remStr != "" {
			remAt = ParseReminderTimestampMs(remStr)
		}
		if remAt <= 0 {
			continue
		}
		label := extractMetaString(blk.Meta, "linkTitle", "cardTitle")
		if label == "" {
			label = strings.TrimSpace(blk.Content)
		}
		if label == "" {
			label = docTitle
		}
		rk := doc.ID + "::" + blk.ID
		var remindedAt int64
		if prev, ok := prevBlockReminders[rk]; ok && prev.reminderAt == remAt {
			remindedAt = prev.remindedAt
		}
		_, _ = tx.Exec(
			`INSERT OR REPLACE INTO block_reminders_idx(
				reminder_key, doc_id, block_id, doc_title, label, reminder_at, reminded_at, owner_email, updated_at
			) VALUES(?, ?, ?, ?, ?, ?, ?, ?, ?);`,
			rk, doc.ID, blk.ID, docTitle, label, remAt, remindedAt, blockOwner, docUpdatedAt,
		)
	}

	// 3. 寫入 tasks_idx
	tasks := ExtractTasksFromDocument(doc, fallbackOwnerEmail)
	for _, t := range tasks {
		var remindedAt int64
		if prev, ok := prevReminders[t.TaskKey]; ok && prev.reminderAt == t.ReminderAt && t.ReminderAt > 0 {
			remindedAt = prev.remindedAt
		}
		if _, err := tx.Exec(
			`INSERT OR REPLACE INTO tasks_idx(
				task_key, doc_id, block_id, is_standalone, doc_title, content, status,
				scheduled_iso, due_iso, reminder_at, reminded_at, category, flag,
				source_doc_id, owner_email, updated_at
			) VALUES(?, ?, ?, ?, ?, ?, ?, ?, ?, ?, ?, ?, ?, ?, ?, ?);`,
			t.TaskKey, t.DocID, t.BlockID, boolToInt(t.IsStandalone), t.DocTitle, t.Content, t.Status,
			t.ScheduledISO, t.DueISO, t.ReminderAt, remindedAt, t.Category, boolToInt(t.Flag),
			t.SourceDocID, t.OwnerEmail, t.UpdatedAt,
		); err != nil {
			return err
		}
	}

	// 4. 寫入 daily_notes_idx
	if dailyDate := InferDailyDateFromDoc(doc); dailyDate != "" {
		_, _ = tx.Exec(
			`INSERT OR REPLACE INTO daily_notes_idx(daily_date, doc_id, title, updated_at) VALUES(?, ?, ?, ?);`,
			dailyDate, doc.ID, doc.Title, NormalizeTimestampMs(doc.UpdatedAt, 0),
		)
	}

	// 5. 寫入 date_mentions_idx
	for _, dm := range ExtractDateMentions(doc) {
		if _, err := tx.Exec(
			`INSERT OR REPLACE INTO date_mentions_idx(target_date, source_doc_id, block_id, snippet) VALUES(?, ?, ?, ?);`,
			dm.TargetDate, dm.SourceDocID, dm.BlockID, dm.Snippet,
		); err != nil {
			return err
		}
	}
	return nil
}

func boolToInt(b bool) int {
	if b {
		return 1
	}
	return 0
}

// UpsertDoc 增量同步單篇文件至 index.sqlite
func (idx *WorkspaceIndex) UpsertDoc(doc model.Document, fallbackOwnerEmail string) error {
	return idx.UpsertDocsBatch([]model.Document{doc}, fallbackOwnerEmail)
}

// UpsertDocsBatch 單交易批次增量同步多篇文件至 index.sqlite
func (idx *WorkspaceIndex) UpsertDocsBatch(docs []model.Document, fallbackOwnerEmail string) error {
	if len(docs) == 0 {
		return nil
	}
	idx.touch()
	idx.mu.Lock()
	defer idx.mu.Unlock()
	if err := idx.ensureReadyLocked(); err != nil {
		return err
	}

	run := func() error {
		tx, err := idx.db.Begin()
		if err != nil {
			return err
		}
		for _, doc := range docs {
			if err := upsertDocTx(tx, doc, fallbackOwnerEmail, idx.fts5Available); err != nil {
				_ = tx.Rollback()
				return err
			}
		}
		return tx.Commit()
	}

	if err := run(); err != nil {
		if isSQLiteRecoverableErr(err) {
			if healErr := idx.reopenSelfHealLocked(); healErr == nil {
				return run()
			}
		}
		return err
	}
	return nil
}

// DeleteDoc 從 index.sqlite 移除指定文件的所有索引紀錄（永久清除或跨工作區移出時呼叫）
func (idx *WorkspaceIndex) DeleteDoc(docID string) error {
	return idx.DeleteDocsBatch([]string{docID})
}

// DeleteDocsBatch 單交易批次從 index.sqlite 移除多篇文件之索引
func (idx *WorkspaceIndex) DeleteDocsBatch(docIDs []string) error {
	if len(docIDs) == 0 {
		return nil
	}
	idx.touch()
	idx.mu.Lock()
	defer idx.mu.Unlock()
	if err := idx.ensureReadyLocked(); err != nil {
		return err
	}

	run := func() error {
		tx, err := idx.db.Begin()
		if err != nil {
			return err
		}
		for _, id := range docIDs {
			if strings.TrimSpace(id) == "" {
				continue
			}
			if _, err := tx.Exec(`DELETE FROM tasks_idx WHERE doc_id = ?;`, id); err != nil {
				_ = tx.Rollback()
				return err
			}
			_, _ = tx.Exec(`DELETE FROM block_reminders_idx WHERE doc_id = ?;`, id)
			if _, err := tx.Exec(`DELETE FROM daily_notes_idx WHERE doc_id = ?;`, id); err != nil {
				_ = tx.Rollback()
				return err
			}
			if _, err := tx.Exec(`DELETE FROM date_mentions_idx WHERE source_doc_id = ?;`, id); err != nil {
				_ = tx.Rollback()
				return err
			}
			if _, err := tx.Exec(`DELETE FROM doc_graph_meta WHERE doc_id = ?;`, id); err != nil {
				_ = tx.Rollback()
				return err
			}
			if _, err := tx.Exec(`DELETE FROM sub_doc_refs WHERE parent_doc_id = ?;`, id); err != nil {
				_ = tx.Rollback()
				return err
			}
			if _, err := tx.Exec(`DELETE FROM doc_attachments_idx WHERE doc_id = ?;`, id); err != nil {
				_ = tx.Rollback()
				return err
			}
			if idx.fts5Available {
				if _, err := tx.Exec(`DELETE FROM docs_fts WHERE doc_id = ?;`, id); err != nil {
					_ = tx.Rollback()
					return err
				}
			}
			_, _ = tx.Exec(`DELETE FROM notification_reads WHERE notification_id IN (SELECT id FROM notifications WHERE kind = 'comment' AND doc_id = ?);`, id)
			_, _ = tx.Exec(`DELETE FROM notifications WHERE kind = 'comment' AND doc_id = ?;`, id)
		}
		return tx.Commit()
	}

	if err := run(); err != nil {
		if isSQLiteRecoverableErr(err) {
			if healErr := idx.reopenSelfHealLocked(); healErr == nil {
				return run()
			}
		}
		return err
	}
	return nil
}

func scanUnifiedTaskRows(rows *sql.Rows) ([]model.UnifiedTaskItem, error) {
	var result []model.UnifiedTaskItem
	for rows.Next() {
		var item model.UnifiedTaskItem
		var isStandaloneInt, flagInt int
		if err := rows.Scan(
			&item.TaskKey,
			&item.DocID,
			&item.BlockID,
			&isStandaloneInt,
			&item.DocTitle,
			&item.Content,
			&item.Status,
			&item.ScheduledISO,
			&item.DueISO,
			&item.ReminderAt,
			&flagInt,
			&item.Category,
			&item.SourceDocID,
			&item.OwnerEmail,
			&item.UpdatedAt,
		); err != nil {
			return nil, err
		}
		item.IsStandalone = isStandaloneInt != 0
		item.Flag = flagInt != 0
		result = append(result, item)
	}
	if err := rows.Err(); err != nil {
		return nil, err
	}
	return result, nil
}

// QueryTasks 查詢工作區內所有已索引的任務（後續由 Handler 依使用者權限與視圖參數精準過濾）
func (idx *WorkspaceIndex) QueryTasks() ([]model.UnifiedTaskItem, error) {
	return idx.QueryTasksFiltered(TaskQueryFilter{})
}

// QueryTasksFiltered 支援將狀態、排除已完成、文件權限白名單、擁有者與筆數上限直接下推至 SQLite 執行
func (idx *WorkspaceIndex) QueryTasksFiltered(filter TaskQueryFilter) ([]model.UnifiedTaskItem, error) {
	idx.touch()
	idx.mu.Lock()
	defer idx.mu.Unlock()
	if err := idx.ensureReadyLocked(); err != nil {
		return nil, err
	}

	var conds []string
	var args []interface{}
	needGoDocFilter := false

	if len(filter.Statuses) > 0 {
		cleanStatuses := make([]string, 0, len(filter.Statuses))
		seen := make(map[string]struct{}, len(filter.Statuses))
		for _, st := range filter.Statuses {
			s := strings.ToLower(strings.TrimSpace(st))
			if s == "" {
				continue
			}
			if _, dup := seen[s]; !dup {
				seen[s] = struct{}{}
				cleanStatuses = append(cleanStatuses, s)
			}
		}
		if len(cleanStatuses) > 0 {
			sort.Strings(cleanStatuses)
			placeholders := make([]string, len(cleanStatuses))
			for i, s := range cleanStatuses {
				placeholders[i] = "?"
				args = append(args, s)
			}
			conds = append(conds, "status IN ("+strings.Join(placeholders, ",")+")")
		}
	} else if filter.ExcludeDone {
		conds = append(conds, "status NOT IN ('done', 'canceled')")
	}

	if owner := strings.ToLower(strings.TrimSpace(filter.OwnerEmail)); owner != "" {
		conds = append(conds, "owner_email = ?")
		args = append(args, owner)
	}

	if filter.AllowedDocIDs != nil {
		if len(filter.AllowedDocIDs) == 0 {
			return []model.UnifiedTaskItem{}, nil
		}
		if len(filter.AllowedDocIDs) <= sqlInPushdownThreshold {
			docIDs := make([]string, 0, len(filter.AllowedDocIDs))
			for id, ok := range filter.AllowedDocIDs {
				if ok && id != "" {
					docIDs = append(docIDs, id)
				}
			}
			if len(docIDs) == 0 {
				return []model.UnifiedTaskItem{}, nil
			}
			sort.Strings(docIDs)
			placeholders := make([]string, len(docIDs))
			for i, id := range docIDs {
				placeholders[i] = "?"
				args = append(args, id)
			}
			conds = append(conds, "doc_id IN ("+strings.Join(placeholders, ",")+")")
		} else {
			needGoDocFilter = true
		}
	}

	var qb strings.Builder
	qb.WriteString(`SELECT task_key, doc_id, block_id, is_standalone, doc_title, content, status,
		scheduled_iso, due_iso, reminder_at, flag, category, source_doc_id, owner_email, updated_at
		FROM tasks_idx`)
	if len(conds) > 0 {
		qb.WriteString(" WHERE ")
		qb.WriteString(strings.Join(conds, " AND "))
	}
	qb.WriteString(" ORDER BY updated_at DESC, task_key ASC")
	if filter.Limit > 0 && !needGoDocFilter {
		qb.WriteString(" LIMIT ?")
		args = append(args, filter.Limit)
	}
	qb.WriteByte(';')
	querySQL := qb.String()

	execQuery := func() ([]model.UnifiedTaskItem, error) {
		rows, err := idx.db.Query(querySQL, args...)
		if err != nil {
			return nil, err
		}
		defer rows.Close()
		items, err := scanUnifiedTaskRows(rows)
		if err != nil {
			return nil, err
		}
		if !needGoDocFilter {
			return items, nil
		}
		filtered := make([]model.UnifiedTaskItem, 0, len(items))
		for _, item := range items {
			if !filter.AllowedDocIDs[item.DocID] {
				continue
			}
			filtered = append(filtered, item)
			if filter.Limit > 0 && len(filtered) >= filter.Limit {
				break
			}
		}
		return filtered, nil
	}

	res, err := execQuery()
	if err != nil && isSQLiteRecoverableErr(err) {
		if healErr := idx.reopenSelfHealLocked(); healErr == nil {
			return execQuery()
		}
	}
	return res, err
}

// GetTask 依 (docID, blockID) 讀取單一已索引任務
func (idx *WorkspaceIndex) GetTask(docID, blockID string) (model.UnifiedTaskItem, bool, error) {
	idx.touch()
	idx.mu.Lock()
	defer idx.mu.Unlock()
	if err := idx.ensureReadyLocked(); err != nil {
		return model.UnifiedTaskItem{}, false, err
	}
	taskKey := docID + "::" + blockID
	var item model.UnifiedTaskItem
	var isStandaloneInt, flagInt int
	err := idx.db.QueryRow(
		`SELECT task_key, doc_id, block_id, is_standalone, doc_title, content, status,
		        scheduled_iso, due_iso, reminder_at, flag, category, source_doc_id, owner_email, updated_at
		 FROM tasks_idx WHERE task_key = ?;`,
		taskKey,
	).Scan(
		&item.TaskKey,
		&item.DocID,
		&item.BlockID,
		&isStandaloneInt,
		&item.DocTitle,
		&item.Content,
		&item.Status,
		&item.ScheduledISO,
		&item.DueISO,
		&item.ReminderAt,
		&flagInt,
		&item.Category,
		&item.SourceDocID,
		&item.OwnerEmail,
		&item.UpdatedAt,
	)
	if err == sql.ErrNoRows {
		return model.UnifiedTaskItem{}, false, nil
	}
	if err != nil {
		return model.UnifiedTaskItem{}, false, err
	}
	item.IsStandalone = isStandaloneInt != 0
	item.Flag = flagInt != 0
	return item, true, nil
}

// QueryDocGraphMeta 查詢所有文件的圖譜元資料標記（替代每次請求全掃磁碟 docs/*.json）
func (idx *WorkspaceIndex) QueryDocGraphMeta() (map[string]DocGraphMetaRow, error) {
	idx.touch()
	idx.mu.Lock()
	defer idx.mu.Unlock()
	if err := idx.ensureReadyLocked(); err != nil {
		return nil, err
	}

	execQuery := func() (map[string]DocGraphMetaRow, error) {
		rows, err := idx.db.Query(
			`SELECT doc_id, is_task, is_sub_doc, parent_doc_id, deleted_at, sub_doc_ids_json, updated_at
			 FROM doc_graph_meta;`,
		)
		if err != nil {
			return nil, err
		}
		defer rows.Close()

		res := make(map[string]DocGraphMetaRow)
		for rows.Next() {
			var row DocGraphMetaRow
			var isTaskInt, isSubInt int
			var subJSON string
			if err := rows.Scan(
				&row.DocID,
				&isTaskInt,
				&isSubInt,
				&row.ParentDocID,
				&row.DeletedAt,
				&subJSON,
				&row.UpdatedAt,
			); err != nil {
				return nil, err
			}
			row.IsTask = isTaskInt != 0
			row.IsSubDoc = isSubInt != 0
			if subJSON != "" {
				_ = json.Unmarshal([]byte(subJSON), &row.SubDocIDs)
			}
			res[row.DocID] = row
		}
		return res, rows.Err()
	}

	res, err := execQuery()
	if err != nil && isSQLiteRecoverableErr(err) {
		if healErr := idx.reopenSelfHealLocked(); healErr == nil {
			return execQuery()
		}
	}
	return res, err
}

// ListTrashedDocsMeta 依刪除時間倒序查詢所有已軟刪除文件之元資料（供 GetTrash 走索引快速查詢）
func (idx *WorkspaceIndex) ListTrashedDocsMeta() ([]DocGraphMetaRow, error) {
	idx.touch()
	idx.mu.Lock()
	defer idx.mu.Unlock()
	if err := idx.ensureReadyLocked(); err != nil {
		return nil, err
	}

	execQuery := func() ([]DocGraphMetaRow, error) {
		rows, err := idx.db.Query(
			`SELECT doc_id, is_task, is_sub_doc, parent_doc_id, deleted_at, sub_doc_ids_json, updated_at
			 FROM doc_graph_meta
			 WHERE deleted_at > 0
			 ORDER BY deleted_at DESC, doc_id ASC;`,
		)
		if err != nil {
			return nil, err
		}
		defer rows.Close()

		res := make([]DocGraphMetaRow, 0)
		for rows.Next() {
			var row DocGraphMetaRow
			var isTaskInt, isSubInt int
			var subJSON string
			if err := rows.Scan(
				&row.DocID,
				&isTaskInt,
				&isSubInt,
				&row.ParentDocID,
				&row.DeletedAt,
				&subJSON,
				&row.UpdatedAt,
			); err != nil {
				return nil, err
			}
			row.IsTask = isTaskInt != 0
			row.IsSubDoc = isSubInt != 0
			if subJSON != "" {
				_ = json.Unmarshal([]byte(subJSON), &row.SubDocIDs)
			}
			res = append(res, row)
		}
		return res, rows.Err()
	}

	res, err := execQuery()
	if err != nil && isSQLiteRecoverableErr(err) {
		if healErr := idx.reopenSelfHealLocked(); healErr == nil {
			return execQuery()
		}
	}
	return res, err
}

// SearchDocsFTS 使用 SQLite FTS5 trigram 索引執行毫秒級全文檢索（query rune >= 3 走倒排索引，否則回傳 usedFTS=false 讓呼叫方降級）
func (idx *WorkspaceIndex) SearchDocsFTS(query string, limit int) ([]string, bool, error) {
	idx.touch()
	q := strings.TrimSpace(query)
	if q == "" {
		return []string{}, true, nil
	}
	if len([]rune(q)) < 3 {
		return nil, false, nil
	}
	if limit <= 0 {
		limit = 200
	}
	if limit > 1000 {
		limit = 1000
	}

	idx.mu.Lock()
	defer idx.mu.Unlock()
	if err := idx.ensureReadyLocked(); err != nil {
		return nil, false, err
	}
	if !idx.fts5Available {
		return nil, false, nil
	}

	escaped := strings.ReplaceAll(q, `"`, `""`)
	ftsMatch := `"` + escaped + `"`

	execSearch := func() ([]string, bool, error) {
		rows, err := idx.db.Query(
			`SELECT doc_id
			 FROM docs_fts
			 WHERE docs_fts MATCH ?
			 ORDER BY bm25(docs_fts, 0.0, 10.0, 1.0, 5.0) ASC
			 LIMIT ?;`,
			ftsMatch, limit,
		)
		if err != nil {
			return nil, false, err
		}
		defer rows.Close()

		docIDs := make([]string, 0)
		seen := make(map[string]struct{})
		for rows.Next() {
			var docID string
			if scanErr := rows.Scan(&docID); scanErr != nil {
				return nil, false, scanErr
			}
			if docID == "" {
				continue
			}
			if _, dup := seen[docID]; !dup {
				seen[docID] = struct{}{}
				docIDs = append(docIDs, docID)
			}
		}
		if err := rows.Err(); err != nil {
			return nil, false, err
		}

		// 若 FTS 表完全為空但 doc_graph_meta 存有活躍文件，代表索引尚未與磁碟同步，安全回退呼叫端降級掃描
		if len(docIDs) == 0 {
			var hasFTS, hasActiveMeta int
			_ = idx.db.QueryRow(`SELECT EXISTS(SELECT 1 FROM docs_fts);`).Scan(&hasFTS)
			if hasFTS == 0 {
				_ = idx.db.QueryRow(`SELECT EXISTS(SELECT 1 FROM doc_graph_meta WHERE deleted_at = 0);`).Scan(&hasActiveMeta)
				if hasActiveMeta == 1 {
					return nil, false, nil
				}
			}
		}
		return docIDs, true, nil
	}

	docIDs, usedFTS, err := execSearch()
	if err != nil {
		if isSQLiteRecoverableErr(err) {
			if healErr := idx.reopenSelfHealLocked(); healErr == nil && idx.fts5Available {
				return execSearch()
			}
		}
		// FTS5 語法或執行期異常時優雅降級，不阻斷搜尋 API
		return nil, false, nil
	}
	return docIDs, usedFTS, nil
}

// IsSubDocReferencedByOther 透過 sub_doc_refs 反查表 O(1) 判定子文件是否仍被其他未軟刪活躍文件引用（第二回傳值表示索引已就緒）
func (idx *WorkspaceIndex) IsSubDocReferencedByOther(subDocID string, excludeDocIDs []string) (bool, bool, error) {
	idx.touch()
	targetID := strings.TrimSpace(subDocID)
	if targetID == "" {
		return false, true, nil
	}

	idx.mu.Lock()
	defer idx.mu.Unlock()
	if err := idx.ensureReadyLocked(); err != nil {
		return false, false, err
	}
	if !idx.v3Indexed {
		return false, false, nil
	}

	excludeSet := make(map[string]struct{}, len(excludeDocIDs)+1)
	excludeSet[targetID] = struct{}{}
	cleanExclude := make([]string, 0, len(excludeDocIDs)+1)
	cleanExclude = append(cleanExclude, targetID)
	for _, eid := range excludeDocIDs {
		trimmed := strings.TrimSpace(eid)
		if trimmed == "" {
			continue
		}
		if _, exists := excludeSet[trimmed]; !exists {
			excludeSet[trimmed] = struct{}{}
			cleanExclude = append(cleanExclude, trimmed)
		}
	}

	execLookup := func() (bool, error) {
		if len(cleanExclude) <= sqlInPushdownThreshold {
			placeholders := make([]string, len(cleanExclude))
			args := make([]interface{}, 0, len(cleanExclude)+1)
			args = append(args, targetID)
			for i, id := range cleanExclude {
				placeholders[i] = "?"
				args = append(args, id)
			}
			var found int
			err := idx.db.QueryRow(
				`SELECT 1 FROM sub_doc_refs WHERE sub_doc_id = ? AND parent_doc_id NOT IN (`+strings.Join(placeholders, ",")+`) LIMIT 1;`,
				args...,
			).Scan(&found)
			if err == sql.ErrNoRows {
				return false, nil
			}
			if err != nil {
				return false, err
			}
			return true, nil
		}

		rows, err := idx.db.Query(`SELECT parent_doc_id FROM sub_doc_refs WHERE sub_doc_id = ?;`, targetID)
		if err != nil {
			return false, err
		}
		defer rows.Close()
		for rows.Next() {
			var parentID string
			if scanErr := rows.Scan(&parentID); scanErr != nil {
				return false, scanErr
			}
			if _, excluded := excludeSet[parentID]; !excluded {
				return true, nil
			}
		}
		return false, rows.Err()
	}

	referenced, err := execLookup()
	if err != nil && isSQLiteRecoverableErr(err) {
		if healErr := idx.reopenSelfHealLocked(); healErr == nil {
			referenced, err = execLookup()
		}
	}
	if err != nil {
		return false, false, err
	}
	return referenced, true, nil
}

// ListReferencedAttachmentIDs 透過 doc_attachments_idx 反查表快速回傳工作區內所有仍被文件引用的附件 ID 集合
func (idx *WorkspaceIndex) ListReferencedAttachmentIDs() (map[string]struct{}, bool, error) {
	idx.touch()
	idx.mu.Lock()
	defer idx.mu.Unlock()
	if err := idx.ensureReadyLocked(); err != nil {
		return nil, false, err
	}
	if !idx.v3Indexed {
		return nil, false, nil
	}

	execQuery := func() (map[string]struct{}, error) {
		rows, err := idx.db.Query(`SELECT DISTINCT att_id FROM doc_attachments_idx;`)
		if err != nil {
			return nil, err
		}
		defer rows.Close()

		res := make(map[string]struct{})
		for rows.Next() {
			var attID string
			if scanErr := rows.Scan(&attID); scanErr != nil {
				return nil, scanErr
			}
			if attID != "" {
				res[attID] = struct{}{}
			}
		}
		return res, rows.Err()
	}

	res, err := execQuery()
	if err != nil && isSQLiteRecoverableErr(err) {
		if healErr := idx.reopenSelfHealLocked(); healErr == nil {
			res, err = execQuery()
		}
	}
	if err != nil {
		return nil, false, err
	}
	return res, true, nil
}

// ProcessDueReminders 掃描到期且尚未提醒的活躍任務，於單一交易內寫入 notifications 並標記 reminded_at = nowMs（防重複提醒）
func (idx *WorkspaceIndex) ProcessDueReminders(nowMs int64, fallbackOwnerEmail string) (int, error) {
	idx.touch()
	idx.mu.Lock()
	defer idx.mu.Unlock()
	if err := idx.ensureReadyLocked(); err != nil {
		return 0, err
	}

	tx, err := idx.db.Begin()
	if err != nil {
		return 0, err
	}
	defer func() {
		if err != nil {
			_ = tx.Rollback()
		}
	}()

	type dueRow struct {
		taskKey      string
		docID        string
		blockID      string
		docTitle     string
		content      string
		scheduledISO string
		dueISO       string
		ownerEmail   string
	}

	rows, err := tx.Query(
		`SELECT task_key, doc_id, block_id, doc_title, content, scheduled_iso, due_iso, owner_email
		 FROM tasks_idx
		 WHERE reminder_at > 0 AND reminder_at <= ? AND reminded_at = 0 AND status NOT IN ('done', 'canceled')
		 ORDER BY reminder_at ASC, task_key ASC;`,
		nowMs,
	)
	if err != nil {
		return 0, err
	}

	var dueList []dueRow
	for rows.Next() {
		var d dueRow
		if scanErr := rows.Scan(&d.taskKey, &d.docID, &d.blockID, &d.docTitle, &d.content, &d.scheduledISO, &d.dueISO, &d.ownerEmail); scanErr != nil {
			_ = rows.Close()
			err = scanErr
			return 0, err
		}
		dueList = append(dueList, d)
	}
	if closeErr := rows.Close(); closeErr != nil {
		err = closeErr
		return 0, err
	}
	type dueBlockRow struct {
		reminderKey string
		docID       string
		blockID     string
		docTitle    string
		label       string
		ownerEmail  string
	}
	var dueBlockList []dueBlockRow
	if bRows, bErr := tx.Query(
		`SELECT reminder_key, doc_id, block_id, doc_title, label, owner_email
		 FROM block_reminders_idx
		 WHERE reminder_at > 0 AND reminder_at <= ? AND reminded_at = 0
		 ORDER BY reminder_at ASC, reminder_key ASC;`,
		nowMs,
	); bErr == nil {
		for bRows.Next() {
			var b dueBlockRow
			if scanErr := bRows.Scan(&b.reminderKey, &b.docID, &b.blockID, &b.docTitle, &b.label, &b.ownerEmail); scanErr == nil {
				dueBlockList = append(dueBlockList, b)
			}
		}
		_ = bRows.Close()
	}

	type dueUserReminderRow struct {
		id         string
		title      string
		docID      string
		blockID    string
		docTitle   string
		ownerEmail string
	}
	var dueUserList []dueUserReminderRow
	if uRows, uErr := tx.Query(
		`SELECT id, title, doc_id, block_id, doc_title, owner_email
		 FROM user_reminders
		 WHERE resolved_at = 0 AND reminder_at > 0 AND reminder_at <= ? AND reminded_at = 0
		 ORDER BY reminder_at ASC, id ASC;`,
		nowMs,
	); uErr == nil {
		for uRows.Next() {
			var u dueUserReminderRow
			if scanErr := uRows.Scan(&u.id, &u.title, &u.docID, &u.blockID, &u.docTitle, &u.ownerEmail); scanErr == nil {
				dueUserList = append(dueUserList, u)
			}
		}
		_ = uRows.Close()
	}

	if len(dueList) == 0 && len(dueBlockList) == 0 && len(dueUserList) == 0 {
		_ = tx.Rollback()
		return 0, nil
	}

	fallbackOwner := strings.ToLower(strings.TrimSpace(fallbackOwnerEmail))
	created := 0
	for _, d := range dueList {
		targetEmail := strings.ToLower(strings.TrimSpace(d.ownerEmail))
		if targetEmail == "" {
			targetEmail = fallbackOwner
		}
		displayTitle := strings.TrimSpace(d.content)
		if displayTitle == "" {
			displayTitle = strings.TrimSpace(d.docTitle)
		}
		payloadObj := map[string]interface{}{
			"title":        d.docTitle,
			"content":      d.content,
			"scheduledIso": d.scheduledISO,
			"dueIso":       d.dueISO,
			"message":      fmt.Sprintf("任務到期提醒：%s", displayTitle),
		}
		payloadBytes, _ := json.Marshal(payloadObj)
		notifID := "notif-" + uuid.New().String()[:12]

		if _, err = tx.Exec(
			`INSERT INTO notifications(id, user_email, kind, doc_id, block_id, actor, payload, read_at, created_at)
			 VALUES(?, ?, 'task_reminder', ?, ?, 'system', ?, 0, ?);`,
			notifID, targetEmail, d.docID, d.blockID, string(payloadBytes), nowMs,
		); err != nil {
			return 0, err
		}
		if _, err = tx.Exec(
			`UPDATE tasks_idx SET reminded_at = ? WHERE task_key = ?;`,
			nowMs, d.taskKey,
		); err != nil {
			return 0, err
		}
		created++
	}

	for _, b := range dueBlockList {
		targetEmail := strings.ToLower(strings.TrimSpace(b.ownerEmail))
		if targetEmail == "" {
			targetEmail = fallbackOwner
		}
		displayTitle := strings.TrimSpace(b.label)
		if displayTitle == "" {
			displayTitle = strings.TrimSpace(b.docTitle)
		}
		payloadObj := map[string]interface{}{
			"title":   b.docTitle,
			"content": b.label,
			"message": fmt.Sprintf("連結與區塊提醒：%s", displayTitle),
		}
		payloadBytes, _ := json.Marshal(payloadObj)
		notifID := "notif-" + uuid.New().String()[:12]

		if _, err = tx.Exec(
			`INSERT INTO notifications(id, user_email, kind, doc_id, block_id, actor, payload, read_at, created_at)
			 VALUES(?, ?, 'task_reminder', ?, ?, 'system', ?, 0, ?);`,
			notifID, targetEmail, b.docID, b.blockID, string(payloadBytes), nowMs,
		); err != nil {
			return 0, err
		}
		if _, err = tx.Exec(
			`UPDATE block_reminders_idx SET reminded_at = ? WHERE reminder_key = ?;`,
			nowMs, b.reminderKey,
		); err != nil {
			return 0, err
		}
		created++
	}

	for _, u := range dueUserList {
		targetEmail := strings.ToLower(strings.TrimSpace(u.ownerEmail))
		if targetEmail == "" {
			targetEmail = fallbackOwner
		}
		payloadObj := map[string]interface{}{
			"title":      u.title,
			"content":    u.docTitle,
			"reminderId": u.id,
			"message":    fmt.Sprintf("提醒事項：%s", u.title),
		}
		payloadBytes, _ := json.Marshal(payloadObj)
		notifID := "notif-" + uuid.New().String()[:12]

		if _, err = tx.Exec(
			`INSERT INTO notifications(id, user_email, kind, doc_id, block_id, actor, payload, read_at, created_at)
			 VALUES(?, ?, 'task_reminder', ?, ?, 'system', ?, 0, ?);`,
			notifID, targetEmail, u.docID, u.blockID, string(payloadBytes), nowMs,
		); err != nil {
			return 0, err
		}
		if _, err = tx.Exec(
			`UPDATE user_reminders SET reminded_at = ?, updated_at = ? WHERE id = ?;`,
			nowMs, nowMs, u.id,
		); err != nil {
			return 0, err
		}
		created++
	}

	if err = tx.Commit(); err != nil {
		return 0, err
	}
	if len(dueUserList) > 0 {
		_ = idx.persistUserRemindersLocked()
	}
	return created, nil
}

// InsertNotification 寫入單筆站內通知（供評論提及、分享或測試使用）
func (idx *WorkspaceIndex) InsertNotification(item model.NotificationItem) error {
	idx.touch()
	idx.mu.Lock()
	defer idx.mu.Unlock()
	if err := idx.ensureReadyLocked(); err != nil {
		return err
	}
	if item.ID == "" {
		item.ID = "notif-" + uuid.New().String()[:12]
	}
	if item.Payload == nil {
		item.Payload = map[string]interface{}{}
	}
	payloadBytes, _ := json.Marshal(item.Payload)
	_, err := idx.db.Exec(
		`INSERT OR REPLACE INTO notifications(id, user_email, kind, doc_id, block_id, actor, payload, read_at, created_at)
		 VALUES(?, ?, ?, ?, ?, ?, ?, ?, ?);`,
		item.ID,
		strings.ToLower(strings.TrimSpace(item.UserEmail)),
		item.Kind,
		item.DocID,
		item.BlockID,
		item.Actor,
		string(payloadBytes),
		item.ReadAt,
		item.CreatedAt,
	)
	return err
}

func isNotificationVisibleToUser(notifUserEmail, kind, docID, reqUserEmail string, allowedDocIDs map[string]bool, isWorkspaceMember bool) bool {
	reqEmail := strings.ToLower(strings.TrimSpace(reqUserEmail))
	nEmail := strings.ToLower(strings.TrimSpace(notifUserEmail))

	// 若通知綁定了 docID，使用者必須具備該文件存取權
	if docID != "" && allowedDocIDs != nil {
		if !allowedDocIDs[docID] {
			return false
		}
	}
	if reqEmail == "" {
		return true
	}
	// 屬於自己、或為工作區內無指定收件人之提醒
	if nEmail == reqEmail {
		return true
	}
	if nEmail == "" && isWorkspaceMember {
		return true
	}
	// 團隊工作區內，成員對自己有權存取的文件之任務到期提醒可見；文件評論對具該文件存取權者可見；私密評論提及仍嚴格限收件人本人
	if kind == "task_reminder" && isWorkspaceMember && docID != "" && allowedDocIDs != nil && allowedDocIDs[docID] {
		return true
	}
	if kind == "comment" && docID != "" && allowedDocIDs != nil && allowedDocIDs[docID] {
		return true
	}
	return false
}

func effectiveNotificationReadAt(notifUserEmail, reqEmail string, baseReadAt, userReadAt int64) int64 {
	if userReadAt > 0 {
		return userReadAt
	}
	nEmail := strings.ToLower(strings.TrimSpace(notifUserEmail))
	if reqEmail == "" || nEmail == reqEmail {
		return baseReadAt
	}
	return 0
}

func buildNotificationVisibilitySQL(reqEmail string, allowedDocIDs map[string]bool, isWorkspaceMember bool) (conds []string, args []interface{}, needGoDocFilter bool) {
	if allowedDocIDs != nil {
		allowedList := make([]string, 0, len(allowedDocIDs))
		for id, ok := range allowedDocIDs {
			if ok && id != "" {
				allowedList = append(allowedList, id)
			}
		}
		if len(allowedList) == 0 {
			conds = append(conds, "n.doc_id = ''")
		} else if len(allowedList) <= sqlInPushdownThreshold {
			sort.Strings(allowedList)
			placeholders := make([]string, len(allowedList))
			for i, id := range allowedList {
				placeholders[i] = "?"
				args = append(args, id)
			}
			conds = append(conds, "(n.doc_id = '' OR n.doc_id IN ("+strings.Join(placeholders, ",")+"))")
		} else {
			needGoDocFilter = true
		}
	}

	if reqEmail != "" {
		branches := make([]string, 0, 3)
		branches = append(branches, "LOWER(TRIM(n.user_email)) = ?")
		args = append(args, reqEmail)

		if isWorkspaceMember {
			branches = append(branches, "TRIM(n.user_email) = ''")
		}
		if allowedDocIDs != nil && len(allowedDocIDs) > 0 {
			if isWorkspaceMember {
				branches = append(branches, "(n.kind IN ('task_reminder', 'comment') AND n.doc_id != '')")
			} else {
				branches = append(branches, "(n.kind = 'comment' AND n.doc_id != '')")
			}
		}
		conds = append(conds, "("+strings.Join(branches, " OR ")+")")
	}
	return conds, args, needGoDocFilter
}

func appendUnreadNotificationCondition(conds []string, args []interface{}, reqEmail string) ([]string, []interface{}) {
	if reqEmail == "" {
		return append(conds, "COALESCE(r.read_at, 0) = 0 AND n.read_at = 0"), args
	}
	conds = append(conds, "COALESCE(r.read_at, 0) = 0 AND (CASE WHEN LOWER(TRIM(n.user_email)) = ? THEN n.read_at ELSE 0 END) = 0")
	args = append(args, reqEmail)
	return conds, args
}

// ListNotifications 查詢使用者在工作區內可見的通知列表與總未讀數（每人已讀狀態獨立隔離，核心過濾與 LIMIT 下推至 SQL）
func (idx *WorkspaceIndex) ListNotifications(
	reqUserEmail string,
	allowedDocIDs map[string]bool,
	isWorkspaceMember bool,
	unreadOnly bool,
	limit int,
) ([]model.NotificationItem, int, error) {
	idx.touch()
	idx.mu.Lock()
	defer idx.mu.Unlock()
	if err := idx.ensureReadyLocked(); err != nil {
		return nil, 0, err
	}
	if limit <= 0 {
		limit = 50
	}
	if limit > 200 {
		limit = 200
	}

	reqEmail := strings.ToLower(strings.TrimSpace(reqUserEmail))
	visConds, visArgs, needGoDocFilter := buildNotificationVisibilitySQL(reqEmail, allowedDocIDs, isWorkspaceMember)

	execList := func() ([]model.NotificationItem, int, error) {
		// 快速路徑：所有權限與可見性條件皆已完整下推至 SQL，直接以 COUNT(1) 與 LIMIT 查詢（免撈全表與無用 payload JSON）
		if !needGoDocFilter {
			countConds, countArgs := appendUnreadNotificationCondition(
				append([]string(nil), visConds...),
				append([]interface{}{reqEmail}, visArgs...),
				reqEmail,
			)
			countSQL := `SELECT COUNT(1)
				FROM notifications n
				LEFT JOIN notification_reads r ON r.notification_id = n.id AND r.user_email = ?`
			if len(countConds) > 0 {
				countSQL += " WHERE " + strings.Join(countConds, " AND ")
			}
			var unreadCount int
			if err := idx.db.QueryRow(countSQL, countArgs...).Scan(&unreadCount); err != nil {
				return nil, 0, err
			}

			listConds := append([]string(nil), visConds...)
			listArgs := append([]interface{}{reqEmail}, visArgs...)
			if unreadOnly {
				listConds, listArgs = appendUnreadNotificationCondition(listConds, listArgs, reqEmail)
			}
			listSQL := `SELECT n.id, n.user_email, n.kind, n.doc_id, n.block_id, n.actor, n.payload, n.read_at, COALESCE(r.read_at, 0), n.created_at
				FROM notifications n
				LEFT JOIN notification_reads r ON r.notification_id = n.id AND r.user_email = ?`
			if len(listConds) > 0 {
				listSQL += " WHERE " + strings.Join(listConds, " AND ")
			}
			listSQL += " ORDER BY n.created_at DESC, n.id ASC LIMIT ?;"
			listArgs = append(listArgs, limit)

			rows, err := idx.db.Query(listSQL, listArgs...)
			if err != nil {
				return nil, 0, err
			}
			defer rows.Close()

			list := make([]model.NotificationItem, 0, limit)
			for rows.Next() {
				var item model.NotificationItem
				var payloadRaw string
				var baseReadAt, userReadAt int64
				if err := rows.Scan(
					&item.ID,
					&item.UserEmail,
					&item.Kind,
					&item.DocID,
					&item.BlockID,
					&item.Actor,
					&payloadRaw,
					&baseReadAt,
					&userReadAt,
					&item.CreatedAt,
				); err != nil {
					return nil, 0, err
				}
				item.ReadAt = effectiveNotificationReadAt(item.UserEmail, reqEmail, baseReadAt, userReadAt)
				payloadMap := make(map[string]interface{})
				if strings.TrimSpace(payloadRaw) != "" {
					_ = json.Unmarshal([]byte(payloadRaw), &payloadMap)
				}
				item.Payload = payloadMap
				list = append(list, item)
			}
			if err := rows.Err(); err != nil {
				return nil, 0, err
			}
			return list, unreadCount, nil
		}

		// 大量允許文件（>500）路徑：仍在 SQL 下推身分/種類與（若 unreadOnly）未讀條件，於 Go 端完成文件集檢查
		queryConds := append([]string(nil), visConds...)
		queryArgs := append([]interface{}{reqEmail}, visArgs...)
		if unreadOnly {
			queryConds, queryArgs = appendUnreadNotificationCondition(queryConds, queryArgs, reqEmail)
		}
		querySQL := `SELECT n.id, n.user_email, n.kind, n.doc_id, n.block_id, n.actor, n.payload, n.read_at, COALESCE(r.read_at, 0), n.created_at
			FROM notifications n
			LEFT JOIN notification_reads r ON r.notification_id = n.id AND r.user_email = ?`
		if len(queryConds) > 0 {
			querySQL += " WHERE " + strings.Join(queryConds, " AND ")
		}
		querySQL += " ORDER BY n.created_at DESC, n.id ASC;"

		rows, err := idx.db.Query(querySQL, queryArgs...)
		if err != nil {
			return nil, 0, err
		}
		defer rows.Close()

		list := make([]model.NotificationItem, 0, limit)
		unreadCount := 0
		for rows.Next() {
			var item model.NotificationItem
			var payloadRaw string
			var baseReadAt, userReadAt int64
			if err := rows.Scan(
				&item.ID,
				&item.UserEmail,
				&item.Kind,
				&item.DocID,
				&item.BlockID,
				&item.Actor,
				&payloadRaw,
				&baseReadAt,
				&userReadAt,
				&item.CreatedAt,
			); err != nil {
				return nil, 0, err
			}
			if !isNotificationVisibleToUser(item.UserEmail, item.Kind, item.DocID, reqEmail, allowedDocIDs, isWorkspaceMember) {
				continue
			}
			item.ReadAt = effectiveNotificationReadAt(item.UserEmail, reqEmail, baseReadAt, userReadAt)
			if item.ReadAt == 0 {
				unreadCount++
			}
			if unreadOnly && item.ReadAt > 0 {
				continue
			}
			if len(list) < limit {
				payloadMap := make(map[string]interface{})
				if strings.TrimSpace(payloadRaw) != "" {
					_ = json.Unmarshal([]byte(payloadRaw), &payloadMap)
				}
				item.Payload = payloadMap
				list = append(list, item)
			}
		}
		if err := rows.Err(); err != nil {
			return nil, 0, err
		}
		return list, unreadCount, nil
	}

	list, unreadCount, err := execList()
	if err != nil && isSQLiteRecoverableErr(err) {
		if healErr := idx.reopenSelfHealLocked(); healErr == nil {
			return execList()
		}
	}
	return list, unreadCount, err
}

type notificationMarkTarget struct {
	id         string
	ownerEmail string
}

// MarkNotificationsRead 將指定或全部該使用者可見通知標記為已讀，並回傳該使用者剩餘未讀數（團隊成員間已讀狀態完全隔離）
func (idx *WorkspaceIndex) MarkNotificationsRead(
	reqUserEmail string,
	allowedDocIDs map[string]bool,
	isWorkspaceMember bool,
	ids []string,
	markAll bool,
	nowMs int64,
) (int, error) {
	idx.touch()
	idx.mu.Lock()
	defer idx.mu.Unlock()
	if err := idx.ensureReadyLocked(); err != nil {
		return 0, err
	}

	reqEmail := strings.ToLower(strings.TrimSpace(reqUserEmail))
	idSet := make(map[string]bool, len(ids))
	cleanIDs := make([]string, 0, len(ids))
	for _, id := range ids {
		if trimmed := strings.TrimSpace(id); trimmed != "" && !idSet[trimmed] {
			idSet[trimmed] = true
			cleanIDs = append(cleanIDs, trimmed)
		}
	}

	visConds, visArgs, needGoDocFilter := buildNotificationVisibilitySQL(reqEmail, allowedDocIDs, isWorkspaceMember)

	tx, err := idx.db.Begin()
	if err != nil {
		return 0, err
	}
	defer func() {
		if err != nil {
			_ = tx.Rollback()
		}
	}()

	var toMark []notificationMarkTarget
	remainingUnread := 0

	// 僅查詢「對該使用者可見且尚未已讀」的通知，完全跳過歷史已讀紀錄
	baseConds, baseArgs := appendUnreadNotificationCondition(
		append([]string(nil), visConds...),
		append([]interface{}{reqEmail}, visArgs...),
		reqEmail,
	)

	// 若指定少量 ids 且權限條件完整下推，僅撈目標通知並用 COUNT(1) 取剩餘未讀數
	if !needGoDocFilter && !markAll && len(cleanIDs) > 0 && len(cleanIDs) <= sqlInPushdownThreshold {
		sort.Strings(cleanIDs)
		placeholders := make([]string, len(cleanIDs))
		targetArgs := append([]interface{}(nil), baseArgs...)
		for i, cid := range cleanIDs {
			placeholders[i] = "?"
			targetArgs = append(targetArgs, cid)
		}
		targetConds := append(append([]string(nil), baseConds...), "n.id IN ("+strings.Join(placeholders, ",")+")")
		rows, qErr := tx.Query(
			`SELECT n.id, n.user_email
			 FROM notifications n
			 LEFT JOIN notification_reads r ON r.notification_id = n.id AND r.user_email = ?
			 WHERE `+strings.Join(targetConds, " AND ")+`
			 ORDER BY n.id ASC;`,
			targetArgs...,
		)
		if qErr != nil {
			err = qErr
			return 0, err
		}
		for rows.Next() {
			var id, uEmail string
			if scanErr := rows.Scan(&id, &uEmail); scanErr != nil {
				_ = rows.Close()
				err = scanErr
				return 0, err
			}
			toMark = append(toMark, notificationMarkTarget{id: id, ownerEmail: strings.ToLower(strings.TrimSpace(uEmail))})
		}
		if closeErr := rows.Close(); closeErr != nil {
			err = closeErr
			return 0, err
		}

		if err = applyNotificationReadsBatchTx(tx, reqEmail, nowMs, toMark); err != nil {
			return 0, err
		}

		countSQL := `SELECT COUNT(1)
			FROM notifications n
			LEFT JOIN notification_reads r ON r.notification_id = n.id AND r.user_email = ?
			WHERE ` + strings.Join(baseConds, " AND ") + `;`
		if err = tx.QueryRow(countSQL, baseArgs...).Scan(&remainingUnread); err != nil {
			return 0, err
		}
		if err = tx.Commit(); err != nil {
			return 0, err
		}
		return remainingUnread, nil
	}

	rows, qErr := tx.Query(
		`SELECT n.id, n.user_email, n.kind, n.doc_id, n.read_at, COALESCE(r.read_at, 0)
		 FROM notifications n
		 LEFT JOIN notification_reads r ON r.notification_id = n.id AND r.user_email = ?
		 WHERE `+strings.Join(baseConds, " AND ")+`;`,
		baseArgs...,
	)
	if qErr != nil {
		err = qErr
		return 0, err
	}

	for rows.Next() {
		var id, uEmail, kind, docID string
		var baseReadAt, userReadAt int64
		if scanErr := rows.Scan(&id, &uEmail, &kind, &docID, &baseReadAt, &userReadAt); scanErr != nil {
			_ = rows.Close()
			err = scanErr
			return 0, err
		}
		if needGoDocFilter && !isNotificationVisibleToUser(uEmail, kind, docID, reqEmail, allowedDocIDs, isWorkspaceMember) {
			continue
		}
		if effectiveNotificationReadAt(uEmail, reqEmail, baseReadAt, userReadAt) > 0 {
			continue
		}
		if markAll || idSet[id] {
			toMark = append(toMark, notificationMarkTarget{id: id, ownerEmail: strings.ToLower(strings.TrimSpace(uEmail))})
		} else {
			remainingUnread++
		}
	}
	if closeErr := rows.Close(); closeErr != nil {
		err = closeErr
		return 0, err
	}

	sort.Slice(toMark, func(i, j int) bool { return toMark[i].id < toMark[j].id })
	if err = applyNotificationReadsBatchTx(tx, reqEmail, nowMs, toMark); err != nil {
		return 0, err
	}

	if err = tx.Commit(); err != nil {
		return 0, err
	}
	return remainingUnread, nil
}

func applyNotificationReadsBatchTx(tx *sql.Tx, reqEmail string, nowMs int64, toMark []notificationMarkTarget) error {
	if len(toMark) == 0 {
		return nil
	}
	updateMainStmt, err := tx.Prepare(`UPDATE notifications SET read_at = ? WHERE id = ? AND read_at = 0;`)
	if err != nil {
		return err
	}
	defer updateMainStmt.Close()

	if reqEmail != "" {
		insertReadStmt, err := tx.Prepare(`INSERT OR REPLACE INTO notification_reads (notification_id, user_email, read_at) VALUES (?, ?, ?);`)
		if err != nil {
			return err
		}
		defer insertReadStmt.Close()

		for _, target := range toMark {
			if _, err := insertReadStmt.Exec(target.id, reqEmail, nowMs); err != nil {
				return err
			}
			// 僅當該通知原收件人即為本人時同步更新主表 read_at，絕不影響團隊工作區其他成員之未讀狀態
			if target.ownerEmail == reqEmail {
				if _, err := updateMainStmt.Exec(nowMs, target.id); err != nil {
					return err
				}
			}
		}
		return nil
	}

	for _, target := range toMark {
		if _, err := updateMainStmt.Exec(nowMs, target.id); err != nil {
			return err
		}
	}
	return nil
}

// GetNotificationByID 查詢單筆通知詳情（供刪除與權限檢查使用）
func (idx *WorkspaceIndex) GetNotificationByID(notificationID string) (*model.NotificationItem, error) {
	idx.touch()
	idx.mu.Lock()
	defer idx.mu.Unlock()
	if err := idx.ensureReadyLocked(); err != nil {
		return nil, err
	}
	var item model.NotificationItem
	var payloadRaw string
	err := idx.db.QueryRow(
		`SELECT id, user_email, kind, doc_id, block_id, actor, payload, read_at, created_at
		 FROM notifications WHERE id = ?;`,
		strings.TrimSpace(notificationID),
	).Scan(
		&item.ID, &item.UserEmail, &item.Kind, &item.DocID, &item.BlockID,
		&item.Actor, &payloadRaw, &item.ReadAt, &item.CreatedAt,
	)
	if err != nil {
		if err == sql.ErrNoRows {
			return nil, nil
		}
		return nil, err
	}
	payloadMap := make(map[string]interface{})
	if strings.TrimSpace(payloadRaw) != "" {
		_ = json.Unmarshal([]byte(payloadRaw), &payloadMap)
	}
	item.Payload = payloadMap
	return &item, nil
}

// DeleteNotificationByID 刪除指定通知與其個人已讀紀錄
func (idx *WorkspaceIndex) DeleteNotificationByID(notificationID string) error {
	idx.touch()
	idx.mu.Lock()
	defer idx.mu.Unlock()
	if err := idx.ensureReadyLocked(); err != nil {
		return err
	}
	nid := strings.TrimSpace(notificationID)
	tx, err := idx.db.Begin()
	if err != nil {
		return err
	}
	if _, err := tx.Exec(`DELETE FROM notification_reads WHERE notification_id = ?;`, nid); err != nil {
		_ = tx.Rollback()
		return err
	}
	if _, err := tx.Exec(`DELETE FROM notifications WHERE id = ?;`, nid); err != nil {
		_ = tx.Rollback()
		return err
	}
	return tx.Commit()
}

// ListWorkspaceReminders 彙整使用者在工作區內可見的所有提醒事項（獨立自訂提醒 + 任務提醒 + 區塊提醒）
func (idx *WorkspaceIndex) ListWorkspaceReminders(
	reqUserEmail string,
	allowedDocIDs map[string]bool,
	isWorkspaceMember bool,
) ([]model.ReminderItem, error) {
	idx.touch()
	idx.mu.Lock()
	defer idx.mu.Unlock()
	if err := idx.ensureReadyLocked(); err != nil {
		return nil, err
	}

	reqEmail := strings.ToLower(strings.TrimSpace(reqUserEmail))
	result := make([]model.ReminderItem, 0)

	// 1. 獨立建立的自訂提醒（user_reminders）
	uRows, err := idx.db.Query(
		`SELECT id, title, preset, reminder_at, reminded_at, resolved_at, doc_id, block_id, doc_title, owner_email, created_at, updated_at
		 FROM user_reminders
		 ORDER BY resolved_at ASC, reminder_at ASC, created_at DESC;`,
	)
	if err != nil {
		return nil, err
	}
	for uRows.Next() {
		var r model.ReminderItem
		if scanErr := uRows.Scan(
			&r.ID, &r.Title, &r.Preset, &r.ReminderAt, &r.RemindedAt, &r.ResolvedAt,
			&r.DocID, &r.BlockID, &r.DocTitle, &r.OwnerEmail, &r.CreatedAt, &r.UpdatedAt,
		); scanErr != nil {
			_ = uRows.Close()
			return nil, scanErr
		}
		r.Source = "custom"
		owner := strings.ToLower(strings.TrimSpace(r.OwnerEmail))
		if reqEmail != "" && owner != "" && owner != reqEmail {
			continue
		}
		if r.DocID != "" && allowedDocIDs != nil && !allowedDocIDs[r.DocID] {
			continue
		}
		result = append(result, r)
	}
	if closeErr := uRows.Close(); closeErr != nil {
		return nil, closeErr
	}

	// 2. 文件內嵌任務／獨立任務中設有 reminder_at 的提醒（tasks_idx）
	if isWorkspaceMember || len(allowedDocIDs) > 0 {
		tRows, tErr := idx.db.Query(
			`SELECT task_key, doc_id, block_id, doc_title, content, status, reminder_at, reminded_at, owner_email, updated_at
			 FROM tasks_idx
			 WHERE reminder_at > 0
			 ORDER BY reminder_at ASC, task_key ASC;`,
		)
		if tErr == nil {
			for tRows.Next() {
				var taskKey, docID, blockID, docTitle, content, status, ownerEmail string
				var reminderAt, remindedAt, updatedAt int64
				if scanErr := tRows.Scan(
					&taskKey, &docID, &blockID, &docTitle, &content, &status,
					&reminderAt, &remindedAt, &ownerEmail, &updatedAt,
				); scanErr != nil {
					continue
				}
				if allowedDocIDs != nil && !allowedDocIDs[docID] {
					continue
				}
				title := strings.TrimSpace(content)
				if title == "" {
					title = strings.TrimSpace(docTitle)
				}
				var resolvedAt int64
				if status == "done" || status == "canceled" {
					if updatedAt > 0 {
						resolvedAt = updatedAt
					} else {
						resolvedAt = 1
					}
				}
				result = append(result, model.ReminderItem{
					ID:         "taskrem::" + taskKey,
					Source:     "task",
					Title:      title,
					ReminderAt: reminderAt,
					RemindedAt: remindedAt,
					ResolvedAt: resolvedAt,
					DocID:      docID,
					BlockID:    blockID,
					DocTitle:   docTitle,
					OwnerEmail: ownerEmail,
					CreatedAt:  updatedAt,
					UpdatedAt:  updatedAt,
				})
			}
			_ = tRows.Close()
		}

		// 3. 連結卡片／非 todo 區塊設定的提醒（block_reminders_idx）
		bRows, bErr := idx.db.Query(
			`SELECT reminder_key, doc_id, block_id, doc_title, label, reminder_at, reminded_at, owner_email, updated_at
			 FROM block_reminders_idx
			 WHERE reminder_at > 0
			 ORDER BY reminder_at ASC, reminder_key ASC;`,
		)
		if bErr == nil {
			for bRows.Next() {
				var rk, docID, blockID, docTitle, label, ownerEmail string
				var reminderAt, remindedAt, updatedAt int64
				if scanErr := bRows.Scan(
					&rk, &docID, &blockID, &docTitle, &label,
					&reminderAt, &remindedAt, &ownerEmail, &updatedAt,
				); scanErr != nil {
					continue
				}
				if allowedDocIDs != nil && !allowedDocIDs[docID] {
					continue
				}
				title := strings.TrimSpace(label)
				if title == "" {
					title = strings.TrimSpace(docTitle)
				}
				result = append(result, model.ReminderItem{
					ID:         "blkrem::" + rk,
					Source:     "block",
					Title:      title,
					ReminderAt: reminderAt,
					RemindedAt: remindedAt,
					ResolvedAt: 0,
					DocID:      docID,
					BlockID:    blockID,
					DocTitle:   docTitle,
					OwnerEmail: ownerEmail,
					CreatedAt:  updatedAt,
					UpdatedAt:  updatedAt,
				})
			}
			_ = bRows.Close()
		}
	}

	sort.SliceStable(result, func(i, j int) bool {
		iRes := result[i].ResolvedAt > 0
		jRes := result[j].ResolvedAt > 0
		if iRes != jRes {
			return !iRes
		}
		if !iRes {
			if result[i].ReminderAt != result[j].ReminderAt {
				if result[i].ReminderAt == 0 {
					return false
				}
				if result[j].ReminderAt == 0 {
					return true
				}
				return result[i].ReminderAt < result[j].ReminderAt
			}
		} else {
			if result[i].ResolvedAt != result[j].ResolvedAt {
				return result[i].ResolvedAt > result[j].ResolvedAt
			}
		}
		return result[i].CreatedAt > result[j].CreatedAt
	})

	return result, nil
}

// GetUserReminder 查詢單筆獨立自訂提醒
func (idx *WorkspaceIndex) GetUserReminder(id string) (*model.ReminderItem, error) {
	idx.touch()
	idx.mu.Lock()
	defer idx.mu.Unlock()
	if err := idx.ensureReadyLocked(); err != nil {
		return nil, err
	}
	var r model.ReminderItem
	err := idx.db.QueryRow(
		`SELECT id, title, preset, reminder_at, reminded_at, resolved_at, doc_id, block_id, doc_title, owner_email, created_at, updated_at
		 FROM user_reminders WHERE id = ?;`,
		strings.TrimSpace(id),
	).Scan(
		&r.ID, &r.Title, &r.Preset, &r.ReminderAt, &r.RemindedAt, &r.ResolvedAt,
		&r.DocID, &r.BlockID, &r.DocTitle, &r.OwnerEmail, &r.CreatedAt, &r.UpdatedAt,
	)
	if err != nil {
		if err == sql.ErrNoRows {
			return nil, nil
		}
		return nil, err
	}
	r.Source = "custom"
	return &r, nil
}

// UpsertUserReminder 新增或更新獨立自訂提醒，並同步持久化至 reminders.json
func (idx *WorkspaceIndex) UpsertUserReminder(r model.ReminderItem) (model.ReminderItem, error) {
	idx.touch()
	idx.mu.Lock()
	defer idx.mu.Unlock()
	if err := idx.ensureReadyLocked(); err != nil {
		return r, err
	}
	if strings.TrimSpace(r.ID) == "" {
		r.ID = "rem-" + uuid.New().String()[:12]
	}
	r.Source = "custom"
	r.OwnerEmail = strings.ToLower(strings.TrimSpace(r.OwnerEmail))
	if r.Preset == "" {
		r.Preset = "later"
	}

	if _, err := idx.db.Exec(
		`INSERT OR REPLACE INTO user_reminders(
			id, title, preset, reminder_at, reminded_at, resolved_at, doc_id, block_id, doc_title, owner_email, created_at, updated_at
		) VALUES(?, ?, ?, ?, ?, ?, ?, ?, ?, ?, ?, ?);`,
		r.ID, r.Title, r.Preset, r.ReminderAt, r.RemindedAt, r.ResolvedAt,
		r.DocID, r.BlockID, r.DocTitle, r.OwnerEmail, r.CreatedAt, r.UpdatedAt,
	); err != nil {
		return r, err
	}
	if err := idx.persistUserRemindersLocked(); err != nil {
		return r, err
	}
	return r, nil
}

// DeleteUserReminder 永久移除指定獨立自訂提醒並同步寫入 reminders.json
func (idx *WorkspaceIndex) DeleteUserReminder(id string) error {
	idx.touch()
	idx.mu.Lock()
	defer idx.mu.Unlock()
	if err := idx.ensureReadyLocked(); err != nil {
		return err
	}
	if _, err := idx.db.Exec(`DELETE FROM user_reminders WHERE id = ?;`, strings.TrimSpace(id)); err != nil {
		return err
	}
	return idx.persistUserRemindersLocked()
}
