package notify

import (
	"bytes"
	"context"
	"database/sql"
	"encoding/json"
	"errors"
	"fmt"
	"io"
	"net/http"
	"strings"
	"sync"
	"time"

	"github.com/lzytaro/tesla-sentry/gateway/internal/domain"
)

// Subscription represents one paired iOS client's opaque push token registered with the gateway.
type Subscription struct {
	ClientID   string     `json:"client_id"`
	DeviceName string     `json:"device_name"`
	RelayURL   string     `json:"relay_url"`
	Enabled    bool       `json:"enabled"`
	UpdatedAt  time.Time  `json:"updated_at"`
	LastPushAt *time.Time `json:"last_push_at,omitempty"`
	LastError  string     `json:"last_error,omitempty"`
}

// Status summarizes the gateway's relay push state for admin and App UIs.
type Status struct {
	Enabled         bool           `json:"enabled"`
	DefaultRelayURL string         `json:"default_relay_url,omitempty"`
	ActiveCount     int            `json:"active_count"`
	TotalNotified   int            `json:"total_notified"`
	LastPushAt      *time.Time     `json:"last_push_at,omitempty"`
	LastError       string         `json:"last_error,omitempty"`
	Subscriptions   []Subscription `json:"subscriptions"`
}

// RegisterRequest is submitted by a paired iOS App to bind its opaque push_token to this gateway.
type RegisterRequest struct {
	ClientID   string `json:"client_id"`
	DeviceName string `json:"device_name"`
	RelayURL   string `json:"relay_url"`
	PushToken  string `json:"push_token"`
	Enabled    *bool  `json:"enabled,omitempty"`
}

// Service manages push subscriptions, event deduplication, and relay delivery.
// It never holds APNs private keys; it only forwards sanitized metadata with opaque push_tokens.
type Service struct {
	db              *sql.DB
	defaultRelayURL string
	vehicleName     string
	httpClient      *http.Client
	logFn           func(ctx context.Context, level, category, msg string)

	mu              sync.RWMutex
	enabled         bool
	baselineSeeded  bool
	freshWindow     time.Duration
}

// NewService initializes push notification tables and returns a relay push service.
func NewService(db *sql.DB, defaultRelayURL, vehicleName string, enabled bool, logFn func(ctx context.Context, level, category, msg string)) (*Service, error) {
	if db == nil {
		return nil, errors.New("notify: db is nil")
	}
	schema := `
CREATE TABLE IF NOT EXISTS push_subscriptions (
	client_id TEXT PRIMARY KEY,
	device_name TEXT NOT NULL DEFAULT '',
	relay_url TEXT NOT NULL,
	push_token TEXT NOT NULL,
	enabled INTEGER NOT NULL DEFAULT 1,
	updated_at TEXT NOT NULL,
	last_push_at TEXT NOT NULL DEFAULT '',
	last_error TEXT NOT NULL DEFAULT ''
);
CREATE TABLE IF NOT EXISTS notified_events (
	event_id TEXT PRIMARY KEY,
	notified_at TEXT NOT NULL
);
CREATE TABLE IF NOT EXISTS push_settings (
	key TEXT PRIMARY KEY,
	value TEXT NOT NULL
);
`
	if _, err := db.Exec(schema); err != nil {
		return nil, err
	}

	svc := &Service{
		db:              db,
		defaultRelayURL: strings.TrimRight(strings.TrimSpace(defaultRelayURL), "/"),
		vehicleName:     strings.TrimSpace(vehicleName),
		httpClient:      &http.Client{Timeout: 10 * time.Second},
		logFn:           logFn,
		enabled:         enabled,
		freshWindow:     30 * time.Minute,
	}

	// Restore persisted toggle if user changed it in Web UI.
	var storedEnabled string
	if err := db.QueryRow(`SELECT value FROM push_settings WHERE key = 'enabled';`).Scan(&storedEnabled); err == nil {
		svc.enabled = storedEnabled == "1" || strings.EqualFold(storedEnabled, "true")
	}

	var cnt int
	if err := db.QueryRow(`SELECT COUNT(1) FROM notified_events;`).Scan(&cnt); err == nil && cnt > 0 {
		svc.baselineSeeded = true
	}

	return svc, nil
}

