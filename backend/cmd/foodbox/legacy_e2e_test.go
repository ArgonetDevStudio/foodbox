package main

import (
	"bytes"
	"context"
	"crypto/md5"
	"crypto/tls"
	"encoding/base64"
	"encoding/json"
	"fmt"
	"io"
	"log/slog"
	"net"
	"net/http"
	"net/http/httptest"
	"os"
	"os/exec"
	"path/filepath"
	"strconv"
	"strings"
	"sync/atomic"
	"testing"
	"time"

	"github.com/LooLookProject/foodbox/backend/internal/clova"
	"github.com/LooLookProject/foodbox/backend/internal/crawler"
	"github.com/LooLookProject/foodbox/backend/internal/domain"
	"github.com/LooLookProject/foodbox/backend/internal/httpapi"
	"github.com/LooLookProject/foodbox/backend/internal/ocr"
	"github.com/LooLookProject/foodbox/backend/internal/pdfmenu"
	"github.com/LooLookProject/foodbox/backend/internal/service"
	"github.com/LooLookProject/foodbox/backend/internal/slack"
	"github.com/LooLookProject/foodbox/backend/internal/store"
)

const acceptanceAdminToken = "acceptance-admin-token"

type acceptanceGoldenMenu struct {
	Date  string   `json:"date"`
	Menus []string `json:"menus"`
	Valid bool     `json:"valid"`
}

type acceptanceDiskMenu struct {
	Date  [3]int   `json:"date"`
	Menus []string `json:"menus"`
	Valid bool     `json:"valid"`
}

type acceptanceAPIMenu struct {
	Date      string   `json:"date"`
	Menus     []string `json:"menus"`
	IsValid   bool     `json:"isValid"`
	LunchPlan *string  `json:"lunchPlan"`
}

type acceptanceEnvelope struct {
	Status int                 `json:"status"`
	Error  any                 `json:"error"`
	Data   []acceptanceAPIMenu `json:"data"`
}

type acceptanceClovaRequest struct {
	Method      string
	Path        string
	Secret      string
	ContentType string
	ImageFormat string
	ImageIsPNG  bool
	DecodeError error
}

type acceptanceSlackRequest struct {
	Method      string
	Path        string
	ContentType string
	Body        []byte
}

type acceptanceDependencies struct {
	crawler *crawler.Client
	clova   *clova.Client
	slack   *slack.Client
}

// requireAcceptancePoppler skips only outside CI, where poppler-utils is
// installed so the PDF pipeline is always exercised.
func requireAcceptancePoppler(t *testing.T) {
	t.Helper()
	for _, name := range []string{"pdftotext", "pdftoppm"} {
		if _, err := exec.LookPath(name); err != nil {
			if os.Getenv("CI") != "" {
				t.Fatalf("%s is required in CI: %v", name, err)
			}
			t.Skipf("%s is not installed", name)
		}
	}
}

