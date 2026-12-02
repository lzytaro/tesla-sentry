package domain

import "time"

// EventType classifies TeslaCam footage directories.
type EventType string

const (
	EventTypeRecent EventType = "recent"
	EventTypeSaved  EventType = "saved"
	EventTypeSentry EventType = "sentry"
)

// ClipStatus represents the index / playability state of a media clip.
type ClipStatus string

const (
	ClipStatusReady       ClipStatus = "ready"
	ClipStatusWriting     ClipStatus = "writing"
	ClipStatusUnsupported ClipStatus = "unsupported"
	ClipStatusError       ClipStatus = "error"
)

// CameraInfo describes a single dynamically discovered camera channel.
type CameraInfo struct {
	ID    string `json:"id"`
	Label string `json:"label"`
	Order int    `json:"order"`
}

// KnownCameraMeta maps TeslaCam camera suffixes to canonical IDs, labels, and symmetrical display order.
// Order follows front-to-back, left/right symmetrical layout:
// Row 1: front | back
// Row 2: left_pillar | right_pillar (HW4 6-camera)
// Row 3: left | right
var knownCameras = map[string]CameraInfo{
	"front":          {ID: "front", Label: "前视", Order: 10},
	"back":           {ID: "back", Label: "后视", Order: 20},
	"left_pillar":    {ID: "left_pillar", Label: "左B柱", Order: 30},
	"right_pillar":   {ID: "right_pillar", Label: "右B柱", Order: 40},
	"left_repeater":  {ID: "left", Label: "左侧", Order: 50},
	"right_repeater": {ID: "right", Label: "右侧", Order: 60},
	"left":           {ID: "left", Label: "左侧", Order: 50},
	"right":          {ID: "right", Label: "右侧", Order: 60},
}

// NormalizeCamera normalizes raw TeslaCam camera names into canonical CameraInfo.
func NormalizeCamera(raw string) CameraInfo {
	if info, ok := knownCameras[raw]; ok {
		return info
	}
	if raw == "" {
		return CameraInfo{ID: "unknown", Label: "未知", Order: 999}
	}
	return CameraInfo{ID: raw, Label: raw, Order: 900}
}

// VideoTelemetry holds optional vehicle state embedded inside an MP4/SEI video stream.
// All fields are pointers so missing / undetectable fields omit cleanly in JSON (never fabricated).
type VideoTelemetry struct {
	Timestamp     *time.Time `json:"timestamp,omitempty"`
	SpeedKmh      *float64   `json:"speed_kmh,omitempty"`
	Gear          *string    `json:"gear,omitempty"`          // P, R, N, D
	SteeringAngle *float64   `json:"steering_angle,omitempty"` // degrees
	TurnSignal    *string    `json:"turn_signal,omitempty"`   // left, right, hazard
	BrakeActive   *bool      `json:"brake_active,omitempty"`
	AutopilotOn   *bool      `json:"autopilot_on,omitempty"`
	AutopilotMode *string    `json:"autopilot_mode,omitempty"`
	Latitude      *float64   `json:"latitude,omitempty"`
	Longitude     *float64   `json:"longitude,omitempty"`
	Lights        *string    `json:"lights,omitempty"`
}

// TimedTelemetry binds a VideoTelemetry sample to its playback offset inside a clip.
type TimedTelemetry struct {
	OffsetSec float64        `json:"t"`
	Telemetry VideoTelemetry `json:"data"`
}

// FieldCount returns how many non-nil telemetry fields are present.
func (v *VideoTelemetry) FieldCount() int {
	if v == nil {
		return 0
	}
	n := 0
	if v.SpeedKmh != nil {
		n++
	}
	if v.Gear != nil {
		n++
	}
	if v.SteeringAngle != nil {
		n++
	}
	if v.TurnSignal != nil {
		n++
	}
	if v.BrakeActive != nil {
		n++
	}
	if v.AutopilotOn != nil {
		n++
	}
	if v.Latitude != nil && v.Longitude != nil {
		n++
	}
	if v.Lights != nil {
		n++
	}
	return n
}

