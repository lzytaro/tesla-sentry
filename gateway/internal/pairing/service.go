package pairing

import (
	"context"
	"crypto/rand"
	"crypto/sha256"
	"database/sql"
	"encoding/base64"
	"encoding/hex"
	"encoding/json"
	"errors"
	"fmt"
	"math/big"
	"net/url"
	"strings"
	"sync"
	"time"

	qrcode "github.com/skip2/go-qrcode"

	"github.com/lzytaro/tesla-sentry/gateway/internal/domain"
)

var (
	ErrInvalidCode = errors.New("配对码无效或不存在")
	ErrExpiredCode = errors.New("配对码已过期，请重新生成")
	ErrUsedCode    = errors.New("配对码已被使用，每个配对码只能使用一次")
	ErrUnauthorized = errors.New("未授权的设备凭据")
)

// PairingService manages one-time pairing codes and bound iOS client credentials.
type PairingService interface {
	CreateCode(ctx context.Context) (domain.PairingCode, error)
	Claim(ctx context.Context, code string, deviceName string, publicKey []byte, remoteIP string) (domain.DeviceCredential, error)
	ValidateToken(ctx context.Context, token string, remoteIP string) (domain.PairedDevice, error)
	ListDevices(ctx context.Context) ([]domain.PairedDevice, error)
	Revoke(ctx context.Context, clientID string) error
}

// GatewayMetaProvider supplies current gateway identity and Tailscale address when encoding QR/credentials.
type GatewayMetaProvider func(ctx context.Context) (deviceID, vehicleName, tailnetHost, tailnetIP string, remotePort int)

type cachedPairedToken struct {
	device      domain.PairedDevice
	validatedAt time.Time
	touchedAt   time.Time
}

// Service implements PairingService backed by SQLite (storing only SHA-256 hashes of codes and tokens).
type Service struct {
	db         *sql.DB
	ttl        time.Duration
	metaFn     GatewayMetaProvider
	nowFn      func() time.Time
	logEvent   func(ctx context.Context, level, category, msg string)
	cacheMu    sync.Mutex
	tokenCache map[string]cachedPairedToken
}

// NewService constructs a pairing service.
func NewService(db *sql.DB, ttl time.Duration, metaFn GatewayMetaProvider, logFn func(ctx context.Context, level, category, msg string)) *Service {
	if ttl <= 0 {
		ttl = 10 * time.Minute
	}
	return &Service{
		db:         db,
		ttl:        ttl,
		metaFn:     metaFn,
		nowFn:      func() time.Time { return time.Now().UTC() },
		logEvent:   logFn,
		tokenCache: make(map[string]cachedPairedToken),
	}
}

// SetNowFunc overrides the clock for deterministic expiration tests.
func (s *Service) SetNowFunc(fn func() time.Time) {
	if fn != nil {
		s.nowFn = fn
	}
}

// CreateCode generates a one-time 8-digit pairing code (XXXX-XXXX) and stores only its SHA-256 hash.
func (s *Service) CreateCode(ctx context.Context) (domain.PairingCode, error) {
	rawCode, err := generateNumericCode()
	if err != nil {
		return domain.PairingCode{}, err
	}
	now := s.nowFn()
	expiresAt := now.Add(s.ttl)
	codeHash := hashSecret(normalizeCode(rawCode))

	if _, err := s.db.ExecContext(ctx,
		`INSERT INTO pairing_codes (code_hash, created_at, expires_at, used_at) VALUES (?, ?, ?, '');`,
		codeHash, now.Format(time.RFC3339), expiresAt.Format(time.RFC3339),
	); err != nil {
		return domain.PairingCode{}, err
	}

	deviceID, vehicleName, host, ip, port := "", "", "", "", 8080
	if s.metaFn != nil {
		deviceID, vehicleName, host, ip, port = s.metaFn(ctx)
	}
	qrObj := map[string]any{
		"v":         1,
		"device_id": deviceID,
		"vehicle":   vehicleName,
		"host":      host,
		"ip":        ip,
		"port":      port,
		"code":      rawCode,
	}
	qrBytes, _ := json.Marshal(qrObj)
	qrPayload := string(qrBytes)

	var qrDataURL string
	if pngBytes, qErr := qrcode.Encode(qrPayload, qrcode.Medium, 320); qErr == nil {
		qrDataURL = "data:image/png;base64," + base64.StdEncoding.EncodeToString(pngBytes)
	}

	deepLink := buildDeepLink(ip, host, port, rawCode)

	if s.logEvent != nil {
		s.logEvent(ctx, "info", "pairing", "已生成新的一次性手机配对码")
	}

	return domain.PairingCode{
		Code:       rawCode,
		QRPayload:  qrPayload,
		QRDataURL:  qrDataURL,
		DeepLink:   deepLink,
		ExpiresAt:  expiresAt,
		TTLSeconds: int(s.ttl.Seconds()),
	}, nil
}

