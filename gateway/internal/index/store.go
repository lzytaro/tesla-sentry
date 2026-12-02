package index

import (
	"context"
	"database/sql"
	"encoding/json"
	"errors"
	"fmt"
	"os"
	"path/filepath"
	"sort"
	"strings"
	"sync"
	"time"

	_ "modernc.org/sqlite"

	"github.com/lzytaro/tesla-sentry/gateway/internal/domain"
	"github.com/lzytaro/tesla-sentry/gateway/internal/storage"
	"github.com/lzytaro/tesla-sentry/gateway/internal/telemetry"
)

// ClipIndexer manages full rebuilds and incremental scans from StorageSource into SQLite.
type ClipIndexer interface {
	Rebuild(ctx context.Context) error
	IncrementalScan(ctx context.Context) error
}

// ClipQuery filters clip and event queries.
type ClipQuery struct {
	EventType domain.EventType
	Camera    string
	Date      string // YYYY-MM-DD (local date)
	Limit     int
	Offset    int
}

// Store owns the SQLite index database, automatic corruption recovery, and diagnostic logs.
type Store struct {
	dbPath    string
	source    storage.StorageSource
	seiParser *telemetry.Parser

	mu             sync.RWMutex
	db             *sql.DB
	lastScanAt     *time.Time
	onScanComplete func(ctx context.Context)
}

// SetOnScanComplete registers a hook invoked after every successful IncrementalScan commit.
func (s *Store) SetOnScanComplete(fn func(ctx context.Context)) {
	s.mu.Lock()
	s.onScanComplete = fn
	s.mu.Unlock()
}

// Open initializes the SQLite database at dbPath, automatically recovering from corruption by recreating the DB.
func Open(dbPath string, source storage.StorageSource) (*Store, error) {
	if err := os.MkdirAll(filepath.Dir(dbPath), 0o755); err != nil {
		return nil, err
	}
	s := &Store{
		dbPath:    dbPath,
		source:    source,
		seiParser: telemetry.NewParser(),
	}
	if err := s.openOrRecover(); err != nil {
		return nil, err
	}
	return s, nil
}

// DB exposes the underlying *sql.DB for pairing/credential tables inside the same database.
func (s *Store) DB() *sql.DB {
	s.mu.RLock()
	defer s.mu.RUnlock()
	return s.db
}

// Close closes the SQLite connection.
func (s *Store) Close() error {
	s.mu.Lock()
	defer s.mu.Unlock()
	if s.db != nil {
		return s.db.Close()
	}
	return nil
}

func (s *Store) openOrRecover() error {
	db, err := openSQLite(s.dbPath)
	if err == nil {
		if checkErr := verifyAndMigrate(db); checkErr == nil {
			s.db = db
			return nil
		}
		_ = db.Close()
	}

	// Corruption recovery: move corrupt file aside and create a fresh database.
	backup := fmt.Sprintf("%s.corrupt.%d", s.dbPath, time.Now().Unix())
	_ = os.Rename(s.dbPath, backup)
	_ = os.Remove(s.dbPath + "-wal")
	_ = os.Remove(s.dbPath + "-shm")

	fresh, err := openSQLite(s.dbPath)
	if err != nil {
		return err
	}
	if err := verifyAndMigrate(fresh); err != nil {
		_ = fresh.Close()
		return err
	}
	s.db = fresh
	_ = s.AddDiagnostic(context.Background(), "warn", "storage", "检测到索引库异常，已自动重建 SQLite 索引")
	return nil
}

func openSQLite(path string) (*sql.DB, error) {
	dsn := fmt.Sprintf("file:%s?_pragma=journal_mode(WAL)&_pragma=busy_timeout(5000)&_pragma=foreign_keys(ON)", path)
	db, err := sql.Open("sqlite", dsn)
	if err != nil {
		return nil, err
	}
	db.SetMaxOpenConns(1)
	if err := db.Ping(); err != nil {
		_ = db.Close()
		return nil, err
	}
	return db, nil
}

