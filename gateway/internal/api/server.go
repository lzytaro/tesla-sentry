package api

import (
	"bytes"
	"context"
	"database/sql"
	"encoding/json"
	"errors"
	"fmt"
	"io"
	"io/fs"
	"net"
	"net/http"
	"os"
	"path/filepath"
	"runtime"
	"strconv"
	"strings"
	"sync"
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
	"github.com/lzytaro/tesla-sentry/gateway/internal/updater"
)

// AppVersion can be overridden at build time via:
// -ldflags "-X github.com/lzytaro/tesla-sentry/gateway/internal/api.AppVersion=0.2.0"
var AppVersion = "0.1.0"

// Server exposes versioned /api/v1 endpoints and the embedded local F50 web admin console.
type Server struct {
	cfg     config.Config
	source  storage.StorageSource
	store   *index.Store
	auth    *auth.Service
	pairing pairing.PairingService
	ts      *tailscale.Service
	live    live.LiveProvider
	updater *updater.Service
	notify  *notify.Service
	tf         *storage.TFManager
	gadget     *storage.GadgetManager
	transcoder *storage.PreviewTranscoder
	webFS      fs.FS

	telMu    sync.Mutex
	telCache map[string]cachedTimeline
	telOrder []string

	prevMu       sync.Mutex
	prevCache    map[string][]byte
	prevOrder    []string
	prevInFlight map[string]chan struct{}

	chunkMu       sync.Mutex
	chunkCache    map[string]cachedChunkedHeader
	chunkOrder    []string
	chunkInFlight map[string]chan struct{}

	clipMu    sync.Mutex
	clipCache map[string]cachedClipMeta
	clipOrder []string
}

type cachedChunkedHeader struct {
	hdr *storage.ChunkedMP4Header // nil means already optimal or unsupported
}

type cachedClipMeta struct {
	clip     domain.Clip
	cachedAt time.Time
}

type cachedTimeline struct {
	durationSec float64
	timeline    []domain.TimedTelemetry
}

// SetNotifyService attaches the optional relay push notification service.
func (s *Server) SetNotifyService(n *notify.Service) {
	s.notify = n
}

// SetTFManager attaches a custom TF card manager (useful for unit tests).
func (s *Server) SetTFManager(m *storage.TFManager) {
	s.tf = m
}

// SetGadgetManager attaches a custom USB Gadget manager.
func (s *Server) SetGadgetManager(g *storage.GadgetManager) {
	s.gadget = g
}

// SetPreviewTranscoder attaches the optional ffmpeg smooth preview transcoder.
func (s *Server) SetPreviewTranscoder(t *storage.PreviewTranscoder) {
	s.transcoder = t
}

// NewServer constructs an HTTP API server.
func NewServer(
	cfg config.Config,
	source storage.StorageSource,
	store *index.Store,
	authSvc *auth.Service,
	pairSvc pairing.PairingService,
	tsSvc *tailscale.Service,
	liveProv live.LiveProvider,
	updaterSvc *updater.Service,
	webFS fs.FS,
) *Server {
	logFn := func(ctx context.Context, level, cat, msg string) {
		if store != nil {
			_ = store.AddDiagnostic(ctx, level, cat, msg)
		}
	}
	tfMgr := storage.NewTFManager(cfg.StorageRoot, cfg.DataDir, logFn)
	return &Server{
		cfg:     cfg,
		source:  source,
		store:   store,
		auth:    authSvc,
		pairing: pairSvc,
		ts:      tsSvc,
		live:    liveProv,
		updater: updaterSvc,
		tf:      tfMgr,
		gadget:  storage.NewGadgetManager(tfMgr, cfg.StorageRoot, logFn),
		webFS:   webFS,
	}
}

// AdminHandler serves the local Wi-Fi management UI + setup/pairing/diagnostic endpoints + media API.
func (s *Server) AdminHandler() http.Handler {
	return s.buildMux(true)
}

// RemoteHandler serves the Tailscale remote API (requiring paired Bearer token for media/device APIs).
func (s *Server) RemoteHandler() http.Handler {
	return s.buildMux(false)
}

func (s *Server) buildMux(isAdminListener bool) http.Handler {
	mux := http.NewServeMux()

	// Public health & pairing claim endpoints
	mux.HandleFunc("GET /api/v1/health", s.handleHealth)
	mux.HandleFunc("POST /api/v1/pair/claim", s.handlePairClaim)

	// Protected device/media/live APIs (require Bearer token on RemoteHandler; allowed locally on AdminHandler)
	protect := func(h http.HandlerFunc) http.Handler {
		return s.authMiddleware(isAdminListener, h)
	}

	mux.Handle("GET /api/v1/device", protect(s.handleDevice))
	mux.Handle("GET /api/v1/storage", protect(s.handleStorage))
	mux.Handle("GET /api/v1/events", protect(s.handleListEvents))
	mux.Handle("GET /api/v1/events/{id}", protect(s.handleGetEvent))
	mux.Handle("GET /api/v1/clips", protect(s.handleListClips))
	mux.Handle("GET /api/v1/clips/{id}", protect(s.handleGetClip))
	mux.Handle("GET /api/v1/clips/{id}/stream", protect(s.handleStreamClip))
	mux.Handle("GET /api/v1/clips/{id}/download", protect(s.handleDownloadClip))
	mux.Handle("GET /api/v1/clips/{id}/telemetry", protect(s.handleClipTelemetry))
	mux.Handle("GET /api/v1/live/capabilities", protect(s.handleLiveCapabilities))
	mux.Handle("POST /api/v1/live/session", protect(s.handleLiveSession))
	mux.Handle("GET /api/v1/live/rolling/{camera}", protect(s.handleLiveRolling))
	mux.Handle("POST /api/v1/push/register", protect(s.handlePushRegister))
	mux.Handle("POST /api/v1/push/unregister", protect(s.handlePushUnregister))
	mux.Handle("GET /api/v1/push/status", protect(s.handlePushStatus))
	mux.Handle("POST /api/v1/push/test", protect(s.handlePushTest))

	// Local admin-only management endpoints (protected by admin session + forced password change)
	if isAdminListener {
		mux.HandleFunc("GET /api/v1/admin/auth/me", s.handleAdminAuthMe)
		mux.HandleFunc("POST /api/v1/admin/auth/login", s.handleAdminLogin)
		mux.HandleFunc("POST /api/v1/admin/auth/logout", s.handleAdminLogout)
		mux.HandleFunc("POST /api/v1/admin/auth/change-password", s.handleAdminChangePassword)

		adminOnly := func(h http.HandlerFunc) http.Handler {
			return s.adminSessionMiddleware(h)
		}

		mux.Handle("GET /api/v1/tailscale/status", adminOnly(s.handleTailscaleStatus))
		mux.Handle("POST /api/v1/tailscale/auth/start", adminOnly(s.handleTailscaleAuthStart))
		mux.Handle("POST /api/v1/pair/start", adminOnly(s.handlePairStart))
		mux.Handle("GET /api/v1/pair/devices", adminOnly(s.handleListPairedDevices))
		mux.Handle("POST /api/v1/pair/revoke", adminOnly(s.handlePairRevoke))
		mux.Handle("POST /api/v1/storage/scan", adminOnly(s.handleStorageScan))
		mux.Handle("GET /api/v1/storage/tf", adminOnly(s.handleTFInventory))
		mux.Handle("POST /api/v1/storage/tf/mount", adminOnly(s.handleTFMount))
		mux.Handle("POST /api/v1/storage/tf/format", adminOnly(s.handleTFFormat))
		mux.Handle("GET /api/v1/storage/gadget", adminOnly(s.handleGadgetStatus))
		mux.Handle("POST /api/v1/storage/gadget/attach", adminOnly(s.handleGadgetAttach))
		mux.Handle("POST /api/v1/storage/gadget/detach", adminOnly(s.handleGadgetDetach))
		mux.Handle("POST /api/v1/storage/gadget/sync", adminOnly(s.handleGadgetSync))
		mux.Handle("GET /api/v1/diagnostics", adminOnly(s.handleDiagnostics))
		mux.Handle("GET /api/v1/system/version", adminOnly(s.handleSystemVersion))
		mux.Handle("GET /api/v1/system/update/check", adminOnly(s.handleUpdateCheck))
		mux.Handle("GET /api/v1/system/update/progress", adminOnly(s.handleUpdateProgress))
		mux.Handle("POST /api/v1/system/update/apply", adminOnly(s.handleUpdateApply))
		mux.Handle("POST /api/v1/system/update/proxy", adminOnly(s.handleUpdateProxy))
		mux.Handle("POST /api/v1/system/update/upload", adminOnly(s.handleUpdateUpload))
		mux.Handle("GET /api/v1/admin/push/status", adminOnly(s.handlePushStatus))
		mux.Handle("POST /api/v1/admin/push/toggle", adminOnly(s.handlePushToggle))
		mux.Handle("POST /api/v1/admin/push/test", adminOnly(s.handlePushTest))

		if s.webFS != nil {
			fileServer := http.FileServer(http.FS(s.webFS))
			mux.Handle("/", fileServer)
		}
	}

	return withCORS(mux)
}

