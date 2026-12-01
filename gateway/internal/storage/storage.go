package storage

import (
	"bytes"
	"context"
	"crypto/sha256"
	"encoding/hex"
	"errors"
	"fmt"
	"io"
	"io/fs"
	"os"
	"path/filepath"
	"runtime"
	"sort"
	"strings"
	"time"

	"github.com/lzytaro/tesla-sentry/gateway/internal/domain"
)

// MediaFile represents a discovered clip file on TeslaCam storage before or during indexing.
type MediaFile struct {
	ID            string
	EventKey      string
	EventType     domain.EventType
	Camera        domain.CameraInfo
	StartAt       time.Time
	EndAt         time.Time
	DurationSec   int
	SourcePath    string
	RelPath       string
	Size          int64
	ModTime       time.Time
	Codec         string
	Encrypted     bool
	Status        domain.ClipStatus
	TriggerCamera string
	Reason        string
	City          string
}

// StorageSource abstracts TeslaCam storage (USB gadget read-only snapshot, external USB/SSD, or local dir).
type StorageSource interface {
	Detect(ctx context.Context) error
	Scan(ctx context.Context) ([]MediaFile, error)
	Open(ctx context.Context, path string) (io.ReadSeekCloser, error)
	Stats(ctx context.Context) domain.StorageStatus
}

// LocalDirSource implements read-only safe scanning of a mounted TeslaCam directory.
// It never writes, moves, or deletes any original TeslaCam file.
type LocalDirSource struct {
	rootPath     string
	mode         string
	settleWindow time.Duration
	spaceWarnPct float64
	parser       ClipFilenameParser
}

// NewLocalDirSource creates a read-only storage adapter rooted at rootPath.
// rootPath may be either the mount point containing a "TeslaCam" directory or the TeslaCam directory itself.
func NewLocalDirSource(rootPath, mode string, settleWindow time.Duration, spaceWarnPct float64) *LocalDirSource {
	if mode == "" {
		mode = "local_dir"
	}
	if spaceWarnPct <= 0 {
		spaceWarnPct = 85.0
	}
	return &LocalDirSource{
		rootPath:     rootPath,
		mode:         mode,
		settleWindow: settleWindow,
		spaceWarnPct: spaceWarnPct,
		parser:       NewTeslaCamParser(),
	}
}

// SetParser allows replacing the TeslaCam filename parser for new firmware variants.
func (s *LocalDirSource) SetParser(p ClipFilenameParser) {
	if p != nil {
		s.parser = p
	}
}

// ResolveTeslaCamDir resolves either <root>/TeslaCam or <root> itself if it directly contains TeslaCam subfolders.
func (s *LocalDirSource) ResolveTeslaCamDir() (string, error) {
	if s.rootPath == "" {
		return "", errors.New("storage root path is empty")
	}
	nested := filepath.Join(s.rootPath, "TeslaCam")
	if info, err := os.Stat(nested); err == nil && info.IsDir() {
		return nested, nil
	}
	info, err := os.Stat(s.rootPath)
	if err != nil {
		return "", err
	}
	if !info.IsDir() {
		return "", fmt.Errorf("storage root %q is not a directory", s.rootPath)
	}
	for _, sub := range []string{"RecentClips", "SavedClips", "SentryClips"} {
		if subInfo, err := os.Stat(filepath.Join(s.rootPath, sub)); err == nil && subInfo.IsDir() {
			return s.rootPath, nil
		}
	}
	return "", fmt.Errorf("TeslaCam directory not found under %q", s.rootPath)
}

// Detect checks whether the USB storage and TeslaCam directory are mounted and readable.
func (s *LocalDirSource) Detect(ctx context.Context) error {
	select {
	case <-ctx.Done():
		return ctx.Err()
	default:
	}
	dir, err := s.ResolveTeslaCamDir()
	if err != nil {
		return err
	}
	f, err := os.Open(dir)
	if err != nil {
		return err
	}
	defer f.Close()
	_, err = f.Readdirnames(1)
	if err != nil && !errors.Is(err, io.EOF) {
		return err
	}
	return nil
}

