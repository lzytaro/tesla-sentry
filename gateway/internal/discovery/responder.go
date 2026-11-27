package discovery

import (
	"context"
	"encoding/json"
	"log"
	"net"
	"strings"
	"time"
)

const (
	DefaultUDPPort = 48620
	ProbeMagic     = "SHAOYING_DISCOVER_V1"
)

// Announcement is returned to LAN scanners (e.g. iOS app) when discovering Shaoying gateways.
type Announcement struct {
	Service     string `json:"service"`
	Version     int    `json:"v"`
	DeviceID    string `json:"device_id"`
	DisplayName string `json:"display_name"`
	VehicleName string `json:"vehicle_name"`
	Port        int    `json:"port"`
	TailnetIP   string `json:"tailnet_ip,omitempty"`
	AppVersion  string `json:"app_version"`
}

// InfoProvider returns the current non-sensitive gateway announcement payload.
type InfoProvider func() Announcement

// StartUDPResponder listens on udpPort and answers LAN broadcast/unicast probes with Announcement JSON.
func StartUDPResponder(ctx context.Context, udpPort int, infoFn InfoProvider) (int, error) {
	if udpPort < 0 {
		udpPort = DefaultUDPPort
	}
	pc, err := net.ListenPacket("udp4", net.JoinHostPort("0.0.0.0", itoa(udpPort)))
	if err != nil {
		return 0, err
	}
	actualPort := pc.LocalAddr().(*net.UDPAddr).Port

	go func() {
		defer pc.Close()
		buf := make([]byte, 512)
		for {
			_ = pc.SetReadDeadline(time.Now().Add(1 * time.Second))
			n, addr, err := pc.ReadFrom(buf)
			if err != nil {
				if ctx.Err() != nil {
					return
				}
				if ne, ok := err.(net.Error); ok && ne.Timeout() {
					continue
				}
				continue
			}
			msg := strings.TrimSpace(string(buf[:n]))
			if !strings.HasPrefix(msg, ProbeMagic) {
				continue
			}
			ann := infoFn()
			ann.Service = "shaoying-gateway"
			ann.Version = 1
			resp, mErr := json.Marshal(ann)
			if mErr != nil {
				continue
			}
			if _, wErr := pc.WriteTo(resp, addr); wErr != nil {
				log.Printf("discovery reply err: %v", wErr)
			}
		}
	}()

	return actualPort, nil
}

func itoa(n int) string {
	if n == 0 {
		return "0"
	}
	var digits [12]byte
	i := len(digits)
	for n > 0 {
		i--
		digits[i] = byte('0' + n%10)
		n /= 10
	}
	return string(digits[i:])
}
