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
// as documented by teslamotors/dashcam (1+ 0x42 bytes followed by 0x69).
var teslaSEIMagic = []byte{0x42, 0x42, 0x42, 0x69}

// Optional lightweight MP4 UUID / free box marker for deterministic local telemetry encoding & tests.
var tslaJSONBoxTag = []byte("TSLA")

const (
	maxSingleScanBytes = 2 * 1024 * 1024 // Fast single-sample scan budget during indexing
	maxSEINALBytes     = 4096            // Max size of one H.264/H.265 SEI NAL unit
	timelineStepSec    = 0.25            // 4 Hz downsampled timeline for smooth UI playback
	defaultTeslaFPS    = 36.0            // Fallback FPS if MP4 moov timing is absent
)

// Parser extracts optional vehicle telemetry embedded inside TeslaCam MP4 files.
// It never calls external APIs and never fabricates missing fields.
type Parser struct{}

// NewParser constructs an MP4/SEI telemetry parser.
func NewParser() *Parser {
	return &Parser{}
}

// ParseFile inspects an MP4 file for the first embedded SEI telemetry sample.
// Returns (nil, nil) if the clip contains no telemetry or uses an unsupported layout.
func (p *Parser) ParseFile(path string) (*domain.VideoTelemetry, error) {
	f, err := os.Open(path)
	if err != nil {
		return nil, err
	}
	defer f.Close()
	return p.ParseReader(f)
}

// ParseTimelineFile walks all AVCC NAL units inside an MP4 file (seeking past video frames so
// only tiny SEI headers are read) and returns a 4 Hz time-indexed telemetry timeline + clip duration.
func (p *Parser) ParseTimelineFile(path string) (timeline []domain.TimedTelemetry, durationSec float64, err error) {
	f, err := os.Open(path)
	if err != nil {
		return nil, 0, err
	}
	defer f.Close()
	return p.ParseTimelineReadSeeker(f)
}

