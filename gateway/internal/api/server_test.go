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
	"github.com/lzytaro/tesla-sentry/gateway/internal/notify"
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

func TestEndToEndPushRegistrationTestAndSentryTrigger(t *testing.T) {
	tmp := t.TempDir()
	baseFolder := filepath.Join(tmp, "TeslaCam", "SentryClips", "2026-11-27_14-32-00")
	if err := os.MkdirAll(baseFolder, 0o755); err != nil {
		t.Fatal(err)
	}

	writeDummyMP4 := func(path string, mod time.Time) {
		var mp4 bytes.Buffer
		mp4.Write([]byte{0x00, 0x00, 0x00, 0x18, 'f', 't', 'y', 'p', 'i', 's', 'o', 'm', 0, 0, 2, 0, 'i', 's', 'o', 'm', 'm', 'p', '4', '1'})
		if err := os.WriteFile(path, mp4.Bytes(), 0o644); err != nil {
			t.Fatal(err)
		}
		_ = os.Chtimes(path, mod, mod)
	}
	oldMod := time.Now().Add(-2 * time.Hour)
	writeDummyMP4(filepath.Join(baseFolder, "2026-11-27_14-32-00-front.mp4"), oldMod)

	type relayCall struct {
		Auth        string
		EventID     string
		Camera      string
		Reason      string
		VehicleName string
		IsTest      bool
	}
	var calls []relayCall
	relayTS := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		if r.URL.Path != "/v1/notify" {
			http.NotFound(w, r)
			return
		}
		var body struct {
			EventID     string `json:"event_id"`
			Camera      string `json:"camera"`
			Reason      string `json:"reason"`
			VehicleName string `json:"vehicle_name"`
			IsTest      bool   `json:"is_test"`
		}
		_ = json.NewDecoder(r.Body).Decode(&body)
		calls = append(calls, relayCall{
			Auth:        r.Header.Get("Authorization"),
			EventID:     body.EventID,
			Camera:      body.Camera,
			Reason:      body.Reason,
			VehicleName: body.VehicleName,
			IsTest:      body.IsTest,
		})
		w.Header().Set("Content-Type", "application/json")
		_, _ = w.Write([]byte(`{"ok":true}`))
	}))
	defer relayTS.Close()

	cfg := config.Default()
	cfg.DeviceID = "f50-push-test"
	cfg.VehicleName = "Model Y 哨影测试"
	cfg.StorageRoot = tmp
	cfg.DataDir = filepath.Join(tmp, "data")
	cfg.FileSettleSec = 1
	cfg.PushRelayURL = relayTS.URL
	cfg.PushEnabled = true

	src := storage.NewLocalDirSource(cfg.StorageRoot, "local_dir", cfg.FileSettleDuration(), cfg.SpaceWarnPct)
	store, err := index.Open(cfg.DBPath(), src)
	if err != nil {
		t.Fatal(err)
	}
	defer store.Close()

	if err := store.IncrementalScan(context.Background()); err != nil {
		t.Fatal(err)
	}

	notifySvc, err := notify.NewService(store.DB(), cfg.PushRelayURL, cfg.VehicleName, cfg.PushEnabled, nil)
	if err != nil {
		t.Fatal(err)
	}
	existing, _ := store.ListEvents(context.Background(), index.ClipQuery{EventType: domain.EventTypeSentry, Limit: 500})
	notifySvc.SeedBaseline(context.Background(), existing)
	store.SetOnScanComplete(func(ctx context.Context) {
		evs, err := store.ListEvents(ctx, index.ClipQuery{EventType: domain.EventTypeSentry, Limit: 20})
		if err == nil {
			notifySvc.NotifyNewSentryEvents(ctx, evs)
		}
	})

	authSvc, err := auth.NewService(store.DB(), auth.DefaultUsername, auth.DefaultPassword, nil)
	if err != nil {
		t.Fatal(err)
	}
	tsSvc := tailscale.NewService(fakeTSRunner{jsonOut: `{}`}, nil)
	pairSvc := pairing.NewService(store.DB(), 10*time.Minute, func(ctx context.Context) (string, string, string, string, int) {
		return cfg.DeviceID, cfg.VehicleName, "", "100.64.0.1", 8080
	}, nil)
	liveProv := live.NewProvider(store, "")

	srv := NewServer(cfg, src, store, authSvc, pairSvc, tsSvc, liveProv, nil, nil)
	srv.SetNotifyService(notifySvc)
	adminTS := httptest.NewServer(srv.AdminHandler())
	defer adminTS.Close()
	remoteTS := httptest.NewServer(srv.RemoteHandler())
	defer remoteTS.Close()

	// 1. Login admin, change default password, and pair a phone
	jar, _ := cookiejar.New(nil)
	adminClient := &http.Client{Jar: jar}
	if _, err := adminClient.Post(adminTS.URL+"/api/v1/admin/auth/login", "application/json", strings.NewReader(`{"username":"admin","password":"`+auth.DefaultPassword+`"}`)); err != nil {
		t.Fatal(err)
	}
	if _, err := adminClient.Post(adminTS.URL+"/api/v1/admin/auth/change-password", "application/json", strings.NewReader(`{"old_password":"`+auth.DefaultPassword+`","new_password":"PushTestSecure99"}`)); err != nil {
		t.Fatal(err)
	}
	pairRes, err := adminClient.Post(adminTS.URL+"/api/v1/pair/start", "application/json", nil)
	if err != nil {
		t.Fatal(err)
	}
	var pairCode domain.PairingCode
	_ = json.NewDecoder(pairRes.Body).Decode(&pairCode)
	_ = pairRes.Body.Close()

	claimRes, err := http.Post(remoteTS.URL+"/api/v1/pair/claim", "application/json", strings.NewReader(`{"code":"`+pairCode.Code+`","device_name":"iPhone 16 Pro"}`))
	if err != nil {
		t.Fatal(err)
	}
	var cred domain.DeviceCredential
	_ = json.NewDecoder(claimRes.Body).Decode(&cred)
	_ = claimRes.Body.Close()

	// 2. Phone registers opaque push_token
	regBody := `{"push_token":"syp1_opaque_test_token","relay_url":"` + relayTS.URL + `"}`
	regReq, _ := http.NewRequest("POST", remoteTS.URL+"/api/v1/push/register", strings.NewReader(regBody))
	regReq.Header.Set("Authorization", "Bearer "+cred.Token)
	regReq.Header.Set("Content-Type", "application/json")
	regRes, err := http.DefaultClient.Do(regReq)
	if err != nil {
		t.Fatal(err)
	}
	var regSt notify.Status
	if err := json.NewDecoder(regRes.Body).Decode(&regSt); err != nil {
		t.Fatalf("decode push register status: %v", err)
	}
	_ = regRes.Body.Close()
	if regRes.StatusCode != http.StatusOK {
		t.Fatalf("push register expected 200, got %d", regRes.StatusCode)
	}
	if regSt.ActiveCount != 1 || len(regSt.Subscriptions) != 1 {
		t.Fatalf("expected 1 active subscription in register response, got %+v", regSt)
	}

	// 3. Send test notification via device endpoint
	testReq, _ := http.NewRequest("POST", remoteTS.URL+"/api/v1/push/test", nil)
	testReq.Header.Set("Authorization", "Bearer "+cred.Token)
	testRes, err := http.DefaultClient.Do(testReq)
	if err != nil {
		t.Fatal(err)
	}
	_ = testRes.Body.Close()
	if testRes.StatusCode != http.StatusOK {
		t.Fatalf("push test expected 200, got %d", testRes.StatusCode)
	}
	if len(calls) != 1 || !calls[0].IsTest || calls[0].Auth != "Bearer syp1_opaque_test_token" {
		t.Fatalf("unexpected test relay call: %+v", calls)
	}

	// 4. Add a brand new Sentry event and trigger scan -> should notify relay
	nowTs := time.Now().Add(-20 * time.Second).Format("2006-01-02_15-04-05")
	newFolder := filepath.Join(tmp, "TeslaCam", "SentryClips", nowTs)
	if err := os.MkdirAll(newFolder, 0o755); err != nil {
		t.Fatal(err)
	}
	eventJSON := `{"timestamp":"` + time.Now().Add(-20*time.Second).Format(time.RFC3339) + `","city":"Shanghai","reason":"sentry_aware_object_detection","camera":"3"}`
	if err := os.WriteFile(filepath.Join(newFolder, "event.json"), []byte(eventJSON), 0o644); err != nil {
		t.Fatal(err)
	}
	writeDummyMP4(filepath.Join(newFolder, nowTs+"-left_repeater.mp4"), time.Now().Add(-15*time.Second))

	if err := store.IncrementalScan(context.Background()); err != nil {
		t.Fatal(err)
	}
	if len(calls) != 2 {
		t.Fatalf("expected 2 relay calls (test + sentry), got %d: %+v", len(calls), calls)
	}
	if calls[1].IsTest || calls[1].EventID == "" || calls[1].VehicleName != cfg.VehicleName {
		t.Fatalf("unexpected sentry relay call: %+v", calls[1])
	}

	// 5. Revoking the paired phone also removes its push subscription
	revRes, err := adminClient.Post(adminTS.URL+"/api/v1/pair/revoke", "application/json", strings.NewReader(`{"client_id":"`+cred.ClientID+`"}`))
	if err != nil {
		t.Fatal(err)
	}
	_ = revRes.Body.Close()
	if revRes.StatusCode != http.StatusOK {
		t.Fatalf("pair revoke expected 200, got %d", revRes.StatusCode)
	}
	stRes, err := adminClient.Get(adminTS.URL + "/api/v1/admin/push/status")
	if err != nil {
		t.Fatal(err)
	}
	var st notify.Status
	_ = json.NewDecoder(stRes.Body).Decode(&st)
	_ = stRes.Body.Close()
	if st.ActiveCount != 0 {
		t.Fatalf("expected 0 active push subscriptions after pair revoke, got %d", st.ActiveCount)
	}
}

