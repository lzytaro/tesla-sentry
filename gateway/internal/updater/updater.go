package updater

import (
	"archive/tar"
	"compress/gzip"
	"context"
	"crypto/sha256"
	"encoding/binary"
	"encoding/hex"
	"encoding/json"
	"errors"
	"fmt"
	"io"
	"net/http"
	"net/url"
	"os"
	"os/exec"
	"path/filepath"
	"regexp"
	"runtime"
	"strconv"
	"strings"
	"sync"
	"time"
)

const (
	// DefaultProxyURL accelerates GitHub release checks and downloads in mainland China.
	DefaultProxyURL = "https://gh-proxy.com"
	// MaxUploadBytes bounds manual package uploads (40 MiB).
	MaxUploadBytes int64 = 40 << 20
)

var (
	releaseTagPathRe  = regexp.MustCompile(`/releases/tag/(v?[0-9]+\.[0-9]+\.[0-9]+(?:[-+][A-Za-z0-9._-]+)?)`)
	filenameVersionRe = regexp.MustCompile(`v?([0-9]+\.[0-9]+\.[0-9]+)`)
)

// UpdateInfo describes the latest GitHub Release check result for the current OS/arch.
type UpdateInfo struct {
	Repo           string    `json:"repo"`
	CurrentVersion string    `json:"current_version"`
	LatestVersion  string    `json:"latest_version"`
	HasUpdate      bool      `json:"has_update"`
	ReleaseURL     string    `json:"release_url,omitempty"`
	ReleaseNotes   string    `json:"release_notes,omitempty"`
	PublishedAt    time.Time `json:"published_at,omitempty"`
	AssetName      string    `json:"asset_name,omitempty"`
	AssetURL       string    `json:"asset_url,omitempty"`
	ChecksumURL    string    `json:"checksum_url,omitempty"`
	AssetSize      int64     `json:"asset_size,omitempty"`
	TargetArch     string    `json:"target_arch"`
	ProxyURL       string    `json:"proxy_url,omitempty"`
	ViaProxy       bool      `json:"via_proxy"`
	CanApply       bool      `json:"can_apply"`
}

// ApplyResult summarizes an executed self-upgrade (online or manual upload).
type ApplyResult struct {
	Applied        bool   `json:"applied"`
	Source         string `json:"source,omitempty"` // "github" | "upload"
	FromVersion    string `json:"from_version"`
	ToVersion      string `json:"to_version"`
	AssetName      string `json:"asset_name"`
	SHA256         string `json:"sha256"`
	BackupPath     string `json:"backup_path"`
	ProxyURL       string `json:"proxy_url,omitempty"`
	RestartPending bool   `json:"restart_pending"`
	Message        string `json:"message"`
}

// UpdateProgress reports live stage and byte-level progress during an upgrade.
type UpdateProgress struct {
	Active          bool      `json:"active"`
	Stage           string    `json:"stage"` // idle | checking | downloading | verifying | extracting | installing | restarting | error
	Percent         int       `json:"percent"`
	DownloadedBytes int64     `json:"downloaded_bytes"`
	TotalBytes      int64     `json:"total_bytes"`
	Message         string    `json:"message"`
	Error           string    `json:"error,omitempty"`
	UpdatedAt       time.Time `json:"updated_at"`
}

// Service checks GitHub Releases (with optional gh-proxy.com acceleration) and performs
// SHA-256 verified self-upgrades from GitHub or manually uploaded packages.
type Service struct {
	repo           string
	currentVersion string
	apiBaseURL     string
	webBaseURL     string
	goos           string
	goarch         string
	httpClient     *http.Client
	execPathFn     func() (string, error)
	restartFn      func()
	logEvent       func(ctx context.Context, level, category, msg string)

	mu       sync.RWMutex
	proxyURL string
	progress UpdateProgress
}

// NewService constructs a GitHub Release updater service.
func NewService(repo, currentVersion string, logFn func(ctx context.Context, level, category, msg string)) *Service {
	if strings.TrimSpace(repo) == "" {
		repo = "lzytaro/tesla-sentry"
	}
	return &Service{
		repo:           strings.TrimSpace(repo),
		currentVersion: strings.TrimPrefix(strings.TrimSpace(currentVersion), "v"),
		apiBaseURL:     "https://api.github.com",
		webBaseURL:     "https://github.com",
		goos:           runtime.GOOS,
		goarch:         runtime.GOARCH,
		httpClient:     &http.Client{Timeout: 60 * time.Second},
		execPathFn:     os.Executable,
		restartFn:      defaultRestart,
		logEvent:       logFn,
		proxyURL:       DefaultProxyURL,
		progress:       UpdateProgress{Stage: "idle", Percent: 0},
	}
}

