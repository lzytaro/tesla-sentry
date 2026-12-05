package main

import (
	"bytes"
	"context"
	"encoding/binary"
	"encoding/json"
	"errors"
	"flag"
	"log"
	"net/http"
	"os"
	"os/signal"
	"path/filepath"
	"syscall"
	"time"

	"github.com/lzytaro/tesla-sentry/gateway/internal/api"
	"github.com/lzytaro/tesla-sentry/gateway/internal/auth"
	"github.com/lzytaro/tesla-sentry/gateway/internal/config"
	"github.com/lzytaro/tesla-sentry/gateway/internal/discovery"
	"github.com/lzytaro/tesla-sentry/gateway/internal/domain"
	"github.com/lzytaro/tesla-sentry/gateway/internal/index"
	"github.com/lzytaro/tesla-sentry/gateway/internal/live"
	"github.com/lzytaro/tesla-sentry/gateway/internal/notify"
	"github.com/lzytaro/tesla-sentry/gateway/internal/pairing"
	"github.com/lzytaro/tesla-sentry/gateway/internal/storage"
	"github.com/lzytaro/tesla-sentry/gateway/internal/tailscale"
	"github.com/lzytaro/tesla-sentry/gateway/internal/telemetry"
	"github.com/lzytaro/tesla-sentry/gateway/internal/updater"
	"github.com/lzytaro/tesla-sentry/gateway/internal/webassets"
)

