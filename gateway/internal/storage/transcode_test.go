package storage

import (
	"context"
	"os"
	"path/filepath"
	"strings"
	"sync"
	"testing"
	"time"
)

func createMockFFmpeg(t *testing.T, dir string, sleepSec string, fail bool) (string, string, string) {
	t.Helper()
	bin := filepath.Join(dir, "mock-ffmpeg.sh")
	argsLog := filepath.Join(dir, "ffmpeg-args.log")
	countLog := filepath.Join(dir, "ffmpeg-count.log")

	var script string
	if fail {
		script = "#!/bin/sh\necho 'mock ffmpeg error' >&2\nexit 1\n"
	} else {
		script = "#!/bin/sh\n" +
			"echo \"$*\" >> \"" + argsLog + "\"\n" +
			"echo 1 >> \"" + countLog + "\"\n" +
			"if [ \"" + sleepSec + "\" != \"0\" ]; then sleep " + sleepSec + "; fi\n" +
			"for last; do :; done\n" +
			"printf '00000018ftypmp4200000000mp42isom_FAKE_15FPS_PREVIEW_PAYLOAD_0123456789_0123456789_0123456789_0123456789_0123456789_0123456789_0123456789' > \"$last\"\n"
	}
	if err := os.WriteFile(bin, []byte(script), 0o755); err != nil {
		t.Fatal(err)
	}
	return bin, argsLog, countLog
}

func TestPreviewTranscoderSingleflightCacheAndFlags(t *testing.T) {
	tmp := t.TempDir()
	bin, argsLog, countLog := createMockFFmpeg(t, tmp, "0.15", false)
	cacheDir := filepath.Join(tmp, "preview-cache")
	src := filepath.Join(tmp, "clip.mp4")
	if err := os.WriteFile(src, []byte("dummy-src-video"), 0o644); err != nil {
		t.Fatal(err)
	}
	mod := time.Now().UTC().Truncate(time.Second)

	tr := NewPreviewTranscoder(TranscoderConfig{
		FFmpegPath:   bin,
		CacheDir:     cacheDir,
		TargetFPS:    15,
		TargetWidth:  480,
		MaxCacheMB:   50,
		MaxJobs:      2,
		ThreadsPerOp: 2,
	})
	if !tr.Available() {
		t.Fatalf("expected transcoder available with mock ffmpeg")
	}

	// Launch 5 concurrent requests for the same clip -> singleflight should invoke ffmpeg ONCE.
	var wg sync.WaitGroup
	paths := make([]string, 5)
	errs := make([]error, 5)
	for i := 0; i < 5; i++ {
		wg.Add(1)
		go func(idx int) {
			defer wg.Done()
			paths[idx], errs[idx] = tr.GetOrTranscode(context.Background(), "clip-1", src, 15, mod, true)
		}(i)
	}
	wg.Wait()

	for i := 0; i < 5; i++ {
		if errs[i] != nil {
			t.Fatalf("goroutine %d failed: %v", i, errs[i])
		}
		if paths[i] != paths[0] {
			t.Fatalf("mismatched cached paths: %q vs %q", paths[i], paths[0])
		}
	}

	// Second sequential call must hit cache directly without invoking ffmpeg again.
	p2, err := tr.GetOrTranscode(context.Background(), "clip-1", src, 15, mod, true)
	if err != nil || p2 != paths[0] {
		t.Fatalf("cache hit failed: path=%q err=%v", p2, err)
	}

	countRaw, err := os.ReadFile(countLog)
	if err != nil {
		t.Fatalf("read count log: %v", err)
	}
	lines := strings.Split(strings.TrimSpace(string(countRaw)), "\n")
	if len(lines) != 1 {
		t.Fatalf("expected exactly 1 ffmpeg invocation due to singleflight+cache, got %d", len(lines))
	}

	argsRaw, err := os.ReadFile(argsLog)
	if err != nil {
		t.Fatalf("read args log: %v", err)
	}
	argsStr := string(argsRaw)
	for _, want := range []string{"-threads 2", "scale='min(480,iw)':-2,fps=15", "-c:v libx264", "-preset ultrafast", "-movflags +faststart"} {
		if !strings.Contains(argsStr, want) {
			t.Fatalf("ffmpeg args missing %q: %s", want, argsStr)
		}
	}
}

func TestPreviewTranscoderBackgroundWorkerAndLRUPrune(t *testing.T) {
	tmp := t.TempDir()
	bin, _, _ := createMockFFmpeg(t, tmp, "0", false)
	cacheDir := filepath.Join(tmp, "preview-cache")
	src := filepath.Join(tmp, "clip.mp4")
	if err := os.WriteFile(src, []byte("dummy-src-video"), 0o644); err != nil {
		t.Fatal(err)
	}
	mod := time.Now().UTC().Truncate(time.Second)

	tr := NewPreviewTranscoder(TranscoderConfig{
		FFmpegPath: bin,
		CacheDir:   cacheDir,
		TargetFPS:  15,
	})
	ctx, cancel := context.WithCancel(context.Background())
	defer cancel()
	tr.StartBackgroundWorker(ctx)

	tr.EnqueuePretranscode("bg-clip", src, 15, mod)

	deadline := time.Now().Add(3 * time.Second)
	for time.Now().Before(deadline) {
		if _, ok := tr.CachedPath("bg-clip", 15, mod); ok {
			break
		}
		time.Sleep(30 * time.Millisecond)
	}
	if _, ok := tr.CachedPath("bg-clip", 15, mod); !ok {
		t.Fatalf("background worker did not populate cache in time")
	}

	// Test LRU pruning removes oldest file first when over limit.
	oldFile := filepath.Join(cacheDir, "old.mp4")
	newFile := filepath.Join(cacheDir, "new.mp4")
	_ = os.WriteFile(oldFile, make([]byte, 300), 0o644)
	_ = os.WriteFile(newFile, make([]byte, 300), 0o644)
	oldTime := time.Now().Add(-2 * time.Hour)
	_ = os.Chtimes(oldFile, oldTime, oldTime)

	tr.pruneCacheLocked(350)
	if _, err := os.Stat(oldFile); !os.IsNotExist(err) {
		t.Fatalf("expected oldest cache file to be evicted")
	}
	if _, err := os.Stat(newFile); err != nil {
		t.Fatalf("expected newest cache file to remain: %v", err)
	}
}

func TestPreviewTranscoderHandlesFailureGracefully(t *testing.T) {
	tmp := t.TempDir()
	bin, _, _ := createMockFFmpeg(t, tmp, "0", true)
	tr := NewPreviewTranscoder(TranscoderConfig{
		FFmpegPath: bin,
		CacheDir:   filepath.Join(tmp, "cache"),
	})
	if _, err := tr.GetOrTranscode(context.Background(), "bad", filepath.Join(tmp, "missing.mp4"), 10, time.Now(), true); err == nil {
		t.Fatalf("expected error from failing ffmpeg")
	}
}