// Progress returns the latest live upgrade progress snapshot.
func (s *Service) Progress() UpdateProgress {
	s.mu.RLock()
	defer s.mu.RUnlock()
	return s.progress
}

func (s *Service) setProgress(active bool, stage string, percent int, downloaded, total int64, msg string) {
	if percent < 0 {
		percent = 0
	}
	if percent > 100 {
		percent = 100
	}
	s.mu.Lock()
	s.progress = UpdateProgress{
		Active:          active,
		Stage:           stage,
		Percent:         percent,
		DownloadedBytes: downloaded,
		TotalBytes:      total,
		Message:         msg,
		UpdatedAt:       time.Now().UTC(),
	}
	s.mu.Unlock()
}

func (s *Service) failProgress(err error) {
	msg := ""
	if err != nil {
		msg = err.Error()
	}
	s.mu.Lock()
	p := s.progress
	p.Active = false
	p.Stage = "error"
	p.Error = msg
	p.Message = "升级失败：" + msg
	p.UpdatedAt = time.Now().UTC()
	s.progress = p
	s.mu.Unlock()
}

// SetProxyURL updates the default GitHub proxy prefix (empty string disables proxy).
func (s *Service) SetProxyURL(raw string) error {
	norm, err := NormalizeProxyURL(raw)
	if err != nil {
		return err
	}
	s.mu.Lock()
	s.proxyURL = norm
	s.mu.Unlock()
	return nil
}

// ProxyURL returns the currently configured GitHub proxy prefix.
func (s *Service) ProxyURL() string {
	s.mu.RLock()
	defer s.mu.RUnlock()
	return s.proxyURL
}

// NormalizeProxyURL validates and normalizes a GitHub proxy base URL (e.g. "https://gh-proxy.com").
// Passing an empty string or "direct"/"none" returns "" (direct connection).
func NormalizeProxyURL(raw string) (string, error) {
	v := strings.TrimSpace(raw)
	if v == "" || strings.EqualFold(v, "direct") || strings.EqualFold(v, "none") || strings.EqualFold(v, "off") {
		return "", nil
	}
	if !strings.HasPrefix(v, "http://") && !strings.HasPrefix(v, "https://") {
		v = "https://" + v
	}
	u, err := url.Parse(v)
	if err != nil || u.Host == "" || (u.Scheme != "http" && u.Scheme != "https") {
		return "", errors.New("代理地址格式无效，请输入类似 https://gh-proxy.com 的地址")
	}
	return strings.TrimRight(u.String(), "/"), nil
}

// ApplyProxy prefixes a GitHub URL with proxyBase (standard gh-proxy format: https://gh-proxy.com/https://github.com/...).
func ApplyProxy(targetURL, proxyBase string) string {
	p := strings.TrimRight(strings.TrimSpace(proxyBase), "/")
	if p == "" || targetURL == "" {
		return targetURL
	}
	prefix := p + "/"
	if strings.HasPrefix(targetURL, prefix) {
		return targetURL
	}
	return prefix + targetURL
}

type githubRelease struct {
	TagName     string    `json:"tag_name"`
	HTMLURL     string    `json:"html_url"`
	Body        string    `json:"body"`
	PublishedAt time.Time `json:"published_at"`
	Assets      []struct {
		Name               string `json:"name"`
		BrowserDownloadURL string `json:"browser_download_url"`
		Size               int64  `json:"size"`
	} `json:"assets"`
}

type packageManifest struct {
	Version string `json:"version"`
	OS      string `json:"os"`
	Arch    string `json:"arch"`
}

// Repo returns the configured owner/repo slug.
func (s *Service) Repo() string {
	return s.repo
}

// CheckLatest queries GitHub Releases using the service's configured proxy setting.
func (s *Service) CheckLatest(ctx context.Context) (UpdateInfo, error) {
	return s.CheckLatestWithProxy(ctx, s.ProxyURL(), false)
}

