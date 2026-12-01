package crawler

import (
	"bytes"
	"context"
	"fmt"
	"io"
	"net/http"
	"os"
	"path/filepath"
	"reflect"
	"strings"
	"sync"
	"testing"
	"time"
)

func TestLegacyContractDownloadUsesEisoPDFBlockCurrentMonthAndRelativeURL(t *testing.T) {
	document := []byte("%PDF-1.7\n%\xe2\xe3\xcf\xd3\nmenu")
	var mutex sync.Mutex
	var requestURIs []string
	serverURL, httpClient := newCrawlerTLSServer(t, http.HandlerFunc(func(writer http.ResponseWriter, request *http.Request) {
		if request.Method != http.MethodGet {
			t.Errorf("method = %q, want GET", request.Method)
		}
		if got := request.Header.Get("User-Agent"); got != "foodbox/1.0" {
			t.Errorf("User-Agent = %q", got)
		}
		mutex.Lock()
		requestURIs = append(requestURIs, request.URL.RequestURI())
		mutex.Unlock()

		switch request.URL.RequestURI() {
		case "/index.php?page=menu":
			_, _ = io.WriteString(writer, `<div class="month-switch"><h2>2026년 <strong>12월</strong> 식단표</h2></div>
				<div class="meal-document" data-pdf-url="/meal-file.php?month=2026-12&amp;id=unflagged.pdf"></div>
				<a href="/meal-file.php?month=2026-12&amp;id=link.pdf">download</a>
				<div class="meal-document meal-document-pdf " data-pdf-menu data-pdf-url="meal-file.php?month=2026-12&amp;id=10e342e239c42a0cf4b90e47b56a2090.pdf" data-pdf-title="2026년 12월 식단표">
				  <img src="/menu-preview.jpg">
				</div>`)
		case "/meal-file.php?month=2026-12&id=10e342e239c42a0cf4b90e47b56a2090.pdf":
			writer.Header().Set("Content-Type", "application/pdf")
			_, _ = writer.Write(document)
		default:
			http.Error(writer, "unexpected path", http.StatusNotFound)
		}
	}))

	client, err := NewClient(serverURL+"/index.php?page=menu", WithHTTPClient(httpClient), withClock(func() time.Time {
		return time.Date(2026, time.November, 30, 15, 0, 0, 0, time.UTC)
	}))
	if err != nil {
		t.Fatal(err)
	}
	path, err := client.Download(context.Background())
	if err != nil {
		t.Fatal(err)
	}
	defer os.Remove(path)
	downloaded, err := os.ReadFile(path)
	if err != nil {
		t.Fatal(err)
	}
	if !bytes.Equal(downloaded, document) {
		t.Fatalf("downloaded = %v", downloaded)
	}
	mutex.Lock()
	gotURIs := append([]string(nil), requestURIs...)
	mutex.Unlock()
	wantURIs := []string{
		"/index.php?page=menu",
		"/meal-file.php?month=2026-12&id=10e342e239c42a0cf4b90e47b56a2090.pdf",
	}
	if !reflect.DeepEqual(gotURIs, wantURIs) {
		t.Fatalf("request URIs = %#v, want %#v", gotURIs, wantURIs)
	}
}

func TestLegacyContractDownloadUsesSeoulMonthBoundary(t *testing.T) {
	tests := []struct {
		name  string
		now   time.Time
		month string
	}{
		{name: "last Seoul second of November", now: time.Date(2026, time.November, 30, 14, 59, 59, 0, time.UTC), month: "2026-11"},
		{name: "first Seoul second of December", now: time.Date(2026, time.November, 30, 15, 0, 0, 0, time.UTC), month: "2026-12"},
	}
	for _, test := range tests {
		t.Run(test.name, func(t *testing.T) {
			serverURL, httpClient := newCrawlerTLSServer(t, http.HandlerFunc(func(writer http.ResponseWriter, request *http.Request) {
				if request.URL.Path == "/menu" {
					_, _ = fmt.Fprintf(writer, `<div data-pdf-menu data-pdf-url="/meal-file.php?month=%s&amp;id=a.pdf"></div>`, test.month)
					return
				}
				_, _ = io.WriteString(writer, "%PDF-1.4")
			}))
			client, err := NewClient(serverURL+"/menu", WithHTTPClient(httpClient), withClock(func() time.Time {
				return test.now
			}))
			if err != nil {
				t.Fatal(err)
			}
			path, err := client.Download(context.Background())
			if err != nil {
				t.Fatal(err)
			}
			_ = os.Remove(path)
		})
	}
}

