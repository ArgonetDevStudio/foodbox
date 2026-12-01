package service

import (
	"bytes"
	"context"
	"crypto/md5"
	"errors"
	"fmt"
	"io"
	"os"
	"reflect"
	"testing"

	"github.com/LooLookProject/foodbox/backend/internal/domain"
)

const testMenuPDF = "%PDF-1.7\nmenu"

type fakePDFReader struct {
	textMenus   []domain.Menu
	textErr     error
	image       []byte
	renderErr   error
	textCalls   int
	renderCalls int
	textToday   domain.LocalDate
	documents   [][]byte
}

func (r *fakePDFReader) ParseText(_ context.Context, document []byte, today domain.LocalDate) ([]domain.Menu, error) {
	r.textCalls++
	r.textToday = today
	r.documents = append(r.documents, append([]byte(nil), document...))
	return r.textMenus, r.textErr
}

func (r *fakePDFReader) RenderFirstPage(_ context.Context, document []byte) ([]byte, error) {
	r.renderCalls++
	r.documents = append(r.documents, append([]byte(nil), document...))
	return r.image, r.renderErr
}

func TestCrawlPDFUsesTextLayerWithoutOCR(t *testing.T) {
	path := writeImage(t, []byte(testMenuPDF))
	repository := newMemoryRepository()
	hashes := &memoryHashStore{}
	textMenus := []domain.Menu{
		domain.NewMenu(domain.LocalDate{Year: 2026, Month: 12, Day: 1}, []string{"국", "반찬", "김치"}),
		domain.NewMenu(domain.LocalDate{Year: 2026, Month: 12, Day: 25}, []string{"성탄절"}),
	}
	reader := &fakePDFReader{textMenus: textMenus}
	var ocrCalls int
	service := NewMenuService(
		repository,
		crawlerFunc(func(context.Context) (string, error) { return path, nil }),
		ocrFunc(func(context.Context, []byte) ([]byte, error) {
			ocrCalls++
			return nil, errors.New("OCR must not run")
		}),
		parserFunc(func([]byte, io.Reader, domain.LocalDate) ([]domain.Menu, error) {
			return nil, errors.New("OCR parser must not run")
		}),
		hashes,
		WithPDFReader(reader),
		WithDateClock(fixedDate(2026, 12, 1)),
	)

	result, err := service.CrawlWithOptions(context.Background(), CrawlOptions{})
	if err != nil {
		t.Fatal(err)
	}
	if ocrCalls != 0 || reader.renderCalls != 0 || reader.textCalls != 1 {
		t.Fatalf("OCR calls = %d, render calls = %d, text calls = %d", ocrCalls, reader.renderCalls, reader.textCalls)
	}
	if reader.textToday != (domain.LocalDate{Year: 2026, Month: 12, Day: 1}) || !bytes.Equal(reader.documents[0], []byte(testMenuPDF)) {
		t.Fatalf("text extraction received today=%v document=%q", reader.textToday, reader.documents[0])
	}
	if !reflect.DeepEqual(result.Menus, textMenus) || repository.saveCalls != 1 || len(repository.menus) != 2 {
		t.Fatalf("result = %+v, repository saves = %d, menus = %v", result, repository.saveCalls, repository.menus)
	}
	if want := fmt.Sprintf("%x", md5.Sum([]byte(testMenuPDF))); hashes.hash != want || result.Hash != want {
		t.Fatalf("hash = %q, result hash = %q, want PDF hash %q", hashes.hash, result.Hash, want)
	}
	if _, err := os.Stat(path); !errors.Is(err, os.ErrNotExist) {
		t.Fatalf("crawler temp file was not removed: %v", err)
	}
}

func TestCrawlPDFFallsBackToRenderedPageOCR(t *testing.T) {
	tests := []struct {
		name      string
		textMenus []domain.Menu
		textErr   error
	}{
		{name: "text extraction fails", textErr: errors.New("no weekday headings found")},
		{name: "text yields nothing"},
		{name: "text yields only invalid menus", textMenus: []domain.Menu{
			domain.NewMenu(domain.LocalDate{Year: 2026, Month: 12, Day: 25}, []string{"성탄절"}),
		}},
	}
	for _, test := range tests {
		t.Run(test.name, func(t *testing.T) {
			path := writeImage(t, []byte(testMenuPDF))
			repository := newMemoryRepository()
			hashes := &memoryHashStore{}
			rendered := []byte("\x89PNG\r\n\x1a\nrendered page")
			reader := &fakePDFReader{textMenus: test.textMenus, textErr: test.textErr, image: rendered}
			ocrMenu := domain.NewMenu(domain.LocalDate{Year: 2026, Month: 12, Day: 1}, []string{"국", "반찬", "김치"})
			var ocrImages [][]byte
			var parsedImages [][]byte
			service := NewMenuService(
				repository,
				crawlerFunc(func(context.Context) (string, error) { return path, nil }),
				ocrFunc(func(_ context.Context, image []byte) ([]byte, error) {
					ocrImages = append(ocrImages, image)
					return []byte("ocr"), nil
				}),
				parserFunc(func(response []byte, image io.Reader, today domain.LocalDate) ([]domain.Menu, error) {
					data, err := io.ReadAll(image)
					if err != nil {
						return nil, err
					}
					parsedImages = append(parsedImages, data)
					if string(response) != "ocr" || today != (domain.LocalDate{Year: 2026, Month: 12, Day: 1}) {
						return nil, errors.New("unexpected parser input")
					}
					return []domain.Menu{ocrMenu}, nil
				}),
				hashes,
				WithPDFReader(reader),
				WithDateClock(fixedDate(2026, 12, 1)),
			)

			result, err := service.CrawlWithOptions(context.Background(), CrawlOptions{})
			if err != nil {
				t.Fatal(err)
			}
			if reader.textCalls != 1 || reader.renderCalls != 1 || !bytes.Equal(reader.documents[1], []byte(testMenuPDF)) {
				t.Fatalf("text calls = %d, render calls = %d, documents = %q", reader.textCalls, reader.renderCalls, reader.documents)
			}
			if len(ocrImages) != 1 || !bytes.Equal(ocrImages[0], rendered) || len(parsedImages) != 1 || !bytes.Equal(parsedImages[0], rendered) {
				t.Fatalf("OCR images = %q, parsed images = %q", ocrImages, parsedImages)
			}
			if !reflect.DeepEqual(result.Menus, []domain.Menu{ocrMenu}) || repository.saveCalls != 1 {
				t.Fatalf("result = %+v, repository saves = %d", result, repository.saveCalls)
			}
			if want := fmt.Sprintf("%x", md5.Sum([]byte(testMenuPDF))); hashes.hash != want {
				t.Fatalf("hash = %q, want PDF hash %q", hashes.hash, want)
			}
		})
	}
}