func (s *Server) authMiddleware(isAdminListener bool, next http.HandlerFunc) http.Handler {
	return http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		token := extractBearerToken(r)
		if token != "" {
			if _, err := s.pairing.ValidateToken(r.Context(), token, clientIP(r)); err != nil {
				writeError(w, http.StatusUnauthorized, "unauthorized", err.Error())
				return
			}
			next(w, r)
			return
		}
		if isAdminListener && s.auth != nil {
			sess, err := s.auth.ValidateSession(r.Context(), extractAdminSessionToken(r))
			if err == nil {
				if sess.MustChangePassword {
					writeError(w, http.StatusForbidden, "password_change_required", auth.ErrPasswordChangeRequired.Error())
					return
				}
				next(w, r)
				return
			}
		}
		writeError(w, http.StatusUnauthorized, "unauthorized", "请先登录或提供有效的设备认证凭据")
	})
}

func (s *Server) adminSessionMiddleware(next http.HandlerFunc) http.Handler {
	return http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		if s.auth == nil {
			writeError(w, http.StatusUnauthorized, "unauthorized", auth.ErrUnauthenticated.Error())
			return
		}
		sess, err := s.auth.ValidateSession(r.Context(), extractAdminSessionToken(r))
		if err != nil {
			writeError(w, http.StatusUnauthorized, "unauthorized", auth.ErrUnauthenticated.Error())
			return
		}
		if sess.MustChangePassword {
			writeError(w, http.StatusForbidden, "password_change_required", auth.ErrPasswordChangeRequired.Error())
			return
		}
		next(w, r)
	})
}

func (s *Server) handleAdminAuthMe(w http.ResponseWriter, r *http.Request) {
	if s.auth == nil {
		writeJSON(w, http.StatusOK, map[string]any{
			"authenticated":           false,
			"must_change_password":    false,
			"default_password_active": false,
		})
		return
	}
	sess, err := s.auth.ValidateSession(r.Context(), extractAdminSessionToken(r))
	if err != nil {
		writeJSON(w, http.StatusOK, map[string]any{
			"authenticated":           false,
			"must_change_password":    false,
			"default_password_active": s.auth.IsDefaultPasswordActive(r.Context()),
		})
		return
	}
	writeJSON(w, http.StatusOK, map[string]any{
		"authenticated":           true,
		"username":                sess.Username,
		"must_change_password":    sess.MustChangePassword,
		"default_password_active": sess.MustChangePassword,
		"expires_at":              sess.ExpiresAt,
	})
}

func (s *Server) handleAdminLogin(w http.ResponseWriter, r *http.Request) {
	if s.auth == nil {
		writeError(w, http.StatusServiceUnavailable, "auth_disabled", "认证服务未初始化")
		return
	}
	var req struct {
		Username string `json:"username"`
		Password string `json:"password"`
	}
	if err := json.NewDecoder(r.Body).Decode(&req); err != nil {
		writeError(w, http.StatusBadRequest, "bad_request", "请求体格式无效")
		return
	}
	sess, err := s.auth.Login(r.Context(), req.Username, req.Password)
	if err != nil {
		var lockedErr *auth.LockedError
		if errors.As(err, &lockedErr) {
			retrySec := int(lockedErr.RetryAfter.Seconds())
			if retrySec < 1 {
				retrySec = 1
			}
			w.Header().Set("Retry-After", strconv.Itoa(retrySec))
			writeJSON(w, http.StatusTooManyRequests, map[string]any{
				"error": map[string]any{
					"code":            "account_locked",
					"message":         lockedErr.Error(),
					"retry_after_sec": retrySec,
				},
			})
			return
		}
		writeError(w, http.StatusUnauthorized, "invalid_credentials", err.Error())
		return
	}
	http.SetCookie(w, &http.Cookie{
		Name:     auth.SessionCookieName,
		Value:    sess.Token,
		Path:     "/",
		HttpOnly: true,
		SameSite: http.SameSiteLaxMode,
		Expires:  sess.ExpiresAt,
	})
	writeJSON(w, http.StatusOK, map[string]any{
		"authenticated":        true,
		"username":             sess.Username,
		"must_change_password": sess.MustChangePassword,
		"expires_at":           sess.ExpiresAt,
	})
}

