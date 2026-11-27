package updater

import (
	"archive/tar"
	"bytes"
	"compress/gzip"
	"context"
	"crypto/sha256"
	"encoding/hex"
	"encoding/json"
	"net/http"
	"net/http/httptest"
	"os"
	"path/filepath"
	"testing"
)

func buildTestTarGz(t *testing.T, content []byte) []byte {
	t.Helper()
	var buf bytes.Buffer
	gz := gzip.NewWriter(&buf)
	tw := tar.NewWriter(gz)
	hdr := &tar.Header{
		Name: "sentry-gateway",
		Mode: 0o755,
		Size: int64(len(content)),
	}
	if err := tw.WriteHeader(hdr); err != nil {
		t.Fatal(err)
	}
	if _, err := tw.Write(content); err != nil {
		t.Fatal(err)
	}
	_ = tw.Close()
	_ = gz.Close()
	return buf.Bytes()
}

func TestCompareSemver(t *testing.T) {
	if CompareSemver("v0.2.0", "0.1.0") <= 0 {
		t.Fatalf("expected 0.2.0 > 0.1.0")
	}
	if CompareSemver("0.1.0", "v0.1.0") != 0 {
		t.Fatalf("expected 0.1.0 == v0.1.0")
	}
	if CompareSemver("0.1.0", "0.1.1") >= 0 {
		t.Fatalf("expected 0.1.0 < 0.1.1")
	}
}

func TestCheckAndApplyUpgradeWithSHA256Verification(t *testing.T) {
	newBinaryPayload := []byte("#!/bin/sh\necho upgraded-v0.2.0\n")
	tarBytes := buildTestTarGz(t, newBinaryPayload)
	sum := sha256.Sum256(tarBytes)
	shaHex := hex.EncodeToString(sum[:])

	var srv *httptest.Server
	srv = httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		switch r.URL.Path {
		case "/repos/lzytaro/tesla-sentry/releases/latest":
			_ = json.NewEncoder(w).Encode(map[string]any{
				"tag_name": "v0.2.0",
				"html_url": "https://github.com/lzytaro/tesla-sentry/releases/tag/v0.2.0",
				"body":     "Bug fixes and performance improvements",
				"assets": []map[string]any{
					{
						"name":                 "tesla-sentry-0.2.0-linux-arm64.tar.gz",
						"browser_download_url": srv.URL + "/dl/pkg.tar.gz",
						"size":                 len(tarBytes),
					},
					{
						"name":                 "tesla-sentry-0.2.0-linux-arm64.tar.gz.sha256",
						"browser_download_url": srv.URL + "/dl/pkg.tar.gz.sha256",
						"size":                 len(shaHex),
					},
				},
			})
		case "/dl/pkg.tar.gz":
			_, _ = w.Write(tarBytes)
		case "/dl/pkg.tar.gz.sha256":
			_, _ = w.Write([]byte(shaHex + "  tesla-sentry-0.2.0-linux-arm64.tar.gz\n"))
		default:
			http.NotFound(w, r)
		}
	}))
	defer srv.Close()

	tmp := t.TempDir()
	fakeExe := filepath.Join(tmp, "sentry-gateway")
	if err := os.WriteFile(fakeExe, []byte("old-v0.1.0"), 0o755); err != nil {
		t.Fatal(err)
	}

	svc := NewService("lzytaro/tesla-sentry", "0.1.0", nil)
	svc.apiBaseURL = srv.URL
	svc.goos = "linux"
	svc.goarch = "arm64"
	svc.execPathFn = func() (string, error) { return fakeExe, nil }
	restarted := false
	svc.restartFn = func() { restarted = true }

	info, err := svc.CheckLatest(context.Background())
	if err != nil {
		t.Fatalf("CheckLatest failed: %v", err)
	}
	if !info.HasUpdate || !info.CanApply || info.LatestVersion != "0.2.0" {
		t.Fatalf("unexpected UpdateInfo: %+v", info)
	}

	res, err := svc.ApplyUpgrade(context.Background())
	if err != nil {
		t.Fatalf("ApplyUpgrade failed: %v", err)
	}
	if !res.Applied || res.ToVersion != "0.2.0" || res.SHA256 != shaHex {
		t.Fatalf("unexpected ApplyResult: %+v", res)
	}

	gotBytes, err := os.ReadFile(fakeExe)
	if err != nil || !bytes.Equal(gotBytes, newBinaryPayload) {
		t.Fatalf("expected replaced binary content, got %q (err=%v)", string(gotBytes), err)
	}
	if _, err := os.Stat(fakeExe + ".prev"); err != nil {
		t.Fatalf("expected backup .prev binary to exist: %v", err)
	}
	_ = restarted
}
