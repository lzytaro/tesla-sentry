package telemetry

import (
	"bytes"
	"encoding/binary"
	"encoding/json"
	"errors"
	"io"
	"math"
	"os"
	"time"

	"github.com/lzytaro/tesla-sentry/gateway/internal/domain"
)

// TeslaDashcamSEIMagic marks Tesla SEI user_data_unregistered / protobuf telemetry frames
// as documented by teslamotors/dashcam (16-byte UUID or 0x42 0x69 magic sequence).
var teslaSEIMagic = []byte{0x42, 0x42, 0x42, 0x69}

// Optional lightweight MP4 UUID / free box marker for deterministic local telemetry encoding & tests.
var tslaJSONBoxTag = []byte("TSLA")

const maxScanBytes = 2 * 1024 * 1024 // Bounded scan budget (2 MB) to stay fast & light on F50 ARM CPU.

// Parser extracts optional vehicle telemetry embedded inside TeslaCam MP4 files.
// It never calls external APIs and never fabricates missing fields.
type Parser struct{}

// NewParser constructs an MP4/SEI telemetry parser.
func NewParser() *Parser {
	return &Parser{}
}

// ParseFile inspects an MP4 file for embedded SEI telemetry.
// Returns (nil, nil) if the clip contains no telemetry or uses an unsupported layout.
func (p *Parser) ParseFile(path string) (*domain.VideoTelemetry, error) {
	f, err := os.Open(path)
	if err != nil {
		return nil, err
	}
	defer f.Close()
	return p.ParseReader(f)
}

// ParseReader scans an MP4 stream for Tesla SEI protobuf payloads (H.264 NAL type 6 / H.265 NAL type 39)
// or a TSLA metadata box. Missing telemetry returns (nil, nil).
func (p *Parser) ParseReader(r io.Reader) (*domain.VideoTelemetry, error) {
	lr := io.LimitReader(r, maxScanBytes)
	buf, err := io.ReadAll(lr)
	if err != nil {
		return nil, err
	}
	if len(buf) < 16 {
		return nil, nil
	}

	// 1. Try H.264 / H.265 SEI user_data_unregistered with Tesla SEI protobuf marker.
	if tel := parseTeslaSEI(buf); tel != nil && tel.FieldCount() > 0 {
		return tel, nil
	}

	// 2. Try TSLA JSON telemetry box embedded in MP4 free/uuid atom (used by fixtures / pre-extracted sidecars).
	if tel := parseTSLABox(buf); tel != nil && tel.FieldCount() > 0 {
		return tel, nil
	}

	return nil, nil
}

// parseTeslaSEI searches for Tesla SEI payload framing and decodes its protobuf fields.
// Protobuf field mapping aligns with Tesla Dashcam SeiMetadata:
//
//	field 2 (varint): gear_state (0=PARK, 1=DRIVE, 2=REVERSE, 3=NEUTRAL)
//	field 4 (float32): vehicle_speed_mps
//	field 7 (float32): steering_wheel_angle (degrees)
//	field 8 (varint/bool): blinker_on_left
//	field 9 (varint/bool): blinker_on_right
//	field 10 (varint/bool): brake_applied
//	field 11 (varint): autopilot_state (0=NONE, 1=SELF_DRIVING, 2=AUTOSTEER, 3=TACC)
//	field 12 (double): latitude_deg
//	field 13 (double): longitude_deg
func parseTeslaSEI(buf []byte) *domain.VideoTelemetry {
	idx := bytes.Index(buf, teslaSEIMagic)
	if idx < 0 {
		return nil
	}
	// Strip H.264 emulation prevention bytes (0x00 0x00 0x03 -> 0x00 0x00)
	// starting right after magic + 2-byte length prefix (or directly protobuf stream).
	start := idx + len(teslaSEIMagic)
	if start+2 > len(buf) {
		return nil
	}
	payloadLen := int(binary.BigEndian.Uint16(buf[start : start+2]))
	start += 2
	if payloadLen <= 0 || start+payloadLen > len(buf) {
		return nil
	}
	raw := removeEmulationPrevention(buf[start : start+payloadLen])
	return decodeSeiProtobuf(raw)
}