func verifyAndMigrate(db *sql.DB) error {
	var check string
	if err := db.QueryRow(`PRAGMA quick_check;`).Scan(&check); err != nil {
		return err
	}
	if !strings.EqualFold(check, "ok") {
		return fmt.Errorf("sqlite quick_check failed: %s", check)
	}

	schema := `
CREATE TABLE IF NOT EXISTS clips (
	id TEXT PRIMARY KEY,
	event_id TEXT NOT NULL,
	event_type TEXT NOT NULL,
	camera TEXT NOT NULL,
	camera_label TEXT NOT NULL,
	camera_order INTEGER NOT NULL,
	start_at TEXT NOT NULL,
	end_at TEXT NOT NULL,
	duration_sec INTEGER NOT NULL,
	source_path TEXT NOT NULL UNIQUE,
	size INTEGER NOT NULL,
	mod_time TEXT NOT NULL,
	sha256 TEXT NOT NULL DEFAULT '',
	codec TEXT NOT NULL,
	encrypted INTEGER NOT NULL DEFAULT 0,
	status TEXT NOT NULL,
	trigger_camera TEXT NOT NULL DEFAULT '',
	event_at TEXT NOT NULL DEFAULT '',
	reason TEXT NOT NULL DEFAULT '',
	city TEXT NOT NULL DEFAULT '',
	telemetry_json TEXT NOT NULL DEFAULT ''
);
CREATE INDEX IF NOT EXISTS idx_clips_event_id ON clips(event_id);
CREATE INDEX IF NOT EXISTS idx_clips_start_at ON clips(start_at DESC);
CREATE INDEX IF NOT EXISTS idx_clips_type_cam ON clips(event_type, camera);

CREATE TABLE IF NOT EXISTS pairing_codes (
	code_hash TEXT PRIMARY KEY,
	created_at TEXT NOT NULL,
	expires_at TEXT NOT NULL,
	used_at TEXT NOT NULL DEFAULT ''
);

CREATE TABLE IF NOT EXISTS paired_devices (
	client_id TEXT PRIMARY KEY,
	device_name TEXT NOT NULL,
	token_hash TEXT NOT NULL UNIQUE,
	public_key TEXT NOT NULL DEFAULT '',
	remote_ip TEXT NOT NULL DEFAULT '',
	paired_at TEXT NOT NULL,
	last_used_at TEXT NOT NULL DEFAULT '',
	revoked INTEGER NOT NULL DEFAULT 0
);

CREATE TABLE IF NOT EXISTS diagnostics (
	id INTEGER PRIMARY KEY AUTOINCREMENT,
	timestamp TEXT NOT NULL,
	level TEXT NOT NULL,
	category TEXT NOT NULL,
	message TEXT NOT NULL
);

CREATE TABLE IF NOT EXISTS admin_users (
	username TEXT PRIMARY KEY,
	password_hash TEXT NOT NULL,
	must_change_password INTEGER NOT NULL DEFAULT 1,
	failed_attempts INTEGER NOT NULL DEFAULT 0,
	locked_until TEXT NOT NULL DEFAULT '',
	updated_at TEXT NOT NULL
);

CREATE TABLE IF NOT EXISTS admin_sessions (
	token_hash TEXT PRIMARY KEY,
	username TEXT NOT NULL,
	created_at TEXT NOT NULL,
	expires_at TEXT NOT NULL
);
`
	if _, err := db.Exec(schema); err != nil {
		return err
	}
	// Forward-compatible column migrations for existing databases.
	_, _ = db.Exec(`ALTER TABLE admin_users ADD COLUMN failed_attempts INTEGER NOT NULL DEFAULT 0;`)
	_, _ = db.Exec(`ALTER TABLE admin_users ADD COLUMN locked_until TEXT NOT NULL DEFAULT '';`)
	_, _ = db.Exec(`ALTER TABLE clips ADD COLUMN event_at TEXT NOT NULL DEFAULT '';`)
	return nil
}

// Rebuild clears the clips table and re-indexes everything from TeslaCam storage.
func (s *Store) Rebuild(ctx context.Context) error {
	s.mu.Lock()
	if _, err := s.db.ExecContext(ctx, `DELETE FROM clips;`); err != nil {
		s.mu.Unlock()
		return err
	}
	s.mu.Unlock()
	return s.IncrementalScan(ctx)
}