func TestEmptyStorageReturnsJSONArraysNeverNull(t *testing.T) {
	tmp := t.TempDir()
	cfg := config.Default()
	cfg.DeviceID = "f50-empty"
	cfg.StorageRoot = filepath.Join(tmp, "empty-mount")
	_ = os.MkdirAll(cfg.StorageRoot, 0o755)
	cfg.DataDir = filepath.Join(tmp, "data")

	src := storage.NewLocalDirSource(cfg.StorageRoot, "local_dir", 0, 85)
	store, err := index.Open(cfg.DBPath(), src)
	if err != nil {
		t.Fatal(err)
	}
	defer store.Close()

	authSvc, err := auth.NewService(store.DB(), auth.DefaultUsername, auth.DefaultPassword, nil)
	if err != nil {
		t.Fatal(err)
	}
	tsSvc := tailscale.NewService(fakeTSRunner{jsonOut: `{}`}, nil)
	pairSvc := pairing.NewService(store.DB(), 10*time.Minute, func(ctx context.Context) (string, string, string, string, int) {
		return cfg.DeviceID, cfg.VehicleName, "", "100.64.0.1", 8080
	}, nil)
	liveProv := live.NewProvider(store, "")

	srv := NewServer(cfg, src, store, authSvc, pairSvc, tsSvc, liveProv, nil, nil)
	adminTS := httptest.NewServer(srv.AdminHandler())
	defer adminTS.Close()

	jar, _ := cookiejar.New(nil)
	client := &http.Client{Jar: jar}
	_, _ = client.Post(adminTS.URL+"/api/v1/admin/auth/login", "application/json", strings.NewReader(`{"username":"admin","password":"`+auth.DefaultPassword+`"}`))
	_, _ = client.Post(adminTS.URL+"/api/v1/admin/auth/change-password", "application/json", strings.NewReader(`{"old_password":"`+auth.DefaultPassword+`","new_password":"EmptyCheckPass99"}`))

	for _, tc := range []struct {
		path    string
		mustSub string
	}{
		{"/api/v1/storage", `"cameras":[]`},
		{"/api/v1/live/capabilities", `"cameras":[]`},
		{"/api/v1/events", `"events":[]`},
		{"/api/v1/clips", `"clips":[]`},
	} {
		res, err := client.Get(adminTS.URL + tc.path)
		if err != nil {
			t.Fatalf("GET %s failed: %v", tc.path, err)
		}
		var buf bytes.Buffer
		_, _ = buf.ReadFrom(res.Body)
		_ = res.Body.Close()
		if res.StatusCode != http.StatusOK {
			t.Fatalf("GET %s expected 200, got %d: %s", tc.path, res.StatusCode, buf.String())
		}
		if !strings.Contains(buf.String(), tc.mustSub) {
			t.Fatalf("GET %s expected %s (not null), got: %s", tc.path, tc.mustSub, buf.String())
		}
	}
}