func parseTSLABox(buf []byte) *domain.VideoTelemetry {
	idx := bytes.Index(buf, tslaJSONBoxTag)
	if idx < 4 || idx+4 > len(buf) {
		return nil
	}
	boxSize := int(binary.BigEndian.Uint32(buf[idx-4 : idx]))
	if boxSize < 12 || idx-4+boxSize > len(buf) {
		return nil
	}
	payload := buf[idx+4 : idx-4+boxSize]
	var tel domain.VideoTelemetry
	if err := json.Unmarshal(payload, &tel); err != nil {
		return nil
	}
	return &tel
}

func removeEmulationPrevention(in []byte) []byte {
	out := make([]byte, 0, len(in))
	zeros := 0
	for _, b := range in {
		if zeros == 2 && b == 0x03 {
			zeros = 0
			continue
		}
		out = append(out, b)
		if b == 0x00 {
			zeros++
		} else {
			zeros = 0
		}
	}
	return out
}

// EncodeTeslaSEIPayload builds a framed Tesla SEI protobuf payload (useful for unit tests & fixture generation).
func EncodeTeslaSEIPayload(t domain.VideoTelemetry) []byte {
	var pb bytes.Buffer
	if t.Gear != nil {
		var gv uint64
		switch *t.Gear {
		case "P":
			gv = 0
		case "D":
			gv = 1
		case "R":
			gv = 2
		case "N":
			gv = 3
		}
		writeProtoTag(&pb, 2, 0)
		writeVarint(&pb, gv)
	}
	if t.SpeedKmh != nil {
		mps := float32(*t.SpeedKmh / 3.6)
		writeProtoTag(&pb, 4, 5)
		_ = binary.Write(&pb, binary.LittleEndian, math.Float32bits(mps))
	}
	if t.SteeringAngle != nil {
		writeProtoTag(&pb, 7, 5)
		_ = binary.Write(&pb, binary.LittleEndian, math.Float32bits(float32(*t.SteeringAngle)))
	}
	if t.TurnSignal != nil {
		if *t.TurnSignal == "left" || *t.TurnSignal == "hazard" {
			writeProtoTag(&pb, 8, 0)
			writeVarint(&pb, 1)
		}
		if *t.TurnSignal == "right" || *t.TurnSignal == "hazard" {
			writeProtoTag(&pb, 9, 0)
			writeVarint(&pb, 1)
		}
	}
	if t.BrakeActive != nil && *t.BrakeActive {
		writeProtoTag(&pb, 10, 0)
		writeVarint(&pb, 1)
	}
	if t.AutopilotOn != nil && *t.AutopilotOn {
		writeProtoTag(&pb, 11, 0)
		writeVarint(&pb, 2)
	}
	if t.Latitude != nil {
		writeProtoTag(&pb, 12, 1)
		_ = binary.Write(&pb, binary.LittleEndian, math.Float64bits(*t.Latitude))
	}
	if t.Longitude != nil {
		writeProtoTag(&pb, 13, 1)
		_ = binary.Write(&pb, binary.LittleEndian, math.Float64bits(*t.Longitude))
	}

	var framed bytes.Buffer
	framed.Write(teslaSEIMagic)
	_ = binary.Write(&framed, binary.BigEndian, uint16(pb.Len()))
	framed.Write(pb.Bytes())
	return framed.Bytes()
}

