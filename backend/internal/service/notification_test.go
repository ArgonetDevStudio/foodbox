package service

import (
	"context"
	"errors"
	"testing"

	"github.com/LooLookProject/foodbox/backend/internal/domain"
)

type menuProviderFunc func(context.Context, domain.LocalDate) (domain.Menu, error)

func (f menuProviderFunc) Today(ctx context.Context, date domain.LocalDate) (domain.Menu, error) {
	return f(ctx, date)
}

type recordingSlackSender struct {
	messages []SlackMessage
	err      error
}

func (s *recordingSlackSender) Send(_ context.Context, message SlackMessage) error {
	s.messages = append(s.messages, message)
	return s.err
}

func TestNotifyWeekendCallsNeitherMenuProviderNorSlack(t *testing.T) {
	providerCalls := 0
	provider := menuProviderFunc(func(context.Context, domain.LocalDate) (domain.Menu, error) {
		providerCalls++
		return domain.Menu{}, nil
	})
	sender := &recordingSlackSender{}
	service := NewNotificationService(provider, sender, NotificationConfig{}, WithNotificationDateClock(fixedDate(2026, 7, 25)))

	result, err := service.Notify(context.Background(), NotifyOptions{})
	if err != nil {
		t.Fatal(err)
	}
	if result.Status != NotificationSkippedWeekend || providerCalls != 0 || len(sender.messages) != 0 {
		t.Fatalf("result=%+v provider calls=%d slack calls=%d", result, providerCalls, len(sender.messages))
	}
}

func TestNotifyInvalidMenuSkipsBeforeWednesdayReplacement(t *testing.T) {
	today := domain.LocalDate{Year: 2025, Month: 5, Day: 7}
	provider := menuProviderFunc(func(context.Context, domain.LocalDate) (domain.Menu, error) {
		return domain.Menu{Date: today, Menus: []string{"holiday"}, Valid: false}, nil
	})
	sender := &recordingSlackSender{}
	service := NewNotificationService(provider, sender, NotificationConfig{}, WithNotificationDateClock(func() domain.LocalDate { return today }))

	result, err := service.Notify(context.Background(), NotifyOptions{})
	if err != nil {
		t.Fatal(err)
	}
	if result.Status != NotificationSkippedInvalid || len(sender.messages) != 0 {
		t.Fatalf("result=%+v messages=%+v", result, sender.messages)
	}
}

func TestNotifyCreatesExactRegularSlackMessage(t *testing.T) {
	today := domain.LocalDate{Year: 2025, Month: 3, Day: 31}
	menuDate := domain.LocalDate{Year: 2024, Month: 11, Day: 8}
	provider := menuProviderFunc(func(_ context.Context, got domain.LocalDate) (domain.Menu, error) {
		if got != today {
			t.Fatalf("date = %+v", got)
		}
		return domain.Menu{Date: menuDate, Menus: []string{"김치찌개", "된장찌개", "제육볶음"}, Valid: true}, nil
	})
	sender := &recordingSlackSender{}
	service := NewNotificationService(provider, sender, NotificationConfig{
		Channel:  "#foodbox",
		Username: "점심봇",
	}, WithNotificationDateClock(func() domain.LocalDate { return today }))

	result, err := service.Notify(context.Background(), NotifyOptions{})
	if err != nil {
		t.Fatal(err)
	}
	want := "11월 8일 금요일\n• 김치찌개\n• 된장찌개\n• 제육볶음"
	if result.Status != NotificationSent || len(sender.messages) != 1 || sender.messages[0].Text != want {
		t.Fatalf("result=%+v messages=%+v", result, sender.messages)
	}
	if result.Message.IconEmoji != ":bento:" || result.Message.Channel != "#foodbox" || result.Message.Username != "점심봇" {
		t.Fatalf("payload = %+v", result.Message)
	}
}

func TestNotifyWednesdayMessages(t *testing.T) {
	tests := []struct {
		name string
		date domain.LocalDate
		text string
	}{
		{name: "non-last Wednesday is salad day", date: domain.LocalDate{Year: 2025, Month: 4, Day: 23}, text: "4월 23일 수요일\n데니스델리 🥗"},
		{name: "last Wednesday is eating-out day", date: domain.LocalDate{Year: 2025, Month: 4, Day: 30}, text: "4월 30일 수요일\n외식 🍽"},
	}
	for _, test := range tests {
		t.Run(test.name, func(t *testing.T) {
			provider := menuProviderFunc(func(context.Context, domain.LocalDate) (domain.Menu, error) {
				return domain.Menu{Date: test.date, Menus: []string{"a", "b", "c"}, Valid: true}, nil
			})
			sender := &recordingSlackSender{}
			service := NewNotificationService(provider, sender, NotificationConfig{}, WithNotificationDateClock(func() domain.LocalDate { return test.date }))

			if err := service.NotifyToday(context.Background()); err != nil {
				t.Fatal(err)
			}
			if len(sender.messages) != 1 || sender.messages[0].Text != test.text {
				t.Fatalf("messages = %+v", sender.messages)
			}
		})
	}
}