func (s *Server) handleAdminChangePassword(w http.ResponseWriter, r *http.Request) {
	if s.auth == nil {
		writeError(w, http.StatusServiceUnavailable, "auth_disabled", "认证服务未初始化")
		return
	}
	sess, err := s.auth.ValidateSession(r.Context(), extractAdminSessionToken(r))
	if err != nil {
		writeError(w, http.StatusUnauthorized, "unauthorized", auth.ErrUnauthenticated.Error())
		return
	}
	var req struct {
		OldPassword string `json:"old_password"`
		NewPassword string `json:"new_password"`
	}
	if err := json.NewDecoder(r.Body).Decode(&req); err != nil {
		writeError(w, http.StatusBadRequest, "bad_request", "请求体格式无效")
		return
	}
	if err := s.auth.ChangePassword(r.Context(), sess.Username, req.OldPassword, req.NewPassword); err != nil {
		status := http.StatusBadRequest
		code := "change_password_failed"
		switch {
		case errors.Is(err, auth.ErrInvalidCredentials):
			status = http.StatusUnauthorized
			code = "invalid_old_password"
		case errors.Is(err, auth.ErrWeakPassword):
			code = "weak_password"
		case errors.Is(err, auth.ErrSamePassword):
			code = "same_password"
		}
		writeError(w, status, code, err.Error())
		return
	}
	writeJSON(w, http.StatusOK, map[string]any{
		"ok":                   true,
		"username":             sess.Username,
		"must_change_password": false,
	})
}

func (s *Server) handleAdminLogout(w http.ResponseWriter, r *http.Request) {
	if s.auth != nil {
		_ = s.auth.Logout(r.Context(), extractAdminSessionToken(r))
	}
	http.SetCookie(w, &http.Cookie{
		Name:     auth.SessionCookieName,
		Value:    "",
		Path:     "/",
		MaxAge:   -1,
		HttpOnly: true,
		SameSite: http.SameSiteLaxMode,
	})
	writeJSON(w, http.StatusOK, map[string]any{"ok": true})
}

func extractAdminSessionToken(r *http.Request) string {
	if c, err := r.Cookie(auth.SessionCookieName); err == nil && strings.TrimSpace(c.Value) != "" {
		return strings.TrimSpace(c.Value)
	}
	return strings.TrimSpace(r.Header.Get("X-Admin-Session"))
}

func (s *Server) handleHealth(w http.ResponseWriter, r *http.Request) {
	ts := s.ts.CachedStatus()
	writeJSON(w, http.StatusOK, map[string]any{
		"ok":           true,
		"service":      "shaoying-gateway",
		"version":      AppVersion,
		"device_id":    s.cfg.DeviceID,
		"display_name": s.cfg.DisplayName,
		"vehicle_name": s.cfg.VehicleName,
		"port":         s.cfg.RemotePort,
		"tailnet_ip":   ts.TailscaleIP,
		"time":         time.Now().UTC(),
	})
}

func (s *Server) handleDevice(w http.ResponseWriter, r *http.Request) {
	st := s.store.EnrichStorageStats(r.Context())
	ts := s.ts.CachedStatus()
	if !ts.Installed && ts.BackendState == "" {
		ts = s.ts.Status(r.Context())
	}
	storageState := "disconnected"
	if st.Connected && st.TeslaCamFound && st.Readable {
		storageState = "ready"
		if st.SpaceWarning {
			storageState = "space_warning"
		}
	} else if st.Connected {
		storageState = "degraded"
	}

	writeJSON(w, http.StatusOK, domain.DeviceInfo{
		DeviceID:        s.cfg.DeviceID,
		DisplayName:     s.cfg.DisplayName,
		VehicleName:     s.cfg.VehicleName,
		TailnetHostname: ts.Hostname,
		TailnetIP:       ts.TailscaleIP,
		LocalAddr:       s.cfg.AdminListenAddr,
		LastSeen:        time.Now().UTC(),
		Firmware:        "OpenWrt",
		Version:         AppVersion,
		Arch:            runtime.GOOS + "/" + runtime.GOARCH,
		StorageStatus:   storageState,
		Online:          true,
	})
}

func (s *Server) handleStorage(w http.ResponseWriter, r *http.Request) {
	writeJSON(w, http.StatusOK, s.store.EnrichStorageStats(r.Context()))
}

func (s *Server) handleStorageScan(w http.ResponseWriter, r *http.Request) {
	rebuild := r.URL.Query().Get("rebuild") == "1"
	var err error
	if rebuild {
		err = s.store.Rebuild(r.Context())
	} else {
		err = s.store.IncrementalScan(r.Context())
	}
	if err != nil {
		writeError(w, http.StatusInternalServerError, "scan_failed", err.Error())
		return
	}
	writeJSON(w, http.StatusOK, s.store.EnrichStorageStats(r.Context()))
}

func (s *Server) handleTFInventory(w http.ResponseWriter, r *http.Request) {
	if s.tf == nil {
		writeJSON(w, http.StatusOK, storage.TFInventory{
			Supported:   false,
			StorageRoot: s.cfg.StorageRoot,
			AvailableFS: []string{},
			Tools:       map[string]bool{},
			Disks:       []storage.TFDiskInfo{},
		})
		return
	}
	writeJSON(w, http.StatusOK, s.tf.Inventory(r.Context()))
}

func (s *Server) handleTFMount(w http.ResponseWriter, r *http.Request) {
	if s.tf == nil {
		writeError(w, http.StatusServiceUnavailable, "tf_unavailable", "TF 卡管理服务未初始化")
		return
	}
	var req storage.MountRequest
	if err := json.NewDecoder(r.Body).Decode(&req); err != nil {
		writeError(w, http.StatusBadRequest, "bad_request", "请求体格式无效")
		return
	}
	ctx, cancel := context.WithTimeout(r.Context(), 30*time.Second)
	defer cancel()

	// Prevent simultaneous Linux local mount + Tesla USB Mass Storage Gadget rw mount,
	// which causes block cache conflict and Tesla filesystem mount errors.
	if s.cfg.StorageMode == "usb_gadget" && s.gadget != nil {
		if gst := s.gadget.Status(ctx); gst.Active {
			writeError(w, http.StatusConflict, "gadget_active", "当前处于车机 USB 模拟 U 盘模式且已挂载到车机，不能同时在网关本地常驻挂载（请使用“立即同步车机录像”或先暂停车机模拟）")
			return
		}
	}

	res, err := s.tf.MountReadOnly(ctx, req)
	if err != nil {
		writeError(w, http.StatusBadRequest, "tf_mount_failed", err.Error())
		return
	}
	if res.HasTeslaCam && s.store != nil {
		_ = s.store.IncrementalScan(ctx)
	}
	writeJSON(w, http.StatusOK, res)
}