func main() {
	var (
		configPath = flag.String("config", "", "Path to persistent JSON config file (e.g. /etc/tesla-sentry/config.json)")
		storageDir = flag.String("storage", "", "Override TeslaCam storage root path")
		dataDir    = flag.String("data-dir", "", "Override SQLite data directory")
		adminAddr  = flag.String("admin-addr", "", "Override local Wi-Fi admin listen address")
		remoteAddr = flag.String("remote-addr", "", "Optional separate Tailscale remote listen address")
		seedDemo   = flag.Bool("seed-demo", false, "Create a sample 6-camera TeslaCam fixture in storage directory if empty")
	)
	flag.Parse()

	cfg, err := config.Load(*configPath)
	if err != nil {
		log.Fatalf("load config: %v", err)
	}
	if *storageDir != "" {
		cfg.StorageRoot = *storageDir
	}
	if *dataDir != "" {
		cfg.DataDir = *dataDir
	}
	if *adminAddr != "" {
		cfg.AdminListenAddr = *adminAddr
	}
	if *remoteAddr != "" {
		cfg.RemoteListenAddr = *remoteAddr
	}

	if *seedDemo {
		if err := seedDemoTeslaCam(cfg.StorageRoot); err != nil {
			log.Printf("seed demo warning: %v", err)
		}
	}

	src := storage.NewLocalDirSource(cfg.StorageRoot, cfg.StorageMode, cfg.FileSettleDuration(), cfg.SpaceWarnPct)
	store, err := index.Open(cfg.DBPath(), src)
	if err != nil {
		log.Fatalf("open index db: %v", err)
	}
	defer store.Close()

	logFn := func(ctx context.Context, level, cat, msg string) {
		_ = store.AddDiagnostic(ctx, level, cat, msg)
	}

	authSvc, err := auth.NewService(store.DB(), cfg.AdminDefaultUser, cfg.AdminDefaultPassword, logFn)
	if err != nil {
		log.Fatalf("init admin auth: %v", err)
	}

	tsSvc := tailscale.NewService(nil, logFn)
	_ = tsSvc.Status(context.Background())

	pairSvc := pairing.NewService(store.DB(), time.Duration(cfg.PairTTLSec)*time.Second, func(ctx context.Context) (string, string, string, string, int) {
		ts := tsSvc.CachedStatus()
		return cfg.DeviceID, cfg.VehicleName, ts.Hostname, ts.TailscaleIP, cfg.RemotePort
	}, logFn)

	liveProv := live.NewProvider(store, cfg.WebRTCStreamURL)
	updaterSvc := updater.NewService(cfg.GitHubRepo, api.AppVersion, logFn)
	if err := updaterSvc.SetProxyURL(cfg.GitHubProxyURL); err != nil {
		log.Printf("invalid github_proxy_url warning: %v", err)
	}
	notifySvc, err := notify.NewService(store.DB(), cfg.PushRelayURL, cfg.VehicleName, cfg.PushEnabled, logFn)
	if err != nil {
		log.Fatalf("init push notify: %v", err)
	}
	srv := api.NewServer(cfg, src, store, authSvc, pairSvc, tsSvc, liveProv, updaterSvc, webassets.FS())
	srv.SetNotifyService(notifySvc)
	tfMgr := storage.NewTFManager(cfg.StorageRoot, cfg.DataDir, logFn)
	gadgetMgr := storage.NewGadgetManager(tfMgr, cfg.StorageRoot, logFn)
	transcoder := storage.NewPreviewTranscoder(storage.TranscoderConfig{
		FFmpegPath: cfg.FFmpegPath,
		CacheDir:   filepath.Join(cfg.DataDir, "preview-cache"),
		TargetFPS:  cfg.PreviewFPS,
		MaxCacheMB: cfg.PreviewCacheMB,
		LogFn:      logFn,
	})
	srv.SetTFManager(tfMgr)
	srv.SetGadgetManager(gadgetMgr)
	srv.SetPreviewTranscoder(transcoder)

	ctx, stop := signal.NotifyContext(context.Background(), syscall.SIGINT, syscall.SIGTERM)
	defer stop()

	_ = store.AddDiagnostic(ctx, "info", "system", "Tesla Sentry Gateway 服务已启动（v"+api.AppVersion+"）")
	if transcoder.Available() {
		log.Printf("ffmpeg detected (%s): smooth %dfps preview transcoding & background precache enabled", transcoder.BinaryPath(), transcoder.TargetFPS())
		_ = store.AddDiagnostic(ctx, "info", "stream", "已检测到 ffmpeg（"+transcoder.BinaryPath()+"），启用低码率流畅省流与后台预转码")
		transcoder.StartBackgroundWorker(ctx)
	} else {
		log.Printf("ffmpeg not found: preview stream will fall back to zero-reencode 2fps keyframe mode")
	}

	enqueueRecentPretranscodes := func(scanCtx context.Context) {
		if !transcoder.Available() {
			return
		}
		// 1. Pre-transcode the latest rolling clip per camera for instant LiveView / Overview playback.
		if latest, err := store.LatestClipByCamera(scanCtx); err == nil {
			for _, c := range latest {
				if c.Status == domain.ClipStatusReady {
					transcoder.EnqueuePretranscode(c.ID, c.SourcePath, c.Size, c.ModTime)
				}
			}
		}
		// 2. Pre-transcode the trigger segment of the 2 newest Sentry events for instant alert playback.
		if evs, err := store.ListEvents(scanCtx, index.ClipQuery{EventType: domain.EventTypeSentry, Limit: 2}); err == nil {
			for _, ev := range evs {
				clips := ev.Clips
				// Prioritize up to the latest 6 camera clips (1-min trigger window) per event.
				start := 0
				if len(clips) > 6 {
					start = len(clips) - 6
				}
				for _, c := range clips[start:] {
					if c.Status == domain.ClipStatusReady {
						transcoder.EnqueuePretranscode(c.ID, c.SourcePath, c.Size, c.ModTime)
					}
				}
			}
		}
	}
	if cfg.StorageMode == "usb_gadget" {
		go func() {
			runSync := func() {
				attached, gErr := gadgetMgr.EnsureAttachedAuto(ctx)
				if gErr != nil {
					log.Printf("usb gadget auto-attach warning: %v", gErr)
					return
				}
				if !attached {
					return
				}
				res, sErr := gadgetMgr.SyncSnapshotOnce(ctx)
				if sErr != nil {
					log.Printf("usb snapshot sync warning: %v", sErr)
					return
				}
				if res.CopiedFiles > 0 {
					_ = store.IncrementalScan(ctx)
				}
			}
			// Run initial attach/sync asynchronously so HTTP server binds immediately (<100ms).
			runSync()
			ticker := time.NewTicker(35 * time.Second)
			defer ticker.Stop()
			for {
				select {
				case <-ctx.Done():
					return
				case <-ticker.C:
					runSync()
				}
			}
		}()
	}
	if err := store.IncrementalScan(ctx); err != nil {
		log.Printf("initial scan warning: %v", err)
	} else {
		if evs, evErr := store.ListEvents(ctx, index.ClipQuery{EventType: domain.EventTypeSentry, Limit: 200}); evErr == nil {
			notifySvc.SeedBaseline(ctx, evs)
		}
		enqueueRecentPretranscodes(ctx)
	}
	store.SetOnScanComplete(func(scanCtx context.Context) {
		if evs, evErr := store.ListEvents(scanCtx, index.ClipQuery{EventType: domain.EventTypeSentry, Limit: 50}); evErr == nil {
			notifySvc.NotifyNewSentryEvents(scanCtx, evs)
		}
		enqueueRecentPretranscodes(scanCtx)
	})
	api.StartBackgroundWorkers(ctx, cfg, store, tsSvc)

	if discPort, dErr := discovery.StartUDPResponder(ctx, discovery.DefaultUDPPort, func() discovery.Announcement {
		ts := tsSvc.CachedStatus()
		return discovery.Announcement{
			DeviceID:    cfg.DeviceID,
			DisplayName: cfg.DisplayName,
			VehicleName: cfg.VehicleName,
			Port:        cfg.RemotePort,
			TailnetIP:   ts.TailscaleIP,
			AppVersion:  api.AppVersion,
		}
	}); dErr != nil {
		log.Printf("LAN UDP discovery warning: %v", dErr)
	} else {
		log.Printf("LAN UDP discovery responder listening on udp :%d", discPort)
	}

	adminServer := &http.Server{
		Addr:              cfg.AdminListenAddr,
		Handler:           srv.AdminHandler(),
		ReadHeaderTimeout: 10 * time.Second,
	}

	errCh := make(chan error, 2)
	go func() {
		log.Printf("admin & local UI listening on http://%s", cfg.AdminListenAddr)
		if err := adminServer.ListenAndServe(); err != nil && !errors.Is(err, http.ErrServerClosed) {
			errCh <- err
		}
	}()

	var remoteServer *http.Server
	if cfg.RemoteListenAddr != "" && cfg.RemoteListenAddr != cfg.AdminListenAddr {
		remoteServer = &http.Server{
			Addr:              cfg.RemoteListenAddr,
			Handler:           srv.RemoteHandler(),
			ReadHeaderTimeout: 10 * time.Second,
		}
		go func() {
			log.Printf("tailscale remote API listening on http://%s", cfg.RemoteListenAddr)
			if err := remoteServer.ListenAndServe(); err != nil && !errors.Is(err, http.ErrServerClosed) {
				errCh <- err
			}
		}()
	}

	select {
	case <-ctx.Done():
		log.Println("shutting down gateway...")
	case err := <-errCh:
		log.Fatalf("server error: %v", err)
	}

	shutdownCtx, cancel := context.WithTimeout(context.Background(), 5*time.Second)
	defer cancel()
	_ = adminServer.Shutdown(shutdownCtx)
	if remoteServer != nil {
		_ = remoteServer.Shutdown(shutdownCtx)
	}
}