func TestLegacyMigrationAcceptanceLifecycle(t *testing.T) {
	requireAcceptancePoppler(t)
	fixtureDirectory := filepath.Join("..", "..", "internal", "pdfmenu", "testdata")
	document := acceptanceReadFile(t, filepath.Join(fixtureDirectory, "eiso_202612.pdf"))
	documentWithoutText := acceptanceReadFile(t, filepath.Join(fixtureDirectory, "blank.pdf"))
	var golden []acceptanceGoldenMenu
	acceptanceDecodeJSON(t, acceptanceReadFile(t, filepath.Join(fixtureDirectory, "eiso_202612.golden.json")), &golden)

	dataDirectory := t.TempDir()
	legacyDatabase := []byte(`[{"date":[2026,5,1],"menus":["legacy soup","legacy main","legacy side"],"valid":true}]`)
	acceptanceWriteFile(t, filepath.Join(dataDirectory, "db.json"), legacyDatabase)
	staticDirectory := t.TempDir()
	acceptanceWriteFile(t, filepath.Join(staticDirectory, "index.html"), []byte("<!doctype html><title>foodbox acceptance</title>"))

	var serveDocumentWithoutText atomic.Bool
	var vendorRequests atomic.Int32
	vendor := httptest.NewTLSServer(http.HandlerFunc(func(response http.ResponseWriter, request *http.Request) {
		vendorRequests.Add(1)
		month := time.Now().In(time.FixedZone("Asia/Seoul", 9*60*60)).Format("2006-01")
		switch request.URL.RequestURI() {
		case "/index.php?page=menu":
			_, _ = fmt.Fprintf(response, `<div class="month-switch"><h2>식단표</h2></div>
<div class="meal-document meal-document-pdf " data-pdf-menu data-pdf-url="meal-file.php?month=%s&amp;id=acceptance.pdf"></div>`, month)
		case "/meal-file.php?month=" + month + "&id=acceptance.pdf":
			response.Header().Set("Content-Type", "application/pdf")
			if serveDocumentWithoutText.Load() {
				_, _ = response.Write(documentWithoutText)
				return
			}
			_, _ = response.Write(document)
		default:
			http.NotFound(response, request)
		}
	}))
	t.Cleanup(vendor.Close)

	clovaRequests := make(chan acceptanceClovaRequest, 4)
	var clovaCalls atomic.Int32
	clovaServer := httptest.NewTLSServer(http.HandlerFunc(func(response http.ResponseWriter, request *http.Request) {
		clovaCalls.Add(1)
		event := acceptanceDecodeClovaRequest(request)
		clovaRequests <- event
		http.Error(response, "mock OCR failure", http.StatusServiceUnavailable)
	}))
	t.Cleanup(clovaServer.Close)

	slackRequests := make(chan acceptanceSlackRequest, 2)
	slackServer := httptest.NewTLSServer(http.HandlerFunc(func(response http.ResponseWriter, request *http.Request) {
		body, _ := io.ReadAll(request.Body)
		slackRequests <- acceptanceSlackRequest{
			Method:      request.Method,
			Path:        request.URL.Path,
			ContentType: request.Header.Get("Content-Type"),
			Body:        body,
		}
		_, _ = io.WriteString(response, "ok")
	}))
	t.Cleanup(slackServer.Close)

	crawlClient, err := crawler.NewClient(
		"https://vendor.example.test/index.php?page=menu",
		crawler.WithHTTPClient(acceptanceHTTPSClient(vendor)),
	)
	if err != nil {
		t.Fatalf("create crawler: %v", err)
	}
	clovaClient, err := clova.NewClient(
		clovaServer.URL+"/invoke",
		"acceptance-clova-secret",
		clova.WithHTTPClient(clovaServer.Client()),
	)
	if err != nil {
		t.Fatalf("create Clova client: %v", err)
	}
	slackClient, err := slack.NewClient(
		slackServer.URL+"/services",
		"T000/B000/acceptance-secret",
		slack.WithHTTPClient(slackServer.Client()),
	)
	if err != nil {
		t.Fatalf("create Slack client: %v", err)
	}
	dependencies := acceptanceDependencies{crawler: crawlClient, clova: clovaClient, slack: slackClient}
	fixedDate := domain.LocalDate{Year: 2026, Month: 12, Day: 17}

	application := acceptanceStartApplication(t, dataDirectory, staticDirectory, fixedDate, dependencies)

	response := acceptanceRequest(t, application.URL, http.MethodGet, "/healthz", "")
	acceptanceAssertResponse(t, response, http.StatusOK, `{"status":200,"error":null,"data":{"ready":true,"version":"dev"}}`+"\n")

	response = acceptanceRequest(t, application.URL, http.MethodGet, "/api/menu", "")
	acceptanceAssertResponse(t, response, http.StatusOK, `{"status":200,"error":null,"data":[{"date":"2026-05-01","menus":["legacy soup","legacy main","legacy side"],"isValid":true,"lunchPlan":null}]}`+"\n")

	response = acceptanceRequest(t, application.URL, http.MethodGet, "/calendar", "")
	acceptanceAssertResponse(t, response, http.StatusOK, "<!doctype html><title>foodbox acceptance</title>")

	response = acceptanceRequest(t, application.URL, http.MethodPost, "/api/crawl", acceptanceAdminToken)
	acceptanceAssertResponse(t, response, http.StatusOK, `{"status":200,"error":null,"data":"ok"}`+"\n")
	if got := vendorRequests.Load(); got != 2 {
		t.Fatalf("vendor requests after crawl = %d, want 2", got)
	}
	if got := clovaCalls.Load(); got != 0 {
		t.Fatalf("Clova calls after text-layer crawl = %d, want 0", got)
	}

	expectedDisk, expectedAPI := acceptanceExpectedMenus(t, golden)
	actualDisk := acceptanceReadFile(t, filepath.Join(dataDirectory, "db.json"))
	if !bytes.Equal(actualDisk, expectedDisk) {
		t.Fatalf("database differs from legacy format\ngot:  %s\nwant: %s", actualDisk, expectedDisk)
	}

	response = acceptanceRequest(t, application.URL, http.MethodGet, "/api/menu", "")
	acceptanceAssertResponse(t, response, http.StatusOK, string(expectedAPI))

	response = acceptanceRequest(t, application.URL, http.MethodGet, "/api/menu/today", "")
	acceptanceAssertResponse(t, response, http.StatusOK, `{"status":200,"error":null,"data":{"date":"2026-12-17","menus":["미역국","제육볶음","도토리묵/양념장","도라지초무침","맛살볶음","오복지무침","꼬마김치"],"isValid":true,"lunchPlan":null}}`+"\n")

	response = acceptanceRequest(t, application.URL, http.MethodPost, "/api/slack/notify", acceptanceAdminToken)
	acceptanceAssertResponse(t, response, http.StatusOK, `{"status":200,"error":null,"data":true}`+"\n")
	slackRequest := acceptanceReceive(t, slackRequests, "Slack request")
	wantSlackBody := []byte(`{"channel":"#lunch","username":"점심봇","text":"\u003c2026-12-17 목요일\u003e 아르고넷 점심 메뉴\n• 미역국\n• 제육볶음\n• 도토리묵/양념장\n• 도라지초무침\n• 맛살볶음\n• 오복지무침\n• 꼬마김치","icon_emoji":":bento:"}`)
	if slackRequest.Method != http.MethodPost || slackRequest.Path != "/services/T000/B000/acceptance-secret" ||
		slackRequest.ContentType != "application/json" || !bytes.Equal(slackRequest.Body, wantSlackBody) {
		t.Fatalf("unexpected Slack request: method=%s path=%s content-type=%s\ngot:  %s\nwant: %s", slackRequest.Method, slackRequest.Path, slackRequest.ContentType, slackRequest.Body, wantSlackBody)
	}

	metadataPath := filepath.Join(dataDirectory, "metadata.json")
	documentHash := fmt.Sprintf("%x", md5.Sum(document))
	wantMetadata := []byte("{\n  \"lastImageHash\": \"" + documentHash + "\"\n}\n")
	if actual := acceptanceReadFile(t, metadataPath); !bytes.Equal(actual, wantMetadata) {
		t.Fatalf("metadata after crawl = %s, want %s", actual, wantMetadata)
	}

	application.Close()
	restarted := acceptanceStartApplication(t, dataDirectory, staticDirectory, fixedDate, dependencies)
	t.Cleanup(restarted.Close)

	response = acceptanceRequest(t, restarted.URL, http.MethodGet, "/healthz", "")
	acceptanceAssertResponse(t, response, http.StatusOK, `{"status":200,"error":null,"data":{"ready":true,"version":"dev"}}`+"\n")
	response = acceptanceRequest(t, restarted.URL, http.MethodGet, "/api/menu", "")
	acceptanceAssertResponse(t, response, http.StatusOK, string(expectedAPI))

	clovaCallsBeforeDuplicate := clovaCalls.Load()
	vendorRequestsBeforeDuplicate := vendorRequests.Load()
	response = acceptanceRequest(t, restarted.URL, http.MethodPost, "/api/crawl", acceptanceAdminToken)
	acceptanceAssertResponse(t, response, http.StatusOK, `{"status":200,"error":null,"data":"ok"}`+"\n")
	if got := clovaCalls.Load(); got != clovaCallsBeforeDuplicate {
		t.Fatalf("Clova calls after restart duplicate = %d, want %d", got, clovaCallsBeforeDuplicate)
	}
	if got := vendorRequests.Load(); got != vendorRequestsBeforeDuplicate+2 {
		t.Fatalf("vendor requests after restart duplicate = %d, want %d", got, vendorRequestsBeforeDuplicate+2)
	}
	if actual := acceptanceReadFile(t, filepath.Join(dataDirectory, "db.json")); !bytes.Equal(actual, expectedDisk) {
		t.Fatal("duplicate crawl after restart changed the database")
	}

	databaseBeforeFailure := acceptanceReadFile(t, filepath.Join(dataDirectory, "db.json"))
	metadataBeforeFailure := acceptanceReadFile(t, metadataPath)
	serveDocumentWithoutText.Store(true)
	response = acceptanceRequest(t, restarted.URL, http.MethodPost, "/api/crawl", acceptanceAdminToken)
	acceptanceAssertResponse(t, response, http.StatusInternalServerError, `{"status":500,"error":{"errorCode":"INTERNAL_SERVER_ERROR","message":"internal server error"},"data":null}`+"\n")
	failedClovaRequest := acceptanceReceive(t, clovaRequests, "failed Clova request")
	if failedClovaRequest.DecodeError != nil {
		t.Fatalf("decode failed Clova request: %v", failedClovaRequest.DecodeError)
	}
	if failedClovaRequest.Method != http.MethodPost || failedClovaRequest.Path != "/invoke" ||
		failedClovaRequest.Secret != "acceptance-clova-secret" || failedClovaRequest.ContentType != "application/json" ||
		failedClovaRequest.ImageFormat != "png" || !failedClovaRequest.ImageIsPNG {
		t.Fatalf("fallback did not submit the rendered PDF page to Clova: %+v", failedClovaRequest)
	}
	if got := clovaCalls.Load(); got != clovaCallsBeforeDuplicate+1 {
		t.Fatalf("Clova calls after fallback = %d, want %d", got, clovaCallsBeforeDuplicate+1)
	}
	if actual := acceptanceReadFile(t, filepath.Join(dataDirectory, "db.json")); !bytes.Equal(actual, databaseBeforeFailure) {
		t.Fatal("failed OCR fallback changed the database")
	}
	if actual := acceptanceReadFile(t, metadataPath); !bytes.Equal(actual, metadataBeforeFailure) {
		t.Fatal("failed OCR fallback changed the persisted document hash")
	}
	response = acceptanceRequest(t, restarted.URL, http.MethodGet, "/healthz", "")
	acceptanceAssertResponse(t, response, http.StatusOK, `{"status":200,"error":null,"data":{"ready":true,"version":"dev"}}`+"\n")
}

