package pdfmenu

import (
	"bytes"
	"context"
	"os"
	"reflect"
	"testing"
	"time"

	"github.com/LooLookProject/foodbox/backend/internal/clova"
	"github.com/LooLookProject/foodbox/backend/internal/domain"
	"github.com/LooLookProject/foodbox/backend/internal/ocr"
)

// TestLiveOCRDryRun sends page one of a menu PDF to the real Clova endpoint
// and compares the OCR result with the text-layer result. It never writes the
// menu database. Opt in with FOODBOX_LIVE_OCR=1, CLOVA_URL, and
// CLOVA_SECRET_KEY; FOODBOX_LIVE_OCR_PDF selects a PDF other than the fixture.
func TestLiveOCRDryRun(t *testing.T) {
	if os.Getenv("FOODBOX_LIVE_OCR") != "1" {
		t.Skip("set FOODBOX_LIVE_OCR=1 to call the real Clova OCR endpoint")
	}
	requirePoppler(t)
	documentPath := os.Getenv("FOODBOX_LIVE_OCR_PDF")
	if documentPath == "" {
		documentPath = "testdata/eiso_202612.pdf"
	}
	document, err := os.ReadFile(documentPath)
	if err != nil {
		t.Fatal(err)
	}
	client, err := clova.NewClient(os.Getenv("CLOVA_URL"), os.Getenv("CLOVA_SECRET_KEY"))
	if err != nil {
		t.Fatal(err)
	}
	today := domain.FromTime(time.Now().In(time.FixedZone("Asia/Seoul", 9*60*60)))
	ctx := context.Background()
	reader := NewReader()

	textMenus, textErr := reader.ParseText(ctx, document, today)
	if textErr != nil {
		t.Logf("text layer: %v", textErr)
	}
	image, err := reader.RenderFirstPage(ctx, document)
	if err != nil {
		t.Fatal(err)
	}
	_, response, err := client.Recognize(ctx, image)
	if err != nil {
		t.Fatal(err)
	}
	ocrMenus, err := ocr.Parse(response, bytes.NewReader(image), today)
	if err != nil {
		t.Fatal(err)
	}

	textByDate := make(map[string]domain.Menu, len(textMenus))
	for _, menu := range textMenus {
		textByDate[menu.Date.String()] = menu
	}
	for _, menu := range ocrMenus {
		date := menu.Date.String()
		t.Logf("OCR %s valid=%t %q", date, menu.Valid, menu.Menus)
		if text, found := textByDate[date]; textErr == nil && (!found || !reflect.DeepEqual(text.Menus, menu.Menus)) {
			t.Errorf("OCR differs from text layer on %s\ntext: %q\nOCR:  %q", date, text.Menus, menu.Menus)
		}
		delete(textByDate, date)
	}
	for date, menu := range textByDate {
		t.Errorf("OCR missed %s from text layer: %q", date, menu.Menus)
	}
}