// CheckLatestWithProxy queries GitHub Releases with an optional per-call proxy override.
// When overrideProxy is true, proxyURL overrides the default (empty string forces direct connection).
func (s *Service) CheckLatestWithProxy(ctx context.Context, proxyURL string, overrideProxy bool) (UpdateInfo, error) {
	effectiveProxy := s.ProxyURL()
	if overrideProxy {
		norm, err := NormalizeProxyURL(proxyURL)
		if err != nil {
			return UpdateInfo{}, err
		}
		effectiveProxy = norm
	}

	apiURL := fmt.Sprintf("%s/repos/%s/releases/latest", strings.TrimRight(s.apiBaseURL, "/"), s.repo)

	var lastErr error
	if effectiveProxy != "" {
		// 1) Try GitHub API through proxy first.
		if info, err := s.fetchReleaseFromAPI(ctx, ApplyProxy(apiURL, effectiveProxy), effectiveProxy, true); err == nil {
			return info, nil
		} else {
			lastErr = err
		}
		// 2) Fallback: resolve latest tag via proxied github.com/<repo>/releases/latest
		// (works reliably with gh-proxy.com even when api.github.com is not proxied or blocked).
		if info, err := s.fetchReleaseFromWebLatest(ctx, effectiveProxy); err == nil {
			return info, nil
		} else if lastErr == nil {
			lastErr = err
		}
		// 3) Fallback: direct GitHub API in case proxy is temporarily unreachable.
		if info, err := s.fetchReleaseFromAPI(ctx, apiURL, "", false); err == nil {
			return info, nil
		}
		return UpdateInfo{}, fmt.Errorf("通过代理（%s）及直连检查更新均失败：%w", effectiveProxy, lastErr)
	}

	return s.fetchReleaseFromAPI(ctx, apiURL, "", false)
}

func (s *Service) fetchReleaseFromAPI(ctx context.Context, reqURL, proxyUsed string, viaProxy bool) (UpdateInfo, error) {
	req, err := http.NewRequestWithContext(ctx, http.MethodGet, reqURL, nil)
	if err != nil {
		return UpdateInfo{}, err
	}
	req.Header.Set("Accept", "application/vnd.github+json")
	req.Header.Set("User-Agent", "shaoying-gateway/"+s.currentVersion)

	res, err := s.httpClient.Do(req)
	if err != nil {
		return UpdateInfo{}, fmt.Errorf("无法连接 GitHub：%w", err)
	}
	defer res.Body.Close()

	if res.StatusCode == http.StatusNotFound {
		return UpdateInfo{
			Repo:           s.repo,
			CurrentVersion: s.currentVersion,
			LatestVersion:  s.currentVersion,
			HasUpdate:      false,
			TargetArch:     s.goos + "-" + s.goarch,
			ProxyURL:       proxyUsed,
			ViaProxy:       viaProxy,
			CanApply:       false,
		}, nil
	}
	if res.StatusCode != http.StatusOK {
		return UpdateInfo{}, fmt.Errorf("GitHub API 返回状态 %d", res.StatusCode)
	}

	var rel githubRelease
	if err := json.NewDecoder(res.Body).Decode(&rel); err != nil {
		return UpdateInfo{}, fmt.Errorf("解析 GitHub Release 失败：%w", err)
	}
	if strings.TrimSpace(rel.TagName) == "" {
		return UpdateInfo{}, errors.New("GitHub Release 响应缺少 tag_name")
	}

	latest := strings.TrimPrefix(strings.TrimSpace(rel.TagName), "v")
	targetSuffix := fmt.Sprintf("-%s-%s.tar.gz", s.goos, s.goarch)
	checksumSuffix := targetSuffix + ".sha256"

	info := UpdateInfo{
		Repo:           s.repo,
		CurrentVersion: s.currentVersion,
		LatestVersion:  latest,
		HasUpdate:      CompareSemver(latest, s.currentVersion) > 0,
		ReleaseURL:     rel.HTMLURL,
		ReleaseNotes:   strings.TrimSpace(rel.Body),
		PublishedAt:    rel.PublishedAt,
		TargetArch:     s.goos + "-" + s.goarch,
		ProxyURL:       proxyUsed,
		ViaProxy:       viaProxy,
	}

	for _, a := range rel.Assets {
		if strings.HasSuffix(a.Name, targetSuffix) {
			info.AssetName = a.Name
			info.AssetURL = a.BrowserDownloadURL
			info.AssetSize = a.Size
		} else if strings.HasSuffix(a.Name, checksumSuffix) {
			info.ChecksumURL = a.BrowserDownloadURL
		}
	}
	info.CanApply = info.HasUpdate && info.AssetURL != ""
	return info, nil
}

