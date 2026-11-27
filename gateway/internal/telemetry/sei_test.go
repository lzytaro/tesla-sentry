package telemetry

import (
	"bytes"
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
