package crawler

import (
	"context"
	"fmt"
	"net"
	"net/http"
	"net/http/httptest"
	"os"
	"path/filepath"
	"strings"
	"sync/atomic"
	"testing"
	"time"
)

func newCrawlerTLSServer(t *testing.T, handler http.Handler) (string, *http.Client) {
	t.Helper()
	server := httptest.NewTLSServer(handler)
	t.Cleanup(server.Close)

	_, port, err := net.SplitHostPort(server.Listener.Addr().String())
	if err != nil {
		t.Fatal(err)
	}
	host := net.JoinHostPort("example.com", port)
	transport := server.Client().Transport.(*http.Transport).Clone()
	dialer := &net.Dialer{}
	transport.DialContext = func(ctx context.Context, network, address string) (net.Conn, error) {
		if address != host {
			return nil, fmt.Errorf("unexpected test address %q", address)
		}
		return dialer.DialContext(ctx, network, server.Listener.Addr().String())
	}
	return "https://" + host, &http.Client{Transport: transport}
}

const testPDF = "%PDF-1.7\nmenu"

func menuPageHTML(pdfURL, title string) string {
	return fmt.Sprintf(`<div class="month-switch"><h2>2026년 <strong>12월</strong> 식단표</h2></div>
<div class="meal-document meal-document-pdf " data-pdf-menu data-pdf-url="%s" data-pdf-title="%s"></div>`, pdfURL, title)
}

func decemberClock() time.Time {
	return time.Date(2026, time.December, 1, 9, 0, 0, 0, koreaLocation)
}

func TestDownloadFindsCurrentMonthPDFAndResolvesRelativeURL(t *testing.T) {
	serverURL, httpClient := newCrawlerTLSServer(t, http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		switch r.URL.RequestURI() {
		case "/index.php?page=menu":
			_, _ = fmt.Fprint(w, menuPageHTML("meal-file.php?month=2026-12&amp;id=abc.pdf", "2026년 12월 식단표"))
		case "/meal-file.php?month=2026-12&id=abc.pdf":
			w.Header().Set("Content-Type", "application/pdf")
			_, _ = fmt.Fprint(w, testPDF)
		default:
			http.NotFound(w, r)
		}
	}))

	client, err := NewClient(serverURL+"/index.php?page=menu", WithHTTPClient(httpClient), withClock(decemberClock))
	if err != nil {
		t.Fatal(err)
	}
	path, err := client.Download(context.Background())
	if err != nil {
		t.Fatal(err)
	}
	defer os.Remove(path)
	got, err := os.ReadFile(path)
	if err != nil {
		t.Fatal(err)
	}
	if string(got) != testPDF {
		t.Fatalf("downloaded %q", got)
	}
	if !strings.HasSuffix(path, ".pdf") {
		t.Fatalf("temporary path %q does not use a PDF extension", path)
	}
}

func TestDownloadRejectsOversizedPDFAndRemovesTemporaryFile(t *testing.T) {
	serverURL, httpClient := newCrawlerTLSServer(t, http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		switch r.URL.Path {
		case "/menu":
			_, _ = fmt.Fprint(w, menuPageHTML("/meal-file.php?month=2026-12&amp;id=a.pdf", ""))
		case "/meal-file.php":
			_, _ = fmt.Fprint(w, "%PDF-1234")
		}
	}))

	client, _ := NewClient(serverURL+"/menu",
		WithHTTPClient(httpClient),
		withClock(decemberClock),
		WithLimits(1024, 8),
	)
	path, err := client.Download(context.Background())
	if err == nil || !strings.Contains(err.Error(), "exceeds") {
		t.Fatalf("path = %q, error = %v", path, err)
	}
	if path != "" {
		t.Fatalf("failed download exposed temporary path %q", path)
	}
}

func TestDownloadRejectsOversizedHTML(t *testing.T) {
	serverURL, httpClient := newCrawlerTLSServer(t, http.HandlerFunc(func(w http.ResponseWriter, _ *http.Request) {
		_, _ = fmt.Fprint(w, strings.Repeat("x", 5))
	}))

	client, _ := NewClient(serverURL, WithHTTPClient(httpClient), WithLimits(4, 1024))
	if _, err := client.Download(context.Background()); err == nil {
		t.Fatal("expected HTML size error")
	}
}

