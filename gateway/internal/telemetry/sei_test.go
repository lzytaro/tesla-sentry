package telemetry

import (
	"bytes"
	"encoding/binary"
	"testing"

	"github.com/lzytaro/tesla-sentry/gateway/internal/domain"
)

func TestParseTeslaSEIRoundTrip(t *testing.T) {
	speed := 42.5
	gear := "D"
	steer := -14.5
	turn := "right"
	brake := true
	ap := true
	lat, lon := 31.2304, 121.4737

	encoded := EncodeTeslaSEIPayload(domain.VideoTelemetry{
		SpeedKmh:      &speed,
		Gear:          &gear,
		SteeringAngle: &steer,
		TurnSignal:    &turn,
		BrakeActive:   &brake,
		AutopilotOn:   &ap,
		Latitude:      &lat,
		Longitude:     &lon,
	})

	// Embed inside synthetic MP4 bytes
	mp4 := append([]byte{0x00, 0x00, 0x00, 0x18, 'f', 't', 'y', 'p', 'i', 's', 'o', 'm', 0, 0, 0, 0, 'i', 's', 'o', 'm', 'm', 'p', '4', '1'}, encoded...)
	p := NewParser()
	got, err := p.ParseReader(bytes.NewReader(mp4))
	if err != nil {
		t.Fatalf("ParseReader unexpected err: %v", err)
	}
	if got == nil {
		t.Fatalf("expected telemetry, got nil")
	}
	if got.Gear == nil || *got.Gear != "D" {
		t.Fatalf("gear mismatch: %+v", got.Gear)
	}
	if got.SpeedKmh == nil || *got.SpeedKmh < 42.0 || *got.SpeedKmh > 43.0 {
		t.Fatalf("speed mismatch: %+v", got.SpeedKmh)
	}
	if got.SteeringAngle == nil || *got.SteeringAngle != -14.5 {
		t.Fatalf("steering mismatch: %+v", got.SteeringAngle)
	}
	if got.TurnSignal == nil || *got.TurnSignal != "right" {
		t.Fatalf("turn signal mismatch: %+v", got.TurnSignal)
	}
	if got.BrakeActive == nil || !*got.BrakeActive {
		t.Fatalf("brake mismatch: %+v", got.BrakeActive)
	}
	if got.AutopilotOn == nil || !*got.AutopilotOn {
		t.Fatalf("autopilot mismatch: %+v", got.AutopilotOn)
	}
	if got.Latitude == nil || got.Longitude == nil {
		t.Fatalf("gps missing")
	}
}

func TestParseMissingSEIReturnsNil(t *testing.T) {
	plain := []byte{0x00, 0x00, 0x00, 0x18, 'f', 't', 'y', 'p', 'i', 's', 'o', 'm', 0, 0, 0, 0, 'm', 'd', 'a', 't', 1, 2, 3, 4}
	p := NewParser()
	got, err := p.ParseReader(bytes.NewReader(plain))
	if err != nil {
		t.Fatalf("unexpected err: %v", err)
	}
	if got != nil {
		t.Fatalf("expected nil telemetry when absent, got %+v", got)
	}
}

