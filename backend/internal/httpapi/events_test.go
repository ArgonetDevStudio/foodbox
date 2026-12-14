package httpapi

import (
	"context"
	"net/http"
	"net/http/httptest"
	"strings"
	"testing"

	"github.com/LooLookProject/foodbox/backend/internal/domain"
	menuservice "github.com/LooLookProject/foodbox/backend/internal/service"
	"github.com/LooLookProject/foodbox/backend/internal/store"
)

type fakeEventService struct {
	events []domain.Event
}

func (service *fakeEventService) FindAll(context.Context) ([]domain.Event, error) {
	return append([]domain.Event{}, service.events...), nil
}

func (service *fakeEventService) Save(_ context.Context, event domain.Event) (domain.Event, error) {
	service.events = append(service.events, event)
	return event, nil
}

func (service *fakeEventService) Delete(context.Context, domain.LocalDate) error {
	return menuservice.ErrEventNotFound
}

func newStoredEventService(t *testing.T, options ...menuservice.EventServiceOption) *menuservice.EventService {
	t.Helper()
	events, err := store.NewEventStore(t.TempDir())
	if err != nil {
		t.Fatalf("NewEventStore: %v", err)
	}
	return menuservice.NewEventService(events, options...)
}

func adminRequest(handler http.Handler, path, body string) *httptest.ResponseRecorder {
	return tokenRequest(handler, path, body, "Authorization", "Bearer secret")
}

func tokenRequest(handler http.Handler, path, body, header, value string) *httptest.ResponseRecorder {
	request := httptest.NewRequest(http.MethodPost, path, strings.NewReader(body))
	request.Header.Set(header, value)
	response := httptest.NewRecorder()
	handler.ServeHTTP(response, request)
	return response
}

func TestEventsEndpointLifecycle(t *testing.T) {
	handler := newEventTestHandler(t, Config{AdminToken: "secret"}, &fakeMenuService{}, newStoredEventService(t), &fakeNotificationService{})

	response := performContractRequest(handler, http.MethodGet, "/api/events", "")
	assertContractHTTP(t, response, http.StatusOK)
	assertJSONEqual(t, response.Body.Bytes(), []byte(`{"status":200,"error":null,"data":[]}`))

	saved := adminRequest(handler, "/api/events/save", `{"date":"2026-12-30","title":"  Draft  "}`)
	assertContractHTTP(t, saved, http.StatusOK)
	assertJSONEqual(t, saved.Body.Bytes(), []byte(`{"status":200,"error":null,"data":{"date":"2026-12-30","title":"Draft"}}`))
	for _, body := range []string{
		`{"date":"2026-12-30","title":"December Table"}`,
		`{"date":"2026-12-04","title":"Kickoff"}`,
	} {
		assertContractHTTP(t, adminRequest(handler, "/api/events/save", body), http.StatusOK)
	}

	response = performContractRequest(handler, http.MethodGet, "/api/events", "")
	assertContractHTTP(t, response, http.StatusOK)
	assertJSONEqual(t, response.Body.Bytes(), []byte(`{"status":200,"error":null,"data":[
		{"date":"2026-12-04","title":"Kickoff"},
		{"date":"2026-12-30","title":"December Table"}
	]}`))

	deleted := adminRequest(handler, "/api/events/delete", `{"date":"2026-12-04"}`)
	assertContractHTTP(t, deleted, http.StatusOK)
	assertJSONEqual(t, deleted.Body.Bytes(), []byte(`{"status":200,"error":null,"data":true}`))

	missing := adminRequest(handler, "/api/events/delete", `{"date":"2026-12-04"}`)
	assertContractHTTP(t, missing, http.StatusNotFound)
	assertJSONEqual(t, missing.Body.Bytes(), []byte(`{"status":404,"error":{"errorCode":"EVENT_NOT_FOUND","message":"event not found"},"data":null}`))
}

