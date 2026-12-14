package service

import (
	"context"
	"fmt"

	"github.com/LooLookProject/foodbox/backend/internal/domain"
)

var ErrEventNotFound error = eventNotFoundError{}

type eventNotFoundError struct{}

func (eventNotFoundError) Error() string     { return "event not found" }
func (eventNotFoundError) HTTPStatus() int   { return 404 }
func (eventNotFoundError) ErrorCode() string { return "EVENT_NOT_FOUND" }

type EventRepository interface {
	FindAll(ctx context.Context) ([]domain.Event, error)
	Save(ctx context.Context, event domain.Event) error
	Delete(ctx context.Context, date domain.LocalDate) (bool, error)
}

type EventServiceOption func(*EventService)

// WithEventWriterCheck rejects event writes unless isWriter reports that this
// instance holds the database writer lock.
func WithEventWriterCheck(isWriter func() bool) EventServiceOption {
	return func(service *EventService) {
		if isWriter != nil {
			service.isWriter = isWriter
		}
	}
}

type EventService struct {
	repository EventRepository
	isWriter   func() bool
}

func NewEventService(repository EventRepository, options ...EventServiceOption) *EventService {
	service := &EventService{repository: repository, isWriter: alwaysWriter}
	for _, option := range options {
		option(service)
	}
	return service
}

// FindAll returns all events in ascending date order.
func (s *EventService) FindAll(ctx context.Context) ([]domain.Event, error) {
	if s.repository == nil {
		return nil, fmt.Errorf("event repository: %w", ErrNotConfigured)
	}
	return s.repository.FindAll(ctx)
}

func (s *EventService) Save(ctx context.Context, event domain.Event) (domain.Event, error) {
	if !s.isWriter() {
		return domain.Event{}, ErrReadOnlyStandby
	}
	if s.repository == nil {
		return domain.Event{}, fmt.Errorf("event repository: %w", ErrNotConfigured)
	}
	if err := s.repository.Save(ctx, event); err != nil {
		return domain.Event{}, fmt.Errorf("save event: %w", err)
	}
	return event, nil
}

func (s *EventService) Delete(ctx context.Context, date domain.LocalDate) error {
	if !s.isWriter() {
		return ErrReadOnlyStandby
	}
	if s.repository == nil {
		return fmt.Errorf("event repository: %w", ErrNotConfigured)
	}
	deleted, err := s.repository.Delete(ctx, date)
	if err != nil {
		return fmt.Errorf("delete event: %w", err)
	}
	if !deleted {
		return ErrEventNotFound
	}
	return nil
}
