package storage

import (
	"context"
	"errors"
	"fmt"
	"os"
	"os/exec"
	"path/filepath"
	"sort"
	"strconv"
	"strings"
	"sync"
	"syscall"
	"time"
)

const (
	defaultPreviewFPS       = 15
	defaultPreviewWidth     = 480
	defaultPreviewMaxMB     = 300
	defaultTranscodeTimeout = 45 * time.Second
	minPreviewDiskFreeBytes = 512 << 20 // Keep at least 512 MiB free on partition
)

// TranscoderConfig configures optional ffmpeg-based smooth preview transcoding.
type TranscoderConfig struct {
	FFmpegPath   string // Optional explicit path; auto-detected when empty.
	CacheDir     string // Directory for cached preview MP4s (e.g. <data_dir>/preview-cache).
	TargetFPS    int    // Default 15 fps.
	TargetWidth  int    // Default 480 px wide (even height auto-scaled).
	MaxCacheMB   int    // Default 300 MiB LRU cap.
	MaxJobs      int    // Max concurrent ffmpeg processes (default 2 for F50 thermal safety).
	ThreadsPerOp int    // ffmpeg -threads limit (default 2).
	LogFn        func(ctx context.Context, level, category, msg string)
}

type transcodeInFlight struct {
	done chan struct{}
	path string
	err  error
}

type pretranscodeItem struct {
	clipID  string
	srcPath string
	srcSize int64
	modTime time.Time
}

// PreviewTranscoder manages lightweight, thermally-throttled ffmpeg preview transcoding
// (e.g. 480p @ 15fps H.264 ~0.35 Mbps) with disk LRU caching, singleflight deduplication,
// and an optional low-priority background pre-transcode worker.
// If ffmpeg is not installed on the host, Available() returns false and callers fall back
// cleanly to the zero-dependency Go I-frame preview builder.
type PreviewTranscoder struct {
	ffmpegPath   string
	cacheDir     string
	targetFPS    int
	targetWidth  int
	maxCacheByte int64
	threadsPerOp int
	logFn        func(ctx context.Context, level, category, msg string)

	sem chan struct{} // Caps total concurrent ffmpeg jobs (fg + bg)

	mu       sync.Mutex
	inFlight map[string]*transcodeInFlight
	fgActive int

	bgQueue chan pretranscodeItem
	bgOnce  sync.Once
}

// NewPreviewTranscoder detects ffmpeg and initializes the preview transcode cache.
func NewPreviewTranscoder(cfg TranscoderConfig) *PreviewTranscoder {
	fps := cfg.TargetFPS
	if fps <= 0 {
		fps = defaultPreviewFPS
	}
	if fps > 30 {
		fps = 30
	}
	width := cfg.TargetWidth
	if width <= 0 {
		width = defaultPreviewWidth
	}
	maxMB := cfg.MaxCacheMB
	if maxMB <= 0 {
		maxMB = defaultPreviewMaxMB
	}
	maxJobs := cfg.MaxJobs
	if maxJobs <= 0 {
		maxJobs = 2
	}
	threads := cfg.ThreadsPerOp
	if threads <= 0 {
		threads = 2
	}

	bin := detectFFmpegBinary(cfg.FFmpegPath)
	cacheDir := strings.TrimSpace(cfg.CacheDir)
	if bin != "" && cacheDir != "" {
		_ = os.MkdirAll(cacheDir, 0o755)
		cleanupStaleTemps(cacheDir)
	}

	t := &PreviewTranscoder{
		ffmpegPath:   bin,
		cacheDir:     cacheDir,
		targetFPS:    fps,
		targetWidth:  width,
		maxCacheByte: int64(maxMB) << 20,
		threadsPerOp: threads,
		logFn:        cfg.LogFn,
		sem:          make(chan struct{}, maxJobs),
		inFlight:     make(map[string]*transcodeInFlight),
		bgQueue:      make(chan pretranscodeItem, 48),
	}
	return t
}

// Available reports whether a usable ffmpeg binary and cache directory are ready.
func (t *PreviewTranscoder) Available() bool {
	return t != nil && t.ffmpegPath != "" && t.cacheDir != ""
}

// BinaryPath returns the resolved ffmpeg executable path (empty if unavailable).
func (t *PreviewTranscoder) BinaryPath() string {
	if t == nil {
		return ""
	}
	return t.ffmpegPath
}

// TargetFPS returns the configured preview framerate.
func (t *PreviewTranscoder) TargetFPS() int {
	if t == nil {
		return 0
	}
	return t.targetFPS
}

// StartBackgroundWorker launches a single low-priority goroutine that pre-transcodes
// enqueued clips (newest live clips & latest sentry events) while yielding to foreground traffic.
func (t *PreviewTranscoder) StartBackgroundWorker(ctx context.Context) {
	if !t.Available() {
		return
	}
	t.bgOnce.Do(func() {
		go func() {
			for {
				select {
				case <-ctx.Done():
					return
				case item := <-t.bgQueue:
					// Yield briefly if foreground on-demand requests are active so F50 stays responsive.
					if t.foregroundActive() > 0 {
						select {
						case <-ctx.Done():
							return
						case <-time.After(1500 * time.Millisecond):
						}
					}
					if _, ok := t.CachedPath(item.clipID, item.srcSize, item.modTime); ok {
						continue
					}
					_, _ = t.GetOrTranscode(ctx, item.clipID, item.srcPath, item.srcSize, item.modTime, false)
					// Cool-down gap between background jobs to prevent thermal buildup in glovebox.
					select {
					case <-ctx.Done():
						return
					case <-time.After(600 * time.Millisecond):
					}
				}
			}
		}()
	})
}

