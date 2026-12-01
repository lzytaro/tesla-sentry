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
	svc.proxyURL = ""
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

func buildTestTarGzWithManifest(t *testing.T, content []byte, manifestJSON string) []byte {
	t.Helper()
	var buf bytes.Buffer
	gz := gzip.NewWriter(&buf)
	tw := tar.NewWriter(gz)
	writeEntry := func(name string, data []byte, mode int64) {
		hdr := &tar.Header{Name: name, Mode: mode, Size: int64(len(data))}
		if err := tw.WriteHeader(hdr); err != nil {
			t.Fatal(err)
		}
		if _, err := tw.Write(data); err != nil {
			t.Fatal(err)
		}
	}
	writeEntry("sentry-gateway", content, 0o755)
	if manifestJSON != "" {
		writeEntry("manifest.json", []byte(manifestJSON), 0o644)
	}
	_ = tw.Close()
	_ = gz.Close()
	return buf.Bytes()
}

func makeFakeELF(eMachine uint16) []byte {
	b := make([]byte, 64)
	copy(b[0:4], []byte{0x7f, 'E', 'L', 'F'})
	b[4] = 2 // 64-bit
	b[5] = 1 // little-endian
	b[18] = byte(eMachine & 0xff)
	b[19] = byte(eMachine >> 8)
	return b
}

func TestProxyCheckAndDownloadFallback(t *testing.T) {
	payload := makeFakeELF(183) // aarch64
	tarBytes := buildTestTarGzWithManifest(t, payload, `{"version":"0.4.0","os":"linux","arch":"arm64"}`)
	sum := sha256.Sum256(tarBytes)
	shaHex := hex.EncodeToString(sum[:])

	proxySrv := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		switch r.URL.Path {
		case "/https://api.github.com/repos/lzytaro/tesla-sentry/releases/latest":
			// Simulate gh-proxy.com only proxying github.com, not api.github.com
			http.Error(w, "api not proxied", http.StatusForbidden)
		case "/https://github.com/lzytaro/tesla-sentry/releases/latest":
			w.Header().Set("Location", "https://github.com/lzytaro/tesla-sentry/releases/tag/v0.4.0")
			w.WriteHeader(http.StatusFound)
		case "/https://github.com/lzytaro/tesla-sentry/releases/download/v0.4.0/tesla-sentry-0.4.0-linux-arm64.tar.gz":
			_, _ = w.Write(tarBytes)
		case "/https://github.com/lzytaro/tesla-sentry/releases/download/v0.4.0/tesla-sentry-0.4.0-linux-arm64.tar.gz.sha256":
			_, _ = w.Write([]byte(shaHex + "  tesla-sentry-0.4.0-linux-arm64.tar.gz\n"))
		default:
			http.NotFound(w, r)
		}
	}))
	defer proxySrv.Close()

	tmp := t.TempDir()
	fakeExe := filepath.Join(tmp, "sentry-gateway")
	if err := os.WriteFile(fakeExe, []byte("old-v0.3.0"), 0o755); err != nil {
		t.Fatal(err)
	}

	svc := NewService("lzytaro/tesla-sentry", "0.3.0", nil)
	svc.apiBaseURL = "https://api.github.com"
	svc.webBaseURL = "https://github.com"
	svc.goos = "linux"
	svc.goarch = "arm64"
	svc.execPathFn = func() (string, error) { return fakeExe, nil }
	svc.restartFn = func() {}
	if err := svc.SetProxyURL(proxySrv.URL); err != nil {
		t.Fatal(err)
	}

	info, err := svc.CheckLatest(context.Background())
	if err != nil {
		t.Fatalf("proxy CheckLatest failed: %v", err)
	}
	if !info.HasUpdate || !info.ViaProxy || info.LatestVersion != "0.4.0" || !info.CanApply {
		t.Fatalf("unexpected proxy UpdateInfo: %+v", info)
	}

	res, err := svc.ApplyUpgrade(context.Background())
	if err != nil {
		t.Fatalf("proxy ApplyUpgrade failed: %v", err)
	}
	if !res.Applied || res.ToVersion != "0.4.0" || res.ProxyURL != proxySrv.URL {
		t.Fatalf("unexpected proxy ApplyResult: %+v", res)
	}
	prog := svc.Progress()
	if prog.Stage != "restarting" || prog.Percent != 100 {
		t.Fatalf("expected restarting 100%% progress after apply, got %+v", prog)
	}
	got, _ := os.ReadFile(fakeExe)
	if !bytes.Equal(got, payload) {
		t.Fatalf("expected replaced ELF payload")
	}
}

