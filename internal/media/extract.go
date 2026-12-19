package media

import (
	"archive/zip"
	"bytes"
	"context"
	"encoding/xml"
	"errors"
	"fmt"
	"image"
	_ "image/gif"
	_ "image/jpeg"
	_ "image/png"
	"io"
	"net/http"
	"os"
	"os/exec"
	"path/filepath"
	"strconv"
	"strings"
	"unicode/utf8"

	"github.com/xuri/excelize/v2"
)

// MaxImageBytes is the maximum raw image size accepted for inline handling (2 MiB).
const MaxImageBytes = 2 * 1024 * 1024

const (
	defaultMaxFileBytes    int64 = 32 * 1024 * 1024
	defaultMaxUnzipBytes   int64 = 50 * 1024 * 1024
	defaultMaxXMLBytes     int64 = 16 * 1024 * 1024
	defaultMaxOutputBytes  int64 = 2 * 1024 * 1024
	defaultMaxRowsPerSheet       = 5000
	defaultMaxColsPerRow         = 200
	defaultMaxSheets             = 50
)

// Limits bounds resource consumption during document extraction.
// Zero or negative values fall back to DefaultLimits.
type Limits struct {
	MaxFileBytes    int64
	MaxUnzipBytes   int64
	MaxXMLBytes     int64
	MaxOutputBytes  int64
	MaxRowsPerSheet int
	MaxColsPerRow   int
	MaxSheets       int
}

// DefaultLimits returns the default safety limits for document extraction.
func DefaultLimits() Limits {
	return Limits{
		MaxFileBytes:    defaultMaxFileBytes,
		MaxUnzipBytes:   defaultMaxUnzipBytes,
		MaxXMLBytes:     defaultMaxXMLBytes,
		MaxOutputBytes:  defaultMaxOutputBytes,
		MaxRowsPerSheet: defaultMaxRowsPerSheet,
		MaxColsPerRow:   defaultMaxColsPerRow,
		MaxSheets:       defaultMaxSheets,
	}
}

func (l Limits) withDefaults() Limits {
	d := DefaultLimits()
	if l.MaxFileBytes <= 0 {
		l.MaxFileBytes = d.MaxFileBytes
	}
	if l.MaxUnzipBytes <= 0 {
		l.MaxUnzipBytes = d.MaxUnzipBytes
	}
	if l.MaxXMLBytes <= 0 {
		l.MaxXMLBytes = d.MaxXMLBytes
	}
	if l.MaxXMLBytes > l.MaxUnzipBytes {
		l.MaxXMLBytes = l.MaxUnzipBytes
	}
	if l.MaxOutputBytes <= 0 {
		l.MaxOutputBytes = d.MaxOutputBytes
	}
	if l.MaxRowsPerSheet <= 0 {
		l.MaxRowsPerSheet = d.MaxRowsPerSheet
	}
	if l.MaxColsPerRow <= 0 {
		l.MaxColsPerRow = d.MaxColsPerRow
	}
	if l.MaxSheets <= 0 {
		l.MaxSheets = d.MaxSheets
	}
	return l
}

// DetectImage reports whether data starts with a supported raster image format
// (PNG, JPEG, GIF, or WebP) and decodes its dimensions when a stdlib decoder is available.
func DetectImage(data []byte) (mimeType string, width, height int, ok bool) {
	if len(data) == 0 {
		return "", 0, 0, false
	}
	detected := http.DetectContentType(data)
	switch detected {
	case "image/png", "image/jpeg", "image/gif", "image/webp":
	default:
		return "", 0, 0, false
	}

	cfg, _, err := image.DecodeConfig(bytes.NewReader(data))
	if err != nil {
		// WebP has no stdlib decoder; truncated headers also fall back to 0x0.
		return detected, 0, 0, true
	}
	return detected, cfg.Width, cfg.Height, true
}

// FormatImageCaption formats a concise text caption for an inline image returned by view_file.
func FormatImageCaption(path, mimeType string, width, height int, size int64) string {
	sizeStr := FormatByteSize(size)
	if width > 0 && height > 0 {
		return fmt.Sprintf("File: %s [%s %dx%d, %s]", path, mimeType, width, height, sizeStr)
	}
	return fmt.Sprintf("File: %s [%s, %s]", path, mimeType, sizeStr)
}

// FormatByteSize formats a byte count as B, KiB, or MiB.
func FormatByteSize(n int64) string {
	switch {
	case n >= 1024*1024:
		return fmt.Sprintf("%.1f MiB", float64(n)/(1024*1024))
	case n >= 1024:
		return fmt.Sprintf("%d KiB", (n+512)/1024)
	default:
		return fmt.Sprintf("%d B", n)
	}
}