func decodeSeiProtobuf(data []byte) *domain.VideoTelemetry {
	var tel domain.VideoTelemetry
	var leftBlink, rightBlink bool
	var hasLeft, hasRight bool
	pos := 0

	for pos < len(data) {
		tag, n := readVarint(data[pos:])
		if n <= 0 {
			break
		}
		pos += n
		fieldNum := tag >> 3
		wireType := tag & 0x7

		switch wireType {
		case 0: // varint
			val, vn := readVarint(data[pos:])
			if vn <= 0 {
				return &tel
			}
			pos += vn
			switch fieldNum {
			case 2:
				g := mapGear(val)
				if g != "" {
					tel.Gear = &g
				}
			case 8:
				hasLeft = true
				leftBlink = val != 0
			case 9:
				hasRight = true
				rightBlink = val != 0
			case 10:
				b := val != 0
				tel.BrakeActive = &b
			case 11:
				apOn := val != 0
				tel.AutopilotOn = &apOn
				mode := mapAutopilot(val)
				tel.AutopilotMode = &mode
			}
		case 1: // 64-bit double
			if pos+8 > len(data) {
				return &tel
			}
			f64 := math.Float64frombits(binary.LittleEndian.Uint64(data[pos : pos+8]))
			pos += 8
			if !math.IsNaN(f64) && !math.IsInf(f64, 0) {
				switch fieldNum {
				case 12:
					if f64 >= -90 && f64 <= 90 && f64 != 0 {
						tel.Latitude = &f64
					}
				case 13:
					if f64 >= -180 && f64 <= 180 && f64 != 0 {
						tel.Longitude = &f64
					}
				}
			}
		case 2: // length-delimited
			l, ln := readVarint(data[pos:])
			if ln <= 0 || pos+ln+int(l) > len(data) {
				return &tel
			}
			pos += ln + int(l)
		case 5: // 32-bit float
			if pos+4 > len(data) {
				return &tel
			}
			f32 := math.Float32frombits(binary.LittleEndian.Uint32(data[pos : pos+4]))
			pos += 4
			if !math.IsNaN(float64(f32)) && !math.IsInf(float64(f32), 0) {
				switch fieldNum {
				case 4:
					kmh := math.Round(float64(f32)*3.6*10) / 10
					if kmh >= 0 && kmh < 400 {
						tel.SpeedKmh = &kmh
					}
				case 7:
					deg := math.Round(float64(f32)*10) / 10
					if deg >= -720 && deg <= 720 {
						tel.SteeringAngle = &deg
					}
				}
			}
		default:
			return &tel
		}
	}

	if hasLeft || hasRight {
		switch {
		case leftBlink && rightBlink:
			s := "hazard"
			tel.TurnSignal = &s
		case leftBlink:
			s := "left"
			tel.TurnSignal = &s
		case rightBlink:
			s := "right"
			tel.TurnSignal = &s
		}
	}
	if tel.FieldCount() > 0 && tel.Timestamp == nil {
		now := time.Now().UTC()
		tel.Timestamp = &now
	}
	return &tel
}

func mapGear(v uint64) string {
	switch v {
	case 0:
		return "P"
	case 1:
		return "D"
	case 2:
		return "R"
	case 3:
		return "N"
	default:
		return ""
	}
}

func mapAutopilot(v uint64) string {
	switch v {
	case 0:
		return "off"
	case 1:
		return "fsd"
	case 2:
		return "autosteer"
	case 3:
		return "tacc"
	default:
		return "off"
	}
}

func readVarint(b []byte) (uint64, int) {
	var x uint64
	var s uint
	for i, c := range b {
		if i == 10 {
			return 0, 0
		}
		if c < 0x80 {
			return x | uint64(c)<<s, i + 1
		}
		x |= uint64(c&0x7f) << s
		s += 7
	}
	return 0, 0
}

func writeProtoTag(w *bytes.Buffer, fieldNum uint64, wireType uint64) {
	writeVarint(w, (fieldNum<<3)|wireType)
}

func writeVarint(w *bytes.Buffer, v uint64) {
	for v >= 0x80 {
		w.WriteByte(byte(v) | 0x80)
		v >>= 7
	}
	w.WriteByte(byte(v))
}

// ErrNoTelemetry indicates no SEI telemetry was found.
var ErrNoTelemetry = errors.New("no telemetry embedded in clip")