// IncrementalScan discovers new/changed files without duplicating existing events,
// skips in-progress writing files, parses optional MP4/SEI telemetry, and prunes deleted files.
func (s *Store) IncrementalScan(ctx context.Context) error {
	if s.source == nil {
		return errors.New("storage source not configured")
	}
	files, err := s.source.Scan(ctx)
	if err != nil {
		_ = s.AddDiagnostic(ctx, "warn", "storage", "扫描存储失败："+err.Error())
		return err
	}

	s.mu.Lock()

	// Load existing path -> (size, mod_time, start_at, event_at) so unchanged clips skip SEI re-parsing,
	// while timezone corrections or event.json trigger timestamps are automatically refreshed in place.
	existing := map[string]struct {
		size    int64
		modTime string
		startAt string
		eventAt string
	}{}
	rows, err := s.db.QueryContext(ctx, `SELECT source_path, size, mod_time, start_at, event_at FROM clips;`)
	if err != nil {
		s.mu.Unlock()
		return err
	}
	for rows.Next() {
		var p, mt, st, evAt string
		var sz int64
		if err := rows.Scan(&p, &sz, &mt, &st, &evAt); err == nil {
			existing[p] = struct {
				size    int64
				modTime string
				startAt string
				eventAt string
			}{size: sz, modTime: mt, startAt: st, eventAt: evAt}
		}
	}
	_ = rows.Close()

	tx, err := s.db.BeginTx(ctx, nil)
	if err != nil {
		s.mu.Unlock()
		return err
	}
	defer func() { _ = tx.Rollback() }()

	upsertStmt, err := tx.PrepareContext(ctx, `
INSERT INTO clips (
	id, event_id, event_type, camera, camera_label, camera_order,
	start_at, end_at, duration_sec, source_path, size, mod_time,
	sha256, codec, encrypted, status, trigger_camera, event_at, reason, city, telemetry_json
) VALUES (?, ?, ?, ?, ?, ?, ?, ?, ?, ?, ?, ?, ?, ?, ?, ?, ?, ?, ?, ?, ?)
ON CONFLICT(id) DO UPDATE SET
	event_id=excluded.event_id,
	event_type=excluded.event_type,
	camera=excluded.camera,
	camera_label=excluded.camera_label,
	camera_order=excluded.camera_order,
	start_at=excluded.start_at,
	end_at=excluded.end_at,
	duration_sec=excluded.duration_sec,
	source_path=excluded.source_path,
	size=excluded.size,
	mod_time=excluded.mod_time,
	codec=excluded.codec,
	encrypted=excluded.encrypted,
	status=excluded.status,
	trigger_camera=excluded.trigger_camera,
	event_at=excluded.event_at,
	reason=excluded.reason,
	city=excluded.city,
	telemetry_json=excluded.telemetry_json;
`)
	if err != nil {
		s.mu.Unlock()
		return err
	}
	defer upsertStmt.Close()

	seenPaths := make(map[string]struct{}, len(files))
	addedOrUpdated := 0

	for _, mf := range files {
		if mf.Status == domain.ClipStatusWriting {
			// Delay indexing currently-writing files until settled.
			continue
		}
		seenPaths[mf.SourcePath] = struct{}{}
		mtStr := mf.ModTime.UTC().Format(time.RFC3339Nano)
		startStr := mf.StartAt.UTC().Format(time.RFC3339)
		eventAtStr := ""
		if mf.EventAt != nil && !mf.EventAt.IsZero() {
			eventAtStr = mf.EventAt.UTC().Format(time.RFC3339)
		}
		if prev, ok := existing[mf.SourcePath]; ok && prev.size == mf.Size && prev.modTime == mtStr && prev.startAt == startStr && prev.eventAt == eventAtStr {
			continue
		}

		var telJSON string
		if mf.Status == domain.ClipStatusReady {
			if tel, err := s.seiParser.ParseFile(mf.SourcePath); err == nil && tel != nil && tel.FieldCount() > 0 {
				if raw, mErr := json.Marshal(tel); mErr == nil {
					telJSON = string(raw)
				}
			}
		}

		encInt := 0
		if mf.Encrypted {
			encInt = 1
		}
		if _, err := upsertStmt.ExecContext(ctx,
			mf.ID,
			mf.EventKey,
			string(mf.EventType),
			mf.Camera.ID,
			mf.Camera.Label,
			mf.Camera.Order,
			mf.StartAt.UTC().Format(time.RFC3339),
			mf.EndAt.UTC().Format(time.RFC3339),
			mf.DurationSec,
			mf.SourcePath,
			mf.Size,
			mtStr,
			"",
			mf.Codec,
			encInt,
			string(mf.Status),
			mf.TriggerCamera,
			eventAtStr,
			mf.Reason,
			mf.City,
			telJSON,
		); err != nil {
			s.mu.Unlock()
			return err
		}
		addedOrUpdated++
	}

	// Remove clips whose source files no longer exist on disk (e.g. rotated RecentClips).
	for oldPath := range existing {
		if _, stillThere := seenPaths[oldPath]; !stillThere {
			if _, err := tx.ExecContext(ctx, `DELETE FROM clips WHERE source_path = ?;`, oldPath); err != nil {
				s.mu.Unlock()
				return err
			}
		}
	}

	if err := tx.Commit(); err != nil {
		s.mu.Unlock()
		return err
	}

	now := time.Now().UTC()
	s.lastScanAt = &now

	if addedOrUpdated > 0 {
		s.addDiagnosticLocked(ctx, "info", "storage", fmt.Sprintf("增量扫描完成，更新 %d 个视频片段", addedOrUpdated))
	}
	cb := s.onScanComplete
	s.mu.Unlock()

	if cb != nil && addedOrUpdated > 0 {
		cb(ctx)
	}
	return nil
}

