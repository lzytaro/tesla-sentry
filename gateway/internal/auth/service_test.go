package auth

import (
	"context"
	"errors"
	"path/filepath"
	"testing"
	"time"

	"github.com/lzytaro/tesla-sentry/gateway/internal/index"
	"github.com/lzytaro/tesla-sentry/gateway/internal/storage"
)

func TestAdminLoginAndForcedPasswordChange(t *testing.T) {
	tmp := t.TempDir()
	src := storage.NewLocalDirSource(tmp, "local_dir", 0, 85)
	store, err := index.Open(filepath.Join(tmp, "auth.db"), src)
	if err != nil {
		t.Fatal(err)
	}
	defer store.Close()

	svc, err := NewService(store.DB(), DefaultUsername, DefaultPassword, nil)
	if err != nil {
		t.Fatal(err)
	}
	ctx := context.Background()

	// Wrong password rejected
	if _, err := svc.Login(ctx, DefaultUsername, "wrong-pass"); !errors.Is(err, ErrInvalidCredentials) {
		t.Fatalf("expected ErrInvalidCredentials, got %v", err)
	}

	// Default credentials succeed with must_change_password=true
	sess, err := svc.Login(ctx, DefaultUsername, DefaultPassword)
	if err != nil {
		t.Fatalf("default login failed: %v", err)
	}
	if !sess.MustChangePassword {
		t.Fatalf("expected must_change_password=true on initial login")
	}

	// Weak or identical password rejected
	if err := svc.ChangePassword(ctx, DefaultUsername, DefaultPassword, "123"); !errors.Is(err, ErrWeakPassword) {
		t.Fatalf("expected ErrWeakPassword, got %v", err)
	}
	if err := svc.ChangePassword(ctx, DefaultUsername, DefaultPassword, DefaultPassword); !errors.Is(err, ErrSamePassword) {
		t.Fatalf("expected ErrSamePassword, got %v", err)
	}

	// Valid password change clears must_change_password
	if err := svc.ChangePassword(ctx, DefaultUsername, DefaultPassword, "MyStrongPass2026!"); err != nil {
		t.Fatalf("change password failed: %v", err)
	}
	validated, err := svc.ValidateSession(ctx, sess.Token)
	if err != nil {
		t.Fatalf("validate session failed: %v", err)
	}
	if validated.MustChangePassword {
		t.Fatalf("expected must_change_password=false after password change")
	}

	// Old password no longer works
	if _, err := svc.Login(ctx, DefaultUsername, DefaultPassword); !errors.Is(err, ErrInvalidCredentials) {
		t.Fatalf("expected old password to be rejected, got %v", err)
	}

	// Logout invalidates session
	if err := svc.Logout(ctx, sess.Token); err != nil {
		t.Fatal(err)
	}
	if _, err := svc.ValidateSession(ctx, sess.Token); !errors.Is(err, ErrUnauthenticated) {
		t.Fatalf("expected ErrUnauthenticated after logout, got %v", err)
	}
}

func TestAdminLoginLockoutAfterFiveFailures(t *testing.T) {
	tmp := t.TempDir()
	src := storage.NewLocalDirSource(tmp, "local_dir", 0, 85)
	store, err := index.Open(filepath.Join(tmp, "lockout.db"), src)
	if err != nil {
		t.Fatal(err)
	}
	defer store.Close()

	now := time.Date(2026, 11, 28, 0, 30, 0, 0, time.UTC)
	svc, err := NewService(store.DB(), DefaultUsername, DefaultPassword, nil)
	if err != nil {
		t.Fatal(err)
	}
	svc.SetNowFunc(func() time.Time { return now })
	ctx := context.Background()

	// 4 wrong attempts -> InvalidCredentialsError with countdown
	for i := 1; i <= 4; i++ {
		_, err := svc.Login(ctx, DefaultUsername, "bad-pass")
		if !errors.Is(err, ErrInvalidCredentials) {
			t.Fatalf("attempt %d: expected ErrInvalidCredentials, got %v", i, err)
		}
	}

	// 5th wrong attempt triggers 5-minute lockout
	_, err = svc.Login(ctx, DefaultUsername, "bad-pass")
	var lockedErr *LockedError
	if !errors.As(err, &lockedErr) {
		t.Fatalf("5th attempt: expected LockedError, got %v", err)
	}

	// Even correct password must be rejected while locked
	now = now.Add(2 * time.Minute)
	_, err = svc.Login(ctx, DefaultUsername, DefaultPassword)
	if !errors.As(err, &lockedErr) {
		t.Fatalf("during lockout: expected LockedError even with valid password, got %v", err)
	}

	// After 5 minutes total, lockout clears and valid password succeeds
	now = now.Add(4 * time.Minute)
	if _, err := svc.Login(ctx, DefaultUsername, DefaultPassword); err != nil {
		t.Fatalf("after lockout expiry: expected login success, got %v", err)
	}
}