func buildDeepLink(ip, host string, port int, code string) string {
	target := strings.TrimSpace(ip)
	if target == "" {
		target = strings.TrimSpace(host)
	}
	q := url.Values{}
	if target != "" {
		q.Set("host", target)
	}
	if port > 0 {
		q.Set("port", fmt.Sprintf("%d", port))
	}
	q.Set("code", code)
	return "shaoying://pair?" + q.Encode()
}

// Claim atomically consumes a one-time pairing code and issues a device bearer credential.
func (s *Service) Claim(ctx context.Context, code string, deviceName string, publicKey []byte, remoteIP string) (domain.DeviceCredential, error) {
	norm := normalizeCode(code)
	if len(norm) < 6 {
		return domain.DeviceCredential{}, ErrInvalidCode
	}
	codeHash := hashSecret(norm)
	now := s.nowFn()

	tx, err := s.db.BeginTx(ctx, nil)
	if err != nil {
		return domain.DeviceCredential{}, err
	}
	defer func() { _ = tx.Rollback() }()

	var expiresStr, usedStr string
	err = tx.QueryRowContext(ctx,
		`SELECT expires_at, used_at FROM pairing_codes WHERE code_hash = ?;`, codeHash,
	).Scan(&expiresStr, &usedStr)
	if errors.Is(err, sql.ErrNoRows) {
		return domain.DeviceCredential{}, ErrInvalidCode
	}
	if err != nil {
		return domain.DeviceCredential{}, err
	}
	if usedStr != "" {
		return domain.DeviceCredential{}, ErrUsedCode
	}
	expiresAt, err := time.Parse(time.RFC3339, expiresStr)
	if err != nil || now.After(expiresAt) {
		return domain.DeviceCredential{}, ErrExpiredCode
	}

	res, err := tx.ExecContext(ctx,
		`UPDATE pairing_codes SET used_at = ? WHERE code_hash = ? AND used_at = '';`,
		now.Format(time.RFC3339), codeHash,
	)
	if err != nil {
		return domain.DeviceCredential{}, err
	}
	affected, _ := res.RowsAffected()
	if affected == 0 {
		return domain.DeviceCredential{}, ErrUsedCode
	}

	clientID, err := randomHex(8)
	if err != nil {
		return domain.DeviceCredential{}, err
	}
	clientID = "ios-" + clientID
	rawToken, err := randomHex(32)
	if err != nil {
		return domain.DeviceCredential{}, err
	}
	tokenHash := hashSecret(rawToken)
	if strings.TrimSpace(deviceName) == "" {
		deviceName = "iPhone"
	}
	pubB64 := base64.StdEncoding.EncodeToString(publicKey)

	if _, err := tx.ExecContext(ctx,
		`INSERT INTO paired_devices (client_id, device_name, token_hash, public_key, remote_ip, paired_at, last_used_at, revoked)
		 VALUES (?, ?, ?, ?, ?, ?, ?, 0);`,
		clientID, deviceName, tokenHash, pubB64, remoteIP, now.Format(time.RFC3339), now.Format(time.RFC3339),
	); err != nil {
		return domain.DeviceCredential{}, err
	}

	if err := tx.Commit(); err != nil {
		return domain.DeviceCredential{}, err
	}

	deviceID, vehicleName, host, ip, port := "", "", "", "", 8080
	if s.metaFn != nil {
		deviceID, vehicleName, host, ip, port = s.metaFn(ctx)
	}
	if s.logEvent != nil {
		s.logEvent(ctx, "info", "pairing", fmt.Sprintf("新设备已配对：%s", deviceName))
	}

	return domain.DeviceCredential{
		ClientID:        clientID,
		DeviceName:      deviceName,
		Token:           rawToken,
		GatewayDeviceID: deviceID,
		VehicleName:     vehicleName,
		TailnetHostname: host,
		TailnetIP:       ip,
		RemotePort:      port,
		PairedAt:        now,
	}, nil
}