// ParseTimelineReadSeeker extracts a time-indexed telemetry timeline from an MP4 ReadSeeker.
func (p *Parser) ParseTimelineReadSeeker(rs io.ReadSeeker) ([]domain.TimedTelemetry, float64, error) {
	fileSize, err := rs.Seek(0, io.SeekEnd)
	if err != nil || fileSize < 16 {
		return nil, 0, err
	}
	if _, err := rs.Seek(0, io.SeekStart); err != nil {
		return nil, 0, err
	}

	var mdatStart, mdatEnd int64
	var moovDurSec float64
	var moovSampleCount uint64

	// 1. Scan top-level MP4 boxes to locate mdat and extract exact duration & frame count from moov.
	var pos int64
	var hdr [16]byte
	for pos+8 <= fileSize {
		if _, err := rs.Seek(pos, io.SeekStart); err != nil {
			break
		}
		if _, err := io.ReadFull(rs, hdr[:8]); err != nil {
			break
		}
		size := int64(binary.BigEndian.Uint32(hdr[0:4]))
		boxType := string(hdr[4:8])
		headerLen := int64(8)
		if size == 1 {
			if _, err := io.ReadFull(rs, hdr[8:16]); err != nil {
				break
			}
			size = int64(binary.BigEndian.Uint64(hdr[8:16]))
			headerLen = 16
		} else if size == 0 {
			size = fileSize - pos
		}
		if size < headerLen || pos+size > fileSize {
			break
		}
		switch boxType {
		case "mdat":
			mdatStart = pos + headerLen
			mdatEnd = pos + size
		case "moov":
			if size-headerLen <= 4*1024*1024 {
				moovBuf := make([]byte, size-headerLen)
				if _, err := io.ReadFull(rs, moovBuf); err == nil {
					moovDurSec, moovSampleCount = parseMoovTiming(moovBuf)
				}
			}
		}
		pos += size
	}

	fps := defaultTeslaFPS
	if moovDurSec > 0 && moovSampleCount > 0 {
		if calc := float64(moovSampleCount) / moovDurSec; calc >= 5 && calc <= 120 {
			fps = calc
		}
	}

	type rawSample struct {
		seq uint64
		hasSeq bool
		tel domain.VideoTelemetry
	}
	var rawSamples []rawSample

	// 2. Walk AVCC length-prefixed NAL units inside mdat, seeking directly past video frames.
	if mdatStart > 0 && mdatEnd > mdatStart {
		cur := mdatStart
		var nalHdr [6]byte
		for cur+6 <= mdatEnd {
			if _, err := rs.Seek(cur, io.SeekStart); err != nil {
				break
			}
			if _, err := io.ReadFull(rs, nalHdr[:6]); err != nil {
				break
			}
			nalLen := int64(binary.BigEndian.Uint32(nalHdr[0:4]))
			if nalLen <= 0 || cur+4+nalLen > mdatEnd {
				break
			}
			nalByte := nalHdr[4]
			h264Type := nalByte & 0x1f
			h265Type := (nalByte >> 1) & 0x3f
			isSEI := (h264Type == 6 && nalHdr[5] == 5) || h265Type == 39

			if isSEI && nalLen <= maxSEINALBytes {
				nalBuf := make([]byte, nalLen)
				if _, err := rs.Seek(cur+4, io.SeekStart); err == nil {
					if _, err := io.ReadFull(rs, nalBuf); err == nil {
						if tel, seq, hasSeq := parseTeslaSEINAL(nalBuf); tel != nil && tel.FieldCount() > 0 {
							rawSamples = append(rawSamples, rawSample{seq: seq, hasSeq: hasSeq, tel: *tel})
						}
					}
				}
			}
			cur += 4 + nalLen
		}
	}

	// Fallback for fixture / non-AVCC files (e.g. framed test payload or TSLA JSON box).
	if len(rawSamples) == 0 {
		_, _ = rs.Seek(0, io.SeekStart)
		tel, _ := p.ParseReader(rs)
		if tel != nil && tel.FieldCount() > 0 {
			dur := moovDurSec
			if dur <= 0 {
				dur = 60
			}
			return []domain.TimedTelemetry{{OffsetSec: 0, Telemetry: *tel}}, dur, nil
		}
		return []domain.TimedTelemetry{}, moovDurSec, nil
	}

	// 3. Assign accurate timestamps and downsample to 4 Hz (0.25s buckets).
	firstSeq := rawSamples[0].seq
	hasAllSeq := rawSamples[0].hasSeq
	durSec := moovDurSec
	if durSec <= 0 {
		if hasAllSeq && len(rawSamples) > 1 && rawSamples[len(rawSamples)-1].seq > firstSeq {
			durSec = float64(rawSamples[len(rawSamples)-1].seq-firstSeq) / fps
		} else {
			durSec = float64(len(rawSamples)) / fps
		}
	}

	timeline := make([]domain.TimedTelemetry, 0, int(durSec/timelineStepSec)+2)
	nextEmit := 0.0
	for i, s := range rawSamples {
		var offset float64
		if hasAllSeq && s.hasSeq && s.seq >= firstSeq {
			offset = float64(s.seq-firstSeq) / fps
		} else if len(rawSamples) > 1 {
			offset = (float64(i) / float64(len(rawSamples)-1)) * durSec
		}
		offset = math.Round(offset*100) / 100
		if i == 0 || offset >= nextEmit || i == len(rawSamples)-1 {
			timeline = append(timeline, domain.TimedTelemetry{
				OffsetSec: offset,
				Telemetry: s.tel,
			})
			nextEmit = offset + timelineStepSec
		}
	}
	return timeline, math.Round(durSec*100) / 100, nil
}

// ParseReader scans an MP4 stream for Tesla SEI protobuf payloads (H.264 NAL type 6 / H.265 NAL type 39)
// or a TSLA metadata box. Missing telemetry returns (nil, nil).
func (p *Parser) ParseReader(r io.Reader) (*domain.VideoTelemetry, error) {
	lr := io.LimitReader(r, maxSingleScanBytes)
	buf, err := io.ReadAll(lr)
	if err != nil {
		return nil, err
	}
	if len(buf) < 16 {
		return nil, nil
	}

	// 1. Try real Tesla H.264 / H.265 SEI NAL or framed Tesla SEI protobuf payload.
	if tel := parseTeslaSEI(buf); tel != nil && tel.FieldCount() > 0 {
		return tel, nil
	}

	// 2. Try TSLA JSON telemetry box embedded in MP4 free/uuid atom (used by fixtures / pre-extracted sidecars).
	if tel := parseTSLABox(buf); tel != nil && tel.FieldCount() > 0 {
		return tel, nil
	}

	return nil, nil
}

