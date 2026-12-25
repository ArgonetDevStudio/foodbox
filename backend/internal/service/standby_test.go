package service

import (
	"bytes"
	"context"
	"encoding/json"
	"errors"
	"io"
	"log/slog"
	"strings"
	"sync/atomic"
	"testing"

	"github.com/LooLookProject/foodbox/backend/internal/domain"
)

type standbyCounters struct {
	crawls, ocrs, parses, pdfs, slacks atomic.Int32
}

func newStandbyMenuService(t *testing.T, repository *writableRepository, hashes *memoryHashStore, counters *standbyCounters, isWriter func() bool) *MenuService {
	t.Helper()
	path := writeImage(t, []byte("image"))
	return NewMenuService(
		repository,
		crawlerFunc(func(context.Context) (string, error) {
			counters.crawls.Add(1)
			return path, nil
		}),
		ocrFunc(func(context.Context, []byte) ([]byte, error) {
			counters.ocrs.Add(1)
			return []byte("ocr"), nil
		}),
		parserFunc(func([]byte, io.Reader, domain.LocalDate) ([]domain.Menu, error) {
			counters.parses.Add(1)
			return []domain.Menu{domain.NewMenu(domain.LocalDate{Year: 2026, Month: 7, Day: 27}, []string{"a", "b", "c"})}, nil
		}),
		hashes,
		WithPDFReader(&countingPDFReader{counters: counters}),
		WithDateClock(fixedDate(2026, 7, 27)),
		WithWriterCheck(isWriter),
		WithRemoveFile(func(string) error { return nil }),
	)
}

type countingPDFReader struct {
	counters *standbyCounters
}

func (r *countingPDFReader) ParseText(context.Context, []byte, domain.LocalDate) ([]domain.Menu, error) {
	r.counters.pdfs.Add(1)
	return nil, errors.New("unexpected")
}

func (r *countingPDFReader) RenderFirstPage(context.Context, []byte) ([]byte, error) {
	r.counters.pdfs.Add(1)
	return nil, errors.New("unexpected")
}

func TestStandbyNeverCrawlsParsesWritesOrNotifies(t *testing.T) {
	stored := domain.NewMenu(domain.LocalDate{Year: 2026, Month: 7, Day: 24}, []string{"one", "two", "three"})
	repository := &writableRepository{memoryRepository: newMemoryRepository(stored)}
	hashes := &memoryHashStore{}
	counters := &standbyCounters{}
	service := newStandbyMenuService(t, repository, hashes, counters, func() bool { return false })
	sender := &recordingSlackSender{}
	notifications := NewNotificationService(
		service,
		SlackSenderFunc(func(ctx context.Context, message SlackMessage) error {
			counters.slacks.Add(1)
			return sender.Send(ctx, message)
		}),
		NotificationConfig{Channel: "#lunch", Username: "bot"},
		WithNotificationDateClock(fixedDate(2026, 7, 27)),
		WithNotificationWriterCheck(func() bool { return false }),
	)
	ctx := context.Background()

	if err := service.Ready(ctx); err != nil {
		t.Fatalf("standby Ready = %v", err)
	}
	if repository.writableCalls != 0 {
		t.Fatal("standby readiness created a writability check file")
	}
	menus, err := service.FindAll(ctx)
	if err != nil || len(menus) != 1 {
		t.Fatalf("standby FindAll = %v, %v", menus, err)
	}
	menu, err := service.Today(ctx, stored.Date)
	if err != nil || !menu.Valid {
		t.Fatalf("standby Today for stored date = %+v, %v", menu, err)
	}
	if _, err := service.Today(ctx, domain.LocalDate{Year: 2026, Month: 7, Day: 27}); !errors.Is(err, ErrMenuNotUploaded) {
		t.Fatalf("standby Today for missing date = %v, want ErrMenuNotUploaded", err)
	}

	assertStandby := func(name string, err error) {
		t.Helper()
		if !errors.Is(err, ErrReadOnlyStandby) {
			t.Fatalf("%s = %v, want ErrReadOnlyStandby", name, err)
		}
	}
	assertStandby("RefreshIfStale", service.RefreshIfStale(ctx))
	assertStandby("Crawl", service.Crawl(ctx))
	_, err = service.CrawlWithOptions(ctx, CrawlOptions{DryRun: true})
	assertStandby("dry-run crawl", err)
	_, err = service.ParseAndSave(ctx, writeImage(t, []byte("upload")))
	assertStandby("ParseAndSave", err)
	_, err = service.SaveManual(ctx, domain.LocalDate{Year: 2026, Month: 7, Day: 28}, []string{"a", "b", "c"})
	assertStandby("SaveManual", err)
	assertStandby("NotifyToday", notifications.NotifyToday(ctx))
	_, err = notifications.Notify(ctx, NotifyOptions{DryRun: true})
	assertStandby("dry-run Notify", err)

	if counters.crawls.Load()+counters.ocrs.Load()+counters.parses.Load()+counters.pdfs.Load()+counters.slacks.Load() != 0 {
		t.Fatalf("standby called external work: crawl=%d ocr=%d parse=%d pdf=%d slack=%d",
			counters.crawls.Load(), counters.ocrs.Load(), counters.parses.Load(), counters.pdfs.Load(), counters.slacks.Load())
	}
	if repository.saveCalls != 0 || hashes.saveCalls != 0 {
		t.Fatalf("standby wrote: menu saves=%d hash saves=%d", repository.saveCalls, hashes.saveCalls)
	}
}

