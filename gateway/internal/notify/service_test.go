package notify

import (
	"context"
	"database/sql"
	"encoding/json"
	"net/http"
	"net/http/httptest"
	"path/filepath"
	"sync"
	"testing"
	"time"

	_ "modernc.org/sqlite"

	"github.com/lzytaro/tesla-sentry/gateway/internal/domain"
)

func openTestDB(t *testing.T) *sql.DB {
	t.Helper()
	db, err := sql.Open("sqlite", "file:"+filepath.Join(t.TempDir(), "test.db"))
	if err != nil {
		t.Fatal(err)
	}
	t.Cleanup(func() { _ = db.Close() })
	return db
}

func TestNotifyDeduplicationBaselineAndInvalidation(t *testing.T) {
	var mu sync.Mutex
	var received []map[string]any
	nextStatus := http.StatusOK

	relay := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		mu.Lock()
		st := nextStatus
		mu.Unlock()
		if r.Header.Get("Authorization") != "Bearer syp1_test_token" {
			w.WriteHeader(http.StatusUnauthorized)
			return
		}
		var body map[string]any
		_ = json.NewDecoder(r.Body).Decode(&body)
		mu.Lock()
		received = append(received, body)
		mu.Unlock()
		w.WriteHeader(st)
		_, _ = w.Write([]byte(`{"sent":true}`))
	}))
	defer relay.Close()

	db := openTestDB(t)
	svc, err := NewService(db, relay.URL, "Model Y", true, nil)
	if err != nil {
		t.Fatal(err)
	}
	svc.SetHTTPClient(relay.Client())

	ctx := context.Background()
	_, err = svc.Register(ctx, RegisterRequest{
		ClientID:   "iphone-1",
		DeviceName: "iPhone 15 Pro",
		PushToken:  "syp1_test_token",
	})
	if err != nil {
		t.Fatal(err)
	}

	// 1. First call seeds baseline without spamming historical sentry clips
	oldEvent := domain.EventGroup{
		ID:            "2026-11-28_10-00-00",
		EventType:     domain.EventTypeSentry,
		StartAt:       time.Now().Add(-5 * time.Minute),
		TriggerCamera: "left",
	}
	if n := svc.NotifyNewSentryEvents(ctx, []domain.EventGroup{oldEvent}); n != 0 {
		t.Fatalf("expected 0 pushes on baseline seed, got %d", n)
	}

	// 2. New fresh sentry event triggers exactly one relay push
	newEvent := domain.EventGroup{
		ID:            "2026-11-28_20-30-00",
		EventType:     domain.EventTypeSentry,
		StartAt:       time.Now().Add(-1 * time.Minute),
		TriggerCamera: "front",
		Reason:        "sentry_aware_object_detection",
		City:          "B2",
	}
	if n := svc.NotifyNewSentryEvents(ctx, []domain.EventGroup{oldEvent, newEvent}); n != 1 {
		t.Fatalf("expected 1 push for new sentry event, got %d", n)
	}
	// Repeating the scan must NOT notify twice
	if n := svc.NotifyNewSentryEvents(ctx, []domain.EventGroup{oldEvent, newEvent}); n != 0 {
		t.Fatalf("expected 0 duplicate pushes, got %d", n)
	}

	// 3. Test notification works
	if n, err := svc.SendTest(ctx); err != nil || n != 1 {
		t.Fatalf("expected test push success, got n=%d err=%v", n, err)
	}

	// 4. 410 Gone from relay auto-disables subscription
	mu.Lock()
	nextStatus = http.StatusGone
	mu.Unlock()
	if _, err := svc.SendTest(ctx); err == nil {
		t.Fatalf("expected error on 410 Gone")
	}
	st, err := svc.Status(ctx)
	if err != nil {
		t.Fatal(err)
	}
	if st.ActiveCount != 0 {
		t.Fatalf("expected stale subscription auto-disabled, active=%d", st.ActiveCount)
	}
}