func TestDownloadRequiresCurrentMonthPDF(t *testing.T) {
	tests := []struct {
		name  string
		page  string
		error string
	}{
		{name: "previous month URL", page: menuPageHTML("/meal-file.php?month=2026-11&amp;id=a.pdf", ""), error: "menu PDF not found for 2026-12"},
		{name: "next month URL", page: menuPageHTML("/meal-file.php?month=2027-01&amp;id=a.pdf", "2027년 1월 식단표"), error: "menu PDF not found for 2026-12"},
		{name: "missing month", page: menuPageHTML("/meal-file.php?id=a.pdf", "2026년 12월 식단표"), error: "menu PDF not found for 2026-12"},
		{name: "title mismatch", page: menuPageHTML("/meal-file.php?month=2026-12&amp;id=a.pdf", "2026년 11월 식단표"), error: "title does not match 2026-12"},
		{name: "missing block", page: `<div class="meal-document" data-pdf-url="/meal-file.php?month=2026-12"></div>`, error: "does not contain a PDF menu"},
		{name: "missing URL", page: `<div data-pdf-menu></div>`, error: "does not contain a PDF menu"},
		{name: "duplicate block", page: menuPageHTML("/meal-file.php?month=2026-12&amp;id=a.pdf", "") + menuPageHTML("/meal-file.php?month=2026-12&amp;id=b.pdf", ""), error: "contains 2 PDF menus"},
		{name: "unexpected path", page: menuPageHTML("/files/menu.pdf?month=2026-12", ""), error: "unexpected path"},
		{name: "empty URL", page: menuPageHTML("", ""), error: "unexpected path"},
	}
	for _, test := range tests {
		t.Run(test.name, func(t *testing.T) {
			var documentRequests atomic.Int32
			serverURL, httpClient := newCrawlerTLSServer(t, http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
				if r.URL.Path != "/menu" {
					documentRequests.Add(1)
				}
				_, _ = fmt.Fprint(w, test.page)
			}))

			client, _ := NewClient(serverURL+"/menu", WithHTTPClient(httpClient), withClock(decemberClock))
			path, err := client.Download(context.Background())
			if err == nil || path != "" || !strings.Contains(err.Error(), test.error) {
				t.Fatalf("path = %q, error = %v, want %q", path, err, test.error)
			}
			if got := documentRequests.Load(); got != 0 {
				t.Fatalf("document requests = %d, want 0", got)
			}
		})
	}
}

func TestDownloadRejectsNonPDFBody(t *testing.T) {
	for _, body := range []string{"", "%PDF", "<html>not found</html>", "\xff\xd8\xff\xe0jpeg"} {
		t.Run(fmt.Sprintf("%q", body), func(t *testing.T) {
			temporaryDirectory := t.TempDir()
			t.Setenv("TMPDIR", temporaryDirectory)
			serverURL, httpClient := newCrawlerTLSServer(t, http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
				if r.URL.Path == "/menu" {
					_, _ = fmt.Fprint(w, menuPageHTML("/meal-file.php?month=2026-12&amp;id=a.pdf", ""))
					return
				}
				_, _ = fmt.Fprint(w, body)
			}))
			client, _ := NewClient(serverURL+"/menu", WithHTTPClient(httpClient), withClock(decemberClock))
			path, err := client.Download(context.Background())
			if err == nil || path != "" || !strings.Contains(err.Error(), "not a PDF") {
				t.Fatalf("path = %q, error = %v", path, err)
			}
			remaining, _ := filepath.Glob(filepath.Join(temporaryDirectory, "foodbox-menu-*"))
			if len(remaining) != 0 {
				t.Fatalf("temporary files were not removed: %v", remaining)
			}
		})
	}
}

func TestMenuPageURLIsAcceptedByNewClient(t *testing.T) {
	client, err := NewClient(MenuPageURL)
	if err != nil {
		t.Fatal(err)
	}
	if got := client.pageURL.String(); got != "https://eisodosirak.gabia.io/index.php?page=menu" {
		t.Fatalf("page URL = %q", got)
	}
}

func TestNewClientRequiresSecurePublicCredentialFreeOrigin(t *testing.T) {
	tests := []string{
		"https://:443/list",
		"http://vendor.example.test/list",
		"ftp://vendor.example.test/list",
		"https://user:secret@vendor.example.test/list",
		"https://localhost/list",
		"https://service.localhost/list",
		"https://0.0.0.1/list",
		"https://127.0.0.1/list",
		"https://169.254.10.20/list",
		"https://10.0.0.1/list",
		"https://100.64.0.1/list",
		"https://198.18.0.1/list",
		"https://[fe80::1]/list",
		"https://[64:ff9b::a9fe:a9fe]/list",
		"https://[2002:a9fe:a9fe::1]/list",
		"https://[fec0::1]/list",
	}
	for _, target := range tests {
		t.Run(target, func(t *testing.T) {
			if _, err := NewClient(target); err == nil {
				t.Fatalf("NewClient(%q) succeeded", target)
			} else if strings.Contains(err.Error(), "secret") {
				t.Fatalf("error leaked URL credentials: %v", err)
			}
		})
	}
}