func (s *Service) fetchReleaseFromWebLatest(ctx context.Context, proxyBase string) (UpdateInfo, error) {
	webLatest := fmt.Sprintf("%s/%s/releases/latest", strings.TrimRight(s.webBaseURL, "/"), s.repo)
	reqURL := ApplyProxy(webLatest, proxyBase)

	// Use a client that inspects redirect Location first without losing it.
	noRedirectClient := *s.httpClient
	noRedirectClient.CheckRedirect = func(req *http.Request, via []*http.Request) error {
		return http.ErrUseLastResponse
	}

	req, err := http.NewRequestWithContext(ctx, http.MethodGet, reqURL, nil)
	if err != nil {
		return UpdateInfo{}, err
	}
	req.Header.Set("User-Agent", "shaoying-gateway/"+s.currentVersion)

	res, err := noRedirectClient.Do(req)
	if err != nil {
		return UpdateInfo{}, err
	}
	defer res.Body.Close()

	tag := ""
	if loc := res.Header.Get("Location"); loc != "" {
		if m := releaseTagPathRe.FindStringSubmatch(loc); len(m) == 2 {
			tag = m[1]
		}
	}
	if tag == "" && res.StatusCode == http.StatusOK {
		body, _ := io.ReadAll(io.LimitReader(res.Body, 256*1024))
		if m := releaseTagPathRe.FindStringSubmatch(string(body)); len(m) == 2 {
			tag = m[1]
		}
	}
	if tag == "" {
		return UpdateInfo{}, fmt.Errorf("未从代理页面解析到最新版本号（HTTP %d）", res.StatusCode)
	}

	latest := strings.TrimPrefix(strings.TrimSpace(tag), "v")
	tagWithV := "v" + latest
	assetName := fmt.Sprintf("tesla-sentry-%s-%s-%s.tar.gz", latest, s.goos, s.goarch)
	dlBase := fmt.Sprintf("%s/%s/releases/download/%s/%s", strings.TrimRight(s.webBaseURL, "/"), s.repo, tagWithV, assetName)

	info := UpdateInfo{
		Repo:           s.repo,
		CurrentVersion: s.currentVersion,
		LatestVersion:  latest,
		HasUpdate:      CompareSemver(latest, s.currentVersion) > 0,
		ReleaseURL:     fmt.Sprintf("%s/%s/releases/tag/%s", strings.TrimRight(s.webBaseURL, "/"), s.repo, tagWithV),
		ReleaseNotes:   fmt.Sprintf("已通过 %s 解析到最新版本 %s，安装包将经由代理加速下载并进行 SHA-256 校验。", proxyBase, tagWithV),
		AssetName:      assetName,
		AssetURL:       dlBase,
		ChecksumURL:    dlBase + ".sha256",
		TargetArch:     s.goos + "-" + s.goarch,
		ProxyURL:       proxyBase,
		ViaProxy:       true,
	}
	info.CanApply = info.HasUpdate && info.AssetURL != ""
	return info, nil
}

// ApplyUpgrade downloads the latest matching tarball from GitHub using configured proxy,
// verifies SHA-256, backs up the running binary, atomically replaces it, and triggers service restart.
func (s *Service) ApplyUpgrade(ctx context.Context) (ApplyResult, error) {
	return s.ApplyUpgradeWithProxy(ctx, s.ProxyURL(), false)
}

