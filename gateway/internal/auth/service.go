package auth

import (
	"context"
	"crypto/hmac"
	"crypto/rand"
	"crypto/sha256"
	"crypto/subtle"
	"database/sql"
	"encoding/hex"
	"errors"
	"fmt"
	"strings"
	"time"
)

const (
	DefaultUsername    = "admin"
	DefaultPassword    = "tesla123"
	SessionCookieName  = "sentry_admin_session"
	sessionTTL         = 24 * time.Hour
	pbkdf2Iterations   = 120000
	minPasswordLength  = 8
	MaxFailedAttempts  = 5
	LockoutDuration    = 5 * time.Minute
)

var (
	ErrInvalidCredentials     = errors.New("账号或密码错误")
	ErrUnauthenticated        = errors.New("请先登录管理后台")
	ErrPasswordChangeRequired = errors.New("首次登录请先修改默认密码")
	ErrWeakPassword           = errors.New("新密码长度至少 8 位")
	ErrSamePassword           = errors.New("新密码不能与当前密码相同")
)

// LockedError is returned when too many consecutive failed login attempts trigger temporary lockout.
type LockedError struct {
	RetryAfter time.Duration
}

func (e *LockedError) Error() string {
	secs := int(e.RetryAfter.Seconds())
	if secs < 1 {
		secs = 1
	}
	mins := (secs + 59) / 60
	return fmt.Sprintf("连续登录失败 %d 次，账号已锁定，请约 %d 分钟后再试", MaxFailedAttempts, mins)
}

// InvalidCredentialsError carries remaining attempts before lockout.
type InvalidCredentialsError struct {
	RemainingAttempts int
}

func (e *InvalidCredentialsError) Error() string {
	if e.RemainingAttempts > 0 {
		return fmt.Sprintf("账号或密码错误，还可尝试 %d 次", e.RemainingAttempts)
	}
	return ErrInvalidCredentials.Error()
}

func (e *InvalidCredentialsError) Unwrap() error {
	return ErrInvalidCredentials
}

// Session describes an authenticated admin session.
type Session struct {
	Token              string    `json:"-"`
	Username           string    `json:"username"`
	MustChangePassword bool      `json:"must_change_password"`
	ExpiresAt          time.Time `json:"expires_at"`
}

// Service manages admin credentials, first-login forced password change, and HTTP sessions in SQLite.
type Service struct {
	db       *sql.DB
	nowFn    func() time.Time
	logEvent func(ctx context.Context, level, category, msg string)
}

// NewService initializes the admin auth service and seeds the default admin account if none exists.
func NewService(db *sql.DB, defaultUser, defaultPass string, logFn func(ctx context.Context, level, category, msg string)) (*Service, error) {
	if strings.TrimSpace(defaultUser) == "" {
		defaultUser = DefaultUsername
	}
	if strings.TrimSpace(defaultPass) == "" {
		defaultPass = DefaultPassword
	}
	s := &Service{
		db:       db,
		nowFn:    func() time.Time { return time.Now().UTC() },
		logEvent: logFn,
	}
	if err := s.ensureDefaultAdmin(context.Background(), defaultUser, defaultPass); err != nil {
		return nil, err
	}
	return s, nil
}

func (s *Service) ensureDefaultAdmin(ctx context.Context, username, password string) error {
	var count int
	if err := s.db.QueryRowContext(ctx, `SELECT COUNT(*) FROM admin_users;`).Scan(&count); err != nil {
		return err
	}
	if count > 0 {
		return nil
	}
	hash, err := hashPassword(password)
	if err != nil {
		return err
	}
	now := s.nowFn().Format(time.RFC3339)
	_, err = s.db.ExecContext(ctx,
		`INSERT INTO admin_users (username, password_hash, must_change_password, updated_at) VALUES (?, ?, 1, ?);`,
		username, hash, now,
	)
	return err
}

// SetNowFunc overrides the clock for deterministic lockout tests.
func (s *Service) SetNowFunc(fn func() time.Time) {
	if fn != nil {
		s.nowFn = fn
	}
}