// SetHTTPClient allows injecting a mock client in unit tests.
func (s *Service) SetHTTPClient(hc *http.Client) {
	if hc != nil {
		s.httpClient = hc
	}
}

// SetFreshWindow overrides the recency threshold for notifying discovered sentry events (for tests).
func (s *Service) SetFreshWindow(d time.Duration) {
	s.mu.Lock()
	defer s.mu.Unlock()
	s.freshWindow = d
}

// SetEnabled toggles global sentry push delivery on this gateway.
func (s *Service) SetEnabled(ctx context.Context, enabled bool) error {
	s.mu.Lock()
	s.enabled = enabled
	s.mu.Unlock()

	val := "0"
	if enabled {
		val = "1"
	}
	_, err := s.db.ExecContext(ctx, `
INSERT INTO push_settings (key, value) VALUES ('enabled', ?)
ON CONFLICT(key) DO UPDATE SET value=excluded.value;`, val)
	if err == nil && s.logFn != nil {
		if enabled {
			s.logFn(ctx, "info", "push", "已开启哨兵事件推送通知")
		} else {
			s.logFn(ctx, "info", "push", "已暂停哨兵事件推送通知")
		}
	}
	return err
}

// Register saves or updates a paired iOS device's opaque push token.
func (s *Service) Register(ctx context.Context, req RegisterRequest) (Subscription, error) {
	cid := strings.TrimSpace(req.ClientID)
	tok := strings.TrimSpace(req.PushToken)
	relay := strings.TrimRight(strings.TrimSpace(req.RelayURL), "/")
	if relay == "" {
		relay = s.defaultRelayURL
	}
	if cid == "" {
		return Subscription{}, errors.New("client_id 不能为空")
	}
	if tok == "" {
		return Subscription{}, errors.New("push_token 不能为空")
	}
	if relay == "" || (!strings.HasPrefix(relay, "https://") && !strings.HasPrefix(relay, "http://")) {
		return Subscription{}, errors.New("relay_url 必须为有效的 http(s) 地址")
	}
	devName := strings.TrimSpace(req.DeviceName)
	if devName == "" {
		devName = "iPhone"
	}
	en := 1
	if req.Enabled != nil && !*req.Enabled {
		en = 0
	}
	now := time.Now().UTC()
	_, err := s.db.ExecContext(ctx, `
INSERT INTO push_subscriptions (client_id, device_name, relay_url, push_token, enabled, updated_at, last_error)
VALUES (?, ?, ?, ?, ?, ?, '')
ON CONFLICT(client_id) DO UPDATE SET
	device_name=excluded.device_name,
	relay_url=excluded.relay_url,
	push_token=excluded.push_token,
	enabled=excluded.enabled,
	updated_at=excluded.updated_at,
	last_error='';`,
		cid, devName, relay, tok, en, now.Format(time.RFC3339),
	)
	if err != nil {
		return Subscription{}, err
	}
	if s.logFn != nil {
		s.logFn(ctx, "info", "push", fmt.Sprintf("已更新设备推送订阅：%s", devName))
	}
	return Subscription{
		ClientID:   cid,
		DeviceName: devName,
		RelayURL:   relay,
		Enabled:    en == 1,
		UpdatedAt:  now,
	}, nil
}

// Unregister removes a paired device's push subscription.
func (s *Service) Unregister(ctx context.Context, clientID string) error {
	cid := strings.TrimSpace(clientID)
	if cid == "" {
		return errors.New("client_id 不能为空")
	}
	_, err := s.db.ExecContext(ctx, `DELETE FROM push_subscriptions WHERE client_id = ?;`, cid)
	if err == nil && s.logFn != nil {
		s.logFn(ctx, "info", "push", "已移除设备推送订阅："+cid)
	}
	return err
}