func (s *Server) handleTFFormat(w http.ResponseWriter, r *http.Request) {
	if s.tf == nil {
		writeError(w, http.StatusServiceUnavailable, "tf_unavailable", "TF 卡管理服务未初始化")
		return
	}
	var req storage.FormatRequest
	if err := json.NewDecoder(r.Body).Decode(&req); err != nil {
		writeError(w, http.StatusBadRequest, "bad_request", "请求体格式无效")
		return
	}
	ctx, cancel := context.WithTimeout(r.Context(), 180*time.Second)
	defer cancel()

	// Cleanly detach USB Gadget before formatting so Tesla releases its SCSI lock,
	// and skip mounting onto StorageRoot (which is the local eMMC snapshot cache dir in usb_gadget mode).
	reattachGadget := false
	if s.gadget != nil && s.cfg.StorageMode == "usb_gadget" {
		gst := s.gadget.Status(ctx)
		if gst.Active {
			_, _ = s.gadget.Detach(ctx, false)
			reattachGadget = true
		} else if gst.Supported {
			reattachGadget = true
		}
		if reattachGadget {
			req.SkipFinalMount = true
		}
	}

	res, err := s.tf.Format(ctx, req)
	if err != nil {
		if reattachGadget && s.gadget != nil {
			_, _ = s.gadget.Attach(ctx, req.Device)
		}
		writeError(w, http.StatusBadRequest, "tf_format_failed", err.Error())
		return
	}
	if reattachGadget && s.gadget != nil {
		s.gadget.ClearSnapshotCache()
		if _, err := s.gadget.Attach(ctx, res.Device); err == nil {
			res.Steps = append(res.Steps, "已刷新块设备缓存并通过 USB 模拟 U 盘重新暴露给特斯拉车机（请等待车机 3~5 秒完成识别）")
		} else {
			res.Steps = append(res.Steps, "格式化已完成，但重新绑定车机 USB 失败："+err.Error())
		}
	}
	if s.store != nil {
		_ = s.store.Rebuild(ctx)
	}
	writeJSON(w, http.StatusOK, res)
}

func (s *Server) handleGadgetStatus(w http.ResponseWriter, r *http.Request) {
	if s.gadget == nil {
		writeJSON(w, http.StatusOK, storage.GadgetStatus{Supported: false})
		return
	}
	writeJSON(w, http.StatusOK, s.gadget.Status(r.Context()))
}

func (s *Server) handleGadgetAttach(w http.ResponseWriter, r *http.Request) {
	if s.gadget == nil {
		writeError(w, http.StatusServiceUnavailable, "gadget_unavailable", "USB Gadget 服务未初始化")
		return
	}
	var req struct {
		Device string `json:"device"`
	}
	_ = json.NewDecoder(r.Body).Decode(&req)

	ctx, cancel := context.WithTimeout(r.Context(), 30*time.Second)
	defer cancel()
	st, err := s.gadget.Attach(ctx, req.Device)
	if err != nil {
		writeError(w, http.StatusBadRequest, "gadget_attach_failed", err.Error())
		return
	}
	// Do NOT run SyncSnapshotOnce (Linux mount -o ro) immediately on the exact millisecond UDC binds:
	// let Tesla's USB host finish enumerating and mounting the filesystem without block contention.
	writeJSON(w, http.StatusOK, st)
}

func (s *Server) handleGadgetDetach(w http.ResponseWriter, r *http.Request) {
	if s.gadget == nil {
		writeError(w, http.StatusServiceUnavailable, "gadget_unavailable", "USB Gadget 服务未初始化")
		return
	}
	ctx, cancel := context.WithTimeout(r.Context(), 15*time.Second)
	defer cancel()
	st, err := s.gadget.Detach(ctx, true)
	if err != nil {
		writeError(w, http.StatusBadRequest, "gadget_detach_failed", err.Error())
		return
	}
	writeJSON(w, http.StatusOK, st)
}

func (s *Server) handleGadgetSync(w http.ResponseWriter, r *http.Request) {
	if s.gadget == nil {
		writeError(w, http.StatusServiceUnavailable, "gadget_unavailable", "USB Gadget 服务未初始化")
		return
	}
	ctx, cancel := context.WithTimeout(r.Context(), 60*time.Second)
	defer cancel()
	res, err := s.gadget.SyncSnapshotOnce(ctx)
	if err != nil {
		writeError(w, http.StatusBadRequest, "gadget_sync_failed", err.Error())
		return
	}
	if s.store != nil {
		_ = s.store.IncrementalScan(ctx)
	}
	writeJSON(w, http.StatusOK, map[string]any{
		"ok":               true,
		"copied_files":     res.CopiedFiles,
		"cache_used_bytes": res.CacheUsedBytes,
		"gadget":           s.gadget.Status(ctx),
	})
}

func (s *Server) handleTailscaleStatus(w http.ResponseWriter, r *http.Request) {
	writeJSON(w, http.StatusOK, s.ts.Status(r.Context()))
}

func (s *Server) handleTailscaleAuthStart(w http.ResponseWriter, r *http.Request) {
	st, err := s.ts.StartAuth(r.Context())
	if err != nil {
		writeJSON(w, http.StatusOK, st)
		return
	}
	writeJSON(w, http.StatusOK, st)
}

func (s *Server) handlePairStart(w http.ResponseWriter, r *http.Request) {
	code, err := s.pairing.CreateCode(r.Context())
	if err != nil {
		writeError(w, http.StatusInternalServerError, "pair_start_failed", err.Error())
		return
	}
	writeJSON(w, http.StatusOK, code)
}

func (s *Server) handlePairClaim(w http.ResponseWriter, r *http.Request) {
	var req struct {
		Code       string `json:"code"`
		DeviceName string `json:"device_name"`
		PublicKey  []byte `json:"public_key"`
	}
	if err := json.NewDecoder(r.Body).Decode(&req); err != nil {
		writeError(w, http.StatusBadRequest, "bad_request", "请求体格式无效")
		return
	}
	cred, err := s.pairing.Claim(r.Context(), req.Code, req.DeviceName, req.PublicKey, clientIP(r))
	if err != nil {
		status := http.StatusBadRequest
		code := "pair_failed"
		switch {
		case errors.Is(err, pairing.ErrExpiredCode):
			status = http.StatusGone
			code = "code_expired"
		case errors.Is(err, pairing.ErrUsedCode):
			status = http.StatusConflict
			code = "code_used"
		case errors.Is(err, pairing.ErrInvalidCode):
			status = http.StatusUnauthorized
			code = "code_invalid"
		}
		writeError(w, status, code, err.Error())
		return
	}
	writeJSON(w, http.StatusOK, cred)
}

func (s *Server) handleListPairedDevices(w http.ResponseWriter, r *http.Request) {
	devs, err := s.pairing.ListDevices(r.Context())
	if err != nil {
		writeError(w, http.StatusInternalServerError, "list_devices_failed", err.Error())
		return
	}
	writeJSON(w, http.StatusOK, map[string]any{"devices": devs})
}