// ListClips queries individual clips with optional filtering.
func (s *Store) ListClips(ctx context.Context, q ClipQuery) ([]domain.Clip, error) {
	s.mu.RLock()
	defer s.mu.RUnlock()

	var conds []string
	var args []any
	if q.EventType != "" {
		conds = append(conds, "event_type = ?")
		args = append(args, string(q.EventType))
	}
	if q.Camera != "" {
		conds = append(conds, "camera = ?")
		args = append(args, q.Camera)
	}
	if q.Date != "" {
		conds = append(conds, "substr(start_at, 1, 10) = ?")
		args = append(args, q.Date)
	}

	sqlStr := `SELECT id, event_id, event_type, camera, camera_label, start_at, end_at, duration_sec,
		source_path, size, mod_time, sha256, codec, encrypted, status, trigger_camera, event_at, reason, city, telemetry_json
		FROM clips`
	if len(conds) > 0 {
		sqlStr += " WHERE " + strings.Join(conds, " AND ")
	}
	sqlStr += " ORDER BY start_at DESC, camera_order ASC"
	limit := q.Limit
	if limit <= 0 || limit > 500 {
		limit = 200
	}
	sqlStr += fmt.Sprintf(" LIMIT %d OFFSET %d;", limit, max(0, q.Offset))

	rows, err := s.db.QueryContext(ctx, sqlStr, args...)
	if err != nil {
		return nil, err
	}
	defer rows.Close()

	out := make([]domain.Clip, 0)
	for rows.Next() {
		c, err := scanClip(rows)
		if err != nil {
			return nil, err
		}
		out = append(out, c)
	}
	return out, nil
}

// GetClip returns a single clip by ID.
func (s *Store) GetClip(ctx context.Context, id string) (domain.Clip, error) {
	s.mu.RLock()
	defer s.mu.RUnlock()

	row := s.db.QueryRowContext(ctx, `SELECT id, event_id, event_type, camera, camera_label, start_at, end_at, duration_sec,
		source_path, size, mod_time, sha256, codec, encrypted, status, trigger_camera, event_at, reason, city, telemetry_json
		FROM clips WHERE id = ?;`, id)
	return scanClip(row)
}