// Status returns current push relay status and registered device summaries (never exposes raw push_token).
func (s *Service) Status(ctx context.Context) (Status, error) {
	s.mu.RLock()
	en := s.enabled
	s.mu.RUnlock()

	st := Status{
		Enabled:         en,
		DefaultRelayURL: s.defaultRelayURL,
		Subscriptions:   []Subscription{},
	}

	_ = s.db.QueryRowContext(ctx, `SELECT COUNT(1) FROM notified_events;`).Scan(&st.TotalNotified)

	rows, err := s.db.QueryContext(ctx, `
SELECT client_id, device_name, relay_url, enabled, updated_at, last_push_at, last_error
FROM push_subscriptions ORDER BY updated_at DESC;`)
	if err != nil {
		return st, err
	}
	defer rows.Close()

	for rows.Next() {
		var sub Subscription
		var enInt int
		var updStr, lastStr string
		if err := rows.Scan(&sub.ClientID, &sub.DeviceName, &sub.RelayURL, &enInt, &updStr, &lastStr, &sub.LastError); err != nil {
			continue
		}
		sub.Enabled = enInt == 1
		sub.UpdatedAt, _ = time.Parse(time.RFC3339, updStr)
		if lastStr != "" {
			if t, err := time.Parse(time.RFC3339, lastStr); err == nil {
				sub.LastPushAt = &t
				if st.LastPushAt == nil || t.After(*st.LastPushAt) {
					tt := t
					st.LastPushAt = &tt
				}
			}
		}
		if sub.Enabled {
			st.ActiveCount++
		}
		if st.LastError == "" && sub.LastError != "" {
			st.LastError = sub.LastError
		}
		st.Subscriptions = append(st.Subscriptions, sub)
	}
	return st, nil
}

// SeedBaseline marks pre-existing sentry events as already seen so the very first scan never spams old recordings.
func (s *Service) SeedBaseline(ctx context.Context, events []domain.EventGroup) {
	s.mu.Lock()
	if s.baselineSeeded {
		s.mu.Unlock()
		return
	}
	s.baselineSeeded = true
	s.mu.Unlock()

	now := time.Now().UTC().Format(time.RFC3339)
	for _, ev := range events {
		if ev.EventType != domain.EventTypeSentry || ev.ID == "" {
			continue
		}
		_, _ = s.db.ExecContext(ctx, `INSERT OR IGNORE INTO notified_events (event_id, notified_at) VALUES (?, ?);`, ev.ID, now)
	}
}

// NotifyNewSentryEvents checks newly discovered sentry events, deduplicates them in SQLite,
// and dispatches alerts through the configured push relay for fresh events.
func (s *Service) NotifyNewSentryEvents(ctx context.Context, events []domain.EventGroup) int {
	s.mu.RLock()
	enabled := s.enabled
	freshWin := s.freshWindow
	seeded := s.baselineSeeded
	s.mu.RUnlock()

	if !seeded {
		s.SeedBaseline(ctx, events)
		return 0
	}

	now := time.Now().UTC()
	sentCount := 0
	for _, ev := range events {
		if ev.EventType != domain.EventTypeSentry || ev.ID == "" {
			continue
		}
		// Atomically claim event_id to guarantee at-most-once notification across scans/restarts.
		res, err := s.db.ExecContext(ctx, `INSERT OR IGNORE INTO notified_events (event_id, notified_at) VALUES (?, ?);`, ev.ID, now.Format(time.RFC3339))
		if err != nil {
			continue
		}
		affected, _ := res.RowsAffected()
		if affected == 0 {
			continue
		}
		if !enabled {
			continue
		}
		// Skip ancient historical events (e.g. swapping in an old SD card) beyond freshWindow.
		if freshWin > 0 && !ev.StartAt.IsZero() && now.Sub(ev.StartAt) > freshWin {
			continue
		}

		if n, err := s.dispatchToAll(ctx, relayPayload{
			EventID:     ev.ID,
			VehicleName: s.vehicleName,
			Camera:      ev.TriggerCamera,
			Reason:      ev.Reason,
			City:        ev.City,
			OccurredAt:  ev.StartAt.UTC().Format(time.RFC3339),
			IsTest:      false,
		}); err == nil && n > 0 {
			sentCount += n
		}
	}
	return sentCount
}

// SendTest sends a test notification to all active subscribed iOS devices.
func (s *Service) SendTest(ctx context.Context) (int, error) {
	return s.dispatchToAll(ctx, relayPayload{
		EventID:     "test-" + time.Now().UTC().Format("20060102-150405"),
		VehicleName: s.vehicleName,
		Camera:      "front",
		Reason:      "test",
		OccurredAt:  time.Now().UTC().Format(time.RFC3339),
		IsTest:      true,
	})
}