func (s *Server) handlePairRevoke(w http.ResponseWriter, r *http.Request) {
	var req struct {
		ClientID string `json:"client_id"`
	}
	if err := json.NewDecoder(r.Body).Decode(&req); err != nil || strings.TrimSpace(req.ClientID) == "" {
		writeError(w, http.StatusBadRequest, "bad_request", "请指定要撤销的 client_id")
		return
	}
	if err := s.pairing.Revoke(r.Context(), req.ClientID); err != nil {
		if errors.Is(err, sql.ErrNoRows) {
			writeError(w, http.StatusNotFound, "not_found", "未找到对应设备")
			return
		}
		writeError(w, http.StatusInternalServerError, "revoke_failed", err.Error())
		return
	}
	if s.notify != nil {
		_ = s.notify.Unregister(r.Context(), req.ClientID)
	}
	writeJSON(w, http.StatusOK, map[string]any{"revoked": true, "client_id": req.ClientID})
}

func (s *Server) handleListEvents(w http.ResponseWriter, r *http.Request) {
	q := parseClipQuery(r)
	events, err := s.store.ListEvents(r.Context(), q)
	if err != nil {
		writeError(w, http.StatusInternalServerError, "events_failed", err.Error())
		return
	}
	writeJSON(w, http.StatusOK, map[string]any{"events": events, "count": len(events)})
}

func (s *Server) handleGetEvent(w http.ResponseWriter, r *http.Request) {
	ev, err := s.store.GetEvent(r.Context(), r.PathValue("id"))
	if errors.Is(err, sql.ErrNoRows) {
		writeError(w, http.StatusNotFound, "not_found", "事件不存在")
		return
	}
	if err != nil {
		writeError(w, http.StatusInternalServerError, "event_failed", err.Error())
		return
	}
	writeJSON(w, http.StatusOK, ev)
}

func (s *Server) handleListClips(w http.ResponseWriter, r *http.Request) {
	q := parseClipQuery(r)
	clips, err := s.store.ListClips(r.Context(), q)
	if err != nil {
		writeError(w, http.StatusInternalServerError, "clips_failed", err.Error())
		return
	}
	writeJSON(w, http.StatusOK, map[string]any{"clips": clips, "count": len(clips)})
}

func (s *Server) handleGetClip(w http.ResponseWriter, r *http.Request) {
	clip, err := s.store.GetClip(r.Context(), r.PathValue("id"))
	if errors.Is(err, sql.ErrNoRows) {
		writeError(w, http.StatusNotFound, "not_found", "视频片段不存在")
		return
	}
	if err != nil {
		writeError(w, http.StatusInternalServerError, "clip_failed", err.Error())
		return
	}
	writeJSON(w, http.StatusOK, clip)
}

func (s *Server) handleStreamClip(w http.ResponseWriter, r *http.Request) {
	s.serveClipFile(w, r, r.PathValue("id"), false)
}

func (s *Server) handleDownloadClip(w http.ResponseWriter, r *http.Request) {
	s.serveClipFile(w, r, r.PathValue("id"), true)
}

func (s *Server) serveClipFile(w http.ResponseWriter, r *http.Request, clipID string, download bool) {
	clip, err := s.getCachedClip(r.Context(), clipID)
	if errors.Is(err, sql.ErrNoRows) {
		writeError(w, http.StatusNotFound, "not_found", "视频片段不存在")
		return
	}
	if err != nil {
		writeError(w, http.StatusInternalServerError, "clip_failed", err.Error())
		return
	}
	if clip.Status != domain.ClipStatusReady {
		writeError(w, http.StatusUnprocessableEntity, "clip_unsupported", "该视频片段暂不支持播放")
		return
	}

	fileName := filepath.Base(clip.SourcePath)
	quality := strings.ToLower(strings.TrimSpace(r.URL.Query().Get("quality")))
	if !download && quality == "preview" && s.transcoder != nil && s.transcoder.Available() {
		// NEVER block live HTTP streaming requests waiting for cold-miss ffmpeg transcoding!
		// Serve 15fps immediately on cache hit; on cache miss, enqueue background transcode
		// and immediately fall through to the <50ms zero-reencode preview stream.
		if cachedPath, ok := s.transcoder.CachedPath(clip.ID, clip.Size, clip.ModTime); ok && cachedPath != "" {
			if cf, openErr := os.Open(cachedPath); openErr == nil {
				defer cf.Close()
				if info, statErr := cf.Stat(); statErr == nil && info.Size() > 0 {
					fps := s.transcoder.TargetFPS()
					w.Header().Set("Content-Type", "video/mp4")
					w.Header().Set("Accept-Ranges", "bytes")
					w.Header().Set("ETag", fmt.Sprintf(`"%s-p%dfps-%d"`, clip.ID, fps, info.Size()))
					w.Header().Set("Cache-Control", "private, max-age=86400, immutable")
					w.Header().Set("X-Stream-Quality", fmt.Sprintf("preview-%dfps", fps))
					http.ServeContent(w, r, fileName, clip.ModTime, cf)
					return
				}
			}
		} else {
			s.transcoder.EnqueuePretranscode(clip.ID, clip.SourcePath, clip.Size, clip.ModTime)
		}
	}
	if !download && (quality == "preview" || quality == "lite") {
		stride := 1
		if quality == "lite" {
			stride = 2
		}
		if prevBytes, ok := s.getOrBuildPreview(clip, quality, stride); ok {
			w.Header().Set("Content-Type", "video/mp4")
			w.Header().Set("Accept-Ranges", "bytes")
			w.Header().Set("ETag", fmt.Sprintf(`"%s-%s-%d"`, clip.ID, quality, len(prevBytes)))
			w.Header().Set("Cache-Control", "private, max-age=86400, immutable")
			w.Header().Set("X-Stream-Quality", quality)
			http.ServeContent(w, r, fileName, clip.ModTime, bytes.NewReader(prevBytes))
			return
		}
	}

	f, err := s.source.Open(r.Context(), clip.SourcePath)
	if err != nil {
		writeError(w, http.StatusNotFound, "file_unavailable", "原始视频文件当前不可读")
		return
	}
	defer f.Close()

	var stream io.ReadSeeker = f
	etag := fmt.Sprintf(`"%s-%d"`, clip.ID, clip.Size)
	streamQuality := "full"
	if !download {
		if hdr := s.getOrBuildChunkedHeader(clip); hdr != nil {
			stream = hdr.NewVirtualReadSeeker(f)
			etag = fmt.Sprintf(`"%s-gop-%d"`, clip.ID, hdr.TotalSize)
			streamQuality = "full-gop"
		}
	}

	w.Header().Set("Content-Type", "video/mp4")
	w.Header().Set("Accept-Ranges", "bytes")
	w.Header().Set("ETag", etag)
	w.Header().Set("Cache-Control", "private, max-age=86400, immutable")
	w.Header().Set("X-Stream-Quality", streamQuality)
	if download {
		w.Header().Set("Content-Disposition", fmt.Sprintf(`attachment; filename="%s"`, fileName))
	}
	// http.ServeContent handles HTTP Range (206 Partial Content), ETag, If-Range, and resume seamlessly without re-encoding.
	http.ServeContent(w, r, fileName, clip.ModTime, stream)
}

