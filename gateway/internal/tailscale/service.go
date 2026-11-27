package tailscale

import (
	"context"
	"encoding/json"
	"errors"
	"os/exec"
	"regexp"
	"strings"
	"sync"
	"time"

	"github.com/lzytaro/tesla-sentry/gateway/internal/domain"
)

// CommandRunner abstracts shell invocation for testability and OpenWrt portability.
type CommandRunner interface {
	Run(ctx context.Context, name string, args ...string) ([]byte, error)
}

type execRunner struct{}

func (execRunner) Run(ctx context.Context, name string, args ...string) ([]byte, error) {
	cmd := exec.CommandContext(ctx, name, args...)
	return cmd.CombinedOutput()
}

// Service monitors and manages Tailscale connectivity on F50.
type Service struct {
	runner CommandRunner

	mu            sync.RWMutex
	lastStatus    domain.TailscaleStatus
	lastConnected bool
	logEvent      func(ctx context.Context, level, category, msg string)
}

// NewService constructs a Tailscale status manager.
func NewService(runner CommandRunner, logFn func(ctx context.Context, level, category, msg string)) *Service {
	if runner == nil {
		runner = execRunner{}
	}
	return &Service{
		runner:   runner,
		logEvent: logFn,
	}
}

type rawTailscaleStatus struct {
	BackendState string `json:"BackendState"`
	AuthURL      string `json:"AuthURL"`
	CurrentTailnet *struct {
		Name string `json:"Name"`
	} `json:"CurrentTailnet"`
	Self *struct {
		HostName     string   `json:"HostName"`
		DNSName      string   `json:"DNSName"`
		TailscaleIPs []string `json:"TailscaleIPs"`
		Online       bool     `json:"Online"`
	} `json:"Self"`
}

var authURLRe = regexp.MustCompile(`https://login\.tailscale\.com/[^\s]+`)

// Status queries `tailscale status --json` and translates state into actionable UI status.
func (s *Service) Status(ctx context.Context) domain.TailscaleStatus {
	ctx, cancel := context.WithTimeout(ctx, 4*time.Second)
	defer cancel()

	out, err := s.runner.Run(ctx, "tailscale", "status", "--json")
	now := time.Now().UTC()

	var st domain.TailscaleStatus
	if err != nil {
		if errors.Is(err, exec.ErrNotFound) || strings.Contains(strings.ToLower(err.Error()), "executable file not found") {
			st = domain.TailscaleStatus{
				Installed:    false,
				Connected:    false,
				BackendState: "NotInstalled",
				LastError:    "未检测到 tailscale 客户端",
				NextAction:   "请在 OpenWrt 上安装 tailscale 软件包并启动服务",
			}
		} else {
			st = domain.TailscaleStatus{
				Installed:    true,
				Connected:    false,
				BackendState: "Stopped",
				LastError:    strings.TrimSpace(string(out)),
				NextAction:   "请点击“开始登录”或在本地网络重启 tailscaled 服务",
			}
			if st.LastError == "" {
				st.LastError = err.Error()
			}
		}
		s.recordTransition(ctx, st)
		return st
	}

	var raw rawTailscaleStatus
	if jErr := json.Unmarshal(out, &raw); jErr != nil {
		st = domain.TailscaleStatus{
			Installed:    true,
			Connected:    false,
			BackendState: "ParseError",
			LastError:    "无法解析 Tailscale 状态输出",
			NextAction:   "请检查 tailscale 版本或重新认证",
		}
		s.recordTransition(ctx, st)
		return st
	}

	st = domain.TailscaleStatus{
		Installed:    true,
		BackendState: raw.BackendState,
		AuthURL:      raw.AuthURL,
		LastBeatAt:   &now,
	}
	if raw.CurrentTailnet != nil {
		st.TailnetName = raw.CurrentTailnet.Name
	}
	if raw.Self != nil {
		st.Hostname = strings.TrimSuffix(raw.Self.DNSName, ".")
		if st.Hostname == "" {
			st.Hostname = raw.Self.HostName
		}
		for _, ip := range raw.Self.TailscaleIPs {
			if strings.Contains(ip, ".") {
				st.TailscaleIP = ip
				break
			}
		}
		if st.TailscaleIP == "" && len(raw.Self.TailscaleIPs) > 0 {
			st.TailscaleIP = raw.Self.TailscaleIPs[0]
		}
	}

	switch raw.BackendState {
	case "Running":
		st.Connected = true
	case "NeedsLogin":
		st.Connected = false
		st.LastError = "Tailscale 尚未登录"
		st.NextAction = "点击“开始登录”扫描二维码完成同一 tailnet 认证"
	default:
		st.Connected = false
		st.LastError = "Tailscale 当前未连接（" + raw.BackendState + "）"
		st.NextAction = "请检查 F50 网络连接或点击重新认证"
	}

	s.recordTransition(ctx, st)
	return st
}

// StartAuth triggers interactive Tailscale login and returns the authentication URL for QR display.
func (s *Service) StartAuth(ctx context.Context) (domain.TailscaleStatus, error) {
	ctx, cancel := context.WithTimeout(ctx, 12*time.Second)
	defer cancel()

	out, err := s.runner.Run(ctx, "tailscale", "up", "--timeout=8s", "--reset")
	st := s.Status(ctx)
	if match := authURLRe.FindString(string(out)); match != "" {
		st.AuthURL = match
	}
	if s.logEvent != nil {
		s.logEvent(ctx, "info", "tailscale", "已启动 Tailscale 登录认证流程")
	}
	if err != nil && st.AuthURL == "" && !st.Connected {
		return st, errors.New(strings.TrimSpace(string(out)))
	}
	return st, nil
}

// CachedStatus returns the most recently polled TailscaleStatus without blocking.
func (s *Service) CachedStatus() domain.TailscaleStatus {
	s.mu.RLock()
	defer s.mu.RUnlock()
	return s.lastStatus
}

func (s *Service) recordTransition(ctx context.Context, st domain.TailscaleStatus) {
	s.mu.Lock()
	prev := s.lastConnected
	s.lastStatus = st
	s.lastConnected = st.Connected
	s.mu.Unlock()

	if s.logEvent == nil {
		return
	}
	if !prev && st.Connected {
		s.logEvent(ctx, "info", "tailscale", "Tailscale 节点已恢复连接（"+st.TailscaleIP+"）")
	} else if prev && !st.Connected {
		s.logEvent(ctx, "warn", "tailscale", "Tailscale 远程连接已断开")
	}
}