// EnqueuePretranscode adds a clip to the non-blocking background pre-transcode queue.
func (t *PreviewTranscoder) EnqueuePretranscode(clipID, srcPath string, srcSize int64, modTime time.Time) {
	if !t.Available() || clipID == "" || srcPath == "" {
		return
	}
	if _, ok := t.CachedPath(clipID, srcSize, modTime); ok {
		return
	}
	select {
	case t.bgQueue <- pretranscodeItem{
		clipID:  clipID,
		srcPath: srcPath,
		srcSize: srcSize,
		modTime: modTime,
	}:
	default:
		// Queue full; drop silently to keep scanning non-blocking.
	}
}

// CachedPath returns the cached transcoded MP4 path if already present and non-empty.
func (t *PreviewTranscoder) CachedPath(clipID string, srcSize int64, modTime time.Time) (string, bool) {
	if !t.Available() {
		return "", false
	}
	dst := t.cacheFilePath(clipID, srcSize, modTime)
	info, err := os.Stat(dst)
	if err != nil || info.IsDir() || info.Size() < 128 {
		return "", false
	}
	// Touch mtime lazily for LRU freshness if older than 5 minutes.
	if time.Since(info.ModTime()) > 5*time.Minute {
		now := time.Now()
		_ = os.Chtimes(dst, now, now)
	}
	return dst, true
}

// GetOrTranscode returns a cached 15fps preview MP4 path, transcoding on demand with
// singleflight deduplication if not yet cached. If the caller's ctx cancels while
// transcoding, the background job continues to completion so subsequent requests hit cache.
func (t *PreviewTranscoder) GetOrTranscode(ctx context.Context, clipID, srcPath string, srcSize int64, modTime time.Time, foreground bool) (string, error) {
	if !t.Available() {
		return "", errors.New("ffmpeg unavailable")
	}
	if dst, ok := t.CachedPath(clipID, srcSize, modTime); ok {
		return dst, nil
	}

	key := t.cacheKey(clipID, srcSize, modTime)
	dst := t.cacheFilePath(clipID, srcSize, modTime)

	if foreground {
		t.mu.Lock()
		t.fgActive++
		t.mu.Unlock()
		defer func() {
			t.mu.Lock()
			t.fgActive--
			t.mu.Unlock()
		}()
	}

	t.mu.Lock()
	if call, exists := t.inFlight[key]; exists {
		t.mu.Unlock()
		select {
		case <-call.done:
			return call.path, call.err
		case <-ctx.Done():
			return "", ctx.Err()
		}
	}
	call := &transcodeInFlight{done: make(chan struct{})}
	t.inFlight[key] = call
	t.mu.Unlock()

	go func() {
		defer func() {
			t.mu.Lock()
			delete(t.inFlight, key)
			t.mu.Unlock()
			close(call.done)
		}()

		// Acquire concurrency slot (respects F50 thermal/CPU cap).
		t.sem <- struct{}{}
		defer func() { <-t.sem }()

		// Re-check cache after acquiring semaphore.
		if existing, ok := t.CachedPath(clipID, srcSize, modTime); ok {
			call.path = existing
			return
		}

		// Protect host partition free space before writing.
		if _, freeBytes, err := diskUsage(t.cacheDir); err == nil && freeBytes < uint64(minPreviewDiskFreeBytes) {
			t.pruneCacheLocked(t.maxCacheByte / 2)
			if _, free2, err2 := diskUsage(t.cacheDir); err2 == nil && free2 < uint64(minPreviewDiskFreeBytes) {
				call.err = errors.New("insufficient free disk space for preview cache")
				return
			}
		}

		jobCtx, cancel := context.WithTimeout(context.Background(), defaultTranscodeTimeout)
		defer cancel()

		err := t.runFFmpeg(jobCtx, srcPath, dst)
		if err != nil {
			call.err = err
			return
		}
		call.path = dst
		t.pruneCacheLocked(t.maxCacheByte)
	}()

	select {
	case <-call.done:
		return call.path, call.err
	case <-ctx.Done():
		return "", ctx.Err()
	}
}

func (t *PreviewTranscoder) foregroundActive() int {
	t.mu.Lock()
	defer t.mu.Unlock()
	return t.fgActive
}