// ValidateToken verifies a bearer token and updates last_used_at (throttled to avoid
// serializing concurrent multi-camera HTTP Range requests behind SQLite write locks).
func (s *Service) ValidateToken(ctx context.Context, token string, remoteIP string) (domain.PairedDevice, error) {
	if strings.TrimSpace(token) == "" {
		return domain.PairedDevice{}, ErrUnauthorized
	}
	tokenHash := hashSecret(strings.TrimSpace(token))
	now := s.nowFn()

	s.cacheMu.Lock()
	if entry, ok := s.tokenCache[tokenHash]; ok && now.Sub(entry.validatedAt) < 5*time.Minute {
		dev := entry.device
		needTouch := now.Sub(entry.touchedAt) >= 60*time.Second || (remoteIP != "" && remoteIP != dev.RemoteIP)
		if needTouch {
			entry.touchedAt = now
			if remoteIP != "" {
				dev.RemoteIP = remoteIP
				entry.device = dev
			}
			s.tokenCache[tokenHash] = entry
		}
		s.cacheMu.Unlock()
		if needTouch {
			go func(cid, ip string, ts time.Time) {
				bgCtx, cancel := context.WithTimeout(context.Background(), 3*time.Second)
				defer cancel()
				_, _ = s.db.ExecContext(bgCtx,
					`UPDATE paired_devices SET last_used_at = ?, remote_ip = CASE WHEN ? != '' THEN ? ELSE remote_ip END WHERE client_id = ?;`,
					ts.Format(time.RFC3339), ip, ip, cid,
				)
			}(dev.ClientID, remoteIP, now)
		}
		return dev, nil
	}
	s.cacheMu.Unlock()

	var dev domain.PairedDevice
	var pairedStr, lastStr string
	var revokedInt int

	err := s.db.QueryRowContext(ctx,
		`SELECT client_id, device_name, remote_ip, paired_at, last_used_at, revoked
		 FROM paired_devices WHERE token_hash = ?;`, tokenHash,
	).Scan(&dev.ClientID, &dev.DeviceName, &dev.RemoteIP, &pairedStr, &lastStr, &revokedInt)
	if errors.Is(err, sql.ErrNoRows) {
		return domain.PairedDevice{}, ErrUnauthorized
	}
	if err != nil {
		return domain.PairedDevice{}, err
	}
	if revokedInt != 0 {
		return domain.PairedDevice{}, ErrUnauthorized
	}
	dev.PairedAt, _ = time.Parse(time.RFC3339, pairedStr)
	if lastStr != "" {
		if t, pErr := time.Parse(time.RFC3339, lastStr); pErr == nil {
			dev.LastUsedAt = &t
		}
	}
	if remoteIP != "" {
		dev.RemoteIP = remoteIP
	}
	dev.LastUsedAt = &now

	_, _ = s.db.ExecContext(ctx,
		`UPDATE paired_devices SET last_used_at = ?, remote_ip = CASE WHEN ? != '' THEN ? ELSE remote_ip END WHERE client_id = ?;`,
		now.Format(time.RFC3339), remoteIP, remoteIP, dev.ClientID,
	)

	s.cacheMu.Lock()
	if s.tokenCache == nil {
		s.tokenCache = make(map[string]cachedPairedToken)
	}
	s.tokenCache[tokenHash] = cachedPairedToken{
		device:      dev,
		validatedAt: now,
		touchedAt:   now,
	}
	s.cacheMu.Unlock()
	return dev, nil
}

// ListDevices returns all non-revoked paired iOS devices.
func (s *Service) ListDevices(ctx context.Context) ([]domain.PairedDevice, error) {
	rows, err := s.db.QueryContext(ctx,
		`SELECT client_id, device_name, remote_ip, paired_at, last_used_at, revoked
		 FROM paired_devices WHERE revoked = 0 ORDER BY paired_at DESC;`,
	)
	if err != nil {
		return nil, err
	}
	defer rows.Close()

	out := []domain.PairedDevice{}
	for rows.Next() {
		var dev domain.PairedDevice
		var pairedStr, lastStr string
		var revokedInt int
		if err := rows.Scan(&dev.ClientID, &dev.DeviceName, &dev.RemoteIP, &pairedStr, &lastStr, &revokedInt); err != nil {
			return nil, err
		}
		dev.Revoked = revokedInt != 0
		dev.PairedAt, _ = time.Parse(time.RFC3339, pairedStr)
		if lastStr != "" {
			if t, pErr := time.Parse(time.RFC3339, lastStr); pErr == nil {
				dev.LastUsedAt = &t
			}
		}
		out = append(out, dev)
	}
	return out, nil
}

// Revoke disables a previously paired iOS device immediately.
func (s *Service) Revoke(ctx context.Context, clientID string) error {
	res, err := s.db.ExecContext(ctx, `UPDATE paired_devices SET revoked = 1 WHERE client_id = ?;`, clientID)
	if err != nil {
		return err
	}
	n, _ := res.RowsAffected()
	if n == 0 {
		return sql.ErrNoRows
	}
	s.cacheMu.Lock()
	for k, v := range s.tokenCache {
		if v.device.ClientID == clientID {
			delete(s.tokenCache, k)
		}
	}
	s.cacheMu.Unlock()
	if s.logEvent != nil {
		s.logEvent(ctx, "warn", "pairing", fmt.Sprintf("已撤销设备访问权限：%s", clientID))
	}
	return nil
}

func normalizeCode(code string) string {
	s := strings.ToUpper(strings.TrimSpace(code))
	s = strings.ReplaceAll(s, "-", "")
	s = strings.ReplaceAll(s, " ", "")
	return s
}

func hashSecret(raw string) string {
	sum := sha256.Sum256([]byte(raw))
	return hex.EncodeToString(sum[:])
}

func generateNumericCode() (string, error) {
	digits := make([]byte, 8)
	ten := big.NewInt(10)
	for i := range digits {
		n, err := rand.Int(rand.Reader, ten)
		if err != nil {
			return "", err
		}
		digits[i] = byte('0' + n.Int64())
	}
	return string(digits[:4]) + "-" + string(digits[4:]), nil
}

func randomHex(nBytes int) (string, error) {
	b := make([]byte, nBytes)
	if _, err := rand.Read(b); err != nil {
		return "", err
	}
	return hex.EncodeToString(b), nil
}