// ApplyUpgradeWithProxy performs an online upgrade with optional per-call proxy override.
func (s *Service) ApplyUpgradeWithProxy(ctx context.Context, proxyURL string, overrideProxy bool) (ApplyResult, error) {
	s.setProgress(true, "checking", 5, 0, 0, "正在获取最新版本信息...")
	info, err := s.CheckLatestWithProxy(ctx, proxyURL, overrideProxy)
	if err != nil {
		s.failProgress(err)
		return ApplyResult{}, err
	}
	if !info.HasUpdate {
		err := errors.New("当前已是最新版本，无需升级")
		s.failProgress(err)
		return ApplyResult{}, err
	}
	if info.AssetURL == "" {
		err := fmt.Errorf("最新 Release（v%s）未包含适用于 %s 的安装包", info.LatestVersion, info.TargetArch)
		s.failProgress(err)
		return ApplyResult{}, err
	}

	effectiveProxy := info.ProxyURL
	if overrideProxy {
		if norm, err := NormalizeProxyURL(proxyURL); err == nil {
			effectiveProxy = norm
		}
	}

	tmpDir, err := os.MkdirTemp("", "shaoying-upgrade-*")
	if err != nil {
		s.failProgress(err)
		return ApplyResult{}, err
	}
	defer os.RemoveAll(tmpDir)

	s.setProgress(true, "downloading", 10, 0, info.AssetSize, "正在连接并下载更新包...")
	tarPath := filepath.Join(tmpDir, info.AssetName)
	actualSHA, usedProxy, err := s.downloadAssetWithFallback(ctx, info.AssetURL, effectiveProxy, tarPath, info.AssetSize)
	if err != nil {
		wrapped := fmt.Errorf("下载更新包失败：%w", err)
		s.failProgress(wrapped)
		return ApplyResult{}, wrapped
	}

	if info.ChecksumURL != "" {
		s.setProgress(true, "verifying", 80, info.AssetSize, info.AssetSize, "正在核对 SHA-256 校验值...")
		expectedSHA, err := s.fetchSHAWithFallback(ctx, info.ChecksumURL, effectiveProxy)
		if err != nil {
			wrapped := fmt.Errorf("获取 SHA-256 校验文件失败：%w", err)
			s.failProgress(wrapped)
			return ApplyResult{}, wrapped
		}
		if !strings.EqualFold(expectedSHA, actualSHA) {
			wrapped := fmt.Errorf("更新包 SHA-256 校验失败（期望 %s，实际 %s）", expectedSHA, actualSHA)
			s.failProgress(wrapped)
			return ApplyResult{}, wrapped
		}
	}

	s.setProgress(true, "extracting", 88, info.AssetSize, info.AssetSize, "正在解压并校验 CPU 架构...")
	newBinPath := filepath.Join(tmpDir, "sentry-gateway")
	manifest, err := extractGatewayBinary(tarPath, newBinPath)
	if err != nil {
		wrapped := fmt.Errorf("解压更新包失败：%w", err)
		s.failProgress(wrapped)
		return ApplyResult{}, wrapped
	}
	if err := s.validateTargetBinary(newBinPath, manifest); err != nil {
		s.failProgress(err)
		return ApplyResult{}, err
	}

	return s.installBinaryAndRestart(ctx, newBinPath, "github", info.LatestVersion, info.AssetName, actualSHA, usedProxy)
}

// ApplyUploadedPackage installs a manually uploaded .tar.gz release tarball or raw sentry-gateway binary.
func (s *Service) ApplyUploadedPackage(ctx context.Context, filename string, r io.Reader, expectedSHA string) (ApplyResult, error) {
	if r == nil {
		return ApplyResult{}, errors.New("未接收到升级包文件")
	}
	safeName := filepath.Base(strings.TrimSpace(filename))
	if safeName == "" || safeName == "." || safeName == "/" {
		safeName = "uploaded-package"
	}

	tmpDir, err := os.MkdirTemp("", "shaoying-upload-*")
	if err != nil {
		return ApplyResult{}, err
	}
	defer os.RemoveAll(tmpDir)

	uploadPath := filepath.Join(tmpDir, "upload.bin")
	out, err := os.Create(uploadPath)
	if err != nil {
		return ApplyResult{}, err
	}
	h := sha256.New()
	limited := io.LimitReader(r, MaxUploadBytes+1)
	n, copyErr := io.Copy(io.MultiWriter(out, h), limited)
	closeErr := out.Close()
	if copyErr != nil {
		return ApplyResult{}, fmt.Errorf("读取上传文件失败：%w", copyErr)
	}
	if closeErr != nil {
		return ApplyResult{}, closeErr
	}
	if n == 0 {
		return ApplyResult{}, errors.New("上传的文件为空")
	}
	if n > MaxUploadBytes {
		return ApplyResult{}, fmt.Errorf("升级包体积超过限制（最大 %d MB）", MaxUploadBytes>>20)
	}

	actualSHA := hex.EncodeToString(h.Sum(nil))
	if exp := strings.TrimSpace(expectedSHA); exp != "" {
		if !strings.EqualFold(exp, actualSHA) {
			return ApplyResult{}, fmt.Errorf("上传包 SHA-256 校验不匹配（期望 %s，实际 %s）", exp, actualSHA)
		}
	}

	// Sniff magic bytes to distinguish gzip tarball vs raw executable binary.
	magic := make([]byte, 4)
	f, err := os.Open(uploadPath)
	if err != nil {
		return ApplyResult{}, err
	}
	mn, _ := io.ReadFull(f, magic)
	_ = f.Close()
	if mn < 4 {
		return ApplyResult{}, errors.New("上传的文件内容过短，不是有效的升级包")
	}

	newBinPath := filepath.Join(tmpDir, "sentry-gateway")
	var manifest *packageManifest
	if magic[0] == 0x1f && magic[1] == 0x8b {
		manifest, err = extractGatewayBinary(uploadPath, newBinPath)
		if err != nil {
			return ApplyResult{}, fmt.Errorf("解析 .tar.gz 升级包失败：%w", err)
		}
	} else if magic[0] == 0x7f && magic[1] == 'E' && magic[2] == 'L' && magic[3] == 'F' {
		newBinPath = uploadPath
	} else {
		return ApplyResult{}, errors.New("仅支持上传 .tar.gz 升级包或 Linux 可执行文件（sentry-gateway）")
	}

	if err := s.validateTargetBinary(newBinPath, manifest); err != nil {
		return ApplyResult{}, err
	}

	toVer := "手动上传"
	if manifest != nil && strings.TrimSpace(manifest.Version) != "" {
		toVer = strings.TrimPrefix(strings.TrimSpace(manifest.Version), "v")
	} else if m := filenameVersionRe.FindStringSubmatch(safeName); len(m) == 2 {
		toVer = m[1]
	}

	return s.installBinaryAndRestart(ctx, newBinPath, "upload", toVer, safeName, actualSHA, "")
}