// ListEvents returns grouped multi-camera events sorted newest first.
func (s *Store) ListEvents(ctx context.Context, q ClipQuery) ([]domain.EventGroup, error) {
	clips, err := s.ListClips(ctx, ClipQuery{
		EventType: q.EventType,
		Camera:    q.Camera,
		Date:      q.Date,
		Limit:     500,
	})
	if err != nil {
		return nil, err
	}

	groupMap := map[string]*domain.EventGroup{}
	camSet := map[string]map[string]domain.CameraInfo{}

	for _, c := range clips {
		g, ok := groupMap[c.EventID]
		if !ok {
			g = &domain.EventGroup{
				ID:            c.EventID,
				EventType:     c.EventType,
				StartAt:       c.StartAt,
				EndAt:         c.EndAt,
				TriggerCamera: c.TriggerCamera,
				Reason:        c.Reason,
				City:          c.City,
			}
			groupMap[c.EventID] = g
			camSet[c.EventID] = map[string]domain.CameraInfo{}
		}
		if c.StartAt.Before(g.StartAt) {
			g.StartAt = c.StartAt
		}
		if c.EndAt.After(g.EndAt) {
			g.EndAt = c.EndAt
		}
		if g.TriggerCamera == "" && c.TriggerCamera != "" {
			g.TriggerCamera = c.TriggerCamera
		}
		if g.EventAt == nil && c.EventAt != nil {
			t := *c.EventAt
			g.EventAt = &t
		}
		if g.City == "" && c.City != "" {
			g.City = c.City
		}
		if g.Reason == "" && c.Reason != "" {
			g.Reason = c.Reason
		}
		if !g.HasTelemetry && c.Telemetry != nil && c.Telemetry.FieldCount() > 0 {
			g.HasTelemetry = true
			g.Telemetry = c.Telemetry
		}
		g.Clips = append(g.Clips, c)
		g.ClipCount++
		camSet[c.EventID][c.Camera] = domain.NormalizeCamera(c.Camera)
	}

	groups := make([]domain.EventGroup, 0, len(groupMap))
	for id, g := range groupMap {
		cams := make([]domain.CameraInfo, 0, len(camSet[id]))
		for _, ci := range camSet[id] {
			cams = append(cams, ci)
		}
		sort.Slice(cams, func(i, j int) bool { return cams[i].Order < cams[j].Order })
		g.Cameras = cams
		g.Title = buildEventTitle(*g)
		groups = append(groups, *g)
	}

	sort.Slice(groups, func(i, j int) bool {
		return groups[i].StartAt.After(groups[j].StartAt)
	})

	if q.Limit > 0 && len(groups) > q.Limit {
		groups = groups[:q.Limit]
	}
	return groups, nil
}

// GetEvent returns a single EventGroup with all of its clips.
func (s *Store) GetEvent(ctx context.Context, eventID string) (domain.EventGroup, error) {
	events, err := s.ListEvents(ctx, ClipQuery{Limit: 500})
	if err != nil {
		return domain.EventGroup{}, err
	}
	for _, ev := range events {
		if ev.ID == eventID {
			return ev, nil
		}
	}
	return domain.EventGroup{}, sql.ErrNoRows
}

// LatestClipByCamera returns the most recent ready clip for each discovered camera.
func (s *Store) LatestClipByCamera(ctx context.Context) (map[string]domain.Clip, error) {
	clips, err := s.ListClips(ctx, ClipQuery{Limit: 500})
	if err != nil {
		return nil, err
	}
	out := map[string]domain.Clip{}
	for _, c := range clips {
		if c.Status != domain.ClipStatusReady {
			continue
		}
		if _, exists := out[c.Camera]; !exists {
			out[c.Camera] = c
		}
	}
	return out, nil
}

// Cameras returns all dynamically discovered cameras ordered front-to-back, left/right symmetrically.
func (s *Store) Cameras(ctx context.Context) ([]domain.CameraInfo, error) {
	s.mu.RLock()
	defer s.mu.RUnlock()

	rows, err := s.db.QueryContext(ctx, `SELECT DISTINCT camera FROM clips;`)
	if err != nil {
		return nil, err
	}
	defer rows.Close()

	cams := make([]domain.CameraInfo, 0)
	for rows.Next() {
		var raw string
		if err := rows.Scan(&raw); err == nil {
			cams = append(cams, domain.NormalizeCamera(raw))
		}
	}
	sort.Slice(cams, func(i, j int) bool { return cams[i].Order < cams[j].Order })
	return cams, nil
}

// EnrichStorageStats augments StorageSource.Stats with SQLite index counts and discovered cameras.
func (s *Store) EnrichStorageStats(ctx context.Context) domain.StorageStatus {
	st := s.source.Stats(ctx)
	s.mu.RLock()
	defer s.mu.RUnlock()

	_ = s.db.QueryRowContext(ctx, `SELECT COUNT(*) FROM clips WHERE status = 'ready';`).Scan(&st.IndexedClips)
	_ = s.db.QueryRowContext(ctx, `SELECT COUNT(DISTINCT event_id) FROM clips WHERE status = 'ready';`).Scan(&st.IndexedEvents)
	_ = s.db.QueryRowContext(ctx, `SELECT COUNT(*) FROM clips WHERE status = 'unsupported';`).Scan(&st.UnsupportedClips)

	rows, err := s.db.QueryContext(ctx, `SELECT DISTINCT camera FROM clips;`)
	if err == nil {
		defer rows.Close()
		cams := make([]domain.CameraInfo, 0)
		for rows.Next() {
			var raw string
			if scanErr := rows.Scan(&raw); scanErr == nil {
				cams = append(cams, domain.NormalizeCamera(raw))
			}
		}
		sort.Slice(cams, func(i, j int) bool { return cams[i].Order < cams[j].Order })
		st.Cameras = cams
	}
	if st.Cameras == nil {
		st.Cameras = []domain.CameraInfo{}
	}
	if s.lastScanAt != nil {
		t := *s.lastScanAt
		st.LastScanAt = &t
	}
	return st
}