// DocumentKind returns the normalized document kind for path ("pdf", "docx", "xlsx")
// or "" if the extension is not a supported document format.
func DocumentKind(path string) string {
	switch strings.ToLower(filepath.Ext(path)) {
	case ".pdf":
		return "pdf"
	case ".docx":
		return "docx"
	case ".xlsx", ".xlsm":
		return "xlsx"
	default:
		return ""
	}
}

// ExtractFile extracts text or Markdown tables from a PDF, DOCX, or XLSX/XLSM file
// while enforcing the configured size and output limits.
func ExtractFile(ctx context.Context, path string, limits Limits) (string, error) {
	if err := ctx.Err(); err != nil {
		return "", err
	}
	limits = limits.withDefaults()

	kind := DocumentKind(path)
	if kind == "" {
		return "", fmt.Errorf("unsupported document type: %q", filepath.Ext(path))
	}

	info, err := os.Stat(path)
	if err != nil {
		return "", err
	}
	if info.IsDir() {
		return "", fmt.Errorf("path is a directory: %s", path)
	}
	if info.Size() > limits.MaxFileBytes {
		return "", fmt.Errorf("file size %d exceeds limit of %d bytes", info.Size(), limits.MaxFileBytes)
	}

	switch kind {
	case "pdf":
		return extractPDF(ctx, path, limits)
	case "xlsx":
		return extractXLSX(ctx, path, limits)
	case "docx":
		return extractDOCX(ctx, path, limits)
	default:
		return "", fmt.Errorf("unsupported document type: %q", kind)
	}
}

func extractPDF(ctx context.Context, path string, limits Limits) (string, error) {
	bin, err := exec.LookPath("pdftotext")
	if err != nil {
		return "", errors.New("pdftotext not found; install poppler-utils to read PDF files")
	}

	cmdCtx, cancel := context.WithCancel(ctx)
	defer cancel()

	cmd := exec.CommandContext(cmdCtx, bin, "-layout", path, "-")
	hideSubprocessWindow(cmd)
	stdout, err := cmd.StdoutPipe()
	if err != nil {
		return "", fmt.Errorf("pdftotext stdout pipe: %w", err)
	}
	var stderr boundedBuffer
	stderr.limit = 4096
	cmd.Stderr = &stderr

	if err := cmd.Start(); err != nil {
		return "", fmt.Errorf("start pdftotext: %w", err)
	}

	out, readErr := io.ReadAll(io.LimitReader(stdout, limits.MaxOutputBytes+1))
	truncated := int64(len(out)) > limits.MaxOutputBytes
	if truncated {
		out = append(truncateUTF8(out, int(limits.MaxOutputBytes)), truncatedMarker...)
		cancel()
	}

	waitErr := cmd.Wait()
	if ctx.Err() != nil {
		return "", ctx.Err()
	}
	if readErr != nil && !truncated {
		return "", fmt.Errorf("read pdftotext output: %w", readErr)
	}
	if waitErr != nil && !truncated {
		msg := strings.TrimSpace(stderr.String())
		if msg != "" {
			return "", fmt.Errorf("pdftotext failed: %s: %w", msg, waitErr)
		}
		return "", fmt.Errorf("pdftotext failed: %w", waitErr)
	}

	return string(out), nil
}

func extractXLSX(ctx context.Context, path string, limits Limits) (string, error) {
	f, err := excelize.OpenFile(path, excelize.Options{
		UnzipSizeLimit:    limits.MaxUnzipBytes,
		UnzipXMLSizeLimit: limits.MaxXMLBytes,
	})
	if err != nil {
		return "", fmt.Errorf("open xlsx: %w", err)
	}
	defer f.Close()

	sheets := f.GetSheetList()
	totalSheets := len(sheets)
	if totalSheets > limits.MaxSheets {
		sheets = sheets[:limits.MaxSheets]
	}

	out := newOutputBuilder(limits.MaxOutputBytes)
	for i, sheet := range sheets {
		if err := ctx.Err(); err != nil {
			return "", err
		}
		if i > 0 && !out.writeString("\n") {
			break
		}
		if !out.writeString("## Sheet: " + sheet + "\n\n") {
			break
		}
		if err := extractXLSXSheet(ctx, f, sheet, limits, out); err != nil {
			return "", err
		}
		if out.truncated {
			break
		}
	}
	if totalSheets > len(sheets) {
		out.writeString(fmt.Sprintf("\n[truncated: showing %d of %d sheets]\n", len(sheets), totalSheets))
	}

	return out.String(), nil
}