func TestCreateSlackTextFormat(t *testing.T) {
	tests := []struct {
		name  string
		date  domain.LocalDate
		menus []string
		want  string
	}{
		{name: "unpadded single-digit month and day", date: domain.LocalDate{Year: 2027, Month: 1, Day: 5}, menus: []string{"미역국", "제육볶음", "꼬마김치"}, want: "1월 5일 화요일\n• 미역국\n• 제육볶음\n• 꼬마김치"},
		{name: "single item has no bullet", date: domain.LocalDate{Year: 2026, Month: 12, Day: 23}, menus: []string{"데니스델리 🥗"}, want: "12월 23일 수요일\n데니스델리 🥗"},
		{name: "two items keep bullets", date: domain.LocalDate{Year: 2026, Month: 12, Day: 22}, menus: []string{"a", "b"}, want: "12월 22일 화요일\n• a\n• b"},
		{name: "single item is escaped", date: domain.LocalDate{Year: 2027, Month: 1, Day: 4}, menus: []string{"<!channel> A & B"}, want: "1월 4일 월요일\n&lt;!channel&gt; A &amp; B"},
		{name: "items are escaped exactly once", date: domain.LocalDate{Year: 2026, Month: 12, Day: 22}, menus: []string{"김치 & 두부", "<b>볶음</b>", "&amp;"}, want: "12월 22일 화요일\n• 김치 &amp; 두부\n• &lt;b&gt;볶음&lt;/b&gt;\n• &amp;amp;"},
	}
	for _, test := range tests {
		t.Run(test.name, func(t *testing.T) {
			if got := createSlackText(test.date, test.menus); got != test.want {
				t.Fatalf("createSlackText() = %q, want %q", got, test.want)
			}
		})
	}
}

func TestNotifyDryRunReturnsPayloadWithoutSending(t *testing.T) {
	today := domain.LocalDate{Year: 2025, Month: 3, Day: 31}
	provider := menuProviderFunc(func(context.Context, domain.LocalDate) (domain.Menu, error) {
		return domain.Menu{Date: today, Menus: []string{"a", "b", "c"}, Valid: true}, nil
	})
	sender := &recordingSlackSender{}
	service := NewNotificationService(provider, sender, NotificationConfig{}, WithNotificationDateClock(func() domain.LocalDate { return today }))

	result, err := service.Notify(context.Background(), NotifyOptions{DryRun: true})
	if err != nil {
		t.Fatal(err)
	}
	if result.Status != NotificationDryRun || result.Message.Text == "" || len(sender.messages) != 0 {
		t.Fatalf("result=%+v messages=%+v", result, sender.messages)
	}
}

func TestNotifyPropagatesProviderAndSenderErrors(t *testing.T) {
	today := domain.LocalDate{Year: 2025, Month: 3, Day: 31}
	providerError := errors.New("repository down")
	provider := menuProviderFunc(func(context.Context, domain.LocalDate) (domain.Menu, error) {
		return domain.Menu{}, providerError
	})
	service := NewNotificationService(provider, nil, NotificationConfig{}, WithNotificationDateClock(func() domain.LocalDate { return today }))
	if _, err := service.Notify(context.Background(), NotifyOptions{}); !errors.Is(err, providerError) {
		t.Fatalf("provider error = %v", err)
	}

	senderError := errors.New("slack down")
	provider = menuProviderFunc(func(context.Context, domain.LocalDate) (domain.Menu, error) {
		return domain.Menu{Date: today, Menus: []string{"a", "b", "c"}, Valid: true}, nil
	})
	sender := &recordingSlackSender{err: senderError}
	service = NewNotificationService(provider, sender, NotificationConfig{}, WithNotificationDateClock(func() domain.LocalDate { return today }))
	if _, err := service.Notify(context.Background(), NotifyOptions{}); !errors.Is(err, senderError) {
		t.Fatalf("sender error = %v", err)
	}
}