func (s *Server) getCachedClip(ctx context.Context, clipID string) (domain.Clip, error) {
	now := time.Now()
	s.clipMu.Lock()
	if s.clipCache != nil {
		if entry, ok := s.clipCache[clipID]; ok && now.Sub(entry.cachedAt) < 45*time.Second {
			s.clipMu.Unlock()
			return entry.clip, nil
		}
	}
	s.clipMu.Unlock()

	clip, err := s.store.GetClip(ctx, clipID)
	if err != nil {
		return domain.Clip{}, err
	}
	if clip.Status == domain.ClipStatusReady {
		s.clipMu.Lock()
		if s.clipCache == nil {
			s.clipCache = make(map[string]cachedClipMeta)
		}
		if _, exists := s.clipCache[clipID]; !exists {
			s.clipOrder = append(s.clipOrder, clipID)
			for len(s.clipOrder) > 96 {
				evict := s.clipOrder[0]
				s.clipOrder = s.clipOrder[1:]
				delete(s.clipCache, evict)
			}
		}
		s.clipCache[clipID] = cachedClipMeta{clip: clip, cachedAt: now}
		s.clipMu.Unlock()
	}
	return clip, nil
}

func (s *Server) getOrBuildChunkedHeader(clip domain.Clip) *storage.ChunkedMP4Header {
	cacheKey := fmt.Sprintf("%s:%d:%d", clip.ID, clip.Size, clip.ModTime.Unix())
	for {
		s.chunkMu.Lock()
		if s.chunkCache != nil {
			if entry, ok := s.chunkCache[cacheKey]; ok {
				s.chunkMu.Unlock()
				return entry.hdr
			}
		}
		if s.chunkInFlight == nil {
			s.chunkInFlight = make(map[string]chan struct{})
		}
		if waitCh, busy := s.chunkInFlight[cacheKey]; busy {
			s.chunkMu.Unlock()
			<-waitCh
			continue
		}
		doneCh := make(chan struct{})
		s.chunkInFlight[cacheKey] = doneCh
		s.chunkMu.Unlock()

		hdr, err := storage.BuildChunkedMP4Header(clip.SourcePath)
		if err != nil {
			hdr = nil
		}

		s.chunkMu.Lock()
		if s.chunkCache == nil {
			s.chunkCache = make(map[string]cachedChunkedHeader)
		}
		if _, exists := s.chunkCache[cacheKey]; !exists {
			s.chunkOrder = append(s.chunkOrder, cacheKey)
			// Keep up to 36 lightweight MP4 headers (~3-6 MiB RAM max) for instant HTTP Range streaming.
			for len(s.chunkOrder) > 36 {
				evict := s.chunkOrder[0]
				s.chunkOrder = s.chunkOrder[1:]
				delete(s.chunkCache, evict)
			}
		}
		s.chunkCache[cacheKey] = cachedChunkedHeader{hdr: hdr}
		delete(s.chunkInFlight, cacheKey)
		close(doneCh)
		s.chunkMu.Unlock()
		return hdr
	}
}

func (s *Server) getOrBuildPreview(clip domain.Clip, quality string, stride int) ([]byte, bool) {
	cacheKey := clip.ID + ":" + quality
	for {
		s.prevMu.Lock()
		if s.prevCache != nil {
			if data, ok := s.prevCache[cacheKey]; ok {
				s.prevMu.Unlock()
				return data, true
			}
		}
		if s.prevInFlight == nil {
			s.prevInFlight = make(map[string]chan struct{})
		}
		if waitCh, busy := s.prevInFlight[cacheKey]; busy {
			s.prevMu.Unlock()
			<-waitCh
			continue
		}
		doneCh := make(chan struct{})
		s.prevInFlight[cacheKey] = doneCh
		s.prevMu.Unlock()

		data, err := storage.BuildPreviewMP4(clip.SourcePath, stride)

		s.prevMu.Lock()
		delete(s.prevInFlight, cacheKey)
		if err == nil && len(data) > 0 {
			if s.prevCache == nil {
				s.prevCache = make(map[string][]byte)
			}
			if _, exists := s.prevCache[cacheKey]; !exists {
				s.prevOrder = append(s.prevOrder, cacheKey)
				// Keep up to 18 cached previews (~45-60 MiB RAM max) for instant multi-camera replay.
				for len(s.prevOrder) > 18 {
					evict := s.prevOrder[0]
					s.prevOrder = s.prevOrder[1:]
					delete(s.prevCache, evict)
				}
			}
			s.prevCache[cacheKey] = data
			close(doneCh)
			s.prevMu.Unlock()
			return data, true
		}
		close(doneCh)
		s.prevMu.Unlock()
		return nil, false
	}
}

func (s *Server) handleClipTelemetry(w http.ResponseWriter, r *http.Request) {
	clip, err := s.store.GetClip(r.Context(), r.PathValue("id"))
	if errors.Is(err, sql.ErrNoRows) {
		writeError(w, http.StatusNotFound, "not_found", "视频片段不存在")
		return
	}
	if err != nil {
		writeError(w, http.StatusInternalServerError, "clip_failed", err.Error())
		return
	}

	timeline, durSec := s.getOrParseTimeline(r.Context(), clip)
	summary := clip.Telemetry
	if (summary == nil || summary.FieldCount() == 0) && len(timeline) > 0 {
		t0 := timeline[0].Telemetry
		summary = &t0
	}
	if durSec <= 0 {
		durSec = float64(clip.DurationSec)
	}
	writeJSON(w, http.StatusOK, map[string]any{
		"clip_id":       clip.ID,
		"has_telemetry": (summary != nil && summary.FieldCount() > 0) || len(timeline) > 0,
		"duration_sec":  durSec,
		"telemetry":     summary,
		"timeline":      timeline,
	})
}

func (s *Server) getOrParseTimeline(ctx context.Context, clip domain.Clip) ([]domain.TimedTelemetry, float64) {
	s.telMu.Lock()
	if s.telCache != nil {
		if entry, ok := s.telCache[clip.ID]; ok {
			s.telMu.Unlock()
			return entry.timeline, entry.durationSec
		}
	}
	s.telMu.Unlock()

	var timeline []domain.TimedTelemetry
	var durSec float64
	if f, err := s.source.Open(ctx, clip.SourcePath); err == nil {
		defer f.Close()
		parser := telemetry.NewParser()
		if tl, d, pErr := parser.ParseTimelineReadSeeker(f); pErr == nil {
			timeline = tl
			durSec = d
		}
	}
	if timeline == nil {
		timeline = []domain.TimedTelemetry{}
	}
	if len(timeline) == 0 && clip.Telemetry != nil && clip.Telemetry.FieldCount() > 0 {
		timeline = []domain.TimedTelemetry{{OffsetSec: 0, Telemetry: *clip.Telemetry}}
	}

	s.telMu.Lock()
	if s.telCache == nil {
		s.telCache = make(map[string]cachedTimeline)
	}
	if _, exists := s.telCache[clip.ID]; !exists {
		s.telOrder = append(s.telOrder, clip.ID)
		if len(s.telOrder) > 12 {
			evict := s.telOrder[0]
			s.telOrder = s.telOrder[1:]
			delete(s.telCache, evict)
		}
	}
	s.telCache[clip.ID] = cachedTimeline{durationSec: durSec, timeline: timeline}
	s.telMu.Unlock()
	return timeline, durSec
}