func (s *Service) validateTargetBinary(binPath string, manifest *packageManifest) error {
	if manifest != nil {
		if manifest.OS != "" && !strings.EqualFold(manifest.OS, s.goos) {
			return fmt.Errorf("升级包系统不匹配（包为 %s/%s，本机为 %s/%s）", manifest.OS, manifest.Arch, s.goos, s.goarch)
		}
		if manifest.Arch != "" && !strings.EqualFold(manifest.Arch, s.goarch) {
			return fmt.Errorf("升级包 CPU 架构不匹配（包为 %s/%s，本机为 %s/%s）", manifest.OS, manifest.Arch, s.goos, s.goarch)
		}
	}

	// Verify ELF architecture header on Linux targets when binary is ELF.
	f, err := os.Open(binPath)
	if err != nil {
		return err
	}
	defer f.Close()
	hdr := make([]byte, 20)
	n, _ := io.ReadFull(f, hdr)
	if n == 20 && hdr[0] == 0x7f && hdr[1] == 'E' && hdr[2] == 'L' && hdr[3] == 'F' && s.goos == "linux" {
		var machine uint16
		if hdr[5] == 2 { // big endian
			machine = binary.BigEndian.Uint16(hdr[18:20])
		} else { // little endian
			machine = binary.LittleEndian.Uint16(hdr[18:20])
		}
		var expected uint16
		switch s.goarch {
		case "arm64":
			expected = 183 // EM_AARCH64
		case "arm":
			expected = 40 // EM_ARM
		case "amd64":
			expected = 62 // EM_X86_64
		case "386":
			expected = 3 // EM_386
		}
		if expected != 0 && machine != expected {
			return fmt.Errorf("可执行文件架构不匹配（本机需要 linux/%s，上传文件 ELF e_machine=%d）", s.goarch, machine)
		}
	}
	return nil
}

