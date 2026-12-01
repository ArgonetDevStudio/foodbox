package pdfmenu

import (
	"bytes"
	"context"
	"encoding/json"
	"errors"
	"image/png"
	"os"
	"os/exec"
	"path/filepath"
	"reflect"
	"strings"
	"testing"
	"time"

	"github.com/LooLookProject/foodbox/backend/internal/domain"
)

type goldenMenu struct {
	Date  string   `json:"date"`
	Menus []string `json:"menus"`
	Valid bool     `json:"valid"`
}

// requirePoppler skips only outside CI. CI installs poppler-utils, so a
// missing binary there is a configuration error rather than an optional test.
func requirePoppler(t *testing.T) {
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

func readTestFile(t *testing.T, name string) []byte {
	t.Helper()
	data, err := os.ReadFile(filepath.Join("testdata", name))
	if err != nil {
		t.Fatal(err)
	}
	return data
}

func TestParseTextMatchesDecemberGolden(t *testing.T) {
	requirePoppler(t)
	t.Parallel()
	document := readTestFile(t, "eiso_202612.pdf")

	menus, err := NewReader().ParseText(context.Background(), document, domain.LocalDate{Year: 2026, Month: 12, Day: 1})
	if err != nil {
		t.Fatalf("ParseText() error = %v", err)
	}
	actual := make([]goldenMenu, 0, len(menus))
	for _, menu := range menus {
		actual = append(actual, goldenMenu{Date: menu.Date.String(), Menus: menu.Menus, Valid: menu.Valid})
	}
	var expected []goldenMenu
	if err := json.Unmarshal(readTestFile(t, "eiso_202612.golden.json"), &expected); err != nil {
		t.Fatalf("decode golden file: %v", err)
	}
	if !reflect.DeepEqual(actual, expected) {
		actualJSON, _ := json.Marshal(actual)
		expectedJSON, _ := json.Marshal(expected)
		t.Fatalf("parsed menus differ from golden\nactual:   %s\nexpected: %s", actualJSON, expectedJSON)
	}
}

func TestParseTextRejectsPDFWithoutTextLayer(t *testing.T) {
	requirePoppler(t)
	t.Parallel()
	menus, err := NewReader().ParseText(context.Background(), readTestFile(t, "blank.pdf"), domain.LocalDate{Year: 2026, Month: 12, Day: 1})
	if err == nil || !strings.Contains(err.Error(), "no weekday headings") {
		t.Fatalf("menus = %#v, error = %v", menus, err)
	}
}

func TestParseTextRejectsInvalidPDF(t *testing.T) {
	requirePoppler(t)
	t.Parallel()
	if _, err := NewReader().ParseText(context.Background(), []byte("%PDF-1.7\nbroken"), domain.LocalDate{Year: 2026, Month: 12, Day: 1}); err == nil {
		t.Fatal("expected invalid PDF error")
	}
}

func TestRenderFirstPageProducesPNGAtRenderDPI(t *testing.T) {
	requirePoppler(t)
	t.Parallel()
	tests := []struct {
		name          string
		width, height int
	}{
		{name: "eiso_202612.pdf", width: 827, height: 1169},
		{name: "blank.pdf", width: 827, height: 1169},
	}
	for _, test := range tests {
		t.Run(test.name, func(t *testing.T) {
			t.Parallel()
			image, err := NewReader().RenderFirstPage(context.Background(), readTestFile(t, test.name))
			if err != nil {
				t.Fatalf("RenderFirstPage() error = %v", err)
			}
			config, err := png.DecodeConfig(bytes.NewReader(image))
			if err != nil {
				t.Fatalf("decode PNG: %v", err)
			}
			if config.Width != test.width || config.Height != test.height {
				t.Fatalf("PNG size = %dx%d, want %dx%d", config.Width, config.Height, test.width, test.height)
			}
		})
	}
}

func TestCommandsHonorCanceledContextAndCleanWorkDirectory(t *testing.T) {
	requirePoppler(t)
	temporaryDirectory := t.TempDir()
	t.Setenv("TMPDIR", temporaryDirectory)
	ctx, cancel := context.WithCancel(context.Background())
	cancel()

	reader := NewReader()
	if _, err := reader.ParseText(ctx, readTestFile(t, "eiso_202612.pdf"), domain.LocalDate{Year: 2026, Month: 12, Day: 1}); err == nil {
		t.Fatal("ParseText succeeded with a canceled context")
	}
	if _, err := reader.RenderFirstPage(ctx, readTestFile(t, "eiso_202612.pdf")); err == nil {
		t.Fatal("RenderFirstPage succeeded with a canceled context")
	}
	remaining, err := filepath.Glob(filepath.Join(temporaryDirectory, "*"))
	if err != nil {
		t.Fatal(err)
	}
	if len(remaining) != 0 {
		t.Fatalf("work directories were not removed: %v", remaining)
	}
}

func TestCommandTimeoutIsNotReportedAsCallerDeadline(t *testing.T) {
	requirePoppler(t)
	t.Parallel()
	reader := &Reader{timeout: time.Nanosecond}
	_, err := reader.RenderFirstPage(context.Background(), readTestFile(t, "eiso_202612.pdf"))
	if err == nil || !strings.Contains(err.Error(), "timed out") || errors.Is(err, context.DeadlineExceeded) {
		t.Fatalf("error = %v", err)
	}
}

func TestParseBBoxReadsFirstPageWordsAndEntities(t *testing.T) {
	t.Parallel()
	input := `<!DOCTYPE html PUBLIC "-//W3C//DTD XHTML 1.0 Transitional//EN" "http://www.w3.org/TR/xhtml1/DTD/xhtml1-transitional.dtd"><html xmlns="http://www.w3.org/1999/xhtml">
<head><title></title><meta name="Creator" content="x"/></head>
<body><doc>
  <word xMin="1" yMin="1" xMax="2" yMax="2">outside</word>
  <page width="595.200000" height="841.680000">
    <word xMin="84.960000" yMin="137.514320" xMax="114.840000" yMax="147.474320">월요일</word>
    <word xMin="203.46" yMin="121.94" xMax="396.83" yMax="132.98">톡&lt;날짜+개수&gt;&amp;</word>
  </page>
  <page width="1" height="1">
    <word xMin="1" yMin="1" xMax="2" yMax="2">second</word>
  </page>
</doc></body></html>`
	page, err := parseBBox(strings.NewReader(input))
	if err != nil {
		t.Fatal(err)
	}
	want := bboxPage{
		Width:  595.2,
		Height: 841.68,
		Words: []bboxWord{
			{XMin: 84.96, YMin: 137.51432, XMax: 114.84, YMax: 147.47432, Text: "월요일"},
			{XMin: 203.46, YMin: 121.94, XMax: 396.83, YMax: 132.98, Text: "톡<날짜+개수>&"},
		},
	}
	if !reflect.DeepEqual(page, want) {
		t.Fatalf("page = %#v, want %#v", page, want)
	}
}

func TestParseBBoxRejectsMissingOrInvalidPage(t *testing.T) {
	t.Parallel()
	for _, input := range []string{
		`<html><body><doc></doc></body></html>`,
		`<html><body><doc><page width="0" height="841"></page></doc></body></html>`,
		`<html><body><doc><page width="595" height="NaN"></page></doc></body></html>`,
		`<html><body><doc><page width="595" height="99999"></page></doc></body></html>`,
	} {
		if _, err := parseBBox(strings.NewReader(input)); err == nil {
			t.Fatalf("parseBBox(%q) succeeded", input)
		}
	}
}