// Login verifies username and password, enforces 5-failure / 5-minute lockout, and issues a session token.
func (s *Service) Login(ctx context.Context, username, password string) (Session, error) {
	username = strings.TrimSpace(username)
	if username == "" || password == "" {
		return Session{}, ErrInvalidCredentials
	}
	var passHash, lockedUntilStr string
	var mustChangeInt, failedAttempts int
	err := s.db.QueryRowContext(ctx,
		`SELECT password_hash, must_change_password, failed_attempts, locked_until FROM admin_users WHERE username = ?;`, username,
	).Scan(&passHash, &mustChangeInt, &failedAttempts, &lockedUntilStr)
	if errors.Is(err, sql.ErrNoRows) {
		return Session{}, ErrInvalidCredentials
	}
	if err != nil {
		return Session{}, err
	}

	now := s.nowFn()
	if lockedUntilStr != "" {
		if lockedUntil, pErr := time.Parse(time.RFC3339, lockedUntilStr); pErr == nil {
			if now.Before(lockedUntil) {
				return Session{}, &LockedError{RetryAfter: lockedUntil.Sub(now)}
			}
			// Lockout expired: reset failure counter
			failedAttempts = 0
			_, _ = s.db.ExecContext(ctx, `UPDATE admin_users SET failed_attempts = 0, locked_until = '' WHERE username = ?;`, username)
		}
	}

	if !verifyPassword(password, passHash) {
		failedAttempts++
		if failedAttempts >= MaxFailedAttempts {
			lockUntil := now.Add(LockoutDuration)
			_, _ = s.db.ExecContext(ctx,
				`UPDATE admin_users SET failed_attempts = ?, locked_until = ? WHERE username = ?;`,
				failedAttempts, lockUntil.Format(time.RFC3339), username,
			)
			if s.logEvent != nil {
				s.logEvent(ctx, "error", "system", fmt.Sprintf("管理后台连续失败 %d 次，已锁定 5 分钟（%s）", failedAttempts, username))
			}
			return Session{}, &LockedError{RetryAfter: LockoutDuration}
		}
		_, _ = s.db.ExecContext(ctx,
			`UPDATE admin_users SET failed_attempts = ? WHERE username = ?;`,
			failedAttempts, username,
		)
		remaining := MaxFailedAttempts - failedAttempts
		if s.logEvent != nil {
			s.logEvent(ctx, "warn", "system", fmt.Sprintf("管理后台登录失败：密码错误（%s，剩余 %d 次）", username, remaining))
		}
		return Session{}, &InvalidCredentialsError{RemainingAttempts: remaining}
	}

	// Successful login resets failed_attempts & locked_until
	if failedAttempts > 0 || lockedUntilStr != "" {
		_, _ = s.db.ExecContext(ctx, `UPDATE admin_users SET failed_attempts = 0, locked_until = '' WHERE username = ?;`, username)
	}

	rawToken, err := randomHex(32)
	if err != nil {
		return Session{}, err
	}
	expiresAt := now.Add(sessionTTL)
	if _, err := s.db.ExecContext(ctx,
		`INSERT INTO admin_sessions (token_hash, username, created_at, expires_at) VALUES (?, ?, ?, ?);`,
		sha256Hex(rawToken), username, now.Format(time.RFC3339), expiresAt.Format(time.RFC3339),
	); err != nil {
		return Session{}, err
	}
	// Prune expired sessions opportunistically.
	_, _ = s.db.ExecContext(ctx, `DELETE FROM admin_sessions WHERE expires_at < ?;`, now.Format(time.RFC3339))

	if s.logEvent != nil {
		s.logEvent(ctx, "info", "system", "管理员已登录本地后台（"+username+"）")
	}

	return Session{
		Token:              rawToken,
		Username:           username,
		MustChangePassword: mustChangeInt != 0,
		ExpiresAt:          expiresAt,
	}, nil
}

// ValidateSession verifies a session token and reads the current must_change_password flag.
func (s *Service) ValidateSession(ctx context.Context, token string) (Session, error) {
	token = strings.TrimSpace(token)
	if token == "" {
		return Session{}, ErrUnauthenticated
	}
	var username, expStr string
	var mustChangeInt int
	err := s.db.QueryRowContext(ctx, `
		SELECT s.username, s.expires_at, u.must_change_password
		FROM admin_sessions s
		JOIN admin_users u ON u.username = s.username
		WHERE s.token_hash = ?;`,
		sha256Hex(token),
	).Scan(&username, &expStr, &mustChangeInt)
	if errors.Is(err, sql.ErrNoRows) {
		return Session{}, ErrUnauthenticated
	}
	if err != nil {
		return Session{}, err
	}
	exp, err := time.Parse(time.RFC3339, expStr)
	if err != nil || s.nowFn().After(exp) {
		_, _ = s.db.ExecContext(ctx, `DELETE FROM admin_sessions WHERE token_hash = ?;`, sha256Hex(token))
		return Session{}, ErrUnauthenticated
	}
	return Session{
		Token:              token,
		Username:           username,
		MustChangePassword: mustChangeInt != 0,
		ExpiresAt:          exp,
	}, nil
}

