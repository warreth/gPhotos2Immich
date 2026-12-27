package web

import (
	"context"
	"errors"
	"net/http"
	"net/http/httptest"
	"strings"
	"testing"

	"warreth.dev/gphotos2immich/pkg/tzrepair"
)

type stubTZRepairManager struct {
	status     tzrepair.Status
	startErr   error
	dismissErr error
	cancelled  bool
	dismissed  bool
}

func (s *stubTZRepairManager) Status() tzrepair.Status { return s.status }
func (s *stubTZRepairManager) Start(context.Context) (tzrepair.Status, error) {
	return s.status, s.startErr
}
func (s *stubTZRepairManager) Cancel() { s.cancelled = true }
func (s *stubTZRepairManager) Dismiss() error {
	if s.dismissErr != nil {
		return s.dismissErr
	}
	s.dismissed = true
	s.status.Dismissed = true
	return nil
}

func TestTimezoneRepairEndpoints(t *testing.T) {
	server := NewServer("dummy.json")
	manager := &stubTZRepairManager{status: tzrepair.Status{Scanned: true, AffectedCount: 12, EstimatedSeconds: 4}}
	server.SetTimezoneRepair(manager)

	w := httptest.NewRecorder()
	server.handleTimezoneRepairStatus(w, httptest.NewRequest(http.MethodGet, "/api/timezone-repair", nil))
	if w.Code != http.StatusOK || !strings.Contains(w.Body.String(), `"affectedCount":12`) {
		t.Fatalf("status = %d body = %s", w.Code, w.Body.String())
	}

	w = httptest.NewRecorder()
	server.handleTimezoneRepairApply(w, httptest.NewRequest(http.MethodPost, "/api/timezone-repair/apply", nil))
	if w.Code != http.StatusAccepted {
		t.Fatalf("apply status = %d body = %s", w.Code, w.Body.String())
	}

	manager.startErr = errors.New("timezone repair is already running")
	w = httptest.NewRecorder()
	server.handleTimezoneRepairApply(w, httptest.NewRequest(http.MethodPost, "/api/timezone-repair/apply", nil))
	if w.Code != http.StatusConflict {
		t.Fatalf("conflict status = %d", w.Code)
	}

	manager.startErr = errors.New("no existing photos need a timezone update")
	w = httptest.NewRecorder()
	server.handleTimezoneRepairApply(w, httptest.NewRequest(http.MethodPost, "/api/timezone-repair/apply", nil))
	if w.Code != http.StatusBadRequest {
		t.Fatalf("empty status = %d", w.Code)
	}

	w = httptest.NewRecorder()
	server.handleTimezoneRepairCancel(w, httptest.NewRequest(http.MethodPost, "/api/timezone-repair/cancel", nil))
	if w.Code != http.StatusOK || !manager.cancelled {
		t.Fatalf("cancel status = %d cancelled = %v", w.Code, manager.cancelled)
	}

	w = httptest.NewRecorder()
	server.handleTimezoneRepairDismiss(w, httptest.NewRequest(http.MethodPost, "/api/timezone-repair/dismiss", nil))
	if w.Code != http.StatusOK || !manager.dismissed {
		t.Fatalf("dismiss status = %d dismissed = %v", w.Code, manager.dismissed)
	}
}