func TestResolvePublicAddressesRejectsPrivateAndMixedDNSAnswers(t *testing.T) {
	tests := []struct {
		name      string
		addresses []net.IPAddr
		wantError bool
	}{
		{
			name:      "public only",
			addresses: []net.IPAddr{{IP: net.ParseIP("93.184.216.34")}},
		},
		{
			name:      "loopback",
			addresses: []net.IPAddr{{IP: net.ParseIP("127.0.0.1")}},
			wantError: true,
		},
		{
			name:      "IPv4 this network",
			addresses: []net.IPAddr{{IP: net.ParseIP("0.0.0.1")}},
			wantError: true,
		},
		{
			name: "mixed public and private",
			addresses: []net.IPAddr{
				{IP: net.ParseIP("93.184.216.34")},
				{IP: net.ParseIP("169.254.169.254")},
			},
			wantError: true,
		},
		{
			name:      "IPv6 unique local",
			addresses: []net.IPAddr{{IP: net.ParseIP("fd00::1")}},
			wantError: true,
		},
		{
			name:      "carrier-grade NAT",
			addresses: []net.IPAddr{{IP: net.ParseIP("100.64.0.1")}},
			wantError: true,
		},
		{
			name:      "benchmark network",
			addresses: []net.IPAddr{{IP: net.ParseIP("198.18.0.1")}},
			wantError: true,
		},
		{
			name:      "NAT64 metadata mapping",
			addresses: []net.IPAddr{{IP: net.ParseIP("64:ff9b::a9fe:a9fe")}},
			wantError: true,
		},
		{
			name:      "6to4 metadata mapping",
			addresses: []net.IPAddr{{IP: net.ParseIP("2002:a9fe:a9fe::1")}},
			wantError: true,
		},
		{
			name:      "deprecated IPv6 site local",
			addresses: []net.IPAddr{{IP: net.ParseIP("fec0::1")}},
			wantError: true,
		},
		{
			name:      "empty address",
			addresses: []net.IPAddr{{}},
			wantError: true,
		},
	}

	for _, test := range tests {
		t.Run(test.name, func(t *testing.T) {
			resolver := staticResolver{addresses: test.addresses}
			addresses, err := resolvePublicAddresses(context.Background(), resolver, "vendor.example.test")
			if test.wantError {
				if err == nil {
					t.Fatalf("addresses = %v, want rejection", addresses)
				}
				return
			}
			if err != nil {
				t.Fatal(err)
			}
			if len(addresses) != len(test.addresses) {
				t.Fatalf("addresses = %v, want %v", addresses, test.addresses)
			}
		})
	}
}

func TestDefaultClientDisablesProxyAndUsesPublicDestinationDialer(t *testing.T) {
	client, err := NewClient("https://vendor.example.test/list")
	if err != nil {
		t.Fatal(err)
	}
	httpClient, ok := client.httpClient.(*http.Client)
	if !ok {
		t.Fatalf("HTTP client type = %T", client.httpClient)
	}
	transport, ok := httpClient.Transport.(*http.Transport)
	if !ok {
		t.Fatalf("transport type = %T", httpClient.Transport)
	}
	if transport.Proxy != nil {
		t.Fatal("default crawler transport must not delegate target resolution to a proxy")
	}
	if transport.DialContext == nil {
		t.Fatal("default crawler transport must validate resolved destination addresses")
	}
}

func TestResolveURLAllowsOnlySameHTTPSOrigin(t *testing.T) {
	client, err := NewClient("https://vendor.example.test/index.php?page=menu")
	if err != nil {
		t.Fatal(err)
	}

	allowed := []string{
		"meal-file.php?month=2026-12&id=a.pdf",
		"/meal-file.php?month=2026-12",
		"https://vendor.example.test/meal-file.php",
		"//vendor.example.test/meal-file.php",
	}
	for _, reference := range allowed {
		t.Run("allow_"+reference, func(t *testing.T) {
			if _, err := client.resolveURL(client.pageURL, reference); err != nil {
				t.Fatalf("resolveURL(%q): %v", reference, err)
			}
		})
	}

	rejected := []string{
		"https://other.example.test/menu.jpg?token=sensitive-value",
		"//other.example.test/menu.jpg?token=sensitive-value",
		"http://vendor.example.test/menu.jpg?token=sensitive-value",
		"https://vendor.example.test:444/menu.jpg?token=sensitive-value",
		"https://user:sensitive-value@vendor.example.test/menu.jpg",
		"file:///etc/passwd",
	}
	for _, reference := range rejected {
		t.Run("reject_"+reference, func(t *testing.T) {
			_, err := client.resolveURL(client.pageURL, reference)
			if err == nil {
				t.Fatalf("resolveURL(%q) succeeded", reference)
			}
			if strings.Contains(err.Error(), "sensitive-value") {
				t.Fatalf("error leaked page-controlled URL: %v", err)
			}
		})
	}
}