func (s *Server) handleLiveCapabilities(w http.ResponseWriter, r *http.Request) {
	caps, err := s.live.Capabilities(r.Context())
	if err != nil {
		writeError(w, http.StatusInternalServerError, "live_probe_failed", err.Error())
		return
	}
	writeJSON(w, http.StatusOK, caps)
}

func (s *Server) handleLiveSession(w http.ResponseWriter, r *http.Request) {
	var req domain.LiveSessionRequest
	_ = json.NewDecoder(r.Body).Decode(&req)
	sess, err := s.live.StartSession(r.Context(), req)
	if err != nil {
		writeError(w, http.StatusInternalServerError, "live_session_failed", err.Error())
		return
	}
	writeJSON(w, http.StatusOK, sess)
}

func (s *Server) handleLiveRolling(w http.ResponseWriter, r *http.Request) {
	camera := domain.NormalizeCamera(r.PathValue("camera")).ID
	latest, err := s.store.LatestClipByCamera(r.Context())
	if err != nil {
		writeError(w, http.StatusInternalServerError, "live_rolling_failed", err.Error())
		return
	}
	clip, ok := latest[camera]
	if !ok {
		writeError(w, http.StatusNotFound, "camera_unavailable", "该摄像头暂无可播放片段")
		return
	}
	s.serveClipFile(w, r, clip.ID, false)
}

func (s *Server) handleDiagnostics(w http.ResponseWriter, r *http.Request) {
	limit, _ := strconv.Atoi(r.URL.Query().Get("limit"))
	logs, err := s.store.ListDiagnostics(r.Context(), limit)
	if err != nil {
		writeError(w, http.StatusInternalServerError, "diag_failed", err.Error())
		return
	}
	writeJSON(w, http.StatusOK, map[string]any{
		"version": AppVersion,
		"arch":    runtime.GOOS + "/" + runtime.GOARCH,
		"logs":    logs,
	})
}

func (s *Server) handleSystemVersion(w http.ResponseWriter, r *http.Request) {
	repo := s.cfg.GitHubRepo
	proxyURL := s.cfg.GitHubProxyURL
	if s.updater != nil {
		repo = s.updater.Repo()
		proxyURL = s.updater.ProxyURL()
	}
	writeJSON(w, http.StatusOK, map[string]any{
		"version":          AppVersion,
		"arch":             runtime.GOOS + "/" + runtime.GOARCH,
		"go_version":       runtime.Version(),
		"config_dir":       "/etc/tesla-sentry",
		"data_dir":         s.cfg.DataDir,
		"github_repo":      repo,
		"github_proxy_url": proxyURL,
		"procd_ready":      runtime.GOOS == "linux",
	})
}

func (s *Server) handleUpdateProxy(w http.ResponseWriter, r *http.Request) {
	if s.updater == nil {
		writeError(w, http.StatusServiceUnavailable, "updater_unavailable", "更新服务未启用")
		return
	}
	var req struct {
		ProxyURL string `json:"proxy_url"`
	}
	if err := json.NewDecoder(r.Body).Decode(&req); err != nil {
		writeError(w, http.StatusBadRequest, "bad_request", "请求体格式无效")
		return
	}
	if err := s.updater.SetProxyURL(req.ProxyURL); err != nil {
		writeError(w, http.StatusBadRequest, "invalid_proxy_url", err.Error())
		return
	}
	writeJSON(w, http.StatusOK, map[string]any{
		"ok":               true,
		"github_proxy_url": s.updater.ProxyURL(),
	})
}

func (s *Server) handleUpdateCheck(w http.ResponseWriter, r *http.Request) {
	if s.updater == nil {
		writeError(w, http.StatusServiceUnavailable, "updater_unavailable", "更新服务未启用")
		return
	}
	q := r.URL.Query()
	override := q.Has("proxy")
	info, err := s.updater.CheckLatestWithProxy(r.Context(), q.Get("proxy"), override)
	if err != nil {
		writeError(w, http.StatusBadGateway, "update_check_failed", err.Error())
		return
	}
	writeJSON(w, http.StatusOK, info)
}

func (s *Server) handleUpdateProgress(w http.ResponseWriter, r *http.Request) {
	if s.updater == nil {
		writeJSON(w, http.StatusOK, updater.UpdateProgress{Stage: "idle", Percent: 0})
		return
	}
	writeJSON(w, http.StatusOK, s.updater.Progress())
}

func (s *Server) handleUpdateApply(w http.ResponseWriter, r *http.Request) {
	if s.updater == nil {
		writeError(w, http.StatusServiceUnavailable, "updater_unavailable", "更新服务未启用")
		return
	}
	var req struct {
		ProxyURL *string `json:"proxy_url"`
	}
	_ = json.NewDecoder(r.Body).Decode(&req)
	override := req.ProxyURL != nil
	proxyVal := ""
	if req.ProxyURL != nil {
		proxyVal = *req.ProxyURL
	}
	res, err := s.updater.ApplyUpgradeWithProxy(r.Context(), proxyVal, override)
	if err != nil {
		writeError(w, http.StatusBadRequest, "update_apply_failed", err.Error())
		return
	}
	writeJSON(w, http.StatusOK, res)
}

func (s *Server) handleUpdateUpload(w http.ResponseWriter, r *http.Request) {
	if s.updater == nil {
		writeError(w, http.StatusServiceUnavailable, "updater_unavailable", "更新服务未启用")
		return
	}
	r.Body = http.MaxBytesReader(w, r.Body, updater.MaxUploadBytes+(2<<20))
	if err := r.ParseMultipartForm(8 << 20); err != nil {
		writeError(w, http.StatusBadRequest, "invalid_upload", "无法解析上传的升级包（请确认文件不超过 40MB）")
		return
	}
	if r.MultipartForm != nil {
		defer r.MultipartForm.RemoveAll()
	}
	file, header, err := r.FormFile("package")
	if err != nil {
		writeError(w, http.StatusBadRequest, "missing_package", "请选择要上传的升级包文件（.tar.gz 或 sentry-gateway）")
		return
	}
	defer file.Close()

	expectedSHA := strings.TrimSpace(r.FormValue("sha256"))
	res, err := s.updater.ApplyUploadedPackage(r.Context(), header.Filename, file, expectedSHA)
	if err != nil {
		writeError(w, http.StatusBadRequest, "update_upload_failed", err.Error())
		return
	}
	writeJSON(w, http.StatusOK, res)
}