// Clip is a single camera MP4 file indexed from TeslaCam storage.
type Clip struct {
	ID            string          `json:"id"`
	EventID       string          `json:"event_id"`
	EventType     EventType       `json:"event_type"`
	Camera        string          `json:"camera"`
	CameraLabel   string          `json:"camera_label"`
	StartAt       time.Time       `json:"start_at"`
	EndAt         time.Time       `json:"end_at"`
	DurationSec   int             `json:"duration_sec"`
	SourcePath    string          `json:"source_path"`
	Size          int64           `json:"size"`
	ModTime       time.Time       `json:"mod_time"`
	SHA256        string          `json:"sha256,omitempty"`
	Codec         string          `json:"codec"`
	Encrypted     bool            `json:"encrypted"`
	Status        ClipStatus      `json:"status"`
	TriggerCamera string          `json:"trigger_camera,omitempty"`
	EventAt       *time.Time      `json:"event_at,omitempty"`
	Reason        string          `json:"reason,omitempty"`
	City          string          `json:"city,omitempty"`
	Telemetry     *VideoTelemetry `json:"telemetry,omitempty"`
}

// EventGroup aggregates multi-camera clips belonging to one TeslaCam event or timestamp window.
type EventGroup struct {
	ID            string          `json:"id"`
	EventType     EventType       `json:"event_type"`
	Title         string          `json:"title"`
	StartAt       time.Time       `json:"start_at"`
	EndAt         time.Time       `json:"end_at"`
	EventAt       *time.Time      `json:"event_at,omitempty"`
	ClipCount     int             `json:"clip_count"`
	Cameras       []CameraInfo    `json:"cameras"`
	TriggerCamera string          `json:"trigger_camera,omitempty"`
	Reason        string          `json:"reason,omitempty"`
	City          string          `json:"city,omitempty"`
	HasTelemetry  bool            `json:"has_telemetry"`
	Telemetry     *VideoTelemetry `json:"telemetry,omitempty"`
	Clips         []Clip          `json:"clips,omitempty"`
}

// DeviceInfo describes the F50 gateway identity and status.
type DeviceInfo struct {
	DeviceID        string    `json:"device_id"`
	DisplayName     string    `json:"display_name"`
	VehicleName     string    `json:"vehicle_name"`
	TailnetHostname string    `json:"tailnet_hostname"`
	TailnetIP       string    `json:"tailnet_ip"`
	LocalAddr       string    `json:"local_addr"`
	LastSeen        time.Time `json:"last_seen"`
	Firmware        string    `json:"firmware"`
	Version         string    `json:"version"`
	Arch            string    `json:"arch"`
	StorageStatus   string    `json:"storage_status"`
	Online          bool      `json:"online"`
}

// StorageStatus reports USB / TeslaCam mount health, capacity, and discovered cameras.
type StorageStatus struct {
	Connected        bool         `json:"connected"`
	Mode             string       `json:"mode"` // usb_gadget | external_usb | local_dir
	RootPath         string       `json:"root_path"`
	TeslaCamFound    bool         `json:"teslacam_found"`
	Readable         bool         `json:"readable"`
	ReadOnlySafe     bool         `json:"read_only_safe"`
	TotalBytes       uint64       `json:"total_bytes"`
	UsedBytes        uint64       `json:"used_bytes"`
	FreeBytes        uint64       `json:"free_bytes"`
	UsedPercent      float64      `json:"used_percent"`
	SpaceWarning     bool         `json:"space_warning"`
	IndexedClips     int          `json:"indexed_clips"`
	IndexedEvents    int          `json:"indexed_events"`
	UnsupportedClips int          `json:"unsupported_clips"`
	Cameras          []CameraInfo `json:"cameras"`
	LastScanAt       *time.Time   `json:"last_scan_at,omitempty"`
	LastError        string       `json:"last_error,omitempty"`
	NextAction       string       `json:"next_action,omitempty"`
}

// LiveMode classifies how live preview is served.
type LiveMode string

const (
	LiveModeWebRTC      LiveMode = "webrtc"
	LiveModeRollingClip LiveMode = "rolling_clip"
	LiveModeUnsupported LiveMode = "unsupported"
)