func (s *Service) installBinaryAndRestart(ctx context.Context, newBinPath, source, toVer, assetName, shaHex, proxyUsed string) (ApplyResult, error) {
	s.setProgress(true, "installing", 95, 0, 0, "正在备份旧版本并替换程序...")
	if err := os.Chmod(newBinPath, 0o755); err != nil {
		s.failProgress(err)
		return ApplyResult{}, err
	}
	exePath, err := s.execPathFn()
	if err != nil {
		wrapped := fmt.Errorf("无法定位当前程序路径：%w", err)
		s.failProgress(wrapped)
		return ApplyResult{}, wrapped
	}
	exePath, _ = filepath.EvalSymlinks(exePath)
	backupPath := exePath + ".prev"
	stagedPath := exePath + ".new"

	if err := copyFile(newBinPath, stagedPath, 0o755); err != nil {
		wrapped := fmt.Errorf("写入新版本程序失败：%w", err)
		s.failProgress(wrapped)
		return ApplyResult{}, wrapped
	}
	_ = copyFile(exePath, backupPath, 0o755)
	if err := os.Rename(stagedPath, exePath); err != nil {
		_ = os.Remove(stagedPath)
		wrapped := fmt.Errorf("替换可执行文件失败：%w", err)
		s.failProgress(wrapped)
		return ApplyResult{}, wrapped
	}

	verLabel := toVer
	if verLabel != "" && !strings.HasPrefix(verLabel, "v") && verLabel != "手动上传" {
		verLabel = "v" + verLabel
	}
	srcLabel := "在线升级"
	if source == "upload" {
		srcLabel = "手动上传升级"
	}
	if s.logEvent != nil {
		s.logEvent(ctx, "info", "system", fmt.Sprintf("已完成%s：v%s → %s（SHA256: %.12s），即将重启服务", srcLabel, s.currentVersion, verLabel, shaHex))
	}

	s.setProgress(true, "restarting", 100, 0, 0, fmt.Sprintf("已替换至 %s，正在重启网关服务...", verLabel))

	if s.restartFn != nil {
		go func() {
			time.Sleep(1200 * time.Millisecond)
			s.restartFn()
		}()
	}

	return ApplyResult{
		Applied:        true,
		Source:         source,
		FromVersion:    s.currentVersion,
		ToVersion:      toVer,
		AssetName:      assetName,
		SHA256:         shaHex,
		BackupPath:     backupPath,
		ProxyURL:       proxyUsed,
		RestartPending: true,
		Message:        fmt.Sprintf("已%s至 %s，服务正在自动重启，请稍候刷新页面", srcLabel, verLabel),
	}, nil
}

func (s *Service) downloadAssetWithFallback(ctx context.Context, rawURL, proxyBase, dst string, hintSize int64) (shaHex string, usedProxy string, err error) {
	if proxyBase != "" {
		proxied := ApplyProxy(rawURL, proxyBase)
		if sha, pErr := s.downloadWithSHA256(ctx, proxied, dst, hintSize); pErr == nil {
			return sha, proxyBase, nil
		} else {
			s.setProgress(true, "downloading", 12, 0, hintSize, "代理下载失败，正在尝试直连下载...")
			if sha2, dErr := s.downloadWithSHA256(ctx, rawURL, dst, hintSize); dErr == nil {
				return sha2, "", nil
			}
			return "", proxyBase, pErr
		}
	}
	sha, err := s.downloadWithSHA256(ctx, rawURL, dst, hintSize)
	return sha, "", err
}

func (s *Service) fetchSHAWithFallback(ctx context.Context, rawURL, proxyBase string) (string, error) {
	if proxyBase != "" {
		if sha, err := s.fetchExpectedSHA256(ctx, ApplyProxy(rawURL, proxyBase)); err == nil {
			return sha, nil
		}
	}
	return s.fetchExpectedSHA256(ctx, rawURL)
}

type progressWriter struct {
	svc        *Service
	total      int64
	downloaded int64
	lastReport time.Time
}

func (pw *progressWriter) Write(p []byte) (int, error) {
	n := len(p)
	pw.downloaded += int64(n)
	now := time.Now()
	if now.Sub(pw.lastReport) >= 120*time.Millisecond || (pw.total > 0 && pw.downloaded >= pw.total) {
		pw.lastReport = now
		pct := 40
		msg := fmt.Sprintf("正在下载更新包：%.2f MB", float64(pw.downloaded)/(1024*1024))
		if pw.total > 0 {
			ratio := float64(pw.downloaded) / float64(pw.total)
			if ratio > 1 {
				ratio = 1
			}
			pct = 10 + int(ratio*65) // 10% -> 75%
			msg = fmt.Sprintf("正在下载更新包：%.2f / %.2f MB", float64(pw.downloaded)/(1024*1024), float64(pw.total)/(1024*1024))
		}
		pw.svc.setProgress(true, "downloading", pct, pw.downloaded, pw.total, msg)
	}
	return n, nil
}

func (s *Service) downloadWithSHA256(ctx context.Context, targetURL, dst string, hintSize int64) (string, error) {
	req, err := http.NewRequestWithContext(ctx, http.MethodGet, targetURL, nil)
	if err != nil {
		return "", err
	}
	req.Header.Set("User-Agent", "shaoying-gateway/"+s.currentVersion)
	res, err := s.httpClient.Do(req)
	if err != nil {
		return "", err
	}
	defer res.Body.Close()
	if res.StatusCode != http.StatusOK {
		return "", fmt.Errorf("HTTP %d", res.StatusCode)
	}

	out, err := os.Create(dst)
	if err != nil {
		return "", err
	}
	defer out.Close()

	total := res.ContentLength
	if total <= 0 {
		total = hintSize
	}
	pw := &progressWriter{svc: s, total: total}
	h := sha256.New()
	if _, err := io.Copy(io.MultiWriter(out, h, pw), res.Body); err != nil {
		return "", err
	}
	s.setProgress(true, "downloading", 75, pw.downloaded, total, "更新包下载完成")
	return hex.EncodeToString(h.Sum(nil)), nil
}