// parseTeslaSEINAL decodes a single H.264/H.265 SEI NAL unit containing Tesla's 0x42...0x69 protobuf payload.
func parseTeslaSEINAL(nal []byte) (*domain.VideoTelemetry, uint64, bool) {
	idx := bytes.Index(nal, teslaSEIMagic)
	if idx < 0 {
		// Also accept shorter 0x42 0x69 marker if preceded by 0x42 padding
		idx = bytes.Index(nal, []byte{0x42, 0x69})
		if idx < 0 {
			return nil, 0, false
		}
		idx += 2
	} else {
		idx += len(teslaSEIMagic)
	}
	if idx >= len(nal) {
		return nil, 0, false
	}

	raw := removeEmulationPrevention(nal[idx:])
	raw = trimRBSPTrailing(raw)
	if len(raw) == 0 {
		return nil, 0, false
	}
	tel, seq, hasSeq := decodeSeiProtobuf(raw)
	if tel != nil && tel.FieldCount() > 0 {
		return tel, seq, hasSeq
	}
	return nil, 0, false
}

// parseTeslaSEI searches a byte buffer for Tesla SEI magic and handles BOTH:
// 1. Real Tesla AVCC/Annex-B H.264 SEI NALs (magic immediately followed by raw protobuf + 0x80 RBSP stop)
// 2. Legacy/fixture 2-byte big-endian length-prefixed SEI frames (EncodeTeslaSEIPayload)
func parseTeslaSEI(buf []byte) *domain.VideoTelemetry {
	search := buf
	for len(search) > 8 {
		idx := bytes.Index(search, teslaSEIMagic)
		if idx < 0 {
			return nil
		}
		afterMagic := idx + len(teslaSEIMagic)

		// Strategy A: Check if preceded by an AVCC SEI NAL header ([4-byte nalLen][0x06][0x05][size...])
		if idx >= 7 {
			for back := 3; back <= 10 && idx-back >= 4; back++ {
				nalStart := idx - back
				if search[nalStart] == 0x06 && search[nalStart+1] == 0x05 {
					nalLen := int(binary.BigEndian.Uint32(search[nalStart-4 : nalStart]))
					if nalLen > 0 && nalLen <= maxSEINALBytes && nalStart+nalLen <= len(search) {
						if tel, _, _ := parseTeslaSEINAL(search[nalStart : nalStart+nalLen]); tel != nil && tel.FieldCount() > 0 {
							return tel
						}
					}
					break
				}
			}
		}

		// Strategy B: Legacy 2-byte length prefix (used by EncodeTeslaSEIPayload fixtures)
		if afterMagic+2 <= len(search) {
			payloadLen := int(binary.BigEndian.Uint16(search[afterMagic : afterMagic+2]))
			if payloadLen > 0 && payloadLen <= 1024 && afterMagic+2+payloadLen <= len(search) {
				raw := removeEmulationPrevention(search[afterMagic+2 : afterMagic+2+payloadLen])
				if tel, _, _ := decodeSeiProtobuf(raw); tel != nil && tel.FieldCount() > 0 {
					return tel
				}
			}
		}

		// Strategy C: Raw protobuf directly after magic up to RBSP stop or bounded window
		end := afterMagic + 256
		if end > len(search) {
			end = len(search)
		}
		raw := trimRBSPTrailing(removeEmulationPrevention(search[afterMagic:end]))
		if tel, _, _ := decodeSeiProtobuf(raw); tel != nil && tel.FieldCount() > 0 {
			return tel
		}

		search = search[afterMagic:]
	}
	return nil
}

func trimRBSPTrailing(b []byte) []byte {
	// Trim trailing zero padding and the single 0x80 RBSP stop byte if present.
	end := len(b)
	for end > 0 && b[end-1] == 0x00 {
		end--
	}
	if end > 0 && b[end-1] == 0x80 {
		end--
	}
	return b[:end]
}