func extractXLSXSheet(ctx context.Context, f *excelize.File, sheet string, limits Limits, out *outputBuilder) error {
	rows, err := f.Rows(sheet)
	if err != nil {
		return fmt.Errorf("read sheet %q: %w", sheet, err)
	}
	defer rows.Close()

	rowCount := 0
	headerCols := 0
	colsCut := false
	for rows.Next() {
		if err := ctx.Err(); err != nil {
			return err
		}
		if rowCount >= limits.MaxRowsPerSheet {
			out.writeString(fmt.Sprintf("\n[truncated: sheet has more than %d rows]\n", limits.MaxRowsPerSheet))
			break
		}

		cols, err := rows.Columns()
		if err != nil {
			return fmt.Errorf("read row %d in sheet %q: %w", rowCount+1, sheet, err)
		}
		if len(cols) > limits.MaxColsPerRow {
			cols = cols[:limits.MaxColsPerRow]
			colsCut = true
		}

		if rowCount == 0 {
			headerCols = len(cols)
			if headerCols == 0 {
				cols = []string{""}
				headerCols = 1
			}
			if !out.writeString(formatMarkdownRow(cols, headerCols)) {
				return nil
			}
			if !out.writeString(formatMarkdownSeparator(headerCols)) {
				return nil
			}
		} else {
			if !out.writeString(formatMarkdownRow(cols, headerCols)) {
				return nil
			}
		}
		rowCount++
	}
	if colsCut {
		out.writeString(fmt.Sprintf("\n[truncated: columns beyond %d omitted]\n", limits.MaxColsPerRow))
	}

	if !out.truncated {
		if err := rows.Error(); err != nil {
			return fmt.Errorf("iterate sheet %q: %w", sheet, err)
		}
	}
	return nil
}

func formatMarkdownRow(cols []string, minCols int) string {
	n := len(cols)
	if n < minCols {
		n = minCols
	}
	var b strings.Builder
	b.WriteByte('|')
	for i := 0; i < n; i++ {
		b.WriteByte(' ')
		if i < len(cols) {
			b.WriteString(sanitizeMarkdownCell(cols[i]))
		}
		b.WriteString(" |")
	}
	b.WriteByte('\n')
	return b.String()
}

func formatMarkdownSeparator(n int) string {
	var b strings.Builder
	b.WriteByte('|')
	for i := 0; i < n; i++ {
		b.WriteString(" --- |")
	}
	b.WriteByte('\n')
	return b.String()
}

func sanitizeMarkdownCell(s string) string {
	s = strings.ReplaceAll(s, "\r\n", " ")
	s = strings.ReplaceAll(s, "\n", " ")
	s = strings.ReplaceAll(s, "\r", " ")
	s = strings.ReplaceAll(s, "|", `\|`)
	return s
}

var errXMLLimitExceeded = errors.New("xml size limit exceeded")

