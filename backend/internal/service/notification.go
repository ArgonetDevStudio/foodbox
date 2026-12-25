package service

import (
	"context"
	"fmt"
	"log/slog"
	"strings"

	"github.com/LooLookProject/foodbox/backend/internal/domain"
)

type MenuProvider interface {
	Today(ctx context.Context, date domain.LocalDate) (domain.Menu, error)
}

// MenuLister and EventLister supply the stored holidays and company events
// that the shared lunch-plan rule needs beyond today's menu.
type MenuLister interface {
	FindAll(ctx context.Context) ([]domain.Menu, error)
}

type EventLister interface {
	FindAll(ctx context.Context) ([]domain.Event, error)
}

type SlackSender interface {
	Send(ctx context.Context, message SlackMessage) error
}

type SlackSenderFunc func(context.Context, SlackMessage) error

func (f SlackSenderFunc) Send(ctx context.Context, message SlackMessage) error {
	return f(ctx, message)
}

type SlackMessage struct {
	Channel   string
	Username  string
	Text      string
	IconEmoji string
}

type NotificationConfig struct {
	Channel   string
	Username  string
	IconEmoji string
}

type NotifyOptions struct {
	DryRun bool
}

type NotificationStatus string

const (
	NotificationSent           NotificationStatus = "sent"
	NotificationDryRun         NotificationStatus = "dry_run"
	NotificationSkippedWeekend NotificationStatus = "skipped_weekend"
	NotificationSkippedInvalid NotificationStatus = "skipped_invalid"
	NotificationSkippedEvent   NotificationStatus = "skipped_event"
)

type NotificationResult struct {
	Status  NotificationStatus
	Message SlackMessage
}

type NotificationService struct {
	menus    MenuProvider
	allMenus MenuLister
	events   EventLister
	sender   SlackSender
	config   NotificationConfig
	now      func() domain.LocalDate
	logger   *slog.Logger
	isWriter func() bool
}

type NotificationOption func(*NotificationService)

func WithNotificationDateClock(now func() domain.LocalDate) NotificationOption {
	return func(service *NotificationService) {
		if now != nil {
			service.now = now
		}
	}
}

// WithNotificationLogger records the outcome of each non-dry-run notification.
func WithNotificationLogger(logger *slog.Logger) NotificationOption {
	return func(service *NotificationService) {
		if logger != nil {
			service.logger = logger
		}
	}
}

// WithNotificationWriterCheck rejects notifications unless isWriter reports
// that this instance holds the database writer lock.
func WithNotificationWriterCheck(isWriter func() bool) NotificationOption {
	return func(service *NotificationService) {
		if isWriter != nil {
			service.isWriter = isWriter
		}
	}
}

// WithNotificationCalendar applies company events and stored holiday menus to
// the lunch plan. Nothing is sent on a date with an event, whatever the state
// of today's menu.
func WithNotificationCalendar(menus MenuLister, events EventLister) NotificationOption {
	return func(service *NotificationService) {
		service.allMenus = menus
		service.events = events
	}
}

func NewNotificationService(
	menus MenuProvider,
	sender SlackSender,
	config NotificationConfig,
	options ...NotificationOption,
) *NotificationService {
	if config.IconEmoji == "" {
		config.IconEmoji = ":bento:"
	}
	service := &NotificationService{
		menus:    menus,
		sender:   sender,
		config:   config,
		now:      todayInSeoul,
		logger:   slog.New(slog.DiscardHandler),
		isWriter: alwaysWriter,
	}
	for _, option := range options {
		option(service)
	}
	return service
}

func (s *NotificationService) NotifyToday(ctx context.Context) error {
	_, err := s.Notify(ctx, NotifyOptions{})
	return err
}

func (s *NotificationService) Notify(ctx context.Context, options NotifyOptions) (NotificationResult, error) {
	if !s.isWriter() {
		return NotificationResult{}, ErrReadOnlyStandby
	}
	result, err := s.notify(ctx, options)
	if options.DryRun {
		return result, err
	}
	switch {
	case err != nil:
		s.logger.Error("slack notification failed", "error", err)
	case result.Status == NotificationSent:
		s.logger.Info("slack notification sent")
	default:
		s.logger.Info("slack notification skipped", "reason", string(result.Status))
	}
	return result, err
}

func (s *NotificationService) notify(ctx context.Context, options NotifyOptions) (NotificationResult, error) {
	today := s.now()
	if isWeekend(today) {
		return NotificationResult{Status: NotificationSkippedWeekend}, nil
	}

	var events []domain.Event
	if s.events != nil {
		loaded, err := s.events.FindAll(ctx)
		if err != nil {
			return NotificationResult{}, fmt.Errorf("load events: %w", err)
		}
		events = loaded
	}
	calendar := domain.NewLunchCalendar(nil, events)
	if _, ok := calendar.EventTitle(today); ok {
		return NotificationResult{Status: NotificationSkippedEvent}, nil
	}

	if s.menus == nil {
		return NotificationResult{}, fmt.Errorf("menu provider: %w", ErrNotConfigured)
	}
	menu, err := s.menus.Today(ctx, today)
	if err != nil {
		return NotificationResult{}, fmt.Errorf("get today's menu: %w", err)
	}
	if !menu.Valid {
		return NotificationResult{Status: NotificationSkippedInvalid}, nil
	}
	if s.allMenus != nil {
		menus, err := s.allMenus.FindAll(ctx)
		if err != nil {
			return NotificationResult{}, fmt.Errorf("load menus: %w", err)
		}
		calendar = domain.NewLunchCalendar(menus, events)
	}

	messageDate := menu.Date
	menuItems := menu.Menus
	if plan, ok := domain.LunchPlan(today, menu.Valid, calendar); ok {
		messageDate = today
		menuItems = []string{plan}
	}
	return s.send(ctx, options, messageDate, menuItems)
}

func (s *NotificationService) send(
	ctx context.Context,
	options NotifyOptions,
	date domain.LocalDate,
	menuItems []string,
) (NotificationResult, error) {
	message := SlackMessage{
		Channel:   s.config.Channel,
		Username:  s.config.Username,
		Text:      createSlackText(date, menuItems),
		IconEmoji: s.config.IconEmoji,
	}
	if options.DryRun {
		return NotificationResult{Status: NotificationDryRun, Message: message}, nil
	}
	if s.sender == nil {
		return NotificationResult{}, fmt.Errorf("slack sender: %w", ErrNotConfigured)
	}
	if err := s.sender.Send(ctx, message); err != nil {
		return NotificationResult{}, fmt.Errorf("send Slack message: %w", err)
	}
	return NotificationResult{Status: NotificationSent, Message: message}, nil
}

var slackTextEscaper = strings.NewReplacer("&", "&amp;", "<", "&lt;", ">", "&gt;")

func createSlackText(date domain.LocalDate, menus []string) string {
	lines := make([]string, len(menus))
	for i, menu := range menus {
		lines[i] = slackTextEscaper.Replace(menu)
		if len(menus) > 1 {
			lines[i] = "• " + lines[i]
		}
	}
	return fmt.Sprintf("%d월 %d일 %s\n%s", date.Month, date.Day, koreanWeekday(date), strings.Join(lines, "\n"))
}