func (t *PreviewTranscoder) runFFmpeg(ctx context.Context, srcPath, dstPath string) error {
	if err := os.MkdirAll(filepath.Dir(dstPath), 0o755); err != nil {
		return err
	}
	tmpPath := dstPath + ".tmp.mp4"
	_ = os.Remove(tmpPath)

	vf := fmt.Sprintf("scale='min(%d,iw)':-2,fps=%d", t.targetWidth, t.targetFPS)
	gop := t.targetFPS * 2
	if gop < 15 {
		gop = 15
	}

	args := []string{
		"-hide_banner",
		"-loglevel", "error",
		"-y",
		"-threads", strconv.Itoa(t.threadsPerOp),
		"-i", srcPath,
		"-an",
		"-vf", vf,
		"-c:v", "libx264",
		"-preset", "ultrafast",
		"-profile:v", "main",
		"-level", "3.1",
		"-pix_fmt", "yuv420p",
		"-crf", "28",
		"-maxrate", "550k",
		"-bufsize", "1100k",
		"-g", strconv.Itoa(gop),
		"-keyint_min", strconv.Itoa(t.targetFPS),
		"-sc_threshold", "0",
		"-movflags", "+faststart",
		"-f", "mp4",
		tmpPath,
	}

	cmd := exec.CommandContext(ctx, t.ffmpegPath, args...)
	cmd.SysProcAttr = &syscall.SysProcAttr{Setpgid: true}
	cmd.Cancel = func() error {
		if cmd.Process != nil {
			_ = syscall.Kill(-cmd.Process.Pid, syscall.SIGKILL)
		}
		return nil
	}
	out, err := cmd.CombinedOutput()
	if err != nil {
		_ = os.Remove(tmpPath)
		msg := strings.TrimSpace(string(out))
		if msg != "" {
			return fmt.Errorf("ffmpeg failed: %w (%s)", err, msg)
		}
		return fmt.Errorf("ffmpeg failed: %w", err)
	}

	info, err := os.Stat(tmpPath)
	if err != nil || info.Size() < 128 {
		_ = os.Remove(tmpPath)
		return errors.New("ffmpeg produced empty output")
	}
	if err := os.Rename(tmpPath, dstPath); err != nil {
		_ = os.Remove(tmpPath)
		return err
	}
	return nil
}

func (t *PreviewTranscoder) cacheKey(clipID string, srcSize int64, modTime time.Time) string {
	return fmt.Sprintf("%s_%d_%d_%dfps_%dw", sanitizeCacheToken(clipID), srcSize, modTime.Unix(), t.targetFPS, t.targetWidth)
}

func (t *PreviewTranscoder) cacheFilePath(clipID string, srcSize int64, modTime time.Time) string {
	return filepath.Join(t.cacheDir, t.cacheKey(clipID, srcSize, modTime)+".mp4")
}

func (t *PreviewTranscoder) pruneCacheLocked(limitBytes int64) {
	entries, err := os.ReadDir(t.cacheDir)
	if err != nil {
		return
	}
	type cacheFile struct {
		path    string
		size    int64
		modTime time.Time
	}
	var files []cacheFile
	var total int64
	for _, e := range entries {
		if e.IsDir() || !strings.HasSuffix(e.Name(), ".mp4") || strings.HasSuffix(e.Name(), ".tmp.mp4") {
			continue
		}
		info, err := e.Info()
		if err != nil {
			continue
		}
		total += info.Size()
		files = append(files, cacheFile{
			path:    filepath.Join(t.cacheDir, e.Name()),
			size:    info.Size(),
			modTime: info.ModTime(),
		})
	}
	if total <= limitBytes {
		return
	}
	sort.Slice(files, func(i, j int) bool {
		return files[i].modTime.Before(files[j].modTime) // oldest first (LRU)
	})
	for _, f := range files {
		if total <= limitBytes {
			break
		}
		if err := os.Remove(f.path); err == nil {
			total -= f.size
		}
	}
}

func detectFFmpegBinary(configured string) string {
	candidates := []string{}
	if s := strings.TrimSpace(configured); s != "" {
		candidates = append(candidates, s)
	}
	if p, err := exec.LookPath("ffmpeg"); err == nil && p != "" {
		candidates = append(candidates, p)
	}
	candidates = append(candidates,
		"/usr/bin/ffmpeg",
		"/usr/local/bin/ffmpeg",
		"/data/local/tmp/ffmpeg",
		"/opt/bin/ffmpeg",
	)
	for _, c := range candidates {
		info, err := os.Stat(c)
		if err == nil && !info.IsDir() && info.Mode()&0o111 != 0 {
			return c
		}
	}
	return ""
}

func cleanupStaleTemps(dir string) {
	entries, err := os.ReadDir(dir)
	if err != nil {
		return
	}
	for _, e := range entries {
		if strings.HasSuffix(e.Name(), ".tmp.mp4") {
			_ = os.Remove(filepath.Join(dir, e.Name()))
		}
	}
}

func sanitizeCacheToken(s string) string {
	var b strings.Builder
	b.Grow(len(s))
	for _, r := range s {
		if (r >= 'a' && r <= 'z') || (r >= 'A' && r <= 'Z') || (r >= '0' && r <= '9') || r == '-' || r == '_' {
			b.WriteRune(r)
		} else {
			b.WriteByte('_')
		}
	}
	if b.Len() == 0 {
		return "clip"
	}
	return b.String()
}