func TestLegacyContractCrawlerDefaultHTTPClientHasBoundedTimeout(t *testing.T) {
	client, err := NewClient("https://eisodosirak.example.test/list")
	if err != nil {
		t.Fatal(err)
	}
	httpClient, ok := client.httpClient.(*http.Client)
	if !ok {
		t.Fatalf("default HTTP client type = %T", client.httpClient)
	}
	if defaultTimeout != 15*time.Second {
		t.Fatalf("contract timeout constant = %s", defaultTimeout)
	}
	if httpClient.Timeout != defaultTimeout {
		t.Fatalf("timeout = %s", httpClient.Timeout)
	}
}

func TestLegacyContractDownloadRejectsEveryNon2xxStage(t *testing.T) {
	tests := []struct {
		name       string
		failedPath string
		status     int
	}{
		{name: "menu page", failedPath: "/index.php", status: http.StatusServiceUnavailable},
		{name: "PDF", failedPath: "/meal-file.php", status: http.StatusNotFound},
		{name: "PDF gateway", failedPath: "/meal-file.php", status: http.StatusBadGateway},
	}
	for _, test := range tests {
		t.Run(test.name, func(t *testing.T) {
			serverURL, httpClient := newCrawlerTLSServer(t, http.HandlerFunc(func(writer http.ResponseWriter, request *http.Request) {
				if request.URL.Path == test.failedPath {
					writer.WriteHeader(test.status)
					return
				}
				switch request.URL.Path {
				case "/index.php":
					_, _ = io.WriteString(writer, `<div data-pdf-menu data-pdf-url="/meal-file.php?month=2026-12&amp;id=a.pdf"></div>`)
				case "/meal-file.php":
					_, _ = io.WriteString(writer, "%PDF-1.7")
				}
			}))

			client, err := NewClient(serverURL+"/index.php?page=menu", WithHTTPClient(httpClient), withClock(func() time.Time {
				return time.Date(2026, time.December, 1, 0, 0, 0, 0, koreaLocation)
			}))
			if err != nil {
				t.Fatal(err)
			}
			path, err := client.Download(context.Background())
			if err == nil || path != "" || !strings.Contains(err.Error(), fmt.Sprintf("HTTP %d", test.status)) {
				t.Fatalf("path = %q, error = %v", path, err)
			}
		})
	}
}

func TestLegacyContractOversizedStreamRemovesTemporaryDownload(t *testing.T) {
	temporaryDirectory := t.TempDir()
	t.Setenv("TMPDIR", temporaryDirectory)

	serverURL, httpClient := newCrawlerTLSServer(t, http.HandlerFunc(func(writer http.ResponseWriter, request *http.Request) {
		switch request.URL.Path {
		case "/menu":
			_, _ = io.WriteString(writer, `<div data-pdf-menu data-pdf-url="/meal-file.php?month=2026-12&amp;id=a.pdf"></div>`)
		case "/meal-file.php":
			writer.(http.Flusher).Flush()
			_, _ = io.WriteString(writer, "%PDF-1.7 and more")
		}
	}))

	client, err := NewClient(serverURL+"/menu",
		WithHTTPClient(httpClient),
		withClock(func() time.Time { return time.Date(2026, time.December, 1, 0, 0, 0, 0, koreaLocation) }),
		WithLimits(1024, 8),
	)
	if err != nil {
		t.Fatal(err)
	}
	path, err := client.Download(context.Background())
	if err == nil || path != "" || !strings.Contains(err.Error(), "exceeds 8 bytes") {
		t.Fatalf("path = %q, error = %v", path, err)
	}
	remaining, err := filepath.Glob(filepath.Join(temporaryDirectory, "foodbox-menu-*"))
	if err != nil {
		t.Fatal(err)
	}
	if len(remaining) != 0 {
		t.Fatalf("temporary files were not removed: %v", remaining)
	}
}
