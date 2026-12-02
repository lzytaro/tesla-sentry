package storage

import (
	"encoding/json"
	"os"
	"path/filepath"
	"regexp"
	"strings"
	"time"

	"github.com/lzytaro/tesla-sentry/gateway/internal/domain"
)

// ParsedClipMeta holds metadata extracted from a TeslaCam file path and optional event.json.
type ParsedClipMeta struct {
	EventKey         string
	EventType        domain.EventType
	Camera           domain.CameraInfo
	StartAt          time.Time
	WallClock        time.Time // Nominal car-local wall clock stored in UTC (when HasWallTime is true)
	HasWallTime      bool
	EventAt          *time.Time // Exact trigger timestamp from event.json (when RFC3339)
	EventWallClock   time.Time  // Nominal car-local trigger timestamp from event.json (when HasEventWallTime is true)
	HasEventWallTime bool
	TriggerCamera    string
	Reason           string
	City             string
}

// ClipFilenameParser is a pluggable parser for adapting across Tesla firmware versions.
type ClipFilenameParser interface {
	Parse(relPath string, eventMeta *TeslaEventJSON) (ParsedClipMeta, bool)
}

// TeslaEventJSON represents TeslaCam's optional event.json inside SavedClips/SentryClips folders.
type TeslaEventJSON struct {
	Timestamp string `json:"timestamp"`
	City      string `json:"city"`
	EstLat    string `json:"est_lat"`
	EstLon    string `json:"est_lon"`
	Reason    string `json:"reason"`
	Camera    string `json:"camera"`
}

// TeslaCamParser parses standard TeslaCam directory structures:
// - RecentClips/YYYY-MM-DD_HH-MM-SS-<camera>.mp4
// - SavedClips/YYYY-MM-DD_HH-MM-SS/YYYY-MM-DD_HH-MM-SS-<camera>.mp4 (+ event.json)
// - SentryClips/YYYY-MM-DD_HH-MM-SS/YYYY-MM-DD_HH-MM-SS-<camera>.mp4 (+ event.json)
// Supports 4-camera (front, back, left_repeater, right_repeater) and
// 6-camera HW4 (front, back, left_pillar, right_pillar, left_repeater, right_repeater) + future cameras.
type TeslaCamParser struct {
	fileRe *regexp.Regexp
}

// NewTeslaCamParser creates the default TeslaCam filename/directory adapter.
func NewTeslaCamParser() *TeslaCamParser {
	return &TeslaCamParser{
		fileRe: regexp.MustCompile(`^(\d{4}-\d{2}-\d{2}_\d{2}-\d{2}-\d{2})-([a-zA-Z0-9_]+)\.mp4$`),
	}
}

// Parse extracts structured metadata from a TeslaCam-relative path.
func (p *TeslaCamParser) Parse(relPath string, eventMeta *TeslaEventJSON) (ParsedClipMeta, bool) {
	norm := filepath.ToSlash(relPath)
	parts := strings.Split(norm, "/")
	if len(parts) < 2 {
		return ParsedClipMeta{}, false
	}

	var evType domain.EventType
	switch strings.ToLower(parts[0]) {
	case "recentclips":
		evType = domain.EventTypeRecent
	case "savedclips":
		evType = domain.EventTypeSaved
	case "sentryclips":
		evType = domain.EventTypeSentry
	default:
		return ParsedClipMeta{}, false
	}

	fileName := parts[len(parts)-1]
	if !strings.HasSuffix(strings.ToLower(fileName), ".mp4") {
		return ParsedClipMeta{}, false
	}

	var startAt time.Time
	var wallClock time.Time
	var hasWallTime bool
	var camRaw string
	if m := p.fileRe.FindStringSubmatch(fileName); len(m) == 3 {
		if ts, err := time.ParseInLocation("2006-01-02_15-04-05", m[1], time.Local); err == nil {
			startAt = ts
		}
		if wc, err := time.Parse("2006-01-02_15-04-05", m[1]); err == nil {
			wallClock = wc
			hasWallTime = true
		}
		camRaw = strings.ToLower(m[2])
	} else {
		// Fallback for non-standard firmware naming: infer camera suffix if present
		base := strings.TrimSuffix(fileName, filepath.Ext(fileName))
		if idx := strings.LastIndex(base, "-"); idx > 0 {
			camRaw = strings.ToLower(base[idx+1:])
		}
	}

	cam := domain.NormalizeCamera(camRaw)
	eventKey := string(evType) + ":" + startAt.Format("2006-01-02_15-04-05")
	if len(parts) >= 3 && parts[1] != "" {
		// Folder-grouped event (SavedClips/YYYY-MM-DD_HH-MM-SS/...)
		eventKey = string(evType) + ":" + parts[1]
		if startAt.IsZero() {
			if ts, err := time.ParseInLocation("2006-01-02_15-04-05", parts[1], time.Local); err == nil {
				startAt = ts
			}
			if wc, err := time.Parse("2006-01-02_15-04-05", parts[1]); err == nil {
				wallClock = wc
				hasWallTime = true
			}
		}
	}

	meta := ParsedClipMeta{
		EventKey:    eventKey,
		EventType:   evType,
		Camera:      cam,
		StartAt:     startAt,
		WallClock:   wallClock,
		HasWallTime: hasWallTime,
	}

	if eventMeta != nil {
		meta.Reason = eventMeta.Reason
		meta.City = eventMeta.City
		if eventMeta.Camera != "" {
			meta.TriggerCamera = mapEventJSONCamera(eventMeta.Camera)
		}
		if tsStr := strings.TrimSpace(eventMeta.Timestamp); tsStr != "" {
			if ts, err := time.Parse(time.RFC3339, tsStr); err == nil {
				t := ts.UTC()
				meta.EventAt = &t
				if meta.StartAt.IsZero() {
					meta.StartAt = t
				}
			} else if wc, err := time.Parse("2006-01-02T15:04:05", tsStr); err == nil {
				meta.EventWallClock = wc
				meta.HasEventWallTime = true
				if meta.StartAt.IsZero() {
					meta.WallClock = wc
					meta.HasWallTime = true
					meta.StartAt = time.Date(wc.Year(), wc.Month(), wc.Day(), wc.Hour(), wc.Minute(), wc.Second(), 0, time.Local)
				}
			}
		}
	}

	return meta, true
}

// ReadEventJSON loads optional event.json from an event directory.
func ReadEventJSON(dir string) *TeslaEventJSON {
	raw, err := os.ReadFile(filepath.Join(dir, "event.json"))
	if err != nil {
		return nil
	}
	var ev TeslaEventJSON
	if err := json.Unmarshal(raw, &ev); err != nil {
		return nil
	}
	return &ev
}

// mapEventJSONCamera maps Tesla's numeric or string camera IDs in event.json to canonical camera IDs.
// Tesla event.json commonly uses: 0=front, 1=fisheye/front, 3=left_pillar, 4=right_pillar,
// 5=left_repeater, 6=right_repeater, 7=back.
func mapEventJSONCamera(raw string) string {
	switch strings.ToLower(strings.TrimSpace(raw)) {
	case "0", "1", "front":
		return "front"
	case "3", "left_pillar":
		return "left_pillar"
	case "4", "right_pillar":
		return "right_pillar"
	case "5", "left_repeater", "left":
		return "left"
	case "6", "right_repeater", "right":
		return "right"
	case "7", "back", "rear":
		return "back"
	default:
		return domain.NormalizeCamera(raw).ID
	}
}