func (s *Service) fetchExpectedSHA256(ctx context.Context, targetURL string) (string, error) {
	req, err := http.NewRequestWithContext(ctx, http.MethodGet, targetURL, nil)
	if err != nil {
		return "", err
	}
	req.Header.Set("User-Agent", "shaoying-gateway/"+s.currentVersion)
	res, err := s.httpClient.Do(req)
	if err != nil {
		return "", err
	}
	defer res.Body.Close()
	if res.StatusCode != http.StatusOK {
		return "", fmt.Errorf("HTTP %d", res.StatusCode)
	}
	raw, err := io.ReadAll(io.LimitReader(res.Body, 4096))
	if err != nil {
		return "", err
	}
	fields := strings.Fields(string(raw))
	if len(fields) == 0 {
		return "", errors.New("空的校验文件")
	}
	return strings.TrimSpace(fields[0]), nil
}

func extractGatewayBinary(tarGzPath, dst string) (*packageManifest, error) {
	f, err := os.Open(tarGzPath)
	if err != nil {
		return nil, err
	}
	defer f.Close()

	gz, err := gzip.NewReader(f)
	if err != nil {
		return nil, err
	}
	defer gz.Close()

	var manifest *packageManifest
	foundBin := false
	tr := tar.NewReader(gz)
	for {
		hdr, err := tr.Next()
		if errors.Is(err, io.EOF) {
			break
		}
		if err != nil {
			return nil, err
		}
		if hdr.Typeflag != tar.TypeReg {
			continue
		}
		base := filepath.Base(hdr.Name)
		if base == "sentry-gateway" {
			out, err := os.Create(dst)
			if err != nil {
				return nil, err
			}
			_, copyErr := io.Copy(out, tr)
			closeErr := out.Close()
			if copyErr != nil {
				return nil, copyErr
			}
			if closeErr != nil {
				return nil, closeErr
			}
			foundBin = true
		} else if base == "manifest.json" {
			raw, err := io.ReadAll(io.LimitReader(tr, 4096))
			if err == nil {
				var m packageManifest
				if json.Unmarshal(raw, &m) == nil {
					manifest = &m
				}
			}
		}
	}
	if !foundBin {
		return nil, errors.New("更新包中未找到 sentry-gateway 可执行文件")
	}
	return manifest, nil
}

func copyFile(src, dst string, perm os.FileMode) error {
	in, err := os.Open(src)
	if err != nil {
		return err
	}
	defer in.Close()

	out, err := os.OpenFile(dst, os.O_CREATE|os.O_WRONLY|os.O_TRUNC, perm)
	if err != nil {
		return err
	}
	_, copyErr := io.Copy(out, in)
	closeErr := out.Close()
	if copyErr != nil {
		return copyErr
	}
	return closeErr
}

func defaultRestart() {
	if runtime.GOOS == "linux" {
		if _, err := os.Stat("/etc/init.d/tesla-sentry"); err == nil {
			_ = exec.Command("/etc/init.d/tesla-sentry", "restart").Start()
			return
		}
	}
	// Exit cleanly so OpenWrt procd / supervisor respawns with the newly replaced binary.
	os.Exit(0)
}

// CompareSemver compares semantic version strings (ignoring leading "v" and prerelease suffix).
// Returns >0 if a > b, <0 if a < b, 0 if equal.
func CompareSemver(a, b string) int {
	pa := parseSemver(a)
	pb := parseSemver(b)
	for i := 0; i < 3; i++ {
		if pa[i] > pb[i] {
			return 1
		}
		if pa[i] < pb[i] {
			return -1
		}
	}
	return 0
}

func parseSemver(v string) [3]int {
	v = strings.TrimPrefix(strings.TrimSpace(v), "v")
	if idx := strings.IndexAny(v, "-+"); idx >= 0 {
		v = v[:idx]
	}
	parts := strings.Split(v, ".")
	var out [3]int
	for i := 0; i < 3 && i < len(parts); i++ {
		out[i], _ = strconv.Atoi(parts[i])
	}
	return out
}