func TestPromotedServiceResumesWriterWork(t *testing.T) {
	var writer atomic.Bool
	repository := &writableRepository{memoryRepository: newMemoryRepository()}
	hashes := &memoryHashStore{}
	counters := &standbyCounters{}
	service := newStandbyMenuService(t, repository, hashes, counters, writer.Load)
	ctx := context.Background()

	if err := service.RefreshIfStale(ctx); !errors.Is(err, ErrReadOnlyStandby) {
		t.Fatalf("standby RefreshIfStale = %v", err)
	}
	writer.Store(true)
	if err := service.Ready(ctx); err != nil || repository.writableCalls != 1 {
		t.Fatalf("writer Ready = %v, writable checks = %d", err, repository.writableCalls)
	}
	if err := service.RefreshIfStale(ctx); err != nil {
		t.Fatalf("writer RefreshIfStale = %v", err)
	}
	if counters.crawls.Load() != 1 || repository.saveCalls != 1 || hashes.saveCalls != 1 {
		t.Fatalf("writer crawl=%d saves=%d hash saves=%d, want 1 each", counters.crawls.Load(), repository.saveCalls, hashes.saveCalls)
	}
}

func TestReadOnlyStandbyErrorIsPublicServiceUnavailable(t *testing.T) {
	var public interface {
		HTTPStatus() int
		ErrorCode() string
	}
	if !errors.As(ErrReadOnlyStandby, &public) || public.HTTPStatus() != 503 || public.ErrorCode() != "WRITER_STANDBY" {
		t.Fatalf("ErrReadOnlyStandby public mapping is wrong: %v", ErrReadOnlyStandby)
	}
}

func logEntries(t *testing.T, output *bytes.Buffer) []map[string]any {
	t.Helper()
	var entries []map[string]any
	for _, line := range strings.Split(strings.TrimSpace(output.String()), "\n") {
		if line == "" {
			continue
		}
		var entry map[string]any
		if err := json.Unmarshal([]byte(line), &entry); err != nil {
			t.Fatalf("log line is not JSON: %q", line)
		}
		entries = append(entries, entry)
	}
	return entries
}

func TestCrawlAndRefreshLogOutcomes(t *testing.T) {
	var output bytes.Buffer
	logger := slog.New(slog.NewJSONHandler(&output, nil))
	repository := newMemoryRepository()
	hashes := &memoryHashStore{}
	path := writeImage(t, []byte("image"))
	menu := domain.NewMenu(domain.LocalDate{Year: 2026, Month: 7, Day: 27}, []string{"a", "b", "c"})
	service := NewMenuService(
		repository,
		crawlerFunc(func(context.Context) (string, error) { return path, nil }),
		ocrFunc(func(context.Context, []byte) ([]byte, error) { return []byte("ocr"), nil }),
		successfulParser(menu),
		hashes,
		WithDateClock(fixedDate(2026, 7, 27)),
		WithRemoveFile(func(string) error { return nil }),
		WithLogger(logger),
	)
	ctx := context.Background()
	if err := service.RefreshIfStale(ctx); err != nil {
		t.Fatal(err)
	}
	if err := service.Crawl(ctx); err != nil {
		t.Fatal(err)
	}
	repository.menus[formatDate(domain.LocalDate{Year: 2026, Month: 7, Day: 28})] = domain.NewMenu(domain.LocalDate{Year: 2026, Month: 7, Day: 28}, []string{"a", "b", "c"})
	if err := service.RefreshIfStale(ctx); err != nil {
		t.Fatal(err)
	}

	entries := logEntries(t, &output)
	want := []struct{ message, key, value string }{
		{"menu refresh crawling", "reason", "no_future_menu"},
		{"menu crawl stored", "source", "image_ocr"},
		{"menu crawl skipped", "reason", "unchanged_document"},
		{"menu refresh skipped", "reason", "future_menu_present"},
	}
	if len(entries) != len(want) {
		t.Fatalf("log entries = %v", entries)
	}
	for index, expected := range want {
		if entries[index]["msg"] != expected.message || entries[index][expected.key] != expected.value {
			t.Fatalf("log entry %d = %v, want %s %s=%s", index, entries[index], expected.message, expected.key, expected.value)
		}
	}
	if entries[1]["menus"] != float64(1) || entries[1]["validMenus"] != float64(1) {
		t.Fatalf("stored log counts = %v", entries[1])
	}
}

