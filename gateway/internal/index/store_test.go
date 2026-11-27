package index

import (
	"bytes"
	"context"
	"encoding/binary"
	"os"
	"path/filepath"
	"testing"
	"time"

	"github.com/lzytaro/tesla-sentry/gateway/internal/domain"
	"github.com/lzytaro/tesla-sentry/gateway/internal/storage"
	"github.com/lzytaro/tesla-sentry/gateway/internal/telemetry"
)

func makeTestMP4(tel *domain.VideoTelemetry) []byte {
	var b bytes.Buffer
	b.Write([]byte{0x00, 0x00, 0x00, 0x18, 'f', 't', 'y', 'p', 'i', 's', 'o', 'm', 0, 0, 2, 0, 'i', 's', 'o', 'm', 'm', 'p', '4', '1'})
	var mdat bytes.Buffer
	if tel != nil {
		mdat.Write(telemetry.EncodeTeslaSEIPayload(*tel))
	} else {
		mdat.WriteString("plain-video-frame")
	}
	_ = binary.Write(&b, binary.BigEndian, uint32(8+mdat.Len()))
	b.WriteString("mdat")
	b.Write(mdat.Bytes())
	return b.Bytes()
}

func TestIdempotentSixCamScanAndWritingSkip(t *testing.T) {
	tmp := t.TempDir()
	tc := filepath.Join(tmp, "TeslaCam")
	sentryDir := filepath.Join(tc, "SentryClips", "2026-11-27_14-32-00")
	recentDir := filepath.Join(tc, "RecentClips")
	if err := os.MkdirAll(sentryDir, 0o755); err != nil {
		t.Fatal(err)
	}
	if err := os.MkdirAll(recentDir, 0o755); err != nil {
		t.Fatal(err)
	}

	_ = os.WriteFile(filepath.Join(sentryDir, "event.json"), []byte(`{"camera":"3","city":"地下车库","reason":"sentry"}`), 0o644)

	spd, steer, gear := 0.0, 0.0, "P"
	mp4WithSEI := makeTestMP4(&domain.VideoTelemetry{SpeedKmh: &spd, SteeringAngle: &steer, Gear: &gear})
	settledTime := time.Now().Add(-2 * time.Minute)

	cams := []string{"front", "back", "left_pillar", "right_pillar", "left_repeater", "right_repeater"}
	for _, cam := range cams {
		p := filepath.Join(sentryDir, "2026-11-27_14-32-00-"+cam+".mp4")
		if err := os.WriteFile(p, mp4WithSEI, 0o644); err != nil {
			t.Fatal(err)
		}
		_ = os.Chtimes(p, settledTime, settledTime)
	}

	// Currently-writing file (fresh mtime) must NOT be indexed yet.
	writingPath := filepath.Join(recentDir, "2026-11-27_14-35-00-front.mp4")
	if err := os.WriteFile(writingPath, makeTestMP4(nil), 0o644); err != nil {
		t.Fatal(err)
	}

	// Corrupt/unsupported file must be marked unsupported rather than breaking scan.
	badPath := filepath.Join(recentDir, "2026-11-27_14-30-00-back.mp4")
	if err := os.WriteFile(badPath, []byte("not-an-mp4-header-at-all"), 0o644); err != nil {
		t.Fatal(err)
	}
	_ = os.Chtimes(badPath, settledTime, settledTime)

	src := storage.NewLocalDirSource(tmp, "local_dir", 10*time.Second, 85)
	store, err := Open(filepath.Join(tmp, "data", "index.db"), src)
	if err != nil {
		t.Fatal(err)
	}
	defer store.Close()

	ctx := context.Background()
	if err := store.IncrementalScan(ctx); err != nil {
		t.Fatal(err)
	}
	// Repeat scan must be idempotent (no duplicate events/clips).
	if err := store.IncrementalScan(ctx); err != nil {
		t.Fatal(err)
	}

	clips, err := store.ListClips(ctx, ClipQuery{})
	if err != nil {
		t.Fatal(err)
	}
	// 6 ready sentry clips + 1 unsupported clip; writing clip must be skipped.
	if len(clips) != 7 {
		t.Fatalf("expected 7 indexed clips (6 ready + 1 unsupported), got %d", len(clips))
	}

	events, err := store.ListEvents(ctx, ClipQuery{EventType: domain.EventTypeSentry})
	if err != nil {
		t.Fatal(err)
	}
	if len(events) != 1 {
		t.Fatalf("expected 1 sentry event, got %d", len(events))
	}
	if len(events[0].Cameras) != 6 {
		t.Fatalf("expected 6 cameras ordered symmetrically, got %d", len(events[0].Cameras))
	}
	if events[0].TriggerCamera != "left_pillar" {
		t.Fatalf("expected trigger_camera=left_pillar, got %q", events[0].TriggerCamera)
	}
	if !events[0].HasTelemetry || events[0].Telemetry == nil || *events[0].Telemetry.Gear != "P" {
		t.Fatalf("expected parsed SEI telemetry on sentry event")
	}

	stats := store.EnrichStorageStats(ctx)
	if stats.UnsupportedClips != 1 {
		t.Fatalf("expected 1 unsupported clip, got %d", stats.UnsupportedClips)
	}
}

func TestCorruptSQLiteAutoRecovery(t *testing.T) {
	tmp := t.TempDir()
	tc := filepath.Join(tmp, "TeslaCam", "RecentClips")
	if err := os.MkdirAll(tc, 0o755); err != nil {
		t.Fatal(err)
	}
	clipPath := filepath.Join(tc, "2026-11-27_12-00-00-front.mp4")
	_ = os.WriteFile(clipPath, makeTestMP4(nil), 0o644)
	old := time.Now().Add(-time.Minute)
	_ = os.Chtimes(clipPath, old, old)

	dbPath := filepath.Join(tmp, "data", "corrupt.db")
	_ = os.MkdirAll(filepath.Dir(dbPath), 0o755)
	_ = os.WriteFile(dbPath, []byte("this is definitely corrupted sqlite garbage bytes"), 0o644)

	src := storage.NewLocalDirSource(tmp, "local_dir", 2*time.Second, 85)
	store, err := Open(dbPath, src)
	if err != nil {
		t.Fatalf("expected automatic recovery from corrupt db, got: %v", err)
	}
	defer store.Close()

	if err := store.Rebuild(context.Background()); err != nil {
		t.Fatalf("rebuild after recovery failed: %v", err)
	}
	clips, err := store.ListClips(context.Background(), ClipQuery{})
	if err != nil || len(clips) != 1 {
		t.Fatalf("expected 1 rebuilt clip, got %d (err=%v)", len(clips), err)
	}
}