// LiveCapabilities describes live video capabilities probed on the device.
type LiveCapabilities struct {
	Supported       bool         `json:"supported"`
	Cameras         []CameraInfo `json:"cameras"`
	CameraIDs       []string     `json:"camera_ids"`
	Mode            LiveMode     `json:"mode"`
	LatencyClass    string       `json:"latency_class"` // realtime | near_realtime | unavailable
	EstimatedLagSec int          `json:"estimated_lag_sec"`
	Codecs          []string     `json:"codecs"`
	Reason          string       `json:"reason,omitempty"`
}

// LiveSessionRequest requests a live or rolling-clip preview session.
type LiveSessionRequest struct {
	CameraIDs []string `json:"camera_ids,omitempty"`
	Quality   string   `json:"quality,omitempty"` // preview | high
}

// LiveStreamTrack describes one camera stream inside a LiveSession.
type LiveStreamTrack struct {
	CameraID   string     `json:"camera_id"`
	Label      string     `json:"label"`
	StreamURL  string     `json:"stream_url"`
	ClipID     string     `json:"clip_id,omitempty"`
	RecordedAt *time.Time `json:"recorded_at,omitempty"`
	Available  bool       `json:"available"`
}

// LiveSession represents an active live/rolling preview session.
type LiveSession struct {
	SessionID       string            `json:"session_id"`
	Mode            LiveMode          `json:"mode"`
	EstimatedLagSec int               `json:"estimated_lag_sec"`
	CreatedAt       time.Time         `json:"created_at"`
	ExpiresAt       time.Time         `json:"expires_at"`
	Tracks          []LiveStreamTrack `json:"tracks"`
	Telemetry       *VideoTelemetry   `json:"telemetry,omitempty"`
}

// TailscaleStatus summarizes the F50 Tailscale daemon state.
type TailscaleStatus struct {
	Installed   bool       `json:"installed"`
	Connected   bool       `json:"connected"`
	BackendState string    `json:"backend_state"`
	TailnetName string     `json:"tailnet_name,omitempty"`
	Hostname    string     `json:"hostname,omitempty"`
	TailscaleIP string     `json:"tailscale_ip,omitempty"`
	AuthURL     string     `json:"auth_url,omitempty"`
	LastBeatAt  *time.Time `json:"last_beat_at,omitempty"`
	LastError   string     `json:"last_error,omitempty"`
	NextAction  string     `json:"next_action,omitempty"`
}

// PairingCode represents a newly generated one-time pairing challenge (raw code returned once).
type PairingCode struct {
	Code       string    `json:"code"`
	QRPayload  string    `json:"qr_payload"`
	QRDataURL  string    `json:"qr_data_url"`
	DeepLink   string    `json:"deep_link"`
	ExpiresAt  time.Time `json:"expires_at"`
	TTLSeconds int       `json:"ttl_seconds"`
}

// DeviceCredential is returned to an iOS client after claiming a one-time pairing code.
type DeviceCredential struct {
	ClientID        string    `json:"client_id"`
	DeviceName      string    `json:"device_name"`
	Token           string    `json:"token"`
	GatewayDeviceID string    `json:"gateway_device_id"`
	VehicleName     string    `json:"vehicle_name"`
	TailnetHostname string    `json:"tailnet_hostname"`
	TailnetIP       string    `json:"tailnet_ip"`
	RemotePort      int       `json:"remote_port"`
	PairedAt        time.Time `json:"paired_at"`
}

// PairedDevice represents a bound iOS device visible in the F50 admin console.
type PairedDevice struct {
	ClientID   string     `json:"client_id"`
	DeviceName string     `json:"device_name"`
	RemoteIP   string     `json:"remote_ip,omitempty"`
	PairedAt   time.Time  `json:"paired_at"`
	LastUsedAt *time.Time `json:"last_used_at,omitempty"`
	Revoked    bool       `json:"revoked"`
}

// DiagnosticEntry is a user-readable log record surfaced in the admin console.
type DiagnosticEntry struct {
	ID        int64     `json:"id"`
	Timestamp time.Time `json:"timestamp"`
	Level     string    `json:"level"`    // info | warn | error
	Category  string    `json:"category"` // storage | tailscale | pairing | live | system
	Message   string    `json:"message"`
}
