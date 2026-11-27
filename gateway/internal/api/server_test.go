package api

import (
	"bytes"
	"context"
	"encoding/binary"
	"encoding/json"
	"net/http"
	"net/http/cookiejar"
	"net/http/httptest"
	"os"
	"path/filepath"
	"strings"
	"testing"
	"time"

	"github.com/lzytaro/tesla-sentry/gateway/internal/auth"
	"github.com/lzytaro/tesla-sentry/gateway/internal/config"
	"github.com/lzytaro/tesla-sentry/gateway/internal/domain"
	"github.com/lzytaro/tesla-sentry/gateway/internal/index"
	"github.com/lzytaro/tesla-sentry/gateway/internal/live"
	"github.com/lzytaro/tesla-sentry/gateway/internal/pairing"
	"github.com/lzytaro/tesla-sentry/gateway/internal/storage"
	"github.com/lzytaro/tesla-sentry/gateway/internal/tailscale"
	"github.com/lzytaro/tesla-sentry/gateway/internal/telemetry"
)

type fakeTSRunner struct {
	jsonOut string
}

func (f fakeTSRunner) Run(ctx context.Context, name string, args ...string) ([]byte, error) {
	return []byte(f.jsonOut), nil
}

func TestEndToEndRemoteAuthRangeStreamAndLiveFallback(t *testing.T) {
	tmp := t.TempDir()
	tc := filepath.Join(tmp, "TeslaCam", "SentryClips", "2026-11-27_14-32-00")
	if err := os.MkdirAll(tc, 0o755); err != nil {
		t.Fatal(err)
	}

	// Build deterministic 1024-byte valid MP4 with embedded SEI
	spd, gear := 18.0, "D"
	var mp4 bytes.Buffer
	mp4.Write([]byte{0x00, 0x00, 0x00, 0x18, 'f', 't', 'y', 'p', 'i', 's', 'o', 'm', 0, 0, 2, 0, 'i', 's', 'o', 'm', 'm', 'p', '4', '1'})
	sei := telemetry.EncodeTeslaSEIPayload(domain.VideoTelemetry{SpeedKmh: &spd, Gear: &gear})
	pad := bytes.Repeat([]byte{0xAB}, 1024)
	_ = binary.Write(&mp4, binary.BigEndian, uint32(8+len(sei)+len(pad)))
	mp4.WriteString("mdat")
	mp4.Write(sei)
	mp4.Write(pad)

	clipFile := filepath.Join(tc, "2026-11-27_14-32-00-front.mp4")
	if err := os.WriteFile(clipFile, mp4.Bytes(), 0o644); err != nil {
		t.Fatal(err)
	}
	old := time.Now().Add(-2 * time.Minute)
	_ = os.Chtimes(clipFile, old, old)

	cfg := config.Default()
	cfg.DeviceID = "f50-test"
	cfg.StorageRoot = tmp
	cfg.DataDir = filepath.Join(tmp, "data")
	cfg.FileSettleSec = 2

	src := storage.NewLocalDirSource(cfg.StorageRoot, "local_dir", cfg.FileSettleDuration(), cfg.SpaceWarnPct)
	store, err := index.Open(cfg.DBPath(), src)
	if err != nil {
		t.Fatal(err)
	}
	defer store.Close()
	if err := store.IncrementalScan(context.Background()); err != nil {
		t.Fatal(err)
	}

	authSvc, err := auth.NewService(store.DB(), auth.DefaultUsername, auth.DefaultPassword, nil)
	if err != nil {
		t.Fatal(err)
	}
	tsSvc := tailscale.NewService(fakeTSRunner{
		jsonOut: `{"BackendState":"Running","CurrentTailnet":{"Name":"demo.ts.net"},"Self":{"HostName":"f50","DNSName":"f50.demo.ts.net.","TailscaleIPs":["100.92.18.7"]}}`,
	}, nil)
	pairSvc := pairing.NewService(store.DB(), 10*time.Minute, func(ctx context.Context) (string, string, string, string, int) {
		return cfg.DeviceID, cfg.VehicleName, "f50.demo.ts.net", "100.92.18.7", 8080
	}, nil)
	liveProv := live.NewProvider(store, "")

	srv := NewServer(cfg, src, store, authSvc, pairSvc, tsSvc, liveProv, nil, nil)
	adminTS := httptest.NewServer(srv.AdminHandler())
	defer adminTS.Close()
	remoteTS := httptest.NewServer(srv.RemoteHandler())
	defer remoteTS.Close()

	// 1. Unauthenticated remote & admin requests must fail with 401
	res, err := http.Get(remoteTS.URL + "/api/v1/clips")
	if err != nil {
		t.Fatal(err)
	}
	_ = res.Body.Close()
	if res.StatusCode != http.StatusUnauthorized {
		t.Fatalf("expected 401 on unauthenticated remote call, got %d", res.StatusCode)
	}

	unauthAdmin, err := http.Post(adminTS.URL+"/api/v1/pair/start", "application/json", nil)
	if err != nil {
		t.Fatal(err)
	}
	_ = unauthAdmin.Body.Close()
	if unauthAdmin.StatusCode != http.StatusUnauthorized {
		t.Fatalf("expected 401 on unauthenticated admin call, got %d", unauthAdmin.StatusCode)
	}

	// 2. Admin login with default credentials -> must be blocked (403) until password is changed
	jar, _ := cookiejar.New(nil)
	adminClient := &http.Client{Jar: jar}
	loginRes, err := adminClient.Post(adminTS.URL+"/api/v1/admin/auth/login", "application/json", strings.NewReader(`{"username":"admin","password":"`+auth.DefaultPassword+`"}`))
	if err != nil {
		t.Fatal(err)
	}
	_ = loginRes.Body.Close()
	if loginRes.StatusCode != http.StatusOK {
		t.Fatalf("expected 200 on default login, got %d", loginRes.StatusCode)
	}

	blockedRes, err := adminClient.Post(adminTS.URL+"/api/v1/pair/start", "application/json", nil)
	if err != nil {
		t.Fatal(err)
	}
	_ = blockedRes.Body.Close()
	if blockedRes.StatusCode != http.StatusForbidden {
		t.Fatalf("expected 403 password_change_required before changing default password, got %d", blockedRes.StatusCode)
	}

	// Change password -> unlocks admin API
	chRes, err := adminClient.Post(adminTS.URL+"/api/v1/admin/auth/change-password", "application/json", strings.NewReader(`{"old_password":"`+auth.DefaultPassword+`","new_password":"NewSecurePassword99"}`))
	if err != nil {
		t.Fatal(err)
	}
	_ = chRes.Body.Close()
	if chRes.StatusCode != http.StatusOK {
		t.Fatalf("expected 200 on password change, got %d", chRes.StatusCode)
	}

	// 3. Start pairing on local admin listener after auth + password change
	pairRes, err := adminClient.Post(adminTS.URL+"/api/v1/pair/start", "application/json", nil)
	if err != nil {
		t.Fatal(err)
	}
	var pairCode domain.PairingCode
	_ = json.NewDecoder(pairRes.Body).Decode(&pairCode)
	_ = pairRes.Body.Close()
	if pairCode.Code == "" {
		t.Fatalf("expected generated pairing code")
	}

	// 3. Claim code on remote listener
	claimBody := `{"code":"` + pairCode.Code + `","device_name":"iPhone Test"}`
	claimRes, err := http.Post(remoteTS.URL+"/api/v1/pair/claim", "application/json", strings.NewReader(claimBody))
	if err != nil {
		t.Fatal(err)
	}
	var cred domain.DeviceCredential
	_ = json.NewDecoder(claimRes.Body).Decode(&cred)
	_ = claimRes.Body.Close()
	if cred.Token == "" {
		t.Fatalf("expected bearer token after claim")
	}

	// 4. Authenticated clips list & HTTP Range streaming (206 Partial Content)
	req, _ := http.NewRequest("GET", remoteTS.URL+"/api/v1/clips", nil)
	req.Header.Set("Authorization", "Bearer "+cred.Token)
	clipsRes, err := http.DefaultClient.Do(req)
	if err != nil {
		t.Fatal(err)
	}
	var clipList struct {
		Clips []domain.Clip `json:"clips"`
	}
	_ = json.NewDecoder(clipsRes.Body).Decode(&clipList)
	_ = clipsRes.Body.Close()
	if len(clipList.Clips) != 1 {
		t.Fatalf("expected 1 clip, got %d", len(clipList.Clips))
	}
	clipID := clipList.Clips[0].ID

	rangeReq, _ := http.NewRequest("GET", remoteTS.URL+"/api/v1/clips/"+clipID+"/stream", nil)
	rangeReq.Header.Set("Authorization", "Bearer "+cred.Token)
	rangeReq.Header.Set("Range", "bytes=0-127")
	rangeRes, err := http.DefaultClient.Do(rangeReq)
	if err != nil {
		t.Fatal(err)
	}
	_ = rangeRes.Body.Close()
	if rangeRes.StatusCode != http.StatusPartialContent {
		t.Fatalf("expected 206 Partial Content, got %d", rangeRes.StatusCode)
	}
	if !strings.HasPrefix(rangeRes.Header.Get("Content-Range"), "bytes 0-127/") {
		t.Fatalf("unexpected Content-Range: %q", rangeRes.Header.Get("Content-Range"))
	}

	// 5. Download sets attachment header
	dlReq, _ := http.NewRequest("GET", remoteTS.URL+"/api/v1/clips/"+clipID+"/download", nil)
	dlReq.Header.Set("Authorization", "Bearer "+cred.Token)
	dlRes, err := http.DefaultClient.Do(dlReq)
	if err != nil {
		t.Fatal(err)
	}
	_ = dlRes.Body.Close()
	if !strings.Contains(dlRes.Header.Get("Content-Disposition"), "attachment;") {
		t.Fatalf("expected attachment Content-Disposition, got %q", dlRes.Header.Get("Content-Disposition"))
	}

	// 6. Live capabilities degrades gracefully to rolling_clip
	liveReq, _ := http.NewRequest("GET", remoteTS.URL+"/api/v1/live/capabilities", nil)
	liveReq.Header.Set("Authorization", "Bearer "+cred.Token)
	liveRes, err := http.DefaultClient.Do(liveReq)
	if err != nil {
		t.Fatal(err)
	}
	var caps domain.LiveCapabilities
	_ = json.NewDecoder(liveRes.Body).Decode(&caps)
	_ = liveRes.Body.Close()
	if caps.Mode != domain.LiveModeRollingClip || !caps.Supported {
		t.Fatalf("expected rolling_clip fallback, got %+v", caps)
	}
}