func acceptanceHTTPSClient(server *httptest.Server) *http.Client {
	transport := server.Client().Transport.(*http.Transport).Clone()
	transport.DialContext = func(ctx context.Context, network, _ string) (net.Conn, error) {
		return (&net.Dialer{}).DialContext(ctx, network, server.Listener.Addr().String())
	}
	transport.TLSClientConfig = &tls.Config{ //nolint:gosec -- isolated httptest server with a mapped public hostname
		InsecureSkipVerify: true,
	}
	return &http.Client{Transport: transport, Timeout: 2 * time.Second}
}

func acceptanceStartApplication(
	t *testing.T,
	dataDirectory string,
	staticDirectory string,
	today domain.LocalDate,
	dependencies acceptanceDependencies,
) *httptest.Server {
	t.Helper()
	repository, err := store.NewFileStore(dataDirectory)
	if err != nil {
		t.Fatalf("open menu store: %v", err)
	}
	hashes, err := store.NewHashStore(dataDirectory)
	if err != nil {
		t.Fatalf("open hash store: %v", err)
	}
	menus := service.NewMenuService(
		repository,
		dependencies.crawler,
		clovaAdapter{client: dependencies.clova},
		service.ParserFunc(ocr.Parse),
		hashes,
		service.WithPDFReader(pdfmenu.NewReader()),
		service.WithDateClock(func() domain.LocalDate { return today }),
	)
	eventStore, err := store.NewEventStore(dataDirectory)
	if err != nil {
		t.Fatalf("open event store: %v", err)
	}
	events := service.NewEventService(eventStore)
	notifications := service.NewNotificationService(
		menus,
		slackAdapter{client: dependencies.slack},
		service.NotificationConfig{Channel: "lunch", Username: "점심봇", IconEmoji: ":bento:"},
		service.WithNotificationDateClock(func() domain.LocalDate { return today }),
		service.WithNotificationCalendar(menus, events),
	)
	location := time.FixedZone("Asia/Seoul", 9*60*60)
	handler, err := httpapi.NewHandler(httpapi.Config{
		AdminToken: acceptanceAdminToken,
		StaticDir:  staticDirectory,
		Location:   location,
		Now: func() time.Time {
			return time.Date(today.Year, time.Month(today.Month), today.Day, 12, 0, 0, 0, location)
		},
		Logger: slog.New(slog.NewTextHandler(io.Discard, nil)),
	}, menus, events, notifications)
	if err != nil {
		t.Fatalf("build HTTP handler: %v", err)
	}
	return httptest.NewServer(handler)
}

