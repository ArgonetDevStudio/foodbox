// Package pdfmenu reads the vendor's monthly menu PDF with poppler-utils.
// Only the first page is used; later pages hold other products.
package pdfmenu

import (
	"bytes"
	"context"
	"encoding/xml"
	"errors"
	"fmt"
	"io"
	"math"
	"os"
	"os/exec"
	"path/filepath"
	"strconv"
	"strings"
	"time"

	"github.com/LooLookProject/foodbox/backend/internal/domain"
	"github.com/LooLookProject/foodbox/backend/internal/ocr"
)

const (
	// RenderDPI keeps rendered A4 pages near the 600-830 pixel widths of the
	// retained OCR fixtures, matching the parser's pixel thresholds.
	RenderDPI          = 100
	pointsPerInch      = 72
	commandTimeout     = 10 * time.Second
	maxTextOutputBytes = 4 << 20
	maxImageBytes      = 10 << 20
	documentFileName   = "menu.pdf"
	imageFileStem      = "page"
)

var pngSignature = []byte("\x89PNG\r\n\x1a\n")

type Reader struct {
	timeout time.Duration
}

func NewReader() *Reader {
	return &Reader{timeout: commandTimeout}
}

// ParseText parses page one's text layer into menus without OCR.
func (r *Reader) ParseText(ctx context.Context, document []byte, today domain.LocalDate) ([]domain.Menu, error) {
	var output limitedBuffer
	output.limit = maxTextOutputBytes
	err := r.withDocument(document, func(directory, documentPath string) error {
		return r.run(ctx, directory, &output, "pdftotext", "-f", "1", "-l", "1", "-bbox", "-enc", "UTF-8", documentPath, "-")
	})
	if err != nil {
		return nil, fmt.Errorf("extract PDF text: %w", err)
	}
	page, err := parseBBox(bytes.NewReader(output.Bytes()))
	if err != nil {
		return nil, err
	}

	scale := float64(RenderDPI) / pointsPerInch
	fields := make([]ocr.Field, 0, len(page.Words))
	for _, word := range page.Words {
		text := strings.TrimSpace(word.Text)
		if text == "" {
			continue
		}
		fields = append(fields, ocr.Field{
			Text:   text,
			Left:   word.XMin * scale,
			Top:    word.YMin * scale,
			Right:  word.XMax * scale,
			Bottom: word.YMax * scale,
		})
	}
	width := int(math.Ceil(page.Width * scale))
	height := int(math.Ceil(page.Height * scale))
	menus, err := ocr.ParseFields(fields, width, height, today)
	if err != nil {
		return nil, fmt.Errorf("parse PDF text: %w", err)
	}
	return menus, nil
}

// RenderFirstPage renders page one as a PNG at RenderDPI for OCR.
func (r *Reader) RenderFirstPage(ctx context.Context, document []byte) ([]byte, error) {
	var image []byte
	err := r.withDocument(document, func(directory, documentPath string) error {
		prefix := filepath.Join(directory, imageFileStem)
		resolution := strconv.Itoa(RenderDPI)
		if err := r.run(ctx, directory, io.Discard, "pdftoppm", "-f", "1", "-l", "1", "-r", resolution, "-png", "-singlefile", documentPath, prefix); err != nil {
			return err
		}
		var err error
		image, err = readFileLimited(prefix+".png", maxImageBytes)
		return err
	})
	if err != nil {
		return nil, fmt.Errorf("render PDF page: %w", err)
	}
	if !bytes.HasPrefix(image, pngSignature) {
		return nil, errors.New("render PDF page: output is not PNG")
	}
	return image, nil
}