// ChangePassword updates the user's password after verifying oldPassword and clears must_change_password.
func (s *Service) ChangePassword(ctx context.Context, username, oldPassword, newPassword string) error {
	if len(newPassword) < minPasswordLength {
		return ErrWeakPassword
	}
	var passHash string
	err := s.db.QueryRowContext(ctx,
		`SELECT password_hash FROM admin_users WHERE username = ?;`, username,
	).Scan(&passHash)
	if err != nil {
		return ErrInvalidCredentials
	}
	if !verifyPassword(oldPassword, passHash) {
		return ErrInvalidCredentials
	}
	if oldPassword == newPassword {
		return ErrSamePassword
	}
	newHash, err := hashPassword(newPassword)
	if err != nil {
		return err
	}
	now := s.nowFn().Format(time.RFC3339)
	if _, err := s.db.ExecContext(ctx,
		`UPDATE admin_users SET password_hash = ?, must_change_password = 0, updated_at = ? WHERE username = ?;`,
		newHash, now, username,
	); err != nil {
		return err
	}
	if s.logEvent != nil {
		s.logEvent(ctx, "info", "system", "管理员密码已更新（"+username+"）")
	}
	return nil
}

// Logout invalidates the given session token.
func (s *Service) Logout(ctx context.Context, token string) error {
	if strings.TrimSpace(token) == "" {
		return nil
	}
	_, err := s.db.ExecContext(ctx, `DELETE FROM admin_sessions WHERE token_hash = ?;`, sha256Hex(strings.TrimSpace(token)))
	return err
}

// IsDefaultPasswordActive reports whether the admin account still requires first-time password change.
func (s *Service) IsDefaultPasswordActive(ctx context.Context) bool {
	var mustChange int
	if err := s.db.QueryRowContext(ctx, `SELECT must_change_password FROM admin_users LIMIT 1;`).Scan(&mustChange); err != nil {
		return false
	}
	return mustChange != 0
}

// hashPassword derives a salted PBKDF2-HMAC-SHA256 hash formatted as "pbkdf2$iter$saltHex$dkHex".
func hashPassword(password string) (string, error) {
	salt := make([]byte, 16)
	if _, err := rand.Read(salt); err != nil {
		return "", err
	}
	dk := pbkdf2SHA256([]byte(password), salt, pbkdf2Iterations, 32)
	return fmt.Sprintf("pbkdf2$%d$%s$%s", pbkdf2Iterations, hex.EncodeToString(salt), hex.EncodeToString(dk)), nil
}

func verifyPassword(password, encoded string) bool {
	parts := strings.Split(encoded, "$")
	if len(parts) != 4 || parts[0] != "pbkdf2" {
		return false
	}
	var iter int
	if _, err := fmt.Sscanf(parts[1], "%d", &iter); err != nil || iter < 10000 {
		return false
	}
	salt, err := hex.DecodeString(parts[2])
	if err != nil {
		return false
	}
	expected, err := hex.DecodeString(parts[3])
	if err != nil {
		return false
	}
	actual := pbkdf2SHA256([]byte(password), salt, iter, len(expected))
	return subtle.ConstantTimeCompare(actual, expected) == 1
}

// pbkdf2SHA256 implements RFC 2898 PBKDF2-HMAC-SHA256 using Go stdlib only (zero external deps / zero CGO).
func pbkdf2SHA256(password, salt []byte, iter, keyLen int) []byte {
	hashLen := sha256.Size
	numBlocks := (keyLen + hashLen - 1) / hashLen
	dk := make([]byte, 0, numBlocks*hashLen)
	var blockBuf [4]byte

	for block := 1; block <= numBlocks; block++ {
		blockBuf[0] = byte(block >> 24)
		blockBuf[1] = byte(block >> 16)
		blockBuf[2] = byte(block >> 8)
		blockBuf[3] = byte(block)

		mac := hmac.New(sha256.New, password)
		mac.Write(salt)
		mac.Write(blockBuf[:])
		u := mac.Sum(nil)
		t := make([]byte, len(u))
		copy(t, u)

		for i := 1; i < iter; i++ {
			mac.Reset()
			mac.Write(u)
			u = mac.Sum(u[:0])
			for j := range t {
				t[j] ^= u[j]
			}
		}
		dk = append(dk, t...)
	}
	return dk[:keyLen]
}

func sha256Hex(raw string) string {
	sum := sha256.Sum256([]byte(raw))
	return hex.EncodeToString(sum[:])
}

func randomHex(nBytes int) (string, error) {
	b := make([]byte, nBytes)
	if _, err := rand.Read(b); err != nil {
		return "", err
	}
	return hex.EncodeToString(b), nil
}