func acceptanceDecodeClovaRequest(request *http.Request) acceptanceClovaRequest {
	event := acceptanceClovaRequest{
		Method:      request.Method,
		Path:        request.URL.Path,
		Secret:      request.Header.Get("X-OCR-SECRET"),
		ContentType: request.Header.Get("Content-Type"),
	}
	var body struct {
		Images []struct {
			Format string `json:"format"`
			Data   string `json:"data"`
		} `json:"images"`
	}
	if err := json.NewDecoder(request.Body).Decode(&body); err != nil {
		event.DecodeError = err
		return event
	}
	if len(body.Images) != 1 {
		event.DecodeError = fmt.Errorf("image count = %d, want 1", len(body.Images))
		return event
	}
	image, err := base64.StdEncoding.DecodeString(body.Images[0].Data)
	if err != nil {
		event.DecodeError = err
		return event
	}
	event.ImageFormat = body.Images[0].Format
	event.ImageIsPNG = bytes.HasPrefix(image, []byte("\x89PNG\r\n\x1a\n"))
	return event
}

func acceptanceExpectedMenus(t *testing.T, golden []acceptanceGoldenMenu) ([]byte, []byte) {
	t.Helper()
	disk := make([]acceptanceDiskMenu, 0, len(golden)+1)
	disk = append(disk, acceptanceDiskMenu{
		Date:  [3]int{2026, 5, 1},
		Menus: []string{"legacy soup", "legacy main", "legacy side"},
		Valid: true,
	})
	for _, menu := range golden {
		disk = append(disk, acceptanceDiskMenu{
			Date:  acceptanceDateArray(t, menu.Date),
			Menus: menu.Menus,
			Valid: menu.Valid,
		})
	}
	diskJSON, err := json.MarshalIndent(disk, "", "  ")
	if err != nil {
		t.Fatalf("encode expected database: %v", err)
	}
	diskJSON = append(diskJSON, '\n')

	denisDeli, eatingOut := "데니스델리 🥗", "외식 🍽"
	lunchPlans := map[string]*string{
		"2026-12-02": &denisDeli,
		"2026-12-09": &denisDeli,
		"2026-12-16": &denisDeli,
		"2026-12-23": &denisDeli,
		"2026-12-30": &eatingOut,
	}
	apiMenus := make([]acceptanceAPIMenu, 0, len(disk))
	for index := len(golden) - 1; index >= 0; index-- {
		apiMenus = append(apiMenus, acceptanceAPIMenu{
			Date:      golden[index].Date,
			Menus:     golden[index].Menus,
			IsValid:   golden[index].Valid,
			LunchPlan: lunchPlans[golden[index].Date],
		})
	}
	apiMenus = append(apiMenus, acceptanceAPIMenu{
		Date:    "2026-05-01",
		Menus:   []string{"legacy soup", "legacy main", "legacy side"},
		IsValid: true,
	})
	apiJSON, err := json.Marshal(acceptanceEnvelope{Status: http.StatusOK, Data: apiMenus})
	if err != nil {
		t.Fatalf("encode expected API response: %v", err)
	}
	apiJSON = append(apiJSON, '\n')
	return diskJSON, apiJSON
}