// Scan walks RecentClips, SavedClips, and SentryClips in read-only mode.
func (s *LocalDirSource) Scan(ctx context.Context) ([]MediaFile, error) {
	tcDir, err := s.ResolveTeslaCamDir()
	if err != nil {
		return nil, err
	}

	now := time.Now()
	eventMetaCache := map[string]*TeslaEventJSON{}
	var results []MediaFile

	err = filepath.WalkDir(tcDir, func(path string, d fs.DirEntry, walkErr error) error {
		if ctx.Err() != nil {
			return ctx.Err()
		}
		if walkErr != nil {
			// Continue scanning other subdirectories if one file/dir has a transient read error.
			return nil
		}
		if d.IsDir() {
			return nil
		}
		if !strings.HasSuffix(strings.ToLower(d.Name()), ".mp4") {
			return nil
		}

		rel, err := filepath.Rel(tcDir, path)
		if err != nil {
			return nil
		}
		parentDir := filepath.Dir(path)
		evMeta, cached := eventMetaCache[parentDir]
		if !cached {
			evMeta = ReadEventJSON(parentDir)
			eventMetaCache[parentDir] = evMeta
		}

		parsed, ok := s.parser.Parse(rel, evMeta)
		if !ok {
			return nil
		}

		info, err := d.Info()
		if err != nil {
			return nil
		}
		if parsed.StartAt.IsZero() {
			parsed.StartAt = info.ModTime()
		}

		status := domain.ClipStatusReady
		codec := "h264"
		encrypted := false

		// Skip currently-writing files (0 bytes or modified within settle window).
		if info.Size() == 0 || (s.settleWindow > 0 && now.Sub(info.ModTime()) < s.settleWindow) {
			status = domain.ClipStatusWriting
		} else {
			detectedCodec, isEnc, validMP4 := inspectMP4Header(path)
			if !validMP4 {
				status = domain.ClipStatusUnsupported
				codec = "unknown"
			} else if isEnc {
				status = domain.ClipStatusUnsupported
				codec = detectedCodec
				encrypted = true
			} else {
				codec = detectedCodec
			}
		}

		durSec := 60
		endAt := parsed.StartAt.Add(time.Duration(durSec) * time.Second)
		id := stableClipID(filepath.ToSlash(rel))

		results = append(results, MediaFile{
			ID:            id,
			EventKey:      parsed.EventKey,
			EventType:     parsed.EventType,
			Camera:        parsed.Camera,
			StartAt:       parsed.StartAt,
			EndAt:         endAt,
			DurationSec:   durSec,
			SourcePath:    path,
			RelPath:       filepath.ToSlash(rel),
			Size:          info.Size(),
			ModTime:       info.ModTime().UTC(),
			Codec:         codec,
			Encrypted:     encrypted,
			Status:        status,
			TriggerCamera: parsed.TriggerCamera,
			Reason:        parsed.Reason,
			City:          parsed.City,
		})
		return nil
	})
	if err != nil {
		return nil, err
	}

	sort.Slice(results, func(i, j int) bool {
		if !results[i].StartAt.Equal(results[j].StartAt) {
			return results[i].StartAt.After(results[j].StartAt)
		}
		return results[i].Camera.Order < results[j].Camera.Order
	})
	return results, nil
}

// Open opens a clip file strictly read-only after ensuring it stays within storage root.
func (s *LocalDirSource) Open(ctx context.Context, path string) (io.ReadSeekCloser, error) {
	if ctx.Err() != nil {
		return nil, ctx.Err()
	}
	tcDir, err := s.ResolveTeslaCamDir()
	if err != nil {
		return nil, err
	}
	absRoot, err := filepath.Abs(tcDir)
	if err != nil {
		return nil, err
	}
	absPath, err := filepath.Abs(path)
	if err != nil {
		return nil, err
	}
	rel, err := filepath.Rel(absRoot, absPath)
	if err != nil || strings.HasPrefix(rel, "..") {
		return nil, errors.New("access outside TeslaCam storage root denied")
	}
	return os.Open(absPath)
}

