package discovery

import (
	"context"
	"encoding/json"
	"net"
	"testing"
	"time"
)

func TestUDPResponderRepliesToProbe(t *testing.T) {
	ctx, cancel := context.WithCancel(context.Background())
	defer cancel()

	port, err := StartUDPResponder(ctx, 0, func() Announcement {
		return Announcement{
			DeviceID:    "f50-unit",
			DisplayName: "哨影 · F50 网关",
			VehicleName: "车库里的 Model Y",
			Port:        8080,
			TailnetIP:   "100.64.0.10",
			AppVersion:  "0.1.0",
		}
	})
	if err != nil {
		t.Fatalf("StartUDPResponder failed: %v", err)
	}

	conn, err := net.DialUDP("udp4", nil, &net.UDPAddr{IP: net.IPv4(127, 0, 0, 1), Port: port})
	if err != nil {
		t.Fatal(err)
	}
	defer conn.Close()

	_ = conn.SetDeadline(time.Now().Add(2 * time.Second))
	if _, err := conn.Write([]byte(ProbeMagic)); err != nil {
		t.Fatal(err)
	}

	buf := make([]byte, 1024)
	n, err := conn.Read(buf)
	if err != nil {
		t.Fatalf("expected discovery reply, got err: %v", err)
	}
	var got Announcement
	if err := json.Unmarshal(buf[:n], &got); err != nil {
		t.Fatalf("invalid json reply: %v", err)
	}
	if got.Service != "shaoying-gateway" || got.DeviceID != "f50-unit" || got.Port != 8080 {
		t.Fatalf("unexpected announcement: %+v", got)
	}
}
