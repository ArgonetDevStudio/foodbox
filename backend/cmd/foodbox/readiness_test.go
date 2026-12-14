package main

import (
	"context"
	"errors"
	"fmt"
	"io"
	"log/slog"
	"net/http"
	"net/http/httptest"
	"path/filepath"
	"strings"
	"testing"
	"time"

	"github.com/LooLookProject/foodbox/backend/internal/domain"
	"github.com/LooLookProject/foodbox/backend/internal/httpapi"
	"github.com/LooLookProject/foodbox/backend/internal/service"
	"github.com/LooLookProject/foodbox/backend/internal/writerlock"
)

type unwritableRepository struct{}

func (unwritableRepository) FindAll(context.Context) ([]domain.Menu, error) {
	return []domain.Menu{}, nil
}

func (unwritableRepository) FindByDate(context.Context, domain.LocalDate) (domain.Menu, bool, error) {
	return domain.Menu{}, false, nil
}

func (unwritableRepository) SaveAll(context.Context, []domain.Menu) error {
	return nil
}

func (unwritableRepository) CheckWritable(context.Context) error {
	return errors.New("data directory is read-only")
}

func TestHealthReturnsUnavailableWhenRepositoryIsNotWritable(t *testing.T) {
	menus := service.NewMenuService(unwritableRepository{}, nil, nil, nil, nil)
	notifications := service.NewNotificationService(nil, nil, service.NotificationConfig{})
	handler, err := httpapi.NewHandler(httpapi.Config{
		Logger: slog.New(slog.NewTextHandler(io.Discard, nil)),
	}, menus, service.NewEventService(nil), notifications)
	if err != nil {
		t.Fatalf("NewHandler: %v", err)
	}

	response := httptest.NewRecorder()
	handler.ServeHTTP(response, httptest.NewRequest(http.MethodGet, "/healthz", nil))

	if response.Code != http.StatusServiceUnavailable {
		t.Fatalf("status = %d, want %d: %s", response.Code, http.StatusServiceUnavailable, response.Body.String())
	}
	if !strings.Contains(response.Body.String(), `"errorCode":"NOT_READY"`) {
		t.Fatalf("response does not contain NOT_READY: %s", response.Body.String())
	}
	if strings.Contains(response.Body.String(), "read-only") {
		t.Fatalf("response exposed internal storage error: %s", response.Body.String())
	}
}

func TestStandbyHealthIsReadyOnlyWhileLockIsContended(t *testing.T) {
	contended := t.TempDir()
	holder := writerlock.New(contended)
	if acquired, err := holder.TryAcquire(); err != nil || !acquired {
		t.Fatalf("holder TryAcquire = %v, %v", acquired, err)
	}
	t.Cleanup(func() { _ = holder.Release() })

	tests := []struct {
		name       string
		directory  string
		wantStatus int
		wantBody   string
	}{
		{"contended lock", contended, http.StatusOK, `"ready":true`},
		{"missing lock directory", filepath.Join(t.TempDir(), "missing"), http.StatusServiceUnavailable, `"errorCode":"NOT_READY"`},
	}
	for _, test := range tests {
		t.Run(test.name, func(t *testing.T) {
			role := &writerlock.Role{}
			ctx, cancel := context.WithCancel(context.Background())
			done := make(chan error, 1)
			go func() {
				done <- writerlock.Run(ctx, writerlock.New(test.directory), role, 10*time.Millisecond, nil, func(context.Context) error {
					t.Error("standby was promoted")
					return nil
				})
			}()
			t.Cleanup(func() {
				cancel()
				<-done
			})
			time.Sleep(50 * time.Millisecond)

			menus := service.NewMenuService(unwritableRepository{}, nil, nil, nil, nil,
				service.WithWriterCheck(role.IsWriter),
				service.WithReadinessCheck(role.Err),
			)
			notifications := service.NewNotificationService(nil, nil, service.NotificationConfig{})
			handler, err := httpapi.NewHandler(httpapi.Config{
				Logger: slog.New(slog.NewTextHandler(io.Discard, nil)),
			}, menus, service.NewEventService(nil), notifications)
			if err != nil {
				t.Fatalf("NewHandler: %v", err)
			}

			response := httptest.NewRecorder()
			handler.ServeHTTP(response, httptest.NewRequest(http.MethodGet, "/healthz", nil))
			body := response.Body.String()
			if response.Code != test.wantStatus || !strings.Contains(body, test.wantBody) {
				t.Fatalf("status = %d body = %s; want %d containing %s", response.Code, body, test.wantStatus, test.wantBody)
			}
			if !strings.Contains(body, fmt.Sprintf(`"status":%d`, test.wantStatus)) {
				t.Fatalf("envelope status does not match HTTP status %d: %s", test.wantStatus, body)
			}
			if strings.Contains(body, "missing") || strings.Contains(body, ".writer.lock") {
				t.Fatalf("response exposed the lock error: %s", body)
			}
		})
	}
}

func TestBuildVersionDefaultsToDevWithoutLinkerFlags(t *testing.T) {
	if version != "dev" {
		t.Fatalf("version = %q, want %q for builds without -ldflags -X main.version", version, "dev")
	}
}
