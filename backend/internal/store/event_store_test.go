package store

import (
	"context"
	"fmt"
	"os"
	"path/filepath"
	"reflect"
	"sync"
	"testing"

	"github.com/LooLookProject/foodbox/backend/internal/domain"
)

func eventDate(day int) domain.LocalDate {
	return domain.LocalDate{Year: 2026, Month: 12, Day: day}
}

func TestEventStoreStartsEmpty(t *testing.T) {
	t.Parallel()

	directory := t.TempDir()
	store, err := NewEventStore(directory)
	if err != nil {
		t.Fatalf("NewEventStore() error = %v", err)
	}
	events, err := store.FindAll(context.Background())
	if err != nil {
		t.Fatalf("FindAll() error = %v", err)
	}
	if events == nil || len(events) != 0 {
		t.Fatalf("FindAll() = %#v, want empty non-nil slice", events)
	}
	if _, err := os.Stat(filepath.Join(directory, eventDatabaseFilename)); err != nil {
		t.Fatalf("events.json was not created: %v", err)
	}
}

func TestEventStoreRoundTripOrderUpsertAndDelete(t *testing.T) {
	t.Parallel()

	directory := t.TempDir()
	store, err := NewEventStore(directory)
	if err != nil {
		t.Fatalf("NewEventStore() error = %v", err)
	}
	ctx := context.Background()
	for _, event := range []domain.Event{
		{Date: eventDate(30), Title: "Draft"},
		{Date: eventDate(4), Title: "Kickoff"},
		{Date: eventDate(30), Title: "December Table"},
	} {
		if err := store.Save(ctx, event); err != nil {
			t.Fatalf("Save(%v) error = %v", event, err)
		}
	}

	want := []domain.Event{
		{Date: eventDate(4), Title: "Kickoff"},
		{Date: eventDate(30), Title: "December Table"},
	}
	reopened, err := NewEventStore(directory)
	if err != nil {
		t.Fatalf("reopen NewEventStore() error = %v", err)
	}
	got, err := reopened.FindAll(ctx)
	if err != nil {
		t.Fatalf("FindAll() error = %v", err)
	}
	if !reflect.DeepEqual(got, want) {
		t.Fatalf("FindAll() = %#v, want %#v", got, want)
	}
	disk, err := os.ReadFile(filepath.Join(directory, eventDatabaseFilename))
	if err != nil {
		t.Fatal(err)
	}
	wantDisk := `[
  {
    "date": [
      2026,
      12,
      4
    ],
    "title": "Kickoff"
  },
  {
    "date": [
      2026,
      12,
      30
    ],
    "title": "December Table"
  }
]
`
	if string(disk) != wantDisk {
		t.Fatalf("events.json = %s, want %s", disk, wantDisk)
	}

	deleted, err := store.Delete(ctx, eventDate(4))
	if err != nil || !deleted {
		t.Fatalf("Delete(existing) = %v, %v; want true, nil", deleted, err)
	}
	deleted, err = store.Delete(ctx, eventDate(4))
	if err != nil || deleted {
		t.Fatalf("Delete(missing) = %v, %v; want false, nil", deleted, err)
	}
	got, err = store.FindAll(ctx)
	if err != nil {
		t.Fatalf("FindAll() error = %v", err)
	}
	if !reflect.DeepEqual(got, want[1:]) {
		t.Fatalf("FindAll() after delete = %#v, want %#v", got, want[1:])
	}

	leftovers, err := filepath.Glob(filepath.Join(directory, ".events.json.tmp-*"))
	if err != nil {
		t.Fatal(err)
	}
	if len(leftovers) != 0 {
		t.Fatalf("temporary files left behind: %v", leftovers)
	}
}

func TestEventStoreRejectsInvalidDateAndMalformedFile(t *testing.T) {
	t.Parallel()

	directory := t.TempDir()
	store, err := NewEventStore(directory)
	if err != nil {
		t.Fatalf("NewEventStore() error = %v", err)
	}
	ctx := context.Background()
	if err := store.Save(ctx, domain.Event{Date: domain.LocalDate{Year: 2026, Month: 2, Day: 30}, Title: "x"}); err == nil {
		t.Fatal("Save() accepted an invalid date")
	}
	if err := store.Save(ctx, domain.Event{Date: eventDate(30), Title: " \t "}); err == nil {
		t.Fatal("Save() accepted a blank title")
	}

	path := filepath.Join(directory, eventDatabaseFilename)
	for _, content := range []string{
		`[{"date":[2026,12,30],"title":"  "}]`,
		`[{"date":[2026,12,30]}]`,
		`[{"date":[2026,12,30],"title":"x","includesLunch":true}]`,
	} {
		if err := os.WriteFile(path, []byte(content), 0o640); err != nil {
			t.Fatal(err)
		}
		if _, err := store.FindAll(ctx); err == nil {
			t.Fatalf("FindAll() accepted %s", content)
		}
	}
	original := []byte(`[{"date":[2026,12,30],"title":`)
	if err := os.WriteFile(path, original, 0o640); err != nil {
		t.Fatal(err)
	}
	if _, err := store.FindAll(ctx); err == nil {
		t.Fatal("FindAll() accepted malformed events")
	}
	if err := store.Save(ctx, domain.Event{Date: eventDate(30), Title: "December Table"}); err == nil {
		t.Fatal("Save() replaced malformed events")
	}
	got, err := os.ReadFile(path)
	if err != nil {
		t.Fatal(err)
	}
	if string(got) != string(original) {
		t.Fatalf("events.json changed after failed save: %q", got)
	}
}

func TestEventStoreConcurrentAccess(t *testing.T) {
	t.Parallel()

	store, err := NewEventStore(t.TempDir())
	if err != nil {
		t.Fatalf("NewEventStore() error = %v", err)
	}
	ctx := context.Background()
	var group sync.WaitGroup
	for day := 1; day <= 20; day++ {
		group.Add(2)
		go func() {
			defer group.Done()
			if err := store.Save(ctx, domain.Event{Date: eventDate(day), Title: fmt.Sprintf("event %d", day)}); err != nil {
				t.Errorf("Save(%d) error = %v", day, err)
			}
		}()
		go func() {
			defer group.Done()
			if _, err := store.FindAll(ctx); err != nil {
				t.Errorf("FindAll() error = %v", err)
			}
		}()
	}
	group.Wait()

	events, err := store.FindAll(ctx)
	if err != nil {
		t.Fatalf("FindAll() error = %v", err)
	}
	if len(events) != 20 {
		t.Fatalf("FindAll() returned %d events, want 20", len(events))
	}
	for index, event := range events {
		if event.Date != eventDate(index+1) {
			t.Fatalf("events[%d].Date = %s, want %s", index, event.Date, eventDate(index+1))
		}
	}
}