func TestDownloadAllowsSameOriginRedirect(t *testing.T) {
	serverURL, httpClient := newCrawlerTLSServer(t, http.HandlerFunc(func(writer http.ResponseWriter, request *http.Request) {
		switch request.URL.Path {
		case "/menu":
			http.Redirect(writer, request, "/actual-menu", http.StatusFound)
		case "/actual-menu":
			_, _ = fmt.Fprint(writer, menuPageHTML("/meal-file.php?month=2026-12&amp;id=a.pdf", ""))
		case "/meal-file.php":
			http.Redirect(writer, request, "/files/a.pdf", http.StatusFound)
		case "/files/a.pdf":
			_, _ = fmt.Fprint(writer, testPDF)
		default:
			http.NotFound(writer, request)
		}
	}))
	client, err := NewClient(serverURL+"/menu", WithHTTPClient(httpClient), withClock(decemberClock))
	if err != nil {
		t.Fatal(err)
	}
	path, err := client.Download(context.Background())
	if err != nil {
		t.Fatal(err)
	}
	defer os.Remove(path)
	got, err := os.ReadFile(path)
	if err != nil {
		t.Fatal(err)
	}
	if string(got) != testPDF {
		t.Fatalf("download = %q", got)
	}
}

func TestDownloadRejectsCrossOriginPDFRedirect(t *testing.T) {
	serverURL, httpClient := newCrawlerTLSServer(t, http.HandlerFunc(func(writer http.ResponseWriter, request *http.Request) {
		if request.URL.Path == "/menu" {
			_, _ = fmt.Fprint(writer, menuPageHTML("/meal-file.php?month=2026-12&amp;id=a.pdf", ""))
			return
		}
		writer.Header().Set("Location", "https://cdn.example.test/a.pdf?token=sensitive-value")
		writer.WriteHeader(http.StatusFound)
	}))
	client, err := NewClient(serverURL+"/menu", WithHTTPClient(httpClient), withClock(decemberClock))
	if err != nil {
		t.Fatal(err)
	}
	path, err := client.Download(context.Background())
	if err == nil || path != "" {
		t.Fatalf("path = %q, error = %v", path, err)
	}
	if strings.Contains(err.Error(), "cdn.example.test") || strings.Contains(err.Error(), "sensitive-value") {
		t.Fatalf("error leaked redirect target: %v", err)
	}
}

func TestDownloadRejectsCrossOriginPDFURLBeforeRequest(t *testing.T) {
	var requests atomic.Int32
	serverURL, httpClient := newCrawlerTLSServer(t, http.HandlerFunc(func(writer http.ResponseWriter, request *http.Request) {
		requests.Add(1)
		_, _ = fmt.Fprint(writer, menuPageHTML("https://other.example.test/meal-file.php?month=2026-12&amp;token=sensitive-value", ""))
	}))
	client, err := NewClient(serverURL+"/menu", WithHTTPClient(httpClient), withClock(decemberClock))
	if err != nil {
		t.Fatal(err)
	}
	_, err = client.Download(context.Background())
	if err == nil || strings.Contains(err.Error(), "sensitive-value") || strings.Contains(err.Error(), "other.example.test") {
		t.Fatalf("error = %v", err)
	}
	if got := requests.Load(); got != 1 {
		t.Fatalf("requests = %d, want only the menu page", got)
	}
}

func TestDownloadRejectsCrossOriginRedirectBeforeRequest(t *testing.T) {
	serverURL, httpClient := newCrawlerTLSServer(t, http.HandlerFunc(func(writer http.ResponseWriter, request *http.Request) {
		writer.Header().Set("Location", "https://internal.example.test/private?token=sensitive-value")
		writer.WriteHeader(http.StatusFound)
	}))
	client, err := NewClient(serverURL+"/list", WithHTTPClient(httpClient))
	if err != nil {
		t.Fatal(err)
	}
	_, err = client.Download(context.Background())
	if err == nil {
		t.Fatal("expected cross-origin redirect rejection")
	}
	if strings.Contains(err.Error(), "internal.example.test") || strings.Contains(err.Error(), "sensitive-value") {
		t.Fatalf("error leaked redirect target: %v", err)
	}
}

type staticResolver struct {
	addresses []net.IPAddr
	err       error
}

func (resolver staticResolver) LookupIPAddr(context.Context, string) ([]net.IPAddr, error) {
	return resolver.addresses, resolver.err
}
