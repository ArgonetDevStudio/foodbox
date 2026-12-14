package main

import (
	"io"
	"net/http"
	"net/http/httptest"
	"os"
	"os/exec"
	"path/filepath"
	"runtime"
	"strconv"
	"strings"
	"sync/atomic"
	"syscall"
	"testing"
	"time"
)

type foodboxProcess struct {
	command *exec.Cmd
	output  *synchronizedBuffer
	done    chan error
	baseURL string
	exited  bool
}

func startFoodboxProcess(t *testing.T, environment map[string]string) *foodboxProcess {
	t.Helper()
	port := reserveProcessPort(t)
	overrides := map[string]string{processHelperEnvironment: "1", "SERVER_PORT": strconv.Itoa(port)}
	for name, value := range environment {
		overrides[name] = value
	}
	process := &foodboxProcess{
		command: exec.Command(os.Args[0], "-test.run=^TestFoodboxProcessHelper$"),
		output:  &synchronizedBuffer{},
		done:    make(chan error, 1),
		baseURL: "http://127.0.0.1:" + strconv.Itoa(port),
	}
	process.command.Env = processEnvironment(overrides)
	// Hide bytes.Buffer.ReadFrom so exec copies through the locked Write method.
	lockedOutput := struct{ io.Writer }{process.output}
	process.command.Stdout = lockedOutput
	process.command.Stderr = lockedOutput
	if err := process.command.Start(); err != nil {
		t.Fatalf("start Foodbox process: %v", err)
	}
	go func() { process.done <- process.command.Wait() }()
	t.Cleanup(func() {
		if !process.exited {
			_ = process.command.Process.Kill()
			<-process.done
		}
	})
	waitForProcessReady(t, process.baseURL, process.done, process.output)
	return process
}

func (process *foodboxProcess) waitForLog(t *testing.T, fragment string, timeout time.Duration) time.Time {
	t.Helper()
	deadline := time.Now().Add(timeout)
	for time.Now().Before(deadline) {
		if strings.Contains(process.output.String(), fragment) {
			return time.Now()
		}
		time.Sleep(5 * time.Millisecond)
	}
	t.Fatalf("process did not log %s\n%s", fragment, process.output.String())
	return time.Time{}
}

func (process *foodboxProcess) post(t *testing.T, path, token, body string) (int, string) {
	t.Helper()
	request, err := http.NewRequest(http.MethodPost, process.baseURL+path, strings.NewReader(body))
	if err != nil {
		t.Fatal(err)
	}
	request.Header.Set("X-Admin-Token", token)
	request.Header.Set("Content-Type", "application/json")
	response, err := http.DefaultClient.Do(request)
	if err != nil {
		t.Fatalf("POST %s: %v", path, err)
	}
	defer response.Body.Close()
	content, _ := io.ReadAll(response.Body)
	return response.StatusCode, string(content)
}