func TestCrawlFailureLogsSanitizedError(t *testing.T) {
	var output bytes.Buffer
	service := NewMenuService(
		newMemoryRepository(),
		crawlerFunc(func(context.Context) (string, error) { return "", errors.New("vendor unavailable") }),
		ocrFunc(func(context.Context, []byte) ([]byte, error) { return nil, nil }),
		successfulParser(domain.Menu{}),
		&memoryHashStore{},
		WithLogger(slog.New(slog.NewJSONHandler(&output, nil))),
	)
	if err := service.Crawl(context.Background()); err == nil {
		t.Fatal("Crawl succeeded")
	}
	entries := logEntries(t, &output)
	if len(entries) != 1 || entries[0]["msg"] != "menu crawl failed" || entries[0]["level"] != "WARN" ||
		!strings.Contains(entries[0]["error"].(string), "vendor unavailable") {
		t.Fatalf("log entries = %v", entries)
	}
}

func TestNotificationLogsOutcomesWithoutChangingMessages(t *testing.T) {
	for _, test := range []struct {
		name    string
		date    func() domain.LocalDate
		menu    domain.Menu
		events  EventLister
		sendErr error
		message string
		reason  string
	}{
		{name: "sent", date: fixedDate(2026, 7, 27), menu: domain.NewMenu(domain.LocalDate{Year: 2026, Month: 7, Day: 27}, []string{"a", "b", "c"}), message: "slack notification sent"},
		{name: "weekend", date: fixedDate(2026, 7, 25), message: "slack notification skipped", reason: "skipped_weekend"},
		{name: "invalid", date: fixedDate(2026, 7, 27), menu: domain.NewMenu(domain.LocalDate{Year: 2026, Month: 7, Day: 27}, []string{"a"}), message: "slack notification skipped", reason: "skipped_invalid"},
		{name: "event", date: fixedDate(2026, 12, 30), events: eventListerFunc(decemberTableEvents), message: "slack notification skipped", reason: "skipped_event"},
		{name: "failed", date: fixedDate(2026, 7, 27), menu: domain.NewMenu(domain.LocalDate{Year: 2026, Month: 7, Day: 27}, []string{"a", "b", "c"}), sendErr: errors.New("slack down"), message: "slack notification failed"},
	} {
		t.Run(test.name, func(t *testing.T) {
			var output bytes.Buffer
			sender := &recordingSlackSender{err: test.sendErr}
			service := NewNotificationService(
				menuProviderFunc(func(context.Context, domain.LocalDate) (domain.Menu, error) { return test.menu, nil }),
				sender,
				NotificationConfig{Channel: "#lunch", Username: "bot"},
				WithNotificationDateClock(test.date),
				WithNotificationCalendar(nil, test.events),
				WithNotificationLogger(slog.New(slog.NewJSONHandler(&output, nil))),
			)
			_ = service.NotifyToday(context.Background())
			if _, err := service.Notify(context.Background(), NotifyOptions{DryRun: true}); err != nil && test.sendErr == nil {
				t.Fatal(err)
			}
			entries := logEntries(t, &output)
			if len(entries) != 1 || entries[0]["msg"] != test.message {
				t.Fatalf("log entries = %v, want one %q", entries, test.message)
			}
			if test.reason != "" && entries[0]["reason"] != test.reason {
				t.Fatalf("reason = %v, want %s", entries[0]["reason"], test.reason)
			}
			if test.name == "sent" && (len(sender.messages) != 1 || sender.messages[0].Text != "7월 27일 월요일\n• a\n• b\n• c") {
				t.Fatalf("sent messages = %#v", sender.messages)
			}
		})
	}
}
