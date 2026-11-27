package pairing

import (
	"context"
	"errors"
	"path/filepath"
	"testing"
	"time"

	"github.com/lzytaro/tesla-sentry/gateway/internal/index"
	"github.com/lzytaro/tesla-sentry/gateway/internal/storage"
)

func TestPairingLifecycle(t *testing.T) {
	tmp := t.TempDir()
	src := storage.NewLocalDirSource(tmp, "local_dir", 0, 85)
	store, err := index.Open(filepath.Join(tmp, "pair.db"), src)
	if err != nil {
		t.Fatal(err)
	}
	defer store.Close()

	now := time.Date(2026, 11, 27, 14, 0, 0, 0, time.UTC)
	svc := NewService(store.DB(), 10*time.Minute, func(ctx context.Context) (string, string, string, string, int) {
		return "f50-test", "Model Y", "f50.tailnet", "100.92.18.7", 8080
	}, nil)
	svc.SetNowFunc(func() time.Time { return now })

	ctx := context.Background()
	code, err := svc.CreateCode(ctx)
	if err != nil {
		t.Fatal(err)
	}
	if len(code.QRDataURL) < 100 || code.QRDataURL[:22] != "data:image/png;base64," {
		t.Fatalf("expected standard PNG QR data URL, got prefix: %q", code.QRDataURL)
	}

	// Claim once succeeds
	cred, err := svc.Claim(ctx, code.Code, "iPhone 15 Pro Max", []byte("pubkey"), "100.64.0.11")
	if err != nil {
		t.Fatalf("claim failed: %v", err)
	}
	if cred.Token == "" || cred.ClientID == "" {
		t.Fatalf("expected non-empty token and client_id")
	}

	// Second claim with same code must be rejected (one-time)
	if _, err := svc.Claim(ctx, code.Code, "Another Phone", nil, "100.64.0.12"); !errors.Is(err, ErrUsedCode) {
		t.Fatalf("expected ErrUsedCode on replay, got: %v", err)
	}

	// Validate token works
	if _, err := svc.ValidateToken(ctx, cred.Token, "100.64.0.11"); err != nil {
		t.Fatalf("expected valid token, got: %v", err)
	}

	// Revoke invalidates token immediately
	if err := svc.Revoke(ctx, cred.ClientID); err != nil {
		t.Fatalf("revoke failed: %v", err)
	}
	if _, err := svc.ValidateToken(ctx, cred.Token, "100.64.0.11"); !errors.Is(err, ErrUnauthorized) {
		t.Fatalf("expected ErrUnauthorized after revoke, got: %v", err)
	}

	// Expired code rejected
	code2, err := svc.CreateCode(ctx)
	if err != nil {
		t.Fatal(err)
	}
	now = now.Add(11 * time.Minute)
	if _, err := svc.Claim(ctx, code2.Code, "Late Phone", nil, "100.64.0.13"); !errors.Is(err, ErrExpiredCode) {
		t.Fatalf("expected ErrExpiredCode, got: %v", err)
	}
}