type relayPayload struct {
	EventID     string `json:"event_id"`
	VehicleName string `json:"vehicle_name"`
	Camera      string `json:"camera,omitempty"`
	Reason      string `json:"reason,omitempty"`
	City        string `json:"city,omitempty"`
	OccurredAt  string `json:"occurred_at,omitempty"`
	IsTest      bool   `json:"is_test,omitempty"`
}

type subRow struct {
	clientID   string
	deviceName string
	relayURL   string
	pushToken  string
}

func (s *Service) dispatchToAll(ctx context.Context, payload relayPayload) (int, error) {
	rows, err := s.db.QueryContext(ctx, `
SELECT client_id, device_name, relay_url, push_token
FROM push_subscriptions WHERE enabled = 1;`)
	if err != nil {
		return 0, err
	}
	var targets []subRow
	for rows.Next() {
		var r subRow
		if err := rows.Scan(&r.clientID, &r.deviceName, &r.relayURL, &r.pushToken); err == nil {
			targets = append(targets, r)
		}
	}
	_ = rows.Close()

	if len(targets) == 0 {
		return 0, errors.New("当前没有已注册推送的手机设备")
	}

	rawBody, err := json.Marshal(payload)
	if err != nil {
		return 0, err
	}

	sent := 0
	var lastErr error
	for _, tgt := range targets {
		err := s.postRelay(ctx, tgt, rawBody)
		nowStr := time.Now().UTC().Format(time.RFC3339)
		if err != nil {
			lastErr = err
			var goneErr *tokenInvalidError
			if errors.As(err, &goneErr) {
				// Auto-disable stale/revoked tokens so we stop retrying them.
				_, _ = s.db.ExecContext(ctx, `UPDATE push_subscriptions SET enabled = 0, last_error = ? WHERE client_id = ?;`, err.Error(), tgt.clientID)
			} else {
				_, _ = s.db.ExecContext(ctx, `UPDATE push_subscriptions SET last_error = ? WHERE client_id = ?;`, err.Error(), tgt.clientID)
			}
			if s.logFn != nil {
				s.logFn(ctx, "warn", "push", fmt.Sprintf("推送至 %s 失败：%v", tgt.deviceName, err))
			}
			continue
		}
		_, _ = s.db.ExecContext(ctx, `UPDATE push_subscriptions SET last_push_at = ?, last_error = '' WHERE client_id = ?;`, nowStr, tgt.clientID)
		sent++
		if s.logFn != nil {
			kind := "哨兵告警"
			if payload.IsTest {
				kind = "测试通知"
			}
			s.logFn(ctx, "info", "push", fmt.Sprintf("已通过中继发送%s至 %s（%s）", kind, tgt.deviceName, payload.EventID))
		}
	}
	if sent == 0 && lastErr != nil {
		return 0, lastErr
	}
	return sent, nil
}

type tokenInvalidError struct {
	msg string
}

func (e *tokenInvalidError) Error() string { return e.msg }

func (s *Service) postRelay(ctx context.Context, tgt subRow, body []byte) error {
	url := strings.TrimRight(tgt.relayURL, "/") + "/v1/notify"
	req, err := http.NewRequestWithContext(ctx, http.MethodPost, url, bytes.NewReader(body))
	if err != nil {
		return err
	}
	req.Header.Set("Content-Type", "application/json")
	req.Header.Set("Authorization", "Bearer "+tgt.pushToken)

	resp, err := s.httpClient.Do(req)
	if err != nil {
		return err
	}
	defer resp.Body.Close()
	respBytes, _ := io.ReadAll(io.LimitReader(resp.Body, 2048))

	if resp.StatusCode >= 200 && resp.StatusCode < 300 {
		return nil
	}
	msg := strings.TrimSpace(string(respBytes))
	if resp.StatusCode == http.StatusUnauthorized || resp.StatusCode == http.StatusGone {
		return &tokenInvalidError{msg: fmt.Sprintf("推送令牌已失效或被吊销（HTTP %d）", resp.StatusCode)}
	}
	if resp.StatusCode == http.StatusTooManyRequests {
		return fmt.Errorf("触发中继限流保护（HTTP 429）")
	}
	return fmt.Errorf("中继返回 HTTP %d: %s", resp.StatusCode, msg)
}