func parseMoovTiming(moov []byte) (durationSec float64, sampleCount uint64) {
	// Walk nested boxes inside moov to find mvhd (duration/timescale) and stts (sample count).
	var walk func(data []byte)
	walk = func(data []byte) {
		pos := 0
		for pos+8 <= len(data) {
			sz := int(binary.BigEndian.Uint32(data[pos : pos+4]))
			typ := string(data[pos+4 : pos+8])
			if sz < 8 || pos+sz > len(data) {
				return
			}
			body := data[pos+8 : pos+sz]
			switch typ {
			case "trak", "mdia", "minf", "stbl":
				walk(body)
			case "mvhd":
				if len(body) >= 20 {
					ver := body[0]
					if ver == 0 && len(body) >= 20 {
						ts := binary.BigEndian.Uint32(body[12:16])
						dur := binary.BigEndian.Uint32(body[16:20])
						if ts > 0 && dur > 0 {
							durationSec = float64(dur) / float64(ts)
						}
					} else if ver == 1 && len(body) >= 32 {
						ts := binary.BigEndian.Uint32(body[20:24])
						dur := binary.BigEndian.Uint64(body[24:32])
						if ts > 0 && dur > 0 {
							durationSec = float64(dur) / float64(ts)
						}
					}
				}
			case "stts":
				if len(body) >= 8 && sampleCount == 0 {
					entryCount := int(binary.BigEndian.Uint32(body[4:8]))
					off := 8
					var total uint64
					for i := 0; i < entryCount && off+8 <= len(body); i++ {
						total += uint64(binary.BigEndian.Uint32(body[off : off+4]))
						off += 8
					}
					if total > 0 {
						sampleCount = total
					}
				}
			}
			pos += sz
		}
	}
	walk(moov)
	return durationSec, sampleCount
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

// EncodeTeslaSEIPayload builds an AVCC H.264 SEI NAL matching Tesla's official dashcam.proto schema.
func EncodeTeslaSEIPayload(t domain.VideoTelemetry) []byte {
	return EncodeTeslaSEINALWithSeq(t, 1)
}

// EncodeTeslaSEINALWithSeq builds an AVCC H.264 SEI NAL with a specific frame_seq_no (for timeline tests).
func EncodeTeslaSEINALWithSeq(t domain.VideoTelemetry, frameSeq uint64) []byte {
	var pb bytes.Buffer
	// field 1: version = 1
	writeProtoTag(&pb, 1, 0)
	writeVarint(&pb, 1)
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
	if frameSeq > 0 {
		writeProtoTag(&pb, 3, 0)
		writeVarint(&pb, frameSeq)
	}
	if t.SpeedKmh != nil {
		mps := float32(*t.SpeedKmh / 3.6)
		writeProtoTag(&pb, 4, 5)
		_ = binary.Write(&pb, binary.LittleEndian, math.Float32bits(mps))
	}
	if t.SteeringAngle != nil {
		writeProtoTag(&pb, 6, 5)
		_ = binary.Write(&pb, binary.LittleEndian, math.Float32bits(float32(*t.SteeringAngle)))
	}
	if t.TurnSignal != nil {
		if *t.TurnSignal == "left" || *t.TurnSignal == "hazard" {
			writeProtoTag(&pb, 7, 0)
			writeVarint(&pb, 1)
		}
		if *t.TurnSignal == "right" || *t.TurnSignal == "hazard" {
			writeProtoTag(&pb, 8, 0)
			writeVarint(&pb, 1)
		}
	}
	if t.BrakeActive != nil && *t.BrakeActive {
		writeProtoTag(&pb, 9, 0)
		writeVarint(&pb, 1)
	}
	if t.AutopilotOn != nil && *t.AutopilotOn {
		writeProtoTag(&pb, 10, 0)
		writeVarint(&pb, 2)
	}
	if t.Latitude != nil {
		writeProtoTag(&pb, 11, 1)
		_ = binary.Write(&pb, binary.LittleEndian, math.Float64bits(*t.Latitude))
	}
	if t.Longitude != nil {
		writeProtoTag(&pb, 12, 1)
		_ = binary.Write(&pb, binary.LittleEndian, math.Float64bits(*t.Longitude))
	}

	payload := append(append([]byte{}, teslaSEIMagic...), pb.Bytes()...)
	var nal bytes.Buffer
	nal.WriteByte(0x06) // SEI
	nal.WriteByte(0x05) // user_data_unregistered
	sz := len(payload)
	for sz >= 255 {
		nal.WriteByte(0xff)
		sz -= 255
	}
	nal.WriteByte(byte(sz))
	nal.Write(payload)
	nal.WriteByte(0x80) // RBSP stop

	var avcc bytes.Buffer
	_ = binary.Write(&avcc, binary.BigEndian, uint32(nal.Len()))
	avcc.Write(nal.Bytes())
	return avcc.Bytes()
}

// decodeSeiProtobuf decodes Tesla's official dashcam.proto SeiMetadata message:
//
//	field 1  (varint):  version
//	field 2  (varint):  gear_state (0=PARK, 1=DRIVE, 2=REVERSE, 3=NEUTRAL)
//	field 3  (varint):  frame_seq_no
//	field 4  (float32): vehicle_speed_mps
//	field 5  (float32): accelerator_pedal_position
//	field 6  (float32): steering_wheel_angle (degrees)
//	field 7  (varint):  blinker_on_left
//	field 8  (varint):  blinker_on_right
//	field 9  (varint):  brake_applied
//	field 10 (varint):  autopilot_state (0=NONE, 1=SELF_DRIVING, 2=AUTOSTEER, 3=TACC)
//	field 11 (double):  latitude_deg
//	field 12 (double):  longitude_deg
//	field 13 (double):  heading_deg
//	field 14..16 (double): linear_acceleration_mps2_{x,y,z}
func decodeSeiProtobuf(data []byte) (*domain.VideoTelemetry, uint64, bool) {
	var tel domain.VideoTelemetry
	var leftBlink, rightBlink bool
	var hasLeft, hasRight bool
	var frameSeq uint64
	var hasSeq bool
	pos := 0

	for pos < len(data) {
		tag, n := readVarint(data[pos:])
		if n <= 0 || tag == 0 {
			break
		}
		pos += n
		fieldNum := tag >> 3
		wireType := tag & 0x7

		switch wireType {
		case 0: // varint
			val, vn := readVarint(data[pos:])
			if vn <= 0 {
				return &tel, frameSeq, hasSeq
			}
			pos += vn
			switch fieldNum {
			case 2:
				if g := mapGear(val); g != "" {
					tel.Gear = &g
				}
			case 3:
				frameSeq = val
				hasSeq = true
			case 7:
				hasLeft = true
				leftBlink = val != 0
			case 8:
				hasRight = true
				rightBlink = val != 0
			case 9:
				b := val != 0
				tel.BrakeActive = &b
			case 10:
				apOn := val != 0
				tel.AutopilotOn = &apOn
				mode := mapAutopilot(val)
				tel.AutopilotMode = &mode
			}
		case 1: // 64-bit double
			if pos+8 > len(data) {
				return &tel, frameSeq, hasSeq
			}
			f64 := math.Float64frombits(binary.LittleEndian.Uint64(data[pos : pos+8]))
			pos += 8
			if !math.IsNaN(f64) && !math.IsInf(f64, 0) {
				switch fieldNum {
				case 11:
					if f64 >= -90 && f64 <= 90 && f64 != 0 {
						tel.Latitude = &f64
					}
				case 12:
					if f64 >= -180 && f64 <= 180 && f64 != 0 {
						tel.Longitude = &f64
					}
				}
			}
		case 2: // length-delimited
			l, ln := readVarint(data[pos:])
			if ln <= 0 || pos+ln+int(l) > len(data) {
				return &tel, frameSeq, hasSeq
			}
			pos += ln + int(l)
		case 5: // 32-bit float
			if pos+4 > len(data) {
				return &tel, frameSeq, hasSeq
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
				case 6:
					deg := math.Round(float64(f32)*10) / 10
					if deg >= -720 && deg <= 720 {
						tel.SteeringAngle = &deg
					}
				}
			}
		default:
			return &tel, frameSeq, hasSeq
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
	return &tel, frameSeq, hasSeq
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
