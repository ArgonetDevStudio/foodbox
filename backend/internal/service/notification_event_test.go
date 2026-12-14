package service

import (
	"context"
	"errors"
	"testing"

	"github.com/LooLookProject/foodbox/backend/internal/domain"
)

type eventListerFunc func(context.Context) ([]domain.Event, error)

func (f eventListerFunc) FindAll(ctx context.Context) ([]domain.Event, error) { return f(ctx) }

type menuListerFunc func(context.Context) ([]domain.Menu, error)

func (f menuListerFunc) FindAll(ctx context.Context) ([]domain.Menu, error) { return f(ctx) }

func decemberTableEvents(context.Context) ([]domain.Event, error) {
	return []domain.Event{{Date: legacyDate(2026, 12, 30), Title: "December Table"}}, nil
}

func noStoredMenus(context.Context) ([]domain.Menu, error) { return []domain.Menu{}, nil }

func notifyWithCalendar(
	t *testing.T,
	today domain.LocalDate,
	menu func(context.Context, domain.LocalDate) (domain.Menu, error),
	menus menuListerFunc,
	events eventListerFunc,
) (NotificationResult, *legacyRecordingSender, int, error) {
	t.Helper()
	providerCalls := 0
	provider := legacyMenuProviderFunc(func(ctx context.Context, date domain.LocalDate) (domain.Menu, error) {
		providerCalls++
		if date != today {
			t.Fatalf("menu date argument = %s, want %s", date, today)
		}
		return menu(ctx, date)
	})
	sender := &legacyRecordingSender{}
	service := NewNotificationService(provider, sender, NotificationConfig{Channel: "#foodbox", Username: "점심봇"},
		WithNotificationDateClock(func() domain.LocalDate { return today }),
		WithNotificationCalendar(menus, events),
	)
	result, err := service.Notify(context.Background(), NotifyOptions{})
	return result, sender, providerCalls, err
}

func validMenu(_ context.Context, date domain.LocalDate) (domain.Menu, error) {
	return domain.NewMenu(date, []string{"김치찌개", "된장찌개", "제육볶음"}), nil
}

func assertSingleSlackText(t *testing.T, result NotificationResult, err error, sender *legacyRecordingSender, want string) {
	t.Helper()
	if err != nil {
		t.Fatalf("Notify() error = %v", err)
	}
	wantMessage := SlackMessage{Channel: "#foodbox", Username: "점심봇", Text: want, IconEmoji: ":bento:"}
	if result.Status != NotificationSent || len(sender.messages) != 1 || sender.messages[0] != wantMessage {
		t.Fatalf("result = %+v, sent = %+v, want %+v", result, sender.messages, wantMessage)
	}
	assertLegacyBytes(t, sender.messages[0].Text, want)
}

func TestNotifyEatingOutMovesBeforeDecemberTable(t *testing.T) {
	result, sender, _, err := notifyWithCalendar(t, legacyDate(2026, 12, 23), validMenu, noStoredMenus, decemberTableEvents)
	assertSingleSlackText(t, result, err, sender, "<2026-12-23 수요일> 아르고넷 점심 메뉴\n• 외식 🍽")
}

func TestNotifyEventDaySendsEventTitle(t *testing.T) {
	tests := []struct {
		name          string
		menu          func(context.Context, domain.LocalDate) (domain.Menu, error)
		providerCalls int
	}{
		{name: "valid menu", menu: validMenu},
		{name: "missing menu", menu: func(context.Context, domain.LocalDate) (domain.Menu, error) {
			return domain.Menu{}, ErrMenuNotUploaded
		}},
		{name: "invalid menu", menu: func(_ context.Context, date domain.LocalDate) (domain.Menu, error) {
			return domain.NewMenu(date, []string{"holiday"}), nil
		}},
	}
	for _, test := range tests {
		t.Run(test.name, func(t *testing.T) {
			result, sender, providerCalls, err := notifyWithCalendar(t, legacyDate(2026, 12, 30), test.menu, noStoredMenus, decemberTableEvents)
			assertSingleSlackText(t, result, err, sender, "<2026-12-30 수요일> 아르고넷 점심 메뉴\n• December Table")
			if providerCalls != 0 {
				t.Fatalf("menu provider calls = %d, want 0 on an event day", providerCalls)
			}
		})
	}
}

func TestNotifyEventOnOtherWeekdaySendsEventTitle(t *testing.T) {
	events := func(context.Context) ([]domain.Event, error) {
		return []domain.Event{{Date: legacyDate(2026, 12, 31), Title: "Closing Lunch"}}, nil
	}
	result, sender, _, err := notifyWithCalendar(t, legacyDate(2026, 12, 31), validMenu, noStoredMenus, events)
	assertSingleSlackText(t, result, err, sender, "<2026-12-31 목요일> 아르고넷 점심 메뉴\n• Closing Lunch")
}

func TestNotifyEventOnWeekendIsSkipped(t *testing.T) {
	events := func(context.Context) ([]domain.Event, error) {
		return []domain.Event{{Date: legacyDate(2026, 12, 26), Title: "Weekend Party"}}, nil
	}
	result, sender, providerCalls, err := notifyWithCalendar(t, legacyDate(2026, 12, 26), validMenu, noStoredMenus, events)
	if err != nil || result.Status != NotificationSkippedWeekend || len(sender.messages) != 0 || providerCalls != 0 {
		t.Fatalf("result = %+v, err = %v, messages = %+v, provider calls = %d", result, err, sender.messages, providerCalls)
	}
}

func TestNotifyHolidayOnLastWednesdayMovesEatingOut(t *testing.T) {
	menus := func(context.Context) ([]domain.Menu, error) {
		return []domain.Menu{
			domain.NewMenu(legacyDate(2026, 12, 23), []string{"a", "b", "c"}),
			domain.NewMenu(legacyDate(2026, 12, 30), []string{"holiday"}),
		}, nil
	}
	noEvents := func(context.Context) ([]domain.Event, error) { return []domain.Event{}, nil }
	result, sender, _, err := notifyWithCalendar(t, legacyDate(2026, 12, 23), validMenu, menus, noEvents)
	assertSingleSlackText(t, result, err, sender, "<2026-12-23 수요일> 아르고넷 점심 메뉴\n• 외식 🍽")
}

func TestNotifyCalendarLoadFailureSendsNothing(t *testing.T) {
	failure := errors.New("disk failed")
	tests := []struct {
		name   string
		menus  menuListerFunc
		events eventListerFunc
	}{
		{name: "events", menus: noStoredMenus, events: func(context.Context) ([]domain.Event, error) { return nil, failure }},
		{name: "menus", menus: func(context.Context) ([]domain.Menu, error) { return nil, failure }, events: decemberTableEvents},
	}
	for _, test := range tests {
		t.Run(test.name, func(t *testing.T) {
			result, sender, _, err := notifyWithCalendar(t, legacyDate(2026, 12, 23), validMenu, test.menus, test.events)
			if !errors.Is(err, failure) || result.Status != "" || len(sender.messages) != 0 {
				t.Fatalf("result = %+v, err = %v, messages = %+v", result, err, sender.messages)
			}
		})
	}
}
