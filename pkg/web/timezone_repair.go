package web

import (
	"context"
	"encoding/json"
	"net/http"
	"strings"

	"warreth.dev/gphotos2immich/pkg/tzrepair"
)

// TimezoneRepairManager is the part of tzrepair.Manager the Web UI uses.
type TimezoneRepairManager interface {
	Status() tzrepair.Status
	Start(ctx context.Context) (tzrepair.Status, error)
	Cancel()
	Dismiss() error
}

func (s *Server) handleTimezoneRepairStatus(w http.ResponseWriter, r *http.Request) {
	if r.Method != http.MethodGet {
		http.Error(w, "Method not allowed", http.StatusMethodNotAllowed)
		return
	}
	w.Header().Set("Content-Type", "application/json")
	w.Header().Set("Cache-Control", "no-store")
	manager := s.timezoneRepair()
	if manager == nil {
		json.NewEncoder(w).Encode(tzrepair.Status{})
		return
	}
	json.NewEncoder(w).Encode(manager.Status())
}

func (s *Server) handleTimezoneRepairApply(w http.ResponseWriter, r *http.Request) {
	if r.Method != http.MethodPost {
		http.Error(w, "Method not allowed", http.StatusMethodNotAllowed)
		return
	}
	manager := s.timezoneRepair()
	if manager == nil {
		http.Error(w, "Timezone repair is not configured", http.StatusServiceUnavailable)
		return
	}
	status, err := manager.Start(r.Context())
	w.Header().Set("Content-Type", "application/json")
	w.Header().Set("Cache-Control", "no-store")
	if err != nil {
		code := http.StatusBadRequest
		if strings.Contains(err.Error(), "already running") || strings.Contains(err.Error(), "still running") {
			code = http.StatusConflict
		}
		w.WriteHeader(code)
		json.NewEncoder(w).Encode(map[string]any{"error": err.Error(), "status": status})
		return
	}
	w.WriteHeader(http.StatusAccepted)
	json.NewEncoder(w).Encode(map[string]any{"status": status})
}

func (s *Server) handleTimezoneRepairDismiss(w http.ResponseWriter, r *http.Request) {
	if r.Method != http.MethodPost {
		http.Error(w, "Method not allowed", http.StatusMethodNotAllowed)
		return
	}
	manager := s.timezoneRepair()
	if manager == nil {
		http.Error(w, "Timezone repair is not configured", http.StatusServiceUnavailable)
		return
	}
	if err := manager.Dismiss(); err != nil {
		w.Header().Set("Content-Type", "application/json")
		w.WriteHeader(http.StatusInternalServerError)
		json.NewEncoder(w).Encode(map[string]string{"error": err.Error()})
		return
	}
	w.Header().Set("Content-Type", "application/json")
	w.Header().Set("Cache-Control", "no-store")
	json.NewEncoder(w).Encode(manager.Status())
}

func (s *Server) handleTimezoneRepairCancel(w http.ResponseWriter, r *http.Request) {
	if r.Method != http.MethodPost {
		http.Error(w, "Method not allowed", http.StatusMethodNotAllowed)
		return
	}
	manager := s.timezoneRepair()
	if manager == nil {
		http.Error(w, "Timezone repair is not configured", http.StatusServiceUnavailable)
		return
	}
	manager.Cancel()
	w.Header().Set("Content-Type", "application/json")
	w.Header().Set("Cache-Control", "no-store")
	json.NewEncoder(w).Encode(manager.Status())
}