func TestEventManagementRequiresAdminToken(t *testing.T) {
	for _, path := range []string{"/api/events/save", "/api/events/delete"} {
		t.Run(path+" disabled", func(t *testing.T) {
			handler := newEventTestHandler(t, Config{}, &fakeMenuService{}, newStoredEventService(t), &fakeNotificationService{})
			response := performContractRequest(handler, http.MethodPost, path, `{"date":"2026-12-30","title":"x"}`)
			assertContractHTTP(t, response, http.StatusServiceUnavailable)
			assertErrorCode(t, response.Body.Bytes(), "ADMIN_DISABLED")
		})
		t.Run(path+" wrong token", func(t *testing.T) {
			handler := newEventTestHandler(t, Config{AdminToken: "secret"}, &fakeMenuService{}, newStoredEventService(t), &fakeNotificationService{})
			response := tokenRequest(handler, path, `{"date":"2026-12-30","title":"x"}`, "X-Admin-Token", "wrong")
			assertContractHTTP(t, response, http.StatusUnauthorized)
			assertErrorCode(t, response.Body.Bytes(), "UNAUTHORIZED")
		})
		t.Run(path+" GET", func(t *testing.T) {
			handler := newEventTestHandler(t, Config{AdminToken: "secret"}, &fakeMenuService{}, newStoredEventService(t), &fakeNotificationService{})
			response := performContractRequest(handler, http.MethodGet, path, "")
			assertContractHTTP(t, response, http.StatusMethodNotAllowed)
		})
	}

	handler := newEventTestHandler(t, Config{}, &fakeMenuService{}, newStoredEventService(t), &fakeNotificationService{})
	response := performContractRequest(handler, http.MethodPost, "/api/events", "")
	assertContractHTTP(t, response, http.StatusMethodNotAllowed)
	if got := response.Header().Get("Allow"); got != http.MethodGet {
		t.Fatalf("Allow = %q, want GET", got)
	}
}

func TestEventSaveValidation(t *testing.T) {
	tests := []struct {
		name   string
		path   string
		body   string
		status int
		code   string
	}{
		{name: "malformed JSON", path: "/api/events/save", body: `{"date":`, status: http.StatusBadRequest, code: "INVALID_REQUEST"},
		{name: "null body", path: "/api/events/save", body: `null`, status: http.StatusBadRequest, code: "INVALID_REQUEST"},
		{name: "unknown field", path: "/api/events/save", body: `{"date":"2026-12-30","title":"x","includesLunch":true}`, status: http.StatusBadRequest, code: "INVALID_REQUEST"},
		{name: "trailing data", path: "/api/events/save", body: `{"date":"2026-12-30","title":"x"} {}`, status: http.StatusBadRequest, code: "INVALID_REQUEST"},
		{name: "invalid date", path: "/api/events/save", body: `{"date":"2026-02-30","title":"x"}`, status: http.StatusBadRequest, code: "INVALID_DATE"},
		{name: "legacy date array", path: "/api/events/save", body: `{"date":[2026,12,30],"title":"x"}`, status: http.StatusBadRequest, code: "INVALID_REQUEST"},
		{name: "blank title", path: "/api/events/save", body: `{"date":"2026-12-30","title":"   "}`, status: http.StatusBadRequest, code: "INVALID_TITLE"},
		{name: "missing title", path: "/api/events/save", body: `{"date":"2026-12-30"}`, status: http.StatusBadRequest, code: "INVALID_TITLE"},
		{name: "control character", path: "/api/events/save", body: `{"date":"2026-12-30","title":"a\nb"}`, status: http.StatusBadRequest, code: "INVALID_TITLE"},
		{name: "title too long", path: "/api/events/save", body: `{"date":"2026-12-30","title":"` + strings.Repeat("가", maxEventTitleRunes+1) + `"}`, status: http.StatusBadRequest, code: "INVALID_TITLE"},
		{name: "body too large", path: "/api/events/save", body: `{"date":"2026-12-30","title":"` + strings.Repeat("a", int(maxEventRequestBytes)) + `"}`, status: http.StatusRequestEntityTooLarge, code: "REQUEST_TOO_LARGE"},
		{name: "delete invalid date", path: "/api/events/delete", body: `{"date":"20261230"}`, status: http.StatusBadRequest, code: "INVALID_DATE"},
		{name: "delete unknown field", path: "/api/events/delete", body: `{"date":"2026-12-30","title":"x"}`, status: http.StatusBadRequest, code: "INVALID_REQUEST"},
	}
	for _, test := range tests {
		t.Run(test.name, func(t *testing.T) {
			events := newStoredEventService(t)
			handler := newEventTestHandler(t, Config{AdminToken: "secret"}, &fakeMenuService{}, events, &fakeNotificationService{})
			response := adminRequest(handler, test.path, test.body)
			assertContractHTTP(t, response, test.status)
			assertErrorCode(t, response.Body.Bytes(), test.code)
			stored, err := events.FindAll(context.Background())
			if err != nil || len(stored) != 0 {
				t.Fatalf("stored events = %v, %v; want none", stored, err)
			}
		})
	}

	handler := newEventTestHandler(t, Config{AdminToken: "secret"}, &fakeMenuService{}, newStoredEventService(t), &fakeNotificationService{})
	longest := strings.Repeat("가", maxEventTitleRunes)
	response := adminRequest(handler, "/api/events/save", `{"date":"2026-12-30","title":"`+longest+`"}`)
	assertContractHTTP(t, response, http.StatusOK)
}