// Stats inspects mount health, USB gadget capability hints, and disk space.
func (s *LocalDirSource) Stats(ctx context.Context) domain.StorageStatus {
	st := domain.StorageStatus{
		Mode:         s.detectEffectiveMode(),
		RootPath:     s.rootPath,
		ReadOnlySafe: true,
		Cameras:      []domain.CameraInfo{},
	}

	tcDir, err := s.ResolveTeslaCamDir()
	if err != nil {
		if _, statErr := os.Stat(s.rootPath); statErr != nil {
			st.Connected = false
			st.LastError = "未检测到 USB / TF 卡存储挂载目录"
			st.NextAction = "请在「存储与视频 → TF 卡管理」中挂载或格式化 TF 卡，也可检查车载 USB 连接线"
		} else if (s.mode == "usb_gadget" || s.mode == "external_usb") && runtime.GOOS == "linux" && !isPathMounted(s.rootPath) {
			st.Connected = false
			st.TeslaCamFound = false
			st.LastError = "TF 卡 / USB 存储尚未挂载到 " + s.rootPath
			st.NextAction = "请在「存储与视频 → TF 卡管理」中一键挂载 TF 卡，或格式化 TF 卡以初始化 TeslaCam 目录"
		} else {
			st.Connected = true
			st.TeslaCamFound = false
			st.LastError = "存储已挂载，但未找到 TeslaCam 目录"
			st.NextAction = "请在「存储与视频 → TF 卡管理」中格式化并初始化 TeslaCam 目录，或在特斯拉车机中格式化 USB 设备"
		}
		return st
	}

	st.Connected = true
	st.TeslaCamFound = true
	if err := s.Detect(ctx); err != nil {
		st.Readable = false
		st.LastError = "TeslaCam 目录不可读：" + err.Error()
		st.NextAction = "请检查文件系统挂载状态或在后台查看诊断日志"
		return st
	}
	st.Readable = true

	if total, free, err := diskUsage(tcDir); err == nil && total > 0 {
		used := uint64(0)
		if total > free {
			used = total - free
		}
		pct := (float64(used) / float64(total)) * 100.0
		st.TotalBytes = total
		st.FreeBytes = free
		st.UsedBytes = used
		st.UsedPercent = pct
		st.SpaceWarning = pct >= s.spaceWarnPct
		if st.SpaceWarning {
			st.NextAction = "存储空间使用率较高，建议及时备份重要哨兵视频"
		}
	}
	return st
}

func (s *LocalDirSource) detectEffectiveMode() string {
	if s.mode == "usb_gadget" && runtime.GOOS == "linux" {
		if entries, err := os.ReadDir("/sys/class/udc"); err == nil && len(entries) > 0 {
			return "usb_gadget"
		}
		return "external_usb"
	}
	return s.mode
}

func stableClipID(relPath string) string {
	sum := sha256.Sum256([]byte(relPath))
	return hex.EncodeToString(sum[:8])
}

// inspectMP4Header sniffs ISO BMFF headers to distinguish valid H.264/H.265 MP4 from encrypted/unknown files.
func inspectMP4Header(path string) (codec string, encrypted bool, valid bool) {
	f, err := os.Open(path)
	if err != nil {
		return "unknown", false, false
	}
	defer f.Close()

	buf := make([]byte, 8192)
	n, err := f.Read(buf)
	if err != nil && !errors.Is(err, io.EOF) || n < 12 {
		return "unknown", false, false
	}
	head := buf[:n]
	// ISO BMFF starts with [size:4][type="ftyp":4]
	if !bytes.Equal(head[4:8], []byte("ftyp")) {
		return "unknown", false, false
	}
	// Detect common encryption boxes (encv / sinf / pssh)
	if bytes.Contains(head, []byte("encv")) || bytes.Contains(head, []byte("sinf")) || bytes.Contains(head, []byte("pssh")) {
		return "encrypted", true, true
	}
	if bytes.Contains(head, []byte("hvc1")) || bytes.Contains(head, []byte("hev1")) {
		return "h265", false, true
	}
	return "h264", false, true
}