func TestApplyUploadedPackageValidation(t *testing.T) {
	tmp := t.TempDir()
	fakeExe := filepath.Join(tmp, "sentry-gateway")
	if err := os.WriteFile(fakeExe, []byte("old-v0.3.0"), 0o755); err != nil {
		t.Fatal(err)
	}

	svc := NewService("lzytaro/tesla-sentry", "0.3.0", nil)
	svc.goos = "linux"
	svc.goarch = "arm64"
	svc.execPathFn = func() (string, error) { return fakeExe, nil }
	svc.restartFn = func() {}

	// 1. Reject wrong manifest architecture
	wrongArchTar := buildTestTarGzWithManifest(t, makeFakeELF(40), `{"version":"0.4.0","os":"linux","arch":"arm"}`)
	if _, err := svc.ApplyUploadedPackage(context.Background(), "tesla-sentry-0.4.0-linux-arm.tar.gz", bytes.NewReader(wrongArchTar), ""); err == nil {
		t.Fatalf("expected mismatched arch tarball to be rejected")
	}

	// 2. Reject wrong raw ELF architecture (amd64 on arm64)
	if _, err := svc.ApplyUploadedPackage(context.Background(), "sentry-gateway", bytes.NewReader(makeFakeELF(62)), ""); err == nil {
		t.Fatalf("expected amd64 raw ELF on arm64 host to be rejected")
	}

	// 3. Reject invalid file type
	if _, err := svc.ApplyUploadedPackage(context.Background(), "notes.txt", bytes.NewReader([]byte("hello world")), ""); err == nil {
		t.Fatalf("expected plain text file to be rejected")
	}

	// 4. Reject mismatched expected SHA-256
	validTar := buildTestTarGzWithManifest(t, makeFakeELF(183), `{"version":"0.4.0","os":"linux","arch":"arm64"}`)
	if _, err := svc.ApplyUploadedPackage(context.Background(), "tesla-sentry-0.4.0-linux-arm64.tar.gz", bytes.NewReader(validTar), "deadbeef"); err == nil {
		t.Fatalf("expected SHA-256 mismatch to be rejected")
	}

	// 5. Valid arm64 tarball succeeds
	sum := sha256.Sum256(validTar)
	res, err := svc.ApplyUploadedPackage(context.Background(), "tesla-sentry-0.4.0-linux-arm64.tar.gz", bytes.NewReader(validTar), hex.EncodeToString(sum[:]))
	if err != nil {
		t.Fatalf("expected valid upload to succeed: %v", err)
	}
	if !res.Applied || res.Source != "upload" || res.ToVersion != "0.4.0" {
		t.Fatalf("unexpected upload result: %+v", res)
	}

	// 6. Valid raw arm64 ELF binary succeeds
	rawELF := makeFakeELF(183)
	res2, err := svc.ApplyUploadedPackage(context.Background(), "sentry-gateway", bytes.NewReader(rawELF), "")
	if err != nil {
		t.Fatalf("expected valid raw ELF upload to succeed: %v", err)
	}
	if !res2.Applied || res2.Source != "upload" {
		t.Fatalf("unexpected raw ELF upload result: %+v", res2)
	}
}