func TestEventWritesAreRejectedOnStandby(t *testing.T) {
	events := newStoredEventService(t, menuservice.WithEventWriterCheck(func() bool { return false }))
	handler := newEventTestHandler(t, Config{AdminToken: "secret"}, &fakeMenuService{}, events, &fakeNotificationService{})
	for _, test := range []struct{ path, body string }{
		{path: "/api/events/save", body: `{"date":"2026-12-30","title":"December Table"}`},
		{path: "/api/events/delete", body: `{"date":"2026-12-30"}`},
	} {
		response := adminRequest(handler, test.path, test.body)
		assertContractHTTP(t, response, http.StatusServiceUnavailable)
		assertErrorCode(t, response.Body.Bytes(), "WRITER_STANDBY")
	}
	response := performContractRequest(handler, http.MethodGet, "/api/events", "")
	assertContractHTTP(t, response, http.StatusOK)
}

func TestMenuLunchPlanReflectsEventsAndHolidays(t *testing.T) {
	december := func(day int) domain.LocalDate { return mustContractDate(t, 2026, 12, day) }
	valid := func(day int) domain.Menu { return domain.NewMenu(december(day), []string{"one", "two", "three"}) }
	decemberTable := &fakeEventService{events: []domain.Event{{Date: december(30), Title: "December Table"}}}

	t.Run("event moves eating out", func(t *testing.T) {
		handler := newEventTestHandler(t, Config{}, &fakeMenuService{
			findAllFn: func(context.Context) ([]domain.Menu, error) {
				return []domain.Menu{valid(31), valid(30), valid(23), valid(16)}, nil
			},
		}, decemberTable, &fakeNotificationService{})
		response := performContractRequest(handler, http.MethodGet, "/api/menu", "")
		assertContractHTTP(t, response, http.StatusOK)
		assertJSONEqual(t, response.Body.Bytes(), []byte(`{"status":200,"error":null,"data":[
			{"date":"2026-12-31","menus":["one","two","three"],"isValid":true,"lunchPlan":null},
			{"date":"2026-12-30","menus":["one","two","three"],"isValid":true,"lunchPlan":"December Table"},
			{"date":"2026-12-23","menus":["one","two","three"],"isValid":true,"lunchPlan":"외식 🍽"},
			{"date":"2026-12-16","menus":["one","two","three"],"isValid":true,"lunchPlan":"데니스델리 🥗"}
		]}`))
		assertMenuResponseKeys(t, response.Body.Bytes(), 4)
	})

	t.Run("holiday moves eating out", func(t *testing.T) {
		handler := newEventTestHandler(t, Config{}, &fakeMenuService{
			findAllFn: func(context.Context) ([]domain.Menu, error) {
				return []domain.Menu{domain.NewMenu(december(30), []string{"holiday"}), valid(23)}, nil
			},
		}, &fakeEventService{}, &fakeNotificationService{})
		response := performContractRequest(handler, http.MethodGet, "/api/menu", "")
		assertContractHTTP(t, response, http.StatusOK)
		assertJSONEqual(t, response.Body.Bytes(), []byte(`{"status":200,"error":null,"data":[
			{"date":"2026-12-30","menus":["holiday"],"isValid":false,"lunchPlan":null},
			{"date":"2026-12-23","menus":["one","two","three"],"isValid":true,"lunchPlan":"외식 🍽"}
		]}`))
	})

	for _, test := range []struct {
		day  int
		plan string
	}{
		{day: 23, plan: "외식 🍽"},
		{day: 30, plan: "December Table"},
	} {
		t.Run("today "+december(test.day).String(), func(t *testing.T) {
			handler := newEventTestHandler(t, contractClockConfig(december(test.day)), &fakeMenuService{
				todayFn: func(_ context.Context, date domain.LocalDate) (domain.Menu, error) {
					return domain.NewMenu(date, []string{"one", "two", "three"}), nil
				},
			}, decemberTable, &fakeNotificationService{})
			response := performContractRequest(handler, http.MethodGet, "/api/menu/today", "")
			assertContractHTTP(t, response, http.StatusOK)
			assertJSONEqual(t, response.Body.Bytes(), []byte(`{"status":200,"error":null,"data":{"date":"`+
				december(test.day).String()+`","menus":["one","two","three"],"isValid":true,"lunchPlan":"`+test.plan+`"}}`))
			assertMenuResponseKeys(t, response.Body.Bytes(), 1)
		})
	}
}
