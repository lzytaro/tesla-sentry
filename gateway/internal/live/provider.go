package live

import (
	"context"
	"crypto/rand"
	"encoding/hex"
	"fmt"
	"sort"
	"time"

	"github.com/lzytaro/tesla-sentry/gateway/internal/domain"
	"github.com/lzytaro/tesla-sentry/gateway/internal/index"
)

// LiveProvider defines the unified real-time / near-realtime video capability interface.
type LiveProvider interface {
	Capabilities(ctx context.Context) (domain.LiveCapabilities, error)
	StartSession(ctx context.Context, req domain.LiveSessionRequest) (domain.LiveSession, error)
}

// Provider probes real-time video availability and automatically falls back from
// WebRTC -> rolling_clip (10-30s lag) -> unsupported with explicit reason.
type Provider struct {
	store           *index.Store
	webrtcStreamURL string
}

// NewProvider creates a capability-gated LiveProvider.
func NewProvider(store *index.Store, webrtcStreamURL string) *Provider {
	return &Provider{
		store:           store,
		webrtcStreamURL: webrtcStreamURL,
	}
}

// Capabilities probes live video capability and dynamically returns all discovered cameras (4/6/N).
func (p *Provider) Capabilities(ctx context.Context) (domain.LiveCapabilities, error) {
	cams, err := p.store.Cameras(ctx)
	if err != nil {
		return domain.LiveCapabilities{
			Supported:    false,
			Cameras:      []domain.CameraInfo{},
			CameraIDs:    []string{},
			Mode:         domain.LiveModeUnsupported,
			LatencyClass: "unavailable",
			Codecs:       []string{},
			Reason:       "无法读取摄像头列表：" + err.Error(),
		}, nil
	}

	if cams == nil {
		cams = []domain.CameraInfo{}
	}
	camIDs := make([]string, 0, len(cams))
	for _, c := range cams {
		camIDs = append(camIDs, c.ID)
	}

	// Tier 1: True real-time WebRTC source (only enabled if hardware/firmware feasibility gate passes).
	if p.webrtcStreamURL != "" && len(cams) > 0 {
		return domain.LiveCapabilities{
			Supported:       true,
			Cameras:         cams,
			CameraIDs:       camIDs,
			Mode:            domain.LiveModeWebRTC,
			LatencyClass:    "realtime",
			EstimatedLagSec: 2,
			Codecs:          []string{"h264"},
		}, nil
	}

	// Tier 2: Near-realtime rolling clips (latest settled MP4 segments per camera).
	latest, err := p.store.LatestClipByCamera(ctx)
	if err == nil && len(latest) > 0 {
		var newestTime time.Time
		for _, c := range latest {
			t := c.EndAt
			if t.IsZero() {
				t = c.StartAt
			}
			if t.After(newestTime) {
				newestTime = t
			}
		}
		lagSec := 0
		if !newestTime.IsZero() {
			if diff := int(time.Since(newestTime).Seconds()); diff > 0 {
				lagSec = diff
			}
		}
		latencyClass := "near_realtime"
		reason := fmt.Sprintf("近实时回放，延迟约 %d 秒", lagSec)
		if lagSec >= 300 {
			latencyClass = "idle"
			reason = "车辆暂无新录像，当前展示最近一次录制片段"
		}
		return domain.LiveCapabilities{
			Supported:       true,
			Cameras:         cams,
			CameraIDs:       camIDs,
			Mode:            domain.LiveModeRollingClip,
			LatencyClass:    latencyClass,
			EstimatedLagSec: lagSec,
			Codecs:          []string{"h264"},
			Reason:          reason,
		}, nil
	}

	// Tier 3: Explicitly unsupported with actionable reason.
	return domain.LiveCapabilities{
		Supported:    false,
		Cameras:      cams,
		CameraIDs:    camIDs,
		Mode:         domain.LiveModeUnsupported,
		LatencyClass: "unavailable",
		Codecs:       []string{},
		Reason:       "当前未检测到可用视频流或最新录制片段",
	}, nil
}

// StartSession creates a multi-camera live or rolling-clip viewing session.
// If one camera is unavailable, other cameras remain playable.
func (p *Provider) StartSession(ctx context.Context, req domain.LiveSessionRequest) (domain.LiveSession, error) {
	caps, err := p.Capabilities(ctx)
	if err != nil {
		return domain.LiveSession{}, err
	}
	now := time.Now().UTC()
	sess := domain.LiveSession{
		SessionID:       newSessionID(),
		Mode:            caps.Mode,
		EstimatedLagSec: caps.EstimatedLagSec,
		CreatedAt:       now,
		ExpiresAt:       now.Add(30 * time.Minute),
		Tracks:          []domain.LiveStreamTrack{},
	}
	if !caps.Supported {
		return sess, nil
	}

	latest, _ := p.store.LatestClipByCamera(ctx)
	requested := map[string]bool{}
	for _, id := range req.CameraIDs {
		requested[id] = true
	}

	cams := append([]domain.CameraInfo(nil), caps.Cameras...)
	sort.Slice(cams, func(i, j int) bool { return cams[i].Order < cams[j].Order })

	var latestTel *domain.VideoTelemetry
	for _, cam := range cams {
		if len(requested) > 0 && !requested[cam.ID] {
			continue
		}
		track := domain.LiveStreamTrack{
			CameraID: cam.ID,
			Label:    cam.Label,
		}
		if caps.Mode == domain.LiveModeWebRTC {
			track.StreamURL = fmt.Sprintf("%s/%s", p.webrtcStreamURL, cam.ID)
			track.Available = true
		} else if clip, ok := latest[cam.ID]; ok {
			track.StreamURL = fmt.Sprintf("/api/v1/live/rolling/%s", cam.ID)
			track.ClipID = clip.ID
			t := clip.StartAt
			track.RecordedAt = &t
			track.Available = true
			if latestTel == nil && clip.Telemetry != nil && clip.Telemetry.FieldCount() > 0 {
				latestTel = clip.Telemetry
			}
		} else {
			track.Available = false
		}
		sess.Tracks = append(sess.Tracks, track)
	}
	sess.Telemetry = latestTel
	return sess, nil
}

func newSessionID() string {
	b := make([]byte, 8)
	_, _ = rand.Read(b)
	return "live-" + hex.EncodeToString(b)
}