func TestTwoProcessesShareOneWriterAndStandbyPromotesAfterCrash(t *testing.T) {
	if runtime.GOOS == "windows" {
		t.Skip("flock acceptance requires a Unix process model")
	}
	location, err := time.LoadLocation("Asia/Seoul")
	if err != nil {
		t.Fatal(err)
	}
	today := time.Now().In(location)
	dataDirectory := t.TempDir()
	staticDirectory := t.TempDir()
	database := []processDiskMenu{
		processMenu(time.Date(2026, time.January, 7, 0, 0, 0, 0, location), []string{"wednesday soup", "wednesday main", "wednesday side"}),
		processMenu(today, []string{"today soup", "today main", "today side"}),
		processMenu(today.AddDate(0, 0, 1), []string{"tomorrow soup", "tomorrow main", "tomorrow side"}),
	}
	writeProcessJSON(t, filepath.Join(dataDirectory, "db.json"), database)
	if err := os.WriteFile(filepath.Join(staticDirectory, "index.html"), []byte("<!doctype html>"), 0o600); err != nil {
		t.Fatal(err)
	}

	var externalCalls atomic.Int32
	external := httptest.NewTLSServer(http.HandlerFunc(func(response http.ResponseWriter, _ *http.Request) {
		externalCalls.Add(1)
		http.Error(response, "unexpected external request", http.StatusInternalServerError)
	}))
	t.Cleanup(external.Close)
	certificatePath := filepath.Join(t.TempDir(), "fake-external-ca.pem")
	writeServerCertificate(t, external, certificatePath)
	const adminToken = "writer-lock-admin-secret"
	environment := map[string]string{
		"DB_FILE_DIR":      dataDirectory,
		"STATIC_DIR":       staticDirectory,
		"TZ":               "Asia/Seoul",
		"CLOVA_URL":        external.URL + "/clova",
		"CLOVA_SECRET_KEY": "writer-lock-clova-secret",
		"SLACK_URL":        external.URL + "/services/",
		"SLACK_TOKEN":      "T000/B000/writer-lock-slack-secret",
		"SLACK_CHANNEL":    "writer-lock-lunch",
		"ADMIN_TOKEN":      adminToken,
		"SSL_CERT_FILE":    certificatePath,
	}

	writer := startFoodboxProcess(t, environment)
	writer.waitForLog(t, `"msg":"database writer lock acquired"`, 5*time.Second)
	standby := startFoodboxProcess(t, environment)
	standby.waitForLog(t, `"msg":"database writer lock held by another instance; serving as read-only standby"`, 5*time.Second)
	time.Sleep(1500 * time.Millisecond)
	if strings.Contains(standby.output.String(), "database writer lock acquired") {
		t.Fatalf("standby acquired the lock while the writer was alive\n%s", standby.output.String())
	}

	assertProcessResponse(t, standby.baseURL+"/healthz", http.StatusOK,
		`{"status":200,"error":null,"data":{"ready":true,"version":"dev"}}`+"\n")
	standbyMenus := processMenuResponse(t, database)
	if !strings.Contains(standbyMenus, `"date":"2026-01-07","menus":["wednesday soup","wednesday main","wednesday side"],"isValid":true,"lunchPlan":"데니스델리 🥗"`) {
		t.Fatalf("expected standby menus to carry the Wednesday lunch plan: %s", standbyMenus)
	}
	assertProcessResponse(t, standby.baseURL+"/api/menu", http.StatusOK, standbyMenus)
	for _, route := range []struct{ path, body string }{
		{"/api/crawl", ""},
		{"/api/slack/notify", ""},
		{"/api/menu/manual", `{"date":"2030-01-02","menus":["a","b","c"]}`},
		{"/api/events/save", `{"date":"2030-01-02","title":"Standby Event"}`},
		{"/api/events/delete", `{"date":"2030-01-02"}`},
	} {
		status, body := standby.post(t, route.path, adminToken, route.body)
		if status != http.StatusServiceUnavailable || !strings.Contains(body, `"errorCode":"WRITER_STANDBY"`) ||
			!strings.Contains(body, `"status":503`) {
			t.Fatalf("standby POST %s = %d %s, want 503 WRITER_STANDBY", route.path, status, body)
		}
	}
	entries, err := os.ReadDir(dataDirectory)
	if err != nil {
		t.Fatal(err)
	}
	for _, entry := range entries {
		if name := entry.Name(); name != "db.json" && name != ".writer.lock" && name != "metadata.json" && name != "events.json" {
			t.Fatalf("unexpected database directory entry %q", name)
		}
	}

	killed := time.Now()
	if err := writer.command.Process.Signal(syscall.SIGKILL); err != nil {
		t.Fatal(err)
	}
	<-writer.done
	writer.exited = true
	promoted := standby.waitForLog(t, `"msg":"database writer lock acquired"`, 5*time.Second)
	t.Logf("standby promoted %v after writer SIGKILL", promoted.Sub(killed))
	if promoted.Sub(killed) > 3*time.Second {
		t.Fatalf("promotion took %v", promoted.Sub(killed))
	}
	standby.waitForLog(t, `"msg":"menu refresh skipped"`, 5*time.Second)

	status, body := standby.post(t, "/api/menu/manual", adminToken, `{"date":"2030-01-02","menus":["a","b","c"]}`)
	if status != http.StatusOK {
		t.Fatalf("promoted writer manual save = %d %s", status, body)
	}
	if got := externalCalls.Load(); got != 0 {
		t.Fatalf("processes made %d external requests, want none", got)
	}

	if err := standby.command.Process.Signal(syscall.SIGTERM); err != nil {
		t.Fatal(err)
	}
	select {
	case err := <-standby.done:
		standby.exited = true
		if err != nil {
			t.Fatalf("promoted writer exited with error: %v\n%s", err, standby.output.String())
		}
	case <-time.After(5 * time.Second):
		t.Fatal("promoted writer did not stop after SIGTERM")
	}
	successor := startFoodboxProcess(t, environment)
	successor.waitForLog(t, `"msg":"database writer lock acquired"`, 3*time.Second)
}