// AddDiagnostic records a human-readable diagnostic entry.
func (s *Store) AddDiagnostic(ctx context.Context, level, category, message string) error {
	s.mu.Lock()
	defer s.mu.Unlock()
	return s.addDiagnosticLocked(ctx, level, category, message)
}

func (s *Store) addDiagnosticLocked(ctx context.Context, level, category, message string) error {
	if s.db == nil {
		return nil
	}
	_, err := s.db.ExecContext(ctx,
		`INSERT INTO diagnostics (timestamp, level, category, message) VALUES (?, ?, ?, ?);`,
		time.Now().UTC().Format(time.RFC3339), level, category, message,
	)
	// Keep diagnostic ring bounded to latest 500 entries.
	_, _ = s.db.ExecContext(ctx, `DELETE FROM diagnostics WHERE id NOT IN (SELECT id FROM diagnostics ORDER BY id DESC LIMIT 500);`)
	return err
}

// ListDiagnostics returns newest diagnostic entries first.
func (s *Store) ListDiagnostics(ctx context.Context, limit int) ([]domain.DiagnosticEntry, error) {
	s.mu.RLock()
	defer s.mu.RUnlock()

	if limit <= 0 || limit > 200 {
		limit = 50
	}
	rows, err := s.db.QueryContext(ctx, `SELECT id, timestamp, level, category, message FROM diagnostics ORDER BY id DESC LIMIT ?;`, limit)
	if err != nil {
		return nil, err
	}
	defer rows.Close()

	var out []domain.DiagnosticEntry
	for rows.Next() {
		var e domain.DiagnosticEntry
		var ts string
		if err := rows.Scan(&e.ID, &ts, &e.Level, &e.Category, &e.Message); err != nil {
			return nil, err
		}
		e.Timestamp, _ = time.Parse(time.RFC3339, ts)
		out = append(out, e)
	}
	return out, nil
}

type rowScanner interface {
	Scan(dest ...any) error
}

func scanClip(r rowScanner) (domain.Clip, error) {
	var c domain.Clip
	var evType, startStr, endStr, modStr, statusStr, eventAtStr, telJSON string
	var encInt int
	err := r.Scan(
		&c.ID, &c.EventID, &evType, &c.Camera, &c.CameraLabel,
		&startStr, &endStr, &c.DurationSec, &c.SourcePath, &c.Size,
		&modStr, &c.SHA256, &c.Codec, &encInt, &statusStr,
		&c.TriggerCamera, &eventAtStr, &c.Reason, &c.City, &telJSON,
	)
	if err != nil {
		return domain.Clip{}, err
	}
	c.EventType = domain.EventType(evType)
	c.Status = domain.ClipStatus(statusStr)
	c.Encrypted = encInt != 0
	c.StartAt, _ = time.Parse(time.RFC3339, startStr)
	c.EndAt, _ = time.Parse(time.RFC3339, endStr)
	c.ModTime, _ = time.Parse(time.RFC3339Nano, modStr)
	if eventAtStr != "" {
		if t, pErr := time.Parse(time.RFC3339, eventAtStr); pErr == nil {
			c.EventAt = &t
		}
	}
	if telJSON != "" {
		var tel domain.VideoTelemetry
		if err := json.Unmarshal([]byte(telJSON), &tel); err == nil && tel.FieldCount() > 0 {
			c.Telemetry = &tel
		}
	}
	return c, nil
}

func buildEventTitle(g domain.EventGroup) string {
	prefix := "行车记录"
	switch g.EventType {
	case domain.EventTypeSentry:
		prefix = "哨兵事件"
	case domain.EventTypeSaved:
		prefix = "已保存"
	}
	if g.TriggerCamera != "" {
		return prefix + " · " + domain.NormalizeCamera(g.TriggerCamera).Label
	}
	if g.City != "" {
		return prefix + " · " + g.City
	}
	return prefix
}