func TestParseRealModelYHW4SEINal(t *testing.T) {
	// Exact AVCC SEI NAL bytes captured from a real Model Y HW4 front camera MP4:
	// version=1, gear=D(1), frame_seq_no=792648, speed=10.733m/s (38.6 km/h),
	// steering_wheel_angle=-2.0 deg, autopilot_state=AUTOSTEER(2), accel x/y/z
	realNAL := []byte{
		0x00, 0x00, 0x00, 0x3c, 0x06, 0x05, 0x34, 0x42, 0x42, 0x42, 0x69, 0x08, 0x01, 0x10, 0x01, 0x18,
		0xc8, 0xb0, 0x30, 0x25, 0xbc, 0xbb, 0x2b, 0x41, 0x35, 0x00, 0x00, 0x03, 0x00, 0xc0, 0x50, 0x02,
		0x71, 0x00, 0x00, 0x03, 0x00, 0x60, 0x3d, 0x0a, 0x97, 0x3f, 0x79, 0x00, 0x00, 0x03, 0x00, 0x20,
		0x5c, 0x8f, 0xba, 0xbf, 0x81, 0x01, 0x00, 0x00, 0x03, 0x00, 0x60, 0x8f, 0xc2, 0xc9, 0xbf, 0x80,
	}
	p := NewParser()
	got, err := p.ParseReader(bytes.NewReader(realNAL))
	if err != nil {
		t.Fatalf("ParseReader real HW4 NAL err: %v", err)
	}
	if got == nil {
		t.Fatalf("expected parsed telemetry from real HW4 NAL, got nil")
	}
	if got.Gear == nil || *got.Gear != "D" {
		t.Fatalf("expected gear D, got %+v", got.Gear)
	}
	if got.SpeedKmh == nil || *got.SpeedKmh < 38.5 || *got.SpeedKmh > 38.7 {
		t.Fatalf("expected speed ~38.6 km/h, got %+v", got.SpeedKmh)
	}
	if got.SteeringAngle == nil || *got.SteeringAngle != -2.0 {
		t.Fatalf("expected steering angle -2.0, got %+v", got.SteeringAngle)
	}
	if got.AutopilotOn == nil || !*got.AutopilotOn || got.AutopilotMode == nil || *got.AutopilotMode != "autosteer" {
		t.Fatalf("expected autopilot autosteer, got on=%v mode=%v", got.AutopilotOn, got.AutopilotMode)
	}
}

func TestParseTimelineExtractsDynamicSamples(t *testing.T) {
	var mdatPayload bytes.Buffer
	gear := "D"
	// Simulate 36fps frames at seq 100, 118 (+0.5s), 136 (+1.0s) separated by fake IDR/P-frame video NALs
	frames := []struct {
		seq   uint64
		speed float64
		steer float64
	}{
		{100, 10.0, -5.0},
		{118, 25.0, 12.5},
		{136, 40.0, 0.0},
	}
	for _, fr := range frames {
		s, st := fr.speed, fr.steer
		mdatPayload.Write(EncodeTeslaSEINALWithSeq(domain.VideoTelemetry{
			Gear:          &gear,
			SpeedKmh:      &s,
			SteeringAngle: &st,
		}, fr.seq))
		// Fake video slice NAL (type 1, 512 bytes) that the timeline walker should seek past
		vidNAL := make([]byte, 512)
		vidNAL[0] = 0x41
		_ = binary.Write(&mdatPayload, binary.BigEndian, uint32(len(vidNAL)))
		mdatPayload.Write(vidNAL)
	}

	var mp4 bytes.Buffer
	mp4.Write([]byte{0x00, 0x00, 0x00, 0x18, 'f', 't', 'y', 'p', 'm', 'p', '4', '2', 0, 0, 0, 0, 'm', 'p', '4', '2', 'i', 's', 'o', 'm'})
	_ = binary.Write(&mp4, binary.BigEndian, uint32(8+mdatPayload.Len()))
	mp4.WriteString("mdat")
	mp4.Write(mdatPayload.Bytes())

	p := NewParser()
	tl, dur, err := p.ParseTimelineReadSeeker(bytes.NewReader(mp4.Bytes()))
	if err != nil {
		t.Fatalf("ParseTimelineReadSeeker err: %v", err)
	}
	if len(tl) != 3 {
		t.Fatalf("expected 3 timeline samples, got %d: %+v", len(tl), tl)
	}
	if dur < 0.9 || dur > 1.1 {
		t.Fatalf("expected duration ~1.0s, got %v", dur)
	}
	if tl[0].OffsetSec != 0 || *tl[0].Telemetry.SpeedKmh != 10.0 || *tl[0].Telemetry.SteeringAngle != -5.0 {
		t.Fatalf("unexpected sample 0: %+v", tl[0])
	}
	if tl[1].OffsetSec != 0.5 || *tl[1].Telemetry.SpeedKmh != 25.0 || *tl[1].Telemetry.SteeringAngle != 12.5 {
		t.Fatalf("unexpected sample 1: %+v", tl[1])
	}
	if tl[2].OffsetSec != 1.0 || *tl[2].Telemetry.SpeedKmh != 40.0 || *tl[2].Telemetry.SteeringAngle != 0.0 {
		t.Fatalf("unexpected sample 2: %+v", tl[2])
	}
}