func extractDOCX(ctx context.Context, path string, limits Limits) (string, error) {
	zr, err := zip.OpenReader(path)
	if err != nil {
		return "", fmt.Errorf("open docx: %w", err)
	}
	defer zr.Close()

	var docFile *zip.File
	for _, f := range zr.File {
		if f.Name == "word/document.xml" {
			docFile = f
			break
		}
	}
	if docFile == nil {
		return "", errors.New("word/document.xml not found in docx archive")
	}
	if docFile.UncompressedSize64 > uint64(limits.MaxXMLBytes) {
		return "", fmt.Errorf("word/document.xml uncompressed size %d exceeds limit of %d bytes", docFile.UncompressedSize64, limits.MaxXMLBytes)
	}

	rc, err := docFile.Open()
	if err != nil {
		return "", fmt.Errorf("open word/document.xml: %w", err)
	}
	defer rc.Close()

	dec := xml.NewDecoder(&strictLimitReader{r: rc, limit: limits.MaxXMLBytes})
	out := newOutputBuilder(limits.MaxOutputBytes)

	var (
		paraDepth    int
		inText       bool
		headingLevel int
		para         strings.Builder
		wroteAny     bool
	)

	for {
		if err := ctx.Err(); err != nil {
			return "", err
		}

		tok, err := dec.Token()
		if err != nil {
			if errors.Is(err, io.EOF) {
				break
			}
			if errors.Is(err, errXMLLimitExceeded) {
				return "", fmt.Errorf("word/document.xml exceeds limit of %d bytes", limits.MaxXMLBytes)
			}
			return "", fmt.Errorf("parse word/document.xml: %w", err)
		}

		switch t := tok.(type) {
		case xml.StartElement:
			switch t.Name.Local {
			case "p":
				// Text boxes nest paragraphs; fold them into the outer one.
				paraDepth++
				if paraDepth == 1 {
					headingLevel = 0
					para.Reset()
				}
			case "pStyle":
				if paraDepth == 1 {
					if lvl := parseHeadingLevel(t.Attr); lvl > 0 {
						headingLevel = lvl
					}
				}
			case "t":
				if paraDepth > 0 {
					inText = true
				}
			case "tab":
				if paraDepth > 0 {
					para.WriteByte('\t')
				}
			case "br", "cr":
				if paraDepth > 0 {
					para.WriteByte('\n')
				}
			}
		case xml.EndElement:
			switch t.Name.Local {
			case "t":
				inText = false
			case "p":
				if paraDepth > 1 {
					paraDepth--
					para.WriteByte('\n')
				} else if paraDepth == 1 {
					line := para.String()
					if headingLevel > 0 && strings.TrimSpace(line) != "" {
						line = strings.Repeat("#", headingLevel) + " " + strings.TrimSpace(line)
					}
					if wroteAny {
						if !out.writeString("\n\n") {
							return out.String(), nil
						}
					}
					if !out.writeString(line) {
						return out.String(), nil
					}
					wroteAny = true
					paraDepth = 0
					inText = false
					headingLevel = 0
					para.Reset()
				}
			}
		case xml.CharData:
			if paraDepth > 0 && inText && int64(para.Len()) <= limits.MaxOutputBytes {
				para.Write(t)
			}
		}
	}

	return out.String(), nil
}

func parseHeadingLevel(attrs []xml.Attr) int {
	for _, a := range attrs {
		if a.Name.Local != "val" {
			continue
		}
		v := strings.TrimSpace(a.Value)
		lower := strings.ToLower(v)
		var suffix string
		switch {
		case strings.HasPrefix(lower, "heading "):
			suffix = strings.TrimSpace(lower[len("heading "):])
		case strings.HasPrefix(lower, "heading"):
			suffix = lower[len("heading"):]
		default:
			return 0
		}
		n, err := strconv.Atoi(suffix)
		if err == nil && n >= 1 && n <= 6 {
			return n
		}
	}
	return 0
}

type strictLimitReader struct {
	r     io.Reader
	limit int64
	read  int64
}

func (s *strictLimitReader) Read(p []byte) (int, error) {
	if s.read > s.limit {
		return 0, errXMLLimitExceeded
	}
	rem := s.limit - s.read + 1
	if int64(len(p)) > rem {
		p = p[:rem]
	}
	n, err := s.r.Read(p)
	s.read += int64(n)
	if s.read > s.limit {
		return 0, errXMLLimitExceeded
	}
	return n, err
}

type outputBuilder struct {
	buf       bytes.Buffer
	limit     int
	truncated bool
}

func newOutputBuilder(limit int64) *outputBuilder {
	return &outputBuilder{limit: int(limit)}
}

func (o *outputBuilder) writeString(s string) bool {
	if o.truncated {
		return false
	}
	rem := o.limit - o.buf.Len()
	if rem <= 0 {
		o.truncated = true
		return false
	}
	if len(s) <= rem {
		o.buf.WriteString(s)
		return true
	}
	o.buf.Write(truncateUTF8([]byte(s), rem))
	o.truncated = true
	return false
}

func (o *outputBuilder) String() string {
	if o.truncated {
		return o.buf.String() + truncatedMarker
	}
	return o.buf.String()
}

const truncatedMarker = "\n[truncated: output limit reached]\n"

type boundedBuffer struct {
	buf   bytes.Buffer
	limit int
}

func (b *boundedBuffer) Write(p []byte) (int, error) {
	rem := b.limit - b.buf.Len()
	if rem > 0 {
		if len(p) > rem {
			b.buf.Write(p[:rem])
		} else {
			b.buf.Write(p)
		}
	}
	return len(p), nil
}

func (b *boundedBuffer) String() string {
	return b.buf.String()
}

func truncateUTF8(b []byte, maxBytes int) []byte {
	if len(b) <= maxBytes {
		return b
	}
	b = b[:maxBytes]
	for len(b) > 0 && !utf8.Valid(b) {
		b = b[:len(b)-1]
	}
	return b
}
