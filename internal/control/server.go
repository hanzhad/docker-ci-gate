package control

import (
	"context"
	"crypto/subtle"
	"encoding/json"
	"errors"
	"fmt"
	"io"
	"net"
	"net/http"
	"os"
	"path/filepath"
	"strings"
	"time"

	"github.com/hanzhad/docker-ci-gate/internal/forge"
	"github.com/hanzhad/docker-ci-gate/internal/scheduler"
)

// SlotStatus matches status.v2.schema.json #/$defs/slotClass.
type SlotStatus struct {
	Capacity       int `json:"capacity"`
	Used           int `json:"used"`
	MemoryMiB      int `json:"memory_mib"`
	MaxBusySeconds int `json:"max_busy_seconds"`
}

// SlotsStatus holds status for little, big, and mega classes.
type SlotsStatus struct {
	Little SlotStatus `json:"little"`
	Big    SlotStatus `json:"big"`
	Mega   SlotStatus `json:"mega"`
}

// BudgetStatus matches status.v2.schema.json budget object.
type BudgetStatus struct {
	DailyLimit int  `json:"daily_limit"`
	UsedToday  int  `json:"used_today"`
	Exhausted  bool `json:"exhausted"`
}

// HostStatus matches status.v2.schema.json host object.
type HostStatus struct {
	MemAvailableMiB int     `json:"mem_available_mib"`
	MemoryFloorMiB  int     `json:"memory_floor_mib"`
	LoadAvg1m       float64 `json:"loadavg_1m"`
	MaxLoadAvg      float64 `json:"max_loadavg"`
}

// RegistryCacheStatus matches status.v2.schema.json registry_cache object.
type RegistryCacheStatus struct {
	Enabled   bool  `json:"enabled"`
	SizeBytes int64 `json:"size_bytes"`
	CapGB     int   `json:"cap_gb"`
}

// StatusSnapshot matches status.v2.schema.json.
type StatusSnapshot struct {
	SchemaVersion int                          `json:"schema_version"`
	GeneratedAt   time.Time                    `json:"generated_at"`
	Paused        bool                         `json:"paused"`
	Slots         SlotsStatus                  `json:"slots"`
	LabelAliases  map[string]string            `json:"label_aliases"`
	Pods          []scheduler.PodState         `json:"pods"`
	Queue         scheduler.QueueCounts        `json:"queue"`
	Budget        BudgetStatus                 `json:"budget"`
	Host          HostStatus                   `json:"host"`
	Owners        map[string]forge.OwnerStatus `json:"owners"`
	RegistryCache RegistryCacheStatus          `json:"registry_cache"`
}

// Controller is the daemon backend wired to the Control API.
type Controller interface {
	StatusSnapshot() StatusSnapshot
	SetPaused(paused bool)
	SetDailyBudget(limit int) error
}

// NewMux builds the shared Control API router (exposes zero PAT material).
func NewMux(ctrl Controller) *http.ServeMux {
	mux := http.NewServeMux()
	mux.HandleFunc("/v2/health", func(w http.ResponseWriter, r *http.Request) {
		if r.Method != http.MethodGet {
			http.Error(w, "method not allowed", http.StatusMethodNotAllowed)
			return
		}
		writeJSON(w, http.StatusOK, map[string]bool{"ok": true})
	})
	mux.HandleFunc("/v2/status", func(w http.ResponseWriter, r *http.Request) {
		if r.Method != http.MethodGet {
			http.Error(w, "method not allowed", http.StatusMethodNotAllowed)
			return
		}
		snap := ctrl.StatusSnapshot()
		if snap.Pods == nil {
			snap.Pods = []scheduler.PodState{}
		}
		if snap.Owners == nil {
			snap.Owners = map[string]forge.OwnerStatus{}
		}
		if snap.LabelAliases == nil {
			snap.LabelAliases = map[string]string{}
		}
		writeJSON(w, http.StatusOK, snap)
	})
	mux.HandleFunc("/v2/pause", func(w http.ResponseWriter, r *http.Request) {
		if r.Method != http.MethodPost {
			http.Error(w, "method not allowed", http.StatusMethodNotAllowed)
			return
		}
		ctrl.SetPaused(true)
		writeJSON(w, http.StatusOK, map[string]bool{"paused": true})
	})
	mux.HandleFunc("/v2/resume", func(w http.ResponseWriter, r *http.Request) {
		if r.Method != http.MethodPost {
			http.Error(w, "method not allowed", http.StatusMethodNotAllowed)
			return
		}
		ctrl.SetPaused(false)
		writeJSON(w, http.StatusOK, map[string]bool{"paused": false})
	})
	mux.HandleFunc("/v2/budget", func(w http.ResponseWriter, r *http.Request) {
		if r.Method != http.MethodPost {
			http.Error(w, "method not allowed", http.StatusMethodNotAllowed)
			return
		}
		var req struct {
			DailyLimit int `json:"daily_limit"`
		}
		if err := json.NewDecoder(io.LimitReader(r.Body, 4096)).Decode(&req); err != nil {
			http.Error(w, "invalid json", http.StatusBadRequest)
			return
		}
		if req.DailyLimit < 0 {
			http.Error(w, "daily_limit must be >= 0", http.StatusBadRequest)
			return
		}
		if err := ctrl.SetDailyBudget(req.DailyLimit); err != nil {
			http.Error(w, err.Error(), http.StatusBadRequest)
			return
		}
		writeJSON(w, http.StatusOK, map[string]int{"daily_limit": req.DailyLimit})
	})
	return mux
}