func TestCrawlPDFFallbackFailureKeepsStateRetryable(t *testing.T) {
	textErr := errors.New("no weekday headings found")
	renderErr := errors.New("pdftoppm failed")
	ocrErr := errors.New("OCR unavailable")
	tests := []struct {
		name     string
		reader   *fakePDFReader
		ocrErr   error
		wantErrs []error
		wantOCR  int
	}{
		{name: "render failure", reader: &fakePDFReader{textErr: textErr, renderErr: renderErr}, wantErrs: []error{textErr, renderErr}},
		{name: "OCR failure", reader: &fakePDFReader{textErr: textErr, image: []byte("png")}, ocrErr: ocrErr, wantErrs: []error{textErr, ocrErr}, wantOCR: 1},
	}
	for _, test := range tests {
		t.Run(test.name, func(t *testing.T) {
			path := writeImage(t, []byte(testMenuPDF))
			repository := newMemoryRepository()
			hashes := &memoryHashStore{}
			var ocrCalls int
			service := NewMenuService(
				repository,
				crawlerFunc(func(context.Context) (string, error) { return path, nil }),
				ocrFunc(func(context.Context, []byte) ([]byte, error) {
					ocrCalls++
					return nil, test.ocrErr
				}),
				successfulParser(domain.NewMenu(domain.LocalDate{Year: 2026, Month: 12, Day: 1}, []string{"a", "b", "c"})),
				hashes,
				WithPDFReader(test.reader),
			)

			_, err := service.CrawlWithOptions(context.Background(), CrawlOptions{})
			for _, want := range test.wantErrs {
				if !errors.Is(err, want) {
					t.Fatalf("error = %v, want %v", err, want)
				}
			}
			if ocrCalls != test.wantOCR || repository.saveCalls != 0 || hashes.saveCalls != 0 {
				t.Fatalf("OCR calls = %d, repository saves = %d, hash saves = %d", ocrCalls, repository.saveCalls, hashes.saveCalls)
			}
		})
	}
}

func TestCrawlPDFRequiresPDFReader(t *testing.T) {
	path := writeImage(t, []byte(testMenuPDF))
	hashes := &memoryHashStore{}
	service := NewMenuService(
		newMemoryRepository(),
		crawlerFunc(func(context.Context) (string, error) { return path, nil }),
		ocrFunc(func(context.Context, []byte) ([]byte, error) { return nil, errors.New("OCR must not run") }),
		successfulParser(domain.Menu{}),
		hashes,
	)

	if _, err := service.CrawlWithOptions(context.Background(), CrawlOptions{}); !errors.Is(err, ErrNotConfigured) {
		t.Fatalf("error = %v, want ErrNotConfigured", err)
	}
	if hashes.saveCalls != 0 {
		t.Fatalf("hash saves = %d", hashes.saveCalls)
	}
}

func TestMatchingPDFHashSkipsTextExtraction(t *testing.T) {
	path := writeImage(t, []byte(testMenuPDF))
	today := domain.LocalDate{Year: 2026, Month: 12, Day: 1}
	repository := newMemoryRepository(domain.NewMenu(today, []string{"a", "b", "c"}))
	hashes := &memoryHashStore{hash: fmt.Sprintf("%x", md5.Sum([]byte(testMenuPDF)))}
	reader := &fakePDFReader{textErr: errors.New("must not run")}
	service := NewMenuService(
		repository,
		crawlerFunc(func(context.Context) (string, error) { return path, nil }),
		ocrFunc(func(context.Context, []byte) ([]byte, error) { return nil, errors.New("OCR must not run") }),
		successfulParser(domain.Menu{}),
		hashes,
		WithPDFReader(reader),
		WithDateClock(func() domain.LocalDate { return today }),
	)

	result, err := service.CrawlWithOptions(context.Background(), CrawlOptions{})
	if err != nil {
		t.Fatal(err)
	}
	if !result.Skipped || reader.textCalls != 0 || reader.renderCalls != 0 || repository.saveCalls != 0 {
		t.Fatalf("result = %+v, text calls = %d, render calls = %d, saves = %d", result, reader.textCalls, reader.renderCalls, repository.saveCalls)
	}
}
