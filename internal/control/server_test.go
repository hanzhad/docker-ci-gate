package control

import (
	"bytes"
	"context"
	"encoding/json"
	"net"
	"net/http"
	"net/http/httptest"
	"path/filepath"
	"strings"
	"testing"
	"time"

	"github.com/hanzhad/docker-ci-gate/internal/forge"
	"github.com/hanzhad/docker-ci-gate/internal/scheduler"
)

type stubController struct {
	paused     bool
	dailyLimit int
}

func (s *stubController) StatusSnapshot() StatusSnapshot {
	return StatusSnapshot{
		SchemaVersion: 2,
		GeneratedAt:   time.Date(2026, 1, 1, 0, 0, 0, 0, time.UTC),
		Paused:        s.paused,
		Slots: SlotsStatus{
			Little: SlotStatus{Capacity: 2, Used: 0, MemoryMiB: 4096, MaxBusySeconds: 3600},
			Big:    SlotStatus{Capacity: 1, Used: 0, MemoryMiB: 8192, MaxBusySeconds: 7200},
			Mega:   SlotStatus{Capacity: 0, Used: 0, MemoryMiB: 16384, MaxBusySeconds: 21600},
		},
		LabelAliases: map[string]string{"local-docker": "big"},
		Pods:         []scheduler.PodState{},
		Queue:        scheduler.QueueCounts{},
		Budget:       BudgetStatus{DailyLimit: s.dailyLimit, UsedToday: 0, Exhausted: false},
		Host:         HostStatus{MemAvailableMiB: 16384, MemoryFloorMiB: 4096, LoadAvg1m: 0.5, MaxLoadAvg: 12.0},
		Owners:       map[string]forge.OwnerStatus{},
		RegistryCache: RegistryCacheStatus{
			Enabled:   true,
			SizeBytes: 0,
			CapGB:     5,
		},
	}
}

func (s *stubController) SetPaused(p bool) { s.paused = p }
func (s *stubController) SetDailyBudget(limit int) error {
	s.dailyLimit = limit
	return nil
}

func TestTCPGuardMiddlewareSecurityChecks(t *testing.T) {
	ctrl := &stubController{dailyLimit: 100}
	token := "0123456789abcdef0123456789abcdef0123456789abcdef0123456789abcdef"
	h := TCPGuardMiddleware("127.0.0.1:47291", token, NewMux(ctrl))

	t.Run("rejects wrong host", func(t *testing.T) {
		req := httptest.NewRequest(http.MethodGet, "http://evil.local:47291/v2/status", nil)
		req.Host = "evil.local:47291"
		req.Header.Set("Authorization", "Bearer "+token)
		rr := httptest.NewRecorder()
		h.ServeHTTP(rr, req)
		if rr.Code != http.StatusForbidden {
			t.Fatalf("got %d, want 403", rr.Code)
		}
	})

	t.Run("rejects Origin header", func(t *testing.T) {
		req := httptest.NewRequest(http.MethodGet, "http://127.0.0.1:47291/v2/status", nil)
		req.Host = "127.0.0.1:47291"
		req.Header.Set("Origin", "https://attacker.example")
		req.Header.Set("Authorization", "Bearer "+token)
		rr := httptest.NewRecorder()
		h.ServeHTTP(rr, req)
		if rr.Code != http.StatusForbidden {
			t.Fatalf("got %d, want 403", rr.Code)
		}
	})

	t.Run("rejects Sec-Fetch header", func(t *testing.T) {
		req := httptest.NewRequest(http.MethodGet, "http://127.0.0.1:47291/v2/status", nil)
		req.Host = "127.0.0.1:47291"
		req.Header.Set("Sec-Fetch-Mode", "cors")
		req.Header.Set("Authorization", "Bearer "+token)
		rr := httptest.NewRecorder()
		h.ServeHTTP(rr, req)
		if rr.Code != http.StatusForbidden {
			t.Fatalf("got %d, want 403", rr.Code)
		}
	})

	t.Run("rejects missing or wrong bearer token", func(t *testing.T) {
		req := httptest.NewRequest(http.MethodGet, "http://127.0.0.1:47291/v2/status", nil)
		req.Host = "127.0.0.1:47291"
		req.Header.Set("Authorization", "Bearer wrong")
		rr := httptest.NewRecorder()
		h.ServeHTTP(rr, req)
		if rr.Code != http.StatusUnauthorized {
			t.Fatalf("got %d, want 401", rr.Code)
		}
	})

	t.Run("accepts valid request and mutates pause/budget", func(t *testing.T) {
		req := httptest.NewRequest(http.MethodPost, "http://127.0.0.1:47291/v2/pause", nil)
		req.Host = "127.0.0.1:47291"
		req.Header.Set("Authorization", "Bearer "+token)
		rr := httptest.NewRecorder()
		h.ServeHTTP(rr, req)
		if rr.Code != http.StatusOK || !ctrl.paused {
			t.Fatalf("pause failed: code=%d paused=%v", rr.Code, ctrl.paused)
		}

		req2 := httptest.NewRequest(http.MethodGet, "http://127.0.0.1:47291/v2/status", nil)
		req2.Host = "127.0.0.1:47291"
		req2.Header.Set("Authorization", "Bearer "+token)
		rr2 := httptest.NewRecorder()
		h.ServeHTTP(rr2, req2)
		if rr2.Code != http.StatusOK {
			t.Fatalf("status failed: code=%d", rr2.Code)
		}
		var snap StatusSnapshot
		if err := json.Unmarshal(rr2.Body.Bytes(), &snap); err != nil {
			t.Fatalf("decode status: %v", err)
		}
		if snap.SchemaVersion != 2 || !snap.Paused {
			t.Fatalf("unexpected snapshot: %+v", snap)
		}
	})
}

func TestUnixSocketAndSockProxy(t *testing.T) {
	ctrl := &stubController{dailyLimit: 50}
	sockPath := filepath.Join(t.TempDir(), "api.sock")
	srv := &DualServer{
		UnixPath:   sockPath,
		Controller: ctrl,
	}
	if err := srv.Start(); err != nil {
		t.Fatalf("DualServer.Start failed: %v", err)
	}
	defer func() { _ = srv.Shutdown(context.Background()) }()

	// Direct HTTP over Unix socket (no bearer token needed on local socket).
	client := &http.Client{
		Transport: &http.Transport{
			DialContext: func(ctx context.Context, _, _ string) (net.Conn, error) {
				var d net.Dialer
				return d.DialContext(ctx, "unix", sockPath)
			},
		},
	}
	resp, err := client.Get("http://unix/v2/health")
	if err != nil {
		t.Fatalf("GET /v2/health over unix failed: %v", err)
	}
	resp.Body.Close()
	if resp.StatusCode != http.StatusOK {
		t.Fatalf("status = %d, want 200", resp.StatusCode)
	}

	// SockProxy relay test.
	var out bytes.Buffer
	rawReq := strings.NewReader("GET /v2/health HTTP/1.1\r\nHost: unix\r\nConnection: close\r\n\r\n")
	if err := SockProxy(context.Background(), sockPath, rawReq, &out); err != nil {
		t.Fatalf("SockProxy failed: %v", err)
	}
	if !strings.Contains(out.String(), `"ok":true`) {
		t.Fatalf("unexpected SockProxy output: %q", out.String())
	}
}