// seedDemoTeslaCam generates a realistic 6-camera TeslaCam sample tree with valid MP4 headers
// and real embedded Tesla SEI protobuf telemetry payloads (for local demo / testing).
func seedDemoTeslaCam(root string) error {
	tcDir := root
	if filepath.Base(root) != "TeslaCam" {
		tcDir = filepath.Join(root, "TeslaCam")
	}
	cams := []string{"front", "back", "left_pillar", "right_pillar", "left_repeater", "right_repeater"}
	oldMod := time.Now().Add(-2 * time.Minute)

	// 1. Sentry event (parked, P gear, 0 km/h, 0 deg, triggered by front)
	sentryTS := time.Now().Add(-25 * time.Minute).Format("2006-01-02_15-04-05")
	sentryDir := filepath.Join(tcDir, "SentryClips", sentryTS)
	if err := os.MkdirAll(sentryDir, 0o755); err != nil {
		return err
	}
	evJSON, _ := json.MarshalIndent(map[string]string{
		"timestamp": time.Now().Add(-25 * time.Minute).Format(time.RFC3339),
		"city":      "地下车库 B2",
		"reason":    "sentry_aware_object_detection",
		"camera":    "0",
	}, "", "  ")
	_ = os.WriteFile(filepath.Join(sentryDir, "event.json"), evJSON, 0o644)

	spd0, steer0, gearP, apOff := 0.0, 0.0, "P", false
	sentryMP4 := buildMinimalMP4WithSEI(&domain.VideoTelemetry{
		SpeedKmh:      &spd0,
		Gear:          &gearP,
		SteeringAngle: &steer0,
		AutopilotOn:   &apOff,
	})
	for _, cam := range cams {
		p := filepath.Join(sentryDir, sentryTS+"-"+cam+".mp4")
		if err := os.WriteFile(p, sentryMP4, 0o644); err != nil {
			return err
		}
		_ = os.Chtimes(p, oldMod, oldMod)
	}

	// 2. Recent driving event (18 km/h, D gear, -14 deg, right turn signal, GPS)
	recentTS := time.Now().Add(-2 * time.Hour).Format("2006-01-02_15-04-05")
	recentDir := filepath.Join(tcDir, "RecentClips")
	if err := os.MkdirAll(recentDir, 0o755); err != nil {
		return err
	}
	spd18, steer14, gearD, turnRight, lat, lon := 18.0, -14.0, "D", "right", 31.2304, 121.4737
	drivingMP4 := buildMinimalMP4WithSEI(&domain.VideoTelemetry{
		SpeedKmh:      &spd18,
		Gear:          &gearD,
		SteeringAngle: &steer14,
		TurnSignal:    &turnRight,
		AutopilotOn:   &apOff,
		Latitude:      &lat,
		Longitude:     &lon,
	})
	for _, cam := range cams {
		p := filepath.Join(recentDir, recentTS+"-"+cam+".mp4")
		if err := os.WriteFile(p, drivingMP4, 0o644); err != nil {
			return err
		}
		_ = os.Chtimes(p, oldMod, oldMod)
	}

	// 3. Saved clip without SEI telemetry (tests graceful hiding of telemetry UI)
	savedTS := time.Now().Add(-18 * time.Hour).Format("2006-01-02_15-04-05")
	savedDir := filepath.Join(tcDir, "SavedClips", savedTS)
	if err := os.MkdirAll(savedDir, 0o755); err != nil {
		return err
	}
	plainMP4 := buildMinimalMP4WithSEI(nil)
	for _, cam := range cams {
		p := filepath.Join(savedDir, savedTS+"-"+cam+".mp4")
		if err := os.WriteFile(p, plainMP4, 0o644); err != nil {
			return err
		}
		_ = os.Chtimes(p, oldMod, oldMod)
	}
	return nil
}

func buildMinimalMP4WithSEI(tel *domain.VideoTelemetry) []byte {
	var buf bytes.Buffer
	// ftyp box (isom / mp42)
	ftyp := []byte{
		0x00, 0x00, 0x00, 0x18, 'f', 't', 'y', 'p',
		'i', 's', 'o', 'm', 0x00, 0x00, 0x02, 0x00,
		'i', 's', 'o', 'm', 'm', 'p', '4', '1',
	}
	buf.Write(ftyp)
	// mdat box containing optional Tesla SEI payload
	var mdatBody bytes.Buffer
	if tel != nil {
		mdatBody.Write(telemetry.EncodeTeslaSEIPayload(*tel))
	} else {
		mdatBody.Write([]byte("sample-no-sei-payload-bytes"))
	}
	_ = binary.Write(&buf, binary.BigEndian, uint32(8+mdatBody.Len()))
	buf.WriteString("mdat")
	buf.Write(mdatBody.Bytes())
	return buf.Bytes()
}
