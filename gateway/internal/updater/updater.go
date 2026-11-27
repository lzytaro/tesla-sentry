package updater

import (
	"archive/tar"
	"compress/gzip"
	"context"
	"crypto/sha256"
	"encoding/hex"
	"encoding/json"
	"errors"
	"fmt"
	"io"
	"net/http"
	"os"
	"os/exec"
	"path/filepath"
	"runtime"
	"strconv"
	"strings"
	"time"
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
	CanApply       bool      `json:"can_apply"`
}

// ApplyResult summarizes an executed self-upgrade.
type ApplyResult struct {
	Applied        bool   `json:"applied"`
	FromVersion    string `json:"from_version"`
	ToVersion      string `json:"to_version"`
	AssetName      string `json:"asset_name"`
	SHA256         string `json:"sha256"`
	BackupPath     string `json:"backup_path"`
	RestartPending bool   `json:"restart_pending"`
	Message        string `json:"message"`
}

// Service checks GitHub Releases and performs SHA-256 verified self-upgrades with backup preservation.
type Service struct {
	repo           string
	currentVersion string
	apiBaseURL     string
	goos           string
	goarch         string
	httpClient     *http.Client
	execPathFn     func() (string, error)
	restartFn      func()
	logEvent       func(ctx context.Context, level, category, msg string)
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
		goos:           runtime.GOOS,
		goarch:         runtime.GOARCH,
		httpClient:     &http.Client{Timeout: 60 * time.Second},
		execPathFn:     os.Executable,
		restartFn:      defaultRestart,
		logEvent:       logFn,
	}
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

// Repo returns the configured owner/repo slug.
func (s *Service) Repo() string {
	return s.repo
}

// CheckLatest queries GitHub Releases API for the newest published version matching current GOOS/GOARCH.
func (s *Service) CheckLatest(ctx context.Context) (UpdateInfo, error) {
	url := fmt.Sprintf("%s/repos/%s/releases/latest", strings.TrimRight(s.apiBaseURL, "/"), s.repo)
	req, err := http.NewRequestWithContext(ctx, http.MethodGet, url, nil)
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

// ApplyUpgrade downloads the latest matching tarball from GitHub, verifies SHA-256,
// backs up the running binary, atomically replaces it, and triggers service restart.
func (s *Service) ApplyUpgrade(ctx context.Context) (ApplyResult, error) {
	info, err := s.CheckLatest(ctx)
	if err != nil {
		return ApplyResult{}, err
	}
	if !info.HasUpdate {
		return ApplyResult{}, errors.New("当前已是最新版本，无需升级")
	}
	if info.AssetURL == "" {
		return ApplyResult{}, fmt.Errorf("最新 Release（v%s）未包含适用于 %s 的安装包", info.LatestVersion, info.TargetArch)
	}

	tmpDir, err := os.MkdirTemp("", "shaoying-upgrade-*")
	if err != nil {
		return ApplyResult{}, err
	}
	defer os.RemoveAll(tmpDir)

	tarPath := filepath.Join(tmpDir, info.AssetName)
	actualSHA, err := s.downloadWithSHA256(ctx, info.AssetURL, tarPath)
	if err != nil {
		return ApplyResult{}, fmt.Errorf("下载更新包失败：%w", err)
	}

	if info.ChecksumURL != "" {
		expectedSHA, err := s.fetchExpectedSHA256(ctx, info.ChecksumURL)
		if err != nil {
			return ApplyResult{}, fmt.Errorf("获取 SHA-256 校验文件失败：%w", err)
		}
		if !strings.EqualFold(expectedSHA, actualSHA) {
			return ApplyResult{}, fmt.Errorf("更新包 SHA-256 校验失败（期望 %s，实际 %s）", expectedSHA, actualSHA)
		}
	}

	newBinPath := filepath.Join(tmpDir, "sentry-gateway")
	if err := extractGatewayBinary(tarPath, newBinPath); err != nil {
		return ApplyResult{}, fmt.Errorf("解压更新包失败：%w", err)
	}
	if err := os.Chmod(newBinPath, 0o755); err != nil {
		return ApplyResult{}, err
	}

	exePath, err := s.execPathFn()
	if err != nil {
		return ApplyResult{}, fmt.Errorf("无法定位当前程序路径：%w", err)
	}
	exePath, _ = filepath.EvalSymlinks(exePath)
	backupPath := exePath + ".prev"
	stagedPath := exePath + ".new"

	// Copy new binary onto same filesystem as executable for atomic rename.
	if err := copyFile(newBinPath, stagedPath, 0o755); err != nil {
		return ApplyResult{}, fmt.Errorf("写入新版本程序失败：%w", err)
	}
	_ = copyFile(exePath, backupPath, 0o755)
	if err := os.Rename(stagedPath, exePath); err != nil {
		_ = os.Remove(stagedPath)
		return ApplyResult{}, fmt.Errorf("替换可执行文件失败：%w", err)
	}

	if s.logEvent != nil {
		s.logEvent(ctx, "info", "system", fmt.Sprintf("已完成在线升级：v%s → v%s（SHA256: %.12s），即将重启服务", info.CurrentVersion, info.LatestVersion, actualSHA))
	}

	if s.restartFn != nil {
		go func() {
			time.Sleep(1200 * time.Millisecond)
			s.restartFn()
		}()
	}

	return ApplyResult{
		Applied:        true,
		FromVersion:    info.CurrentVersion,
		ToVersion:      info.LatestVersion,
		AssetName:      info.AssetName,
		SHA256:         actualSHA,
		BackupPath:     backupPath,
		RestartPending: true,
		Message:        fmt.Sprintf("已升级至 v%s，服务正在自动重启，请稍候刷新页面", info.LatestVersion),
	}, nil
}

func (s *Service) downloadWithSHA256(ctx context.Context, url, dst string) (string, error) {
	req, err := http.NewRequestWithContext(ctx, http.MethodGet, url, nil)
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

	h := sha256.New()
	if _, err := io.Copy(io.MultiWriter(out, h), res.Body); err != nil {
		return "", err
	}
	return hex.EncodeToString(h.Sum(nil)), nil
}

func (s *Service) fetchExpectedSHA256(ctx context.Context, url string) (string, error) {
	req, err := http.NewRequestWithContext(ctx, http.MethodGet, url, nil)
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

func extractGatewayBinary(tarGzPath, dst string) error {
	f, err := os.Open(tarGzPath)
	if err != nil {
		return err
	}
	defer f.Close()

	gz, err := gzip.NewReader(f)
	if err != nil {
		return err
	}
	defer gz.Close()

	tr := tar.NewReader(gz)
	for {
		hdr, err := tr.Next()
		if errors.Is(err, io.EOF) {
			break
		}
		if err != nil {
			return err
		}
		if filepath.Base(hdr.Name) == "sentry-gateway" && hdr.Typeflag == tar.TypeReg {
			out, err := os.Create(dst)
			if err != nil {
				return err
			}
			_, copyErr := io.Copy(out, tr)
			closeErr := out.Close()
			if copyErr != nil {
				return copyErr
			}
			return closeErr
		}
	}
	return errors.New("更新包中未找到 sentry-gateway 可执行文件")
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
