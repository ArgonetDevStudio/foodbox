package store

import (
	"bytes"
	"context"
	"encoding/json"
	"errors"
	"fmt"
	"os"
	"sort"
	"strings"
	"sync"

	"github.com/LooLookProject/foodbox/backend/internal/domain"
)

const eventDatabaseFilename = "events.json"

// EventStore persists company events in events.json, oldest first, with at
// most one event per date.
type EventStore struct {
	mu   sync.RWMutex
	path string
}

func NewEventStore(directory string) (*EventStore, error) {
	path, err := ensureDataFile(directory, eventDatabaseFilename)
	if err != nil {
		return nil, err
	}
	return &EventStore{path: path}, nil
}

// FindAll returns events in ascending date order.
func (s *EventStore) FindAll(ctx context.Context) ([]domain.Event, error) {
	if err := contextError(ctx); err != nil {
		return nil, err
	}
	s.mu.RLock()
	defer s.mu.RUnlock()
	return s.loadLocked()
}

// Save upserts event by date; the last write wins.
func (s *EventStore) Save(ctx context.Context, event domain.Event) error {
	if err := validateEvent(event); err != nil {
		return fmt.Errorf("save event: %w", err)
	}
	if err := contextError(ctx); err != nil {
		return err
	}
	s.mu.Lock()
	defer s.mu.Unlock()
	events, err := s.loadLocked()
	if err != nil {
		return err
	}
	replaced := false
	for index := range events {
		if events[index].Date == event.Date {
			events[index] = event
			replaced = true
		}
	}
	if !replaced {
		events = append(events, event)
	}
	return s.writeLocked(ctx, events)
}

// Delete removes the event on date and reports whether one existed.
func (s *EventStore) Delete(ctx context.Context, date domain.LocalDate) (bool, error) {
	if err := date.Validate(); err != nil {
		return false, fmt.Errorf("delete event: %w", err)
	}
	if err := contextError(ctx); err != nil {
		return false, err
	}
	s.mu.Lock()
	defer s.mu.Unlock()
	events, err := s.loadLocked()
	if err != nil {
		return false, err
	}
	kept := make([]domain.Event, 0, len(events))
	for _, event := range events {
		if event.Date != date {
			kept = append(kept, event)
		}
	}
	if len(kept) == len(events) {
		return false, nil
	}
	return true, s.writeLocked(ctx, kept)
}

func (s *EventStore) writeLocked(ctx context.Context, events []domain.Event) error {
	sortEvents(events)
	data, err := json.MarshalIndent(events, "", "  ")
	if err != nil {
		return fmt.Errorf("encode event database: %w", err)
	}
	data = append(data, '\n')
	if err := contextError(ctx); err != nil {
		return err
	}
	if err := replaceFileAtomically(s.path, data); err != nil {
		return fmt.Errorf("save event database: %w", err)
	}
	return nil
}

func (s *EventStore) loadLocked() ([]domain.Event, error) {
	data, err := os.ReadFile(s.path)
	if err != nil {
		return nil, fmt.Errorf("read event database %q: %w", s.path, err)
	}
	if len(bytes.TrimSpace(data)) == 0 {
		return []domain.Event{}, nil
	}
	if bytes.Equal(bytes.TrimSpace(data), []byte("null")) {
		return nil, fmt.Errorf("decode event database %q: top-level null is not an event array", s.path)
	}

	var events []domain.Event
	decoder := json.NewDecoder(bytes.NewReader(data))
	decoder.DisallowUnknownFields()
	if err := decoder.Decode(&events); err != nil {
		return nil, fmt.Errorf("decode event database %q: %w", s.path, err)
	}
	if err := ensureJSONEOF(decoder); err != nil {
		return nil, fmt.Errorf("decode event database %q: %w", s.path, err)
	}

	byDate := make(map[domain.LocalDate]domain.Event, len(events))
	for index, event := range events {
		if err := validateEvent(event); err != nil {
			return nil, fmt.Errorf("decode event database %q item %d: %w", s.path, index, err)
		}
		byDate[event.Date] = event
	}
	result := make([]domain.Event, 0, len(byDate))
	for _, event := range byDate {
		result = append(result, event)
	}
	sortEvents(result)
	return result, nil
}

func validateEvent(event domain.Event) error {
	if err := event.Date.Validate(); err != nil {
		return err
	}
	if strings.TrimSpace(event.Title) == "" {
		return errors.New("event title must not be blank")
	}
	return nil
}

func sortEvents(events []domain.Event) {
	sort.Slice(events, func(left, right int) bool {
		return events[left].Date.Before(events[right].Date)
	})
}