func (s *Server) handlePushStatus(w http.ResponseWriter, r *http.Request) {
	if s.notify == nil {
		writeJSON(w, http.StatusOK, notify.Status{Enabled: false, Subscriptions: []notify.Subscription{}})
		return
	}
	st, err := s.notify.Status(r.Context())
	if err != nil {
		writeError(w, http.StatusInternalServerError, "push_status_failed", err.Error())
		return
	}
	writeJSON(w, http.StatusOK, st)
}

func (s *Server) handlePushRegister(w http.ResponseWriter, r *http.Request) {
	if s.notify == nil {
		writeError(w, http.StatusServiceUnavailable, "push_unavailable", "推送服务未初始化")
		return
	}
	var req notify.RegisterRequest
	if err := json.NewDecoder(r.Body).Decode(&req); err != nil {
		writeError(w, http.StatusBadRequest, "bad_request", "请求体格式无效")
		return
	}
	// If called by a paired device over Bearer token, anchor client_id to that paired device.
	if tok := extractBearerToken(r); tok != "" {
		if dev, err := s.pairing.ValidateToken(r.Context(), tok, clientIP(r)); err == nil {
			req.ClientID = dev.ClientID
			if req.DeviceName == "" {
				req.DeviceName = dev.DeviceName
			}
		}
	}
	if _, err := s.notify.Register(r.Context(), req); err != nil {
		writeError(w, http.StatusBadRequest, "push_register_failed", err.Error())
		return
	}
	st, err := s.notify.Status(r.Context())
	if err != nil {
		writeError(w, http.StatusInternalServerError, "push_status_failed", err.Error())
		return
	}
	writeJSON(w, http.StatusOK, st)
}

func (s *Server) handlePushUnregister(w http.ResponseWriter, r *http.Request) {
	if s.notify == nil {
		writeJSON(w, http.StatusOK, map[string]any{"ok": true})
		return
	}
	var req struct {
		ClientID string `json:"client_id"`
	}
	_ = json.NewDecoder(r.Body).Decode(&req)
	if tok := extractBearerToken(r); tok != "" {
		if dev, err := s.pairing.ValidateToken(r.Context(), tok, clientIP(r)); err == nil {
			req.ClientID = dev.ClientID
		}
	}
	if err := s.notify.Unregister(r.Context(), req.ClientID); err != nil {
		writeError(w, http.StatusBadRequest, "push_unregister_failed", err.Error())
		return
	}
	writeJSON(w, http.StatusOK, map[string]any{"ok": true})
}

func (s *Server) handlePushToggle(w http.ResponseWriter, r *http.Request) {
	if s.notify == nil {
		writeError(w, http.StatusServiceUnavailable, "push_unavailable", "推送服务未初始化")
		return
	}
	var req struct {
		Enabled bool `json:"enabled"`
	}
	if err := json.NewDecoder(r.Body).Decode(&req); err != nil {
		writeError(w, http.StatusBadRequest, "bad_request", "请求体格式无效")
		return
	}
	if err := s.notify.SetEnabled(r.Context(), req.Enabled); err != nil {
		writeError(w, http.StatusInternalServerError, "push_toggle_failed", err.Error())
		return
	}
	st, _ := s.notify.Status(r.Context())
	writeJSON(w, http.StatusOK, st)
}

func (s *Server) handlePushTest(w http.ResponseWriter, r *http.Request) {
	if s.notify == nil {
		writeError(w, http.StatusServiceUnavailable, "push_unavailable", "推送服务未初始化")
		return
	}
	n, err := s.notify.SendTest(r.Context())
	if err != nil {
		writeError(w, http.StatusBadGateway, "push_test_failed", err.Error())
		return
	}
	writeJSON(w, http.StatusOK, map[string]any{"sent": n})
}

func parseClipQuery(r *http.Request) index.ClipQuery {
	q := index.ClipQuery{
		EventType: domain.EventType(strings.TrimSpace(r.URL.Query().Get("event_type"))),
		Camera:    strings.TrimSpace(r.URL.Query().Get("camera")),
		Date:      strings.TrimSpace(r.URL.Query().Get("date")),
	}
	if lim, err := strconv.Atoi(r.URL.Query().Get("limit")); err == nil && lim > 0 {
		q.Limit = lim
	}
	if off, err := strconv.Atoi(r.URL.Query().Get("offset")); err == nil && off >= 0 {
		q.Offset = off
	}
	return q
}

func extractBearerToken(r *http.Request) string {
	auth := strings.TrimSpace(r.Header.Get("Authorization"))
	if len(auth) > 7 && strings.EqualFold(auth[:7], "Bearer ") {
		return strings.TrimSpace(auth[7:])
	}
	// Support token query param for AVPlayer HTTP Range streaming URLs where custom headers are inconvenient.
	if tok := strings.TrimSpace(r.URL.Query().Get("token")); tok != "" {
		return tok
	}
	return ""
}

func clientIP(r *http.Request) string {
	host, _, err := net.SplitHostPort(r.RemoteAddr)
	if err != nil {
		return r.RemoteAddr
	}
	return host
}

func writeJSON(w http.ResponseWriter, status int, payload any) {
	w.Header().Set("Content-Type", "application/json; charset=utf-8")
	w.WriteHeader(status)
	_ = json.NewEncoder(w).Encode(payload)
}

func writeError(w http.ResponseWriter, status int, code, msg string) {
	writeJSON(w, status, map[string]any{
		"error": map[string]string{
			"code":    code,
			"message": msg,
		},
	})
}

func withCORS(next http.Handler) http.Handler {
	return http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		w.Header().Set("Access-Control-Allow-Origin", "*")
		w.Header().Set("Access-Control-Allow-Headers", "Authorization, Content-Type, Range")
		w.Header().Set("Access-Control-Allow-Methods", "GET, POST, OPTIONS")
		if r.Method == http.MethodOptions {
			w.WriteHeader(http.StatusNoContent)
			return
		}
		next.ServeHTTP(w, r)
	})
}

// StartBackgroundWorkers periodically scans TeslaCam storage and polls Tailscale status.
func StartBackgroundWorkers(ctx context.Context, cfg config.Config, store *index.Store, ts *tailscale.Service) {
	go func() {
		scanTicker := time.NewTicker(cfg.ScanInterval())
		tsTicker := time.NewTicker(30 * time.Second)
		defer scanTicker.Stop()
		defer tsTicker.Stop()
		for {
			select {
			case <-ctx.Done():
				return
			case <-scanTicker.C:
				_ = store.IncrementalScan(ctx)
			case <-tsTicker.C:
				_ = ts.Status(ctx)
			}
		}
	}()
}