// TCPGuardMiddleware enforces exact Host header, blocks browser Origin/Sec-Fetch-*
// headers, and checks the Bearer api.token in constant time.
func TCPGuardMiddleware(expectedHost, apiToken string, next http.Handler) http.Handler {
	return http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		if expectedHost != "" && r.Host != expectedHost {
			http.Error(w, "forbidden host", http.StatusForbidden)
			return
		}
		if r.Header.Get("Origin") != "" {
			http.Error(w, "browser origin rejected", http.StatusForbidden)
			return
		}
		for k := range r.Header {
			if strings.HasPrefix(strings.ToLower(k), "sec-fetch-") {
				http.Error(w, "sec-fetch header rejected", http.StatusForbidden)
				return
			}
		}
		authz := r.Header.Get("Authorization")
		const prefix = "Bearer "
		if !strings.HasPrefix(authz, prefix) {
			http.Error(w, "unauthorized", http.StatusUnauthorized)
			return
		}
		provided := strings.TrimPrefix(authz, prefix)
		if apiToken == "" || subtle.ConstantTimeCompare([]byte(provided), []byte(apiToken)) != 1 {
			http.Error(w, "unauthorized", http.StatusUnauthorized)
			return
		}
		next.ServeHTTP(w, r)
	})
}

// DualServer runs both the authenticated TCP server and the local Unix socket server.
type DualServer struct {
	TCPAddr    string
	UnixPath   string
	APIToken   string
	Controller Controller

	tcpSrv  *http.Server
	unixSrv *http.Server
	tcpLn   net.Listener
	unixLn  net.Listener
}

// Start binds and serves both TCP and Unix Control API servers.
func (s *DualServer) Start() error {
	mux := NewMux(s.Controller)

	if s.TCPAddr != "" {
		ln, err := net.Listen("tcp", s.TCPAddr)
		if err != nil {
			return fmt.Errorf("listen tcp %s: %w", s.TCPAddr, err)
		}
		s.tcpLn = ln
		s.tcpSrv = &http.Server{
			Handler:           TCPGuardMiddleware(s.TCPAddr, s.APIToken, mux),
			ReadHeaderTimeout: 5 * time.Second,
		}
		go func() {
			_ = s.tcpSrv.Serve(ln)
		}()
	}

	if s.UnixPath != "" {
		if err := os.MkdirAll(filepath.Dir(s.UnixPath), 0o755); err != nil {
			_ = s.Shutdown(context.Background())
			return fmt.Errorf("mkdir unix socket dir: %w", err)
		}
		_ = os.Remove(s.UnixPath)
		ln, err := net.Listen("unix", s.UnixPath)
		if err != nil {
			_ = s.Shutdown(context.Background())
			return fmt.Errorf("listen unix %s: %w", s.UnixPath, err)
		}
		if err := os.Chmod(s.UnixPath, 0o660); err != nil {
			_ = ln.Close()
			_ = s.Shutdown(context.Background())
			return fmt.Errorf("chmod unix socket: %w", err)
		}
		s.unixLn = ln
		s.unixSrv = &http.Server{
			Handler:           mux,
			ReadHeaderTimeout: 5 * time.Second,
		}
		go func() {
			_ = s.unixSrv.Serve(ln)
		}()
	}
	return nil
}

// Shutdown gracefully stops both servers.
func (s *DualServer) Shutdown(ctx context.Context) error {
	var errs []error
	if s.tcpSrv != nil {
		if err := s.tcpSrv.Shutdown(ctx); err != nil {
			errs = append(errs, err)
		}
	}
	if s.unixSrv != nil {
		if err := s.unixSrv.Shutdown(ctx); err != nil {
			errs = append(errs, err)
		}
	}
	if s.UnixPath != "" {
		_ = os.Remove(s.UnixPath)
	}
	return errors.Join(errs...)
}

func writeJSON(w http.ResponseWriter, code int, v any) {
	w.Header().Set("Content-Type", "application/json")
	w.WriteHeader(code)
	_ = json.NewEncoder(w).Encode(v)
}