// withDocument copies the untrusted PDF into a private directory under a fixed
// name so command arguments never contain vendor-controlled text.
func (r *Reader) withDocument(document []byte, use func(directory, documentPath string) error) error {
	directory, err := os.MkdirTemp("", "foodbox-pdf-*")
	if err != nil {
		return fmt.Errorf("create PDF work directory: %w", err)
	}
	defer os.RemoveAll(directory)
	documentPath := filepath.Join(directory, documentFileName)
	if err := os.WriteFile(documentPath, document, 0o600); err != nil {
		return fmt.Errorf("write PDF work file: %w", err)
	}
	return use(directory, documentPath)
}

func (r *Reader) run(parent context.Context, directory string, stdout io.Writer, name string, arguments ...string) error {
	ctx, cancel := context.WithTimeout(parent, r.timeout)
	defer cancel()
	command := exec.CommandContext(ctx, name, arguments...)
	command.Dir = directory
	// The child parses vendor input and must not inherit application secrets.
	command.Env = []string{}
	command.Stdout = stdout
	command.WaitDelay = time.Second
	if err := command.Run(); err != nil {
		if parentErr := parent.Err(); parentErr != nil {
			return fmt.Errorf("%s: %w", name, parentErr)
		}
		if ctx.Err() != nil {
			return fmt.Errorf("%s timed out after %s", name, r.timeout)
		}
		return fmt.Errorf("%s: %w", name, err)
	}
	return nil
}

type bboxPage struct {
	Width  float64
	Height float64
	Words  []bboxWord
}

type bboxWord struct {
	XMin float64 `xml:"xMin,attr"`
	YMin float64 `xml:"yMin,attr"`
	XMax float64 `xml:"xMax,attr"`
	YMax float64 `xml:"yMax,attr"`
	Text string  `xml:",chardata"`
}

// parseBBox reads the first page of pdftotext -bbox XHTML output.
func parseBBox(reader io.Reader) (bboxPage, error) {
	decoder := xml.NewDecoder(reader)
	decoder.Strict = false
	decoder.Entity = xml.HTMLEntity
	var page bboxPage
	inPage := false
	for {
		token, err := decoder.Token()
		if errors.Is(err, io.EOF) {
			break
		}
		if err != nil {
			return bboxPage{}, fmt.Errorf("decode PDF text layout: %w", err)
		}
		switch element := token.(type) {
		case xml.StartElement:
			switch element.Name.Local {
			case "page":
				inPage = true
				for _, attribute := range element.Attr {
					value, err := strconv.ParseFloat(attribute.Value, 64)
					if err != nil {
						continue
					}
					switch attribute.Name.Local {
					case "width":
						page.Width = value
					case "height":
						page.Height = value
					}
				}
			case "word":
				if !inPage {
					continue
				}
				var word bboxWord
				if err := decoder.DecodeElement(&word, &element); err != nil {
					return bboxPage{}, fmt.Errorf("decode PDF word: %w", err)
				}
				page.Words = append(page.Words, word)
			}
		case xml.EndElement:
			if element.Name.Local == "page" && inPage {
				return page, validatePage(page)
			}
		}
	}
	if !inPage {
		return bboxPage{}, errors.New("PDF text layout has no page")
	}
	return page, validatePage(page)
}

func validatePage(page bboxPage) error {
	if !(page.Width > 0 && page.Height > 0) || page.Width > 10000 || page.Height > 10000 {
		return errors.New("PDF page size is invalid")
	}
	return nil
}

type limitedBuffer struct {
	bytes.Buffer
	limit int
}

func (b *limitedBuffer) Write(data []byte) (int, error) {
	if b.Len()+len(data) > b.limit {
		return 0, errors.New("command output exceeds limit")
	}
	return b.Buffer.Write(data)
}

func readFileLimited(path string, limit int64) ([]byte, error) {
	file, err := os.Open(path)
	if err != nil {
		return nil, err
	}
	defer file.Close()
	data, err := io.ReadAll(io.LimitReader(file, limit+1))
	if err != nil {
		return nil, err
	}
	if int64(len(data)) > limit {
		return nil, fmt.Errorf("rendered image exceeds %d bytes", limit)
	}
	return data, nil
}