func acceptanceDateArray(t *testing.T, value string) [3]int {
	t.Helper()
	parts := strings.Split(value, "-")
	if len(parts) != 3 {
		t.Fatalf("invalid golden date %q", value)
	}
	var result [3]int
	for index, part := range parts {
		number, err := strconv.Atoi(part)
		if err != nil {
			t.Fatalf("invalid golden date %q: %v", value, err)
		}
		result[index] = number
	}
	return result
}

func acceptanceRequest(t *testing.T, baseURL, method, path, adminToken string) *http.Response {
	t.Helper()
	request, err := http.NewRequestWithContext(context.Background(), method, baseURL+path, nil)
	if err != nil {
		t.Fatalf("create %s %s request: %v", method, path, err)
	}
	if adminToken != "" {
		request.Header.Set("Authorization", "Bearer "+adminToken)
	}
	response, err := http.DefaultClient.Do(request)
	if err != nil {
		t.Fatalf("perform %s %s request: %v", method, path, err)
	}
	return response
}

func acceptanceAssertResponse(t *testing.T, response *http.Response, status int, body string) {
	t.Helper()
	defer response.Body.Close()
	actualBody, err := io.ReadAll(response.Body)
	if err != nil {
		t.Fatalf("read HTTP response: %v", err)
	}
	if response.StatusCode != status || string(actualBody) != body {
		t.Fatalf("HTTP response = %d %q, want %d %q", response.StatusCode, actualBody, status, body)
	}
}

func acceptanceReceive[T any](t *testing.T, channel <-chan T, description string) T {
	t.Helper()
	select {
	case value := <-channel:
		return value
	case <-time.After(2 * time.Second):
		t.Fatalf("timed out waiting for %s", description)
		var zero T
		return zero
	}
}

func acceptanceReadFile(t *testing.T, path string) []byte {
	t.Helper()
	data, err := os.ReadFile(path)
	if err != nil {
		t.Fatalf("read %s: %v", path, err)
	}
	return data
}

func acceptanceWriteFile(t *testing.T, path string, data []byte) {
	t.Helper()
	if err := os.WriteFile(path, data, 0o600); err != nil {
		t.Fatalf("write %s: %v", path, err)
	}
}

func acceptanceDecodeJSON(t *testing.T, data []byte, target any) {
	t.Helper()
	if err := json.Unmarshal(data, target); err != nil {
		t.Fatalf("decode JSON: %v", err)
	}
}
