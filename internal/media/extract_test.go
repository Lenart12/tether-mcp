package media

import (
	"archive/zip"
	"bytes"
	"context"
	"fmt"
	"image"
	"image/color"
	"image/gif"
	"image/jpeg"
	"image/png"
	"os"
	"os/exec"
	"path/filepath"
	"strings"
	"testing"

	"github.com/xuri/excelize/v2"
)

func TestDetectImage(t *testing.T) {
	makeImg := func(w, h int) image.Image {
		img := image.NewRGBA(image.Rect(0, 0, w, h))
		img.Set(0, 0, color.RGBA{R: 255, A: 255})
		return img
	}

	var pngBuf bytes.Buffer
	if err := png.Encode(&pngBuf, makeImg(13, 7)); err != nil {
		t.Fatalf("encode png: %v", err)
	}

	var jpgBuf bytes.Buffer
	if err := jpeg.Encode(&jpgBuf, makeImg(9, 5), nil); err != nil {
		t.Fatalf("encode jpeg: %v", err)
	}

	var gifBuf bytes.Buffer
	if err := gif.Encode(&gifBuf, makeImg(4, 6), nil); err != nil {
		t.Fatalf("encode gif: %v", err)
	}

	// Minimal RIFF/WEBP header recognized by http.DetectContentType.
	webpHeader := []byte("RIFF\x24\x00\x00\x00WEBPVP8 \x18\x00\x00\x00")
	pngMagicOnly := []byte{0x89, 'P', 'N', 'G', '\r', '\n', 0x1a, '\n'}

	tests := []struct {
		name     string
		data     []byte
		wantMIME string
		wantW    int
		wantH    int
		wantOK   bool
	}{
		{name: "png", data: pngBuf.Bytes(), wantMIME: "image/png", wantW: 13, wantH: 7, wantOK: true},
		{name: "jpeg", data: jpgBuf.Bytes(), wantMIME: "image/jpeg", wantW: 9, wantH: 5, wantOK: true},
		{name: "gif", data: gifBuf.Bytes(), wantMIME: "image/gif", wantW: 4, wantH: 6, wantOK: true},
		{name: "webp", data: webpHeader, wantMIME: "image/webp", wantW: 0, wantH: 0, wantOK: true},
		{name: "png magic only", data: pngMagicOnly, wantMIME: "image/png", wantW: 0, wantH: 0, wantOK: true},
		{name: "plain text", data: []byte("hello world, not an image"), wantMIME: "", wantW: 0, wantH: 0, wantOK: false},
		{name: "empty", data: nil, wantMIME: "", wantW: 0, wantH: 0, wantOK: false},
	}

	for _, tc := range tests {
		t.Run(tc.name, func(t *testing.T) {
			mime, w, h, ok := DetectImage(tc.data)
			if ok != tc.wantOK || mime != tc.wantMIME || w != tc.wantW || h != tc.wantH {
				t.Fatalf("DetectImage() = (%q, %d, %d, %v), want (%q, %d, %d, %v)",
					mime, w, h, ok, tc.wantMIME, tc.wantW, tc.wantH, tc.wantOK)
			}
		})
	}
}

func TestDocumentKind(t *testing.T) {
	tests := []struct {
		path string
		want string
	}{
		{"report.pdf", "pdf"},
		{"REPORT.PDF", "pdf"},
		{"/tmp/spec.docx", "docx"},
		{"budget.xlsx", "xlsx"},
		{"macro.XLSM", "xlsx"},
		{"notes.txt", ""},
		{"noext", ""},
	}
	for _, tc := range tests {
		if got := DocumentKind(tc.path); got != tc.want {
			t.Errorf("DocumentKind(%q) = %q, want %q", tc.path, got, tc.want)
		}
	}
}

func TestExtractXLSX(t *testing.T) {
	dir := t.TempDir()
	path := filepath.Join(dir, "sample.xlsx")

	f := excelize.NewFile()
	defer f.Close()

	if err := f.SetSheetName("Sheet1", "Sales"); err != nil {
		t.Fatalf("rename sheet: %v", err)
	}
	rows := [][]any{
		{"Item", "Qty", "Notes"},
		{"Widget|A", 10, "line1\nline2"},
		{"Gadget", 25, "ok"},
		{"Extra", 99, "should be cut by row limit"},
	}
	for i, r := range rows {
		cell, _ := excelize.CoordinatesToCellName(1, i+1)
		if err := f.SetSheetRow("Sales", cell, &r); err != nil {
			t.Fatalf("set Sales row %d: %v", i+1, err)
		}
	}

	if _, err := f.NewSheet("Summary"); err != nil {
		t.Fatalf("new sheet: %v", err)
	}
	summaryHeader := []any{"Metric", "Value"}
	summaryRow := []any{"Total", 35}
	_ = f.SetSheetRow("Summary", "A1", &summaryHeader)
	_ = f.SetSheetRow("Summary", "A2", &summaryRow)

	if err := f.SaveAs(path); err != nil {
		t.Fatalf("save xlsx: %v", err)
	}

	t.Run("full multi-sheet markdown", func(t *testing.T) {
		got, err := ExtractFile(context.Background(), path, DefaultLimits())
		if err != nil {
			t.Fatalf("ExtractFile: %v", err)
		}
		for _, want := range []string{
			"## Sheet: Sales",
			"| Item | Qty | Notes |",
			"| --- | --- | --- |",
			`| Widget\|A | 10 | line1 line2 |`,
			"| Gadget | 25 | ok |",
			"## Sheet: Summary",
			"| Metric | Value |",
			"| Total | 35 |",
		} {
			if !strings.Contains(got, want) {
				t.Errorf("output missing %q\nfull output:\n%s", want, got)
			}
		}
	})

	t.Run("row and column limits", func(t *testing.T) {
		lim := DefaultLimits()
		lim.MaxRowsPerSheet = 2
		lim.MaxColsPerRow = 2
		lim.MaxSheets = 1
		got, err := ExtractFile(context.Background(), path, lim)
		if err != nil {
			t.Fatalf("ExtractFile: %v", err)
		}
		if strings.Contains(got, "Gadget") || strings.Contains(got, "Notes") || strings.Contains(got, "Summary") {
			t.Errorf("limits not enforced; output:\n%s", got)
		}
		if !strings.Contains(got, "| Item | Qty |") || !strings.Contains(got, `| Widget\|A | 10 |`) {
			t.Errorf("expected capped table; output:\n%s", got)
		}
	})

	t.Run("output byte cap", func(t *testing.T) {
		lim := DefaultLimits()
		lim.MaxOutputBytes = 40
		got, err := ExtractFile(context.Background(), path, lim)
		if err != nil {
			t.Fatalf("ExtractFile: %v", err)
		}
		body, ok := strings.CutSuffix(got, truncatedMarker)
		if !ok || len(body) > 40 {
			t.Fatalf("output %q should be at most 40 bytes plus the truncation marker", got)
		}
	})
}

func writeTestDOCX(t *testing.T, dir, name, documentXML string) string {
	t.Helper()
	path := filepath.Join(dir, name)
	file, err := os.Create(path)
	if err != nil {
		t.Fatalf("create docx: %v", err)
	}
	zw := zip.NewWriter(file)
	if documentXML != "" {
		w, err := zw.Create("word/document.xml")
		if err != nil {
			t.Fatalf("create zip entry: %v", err)
		}
		if _, err := w.Write([]byte(documentXML)); err != nil {
			t.Fatalf("write xml: %v", err)
		}
	}
	if err := zw.Close(); err != nil {
		t.Fatalf("close zip: %v", err)
	}
	if err := file.Close(); err != nil {
		t.Fatalf("close file: %v", err)
	}
	return path
}

func TestExtractDOCX(t *testing.T) {
	dir := t.TempDir()

	docXML := `<?xml version="1.0" encoding="UTF-8" standalone="yes"?>
<w:document xmlns:w="http://schemas.openxmlformats.org/wordprocessingml/2006/main">
  <w:body>
    <w:p>
      <w:pPr><w:pStyle w:val="Heading1"/></w:pPr>
      <w:r><w:t>Project Overview</w:t></w:r>
    </w:p>
    <w:p>
      <w:pPr><w:pStyle w:val="Heading2"/></w:pPr>
      <w:r><w:t>Details</w:t></w:r>
    </w:p>
    <w:p>
      <w:r><w:t>Col1</w:t><w:tab/><w:t>Col2</w:t><w:br/><w:t>Second line</w:t></w:r>
    </w:p>
  </w:body>
</w:document>`

	path := writeTestDOCX(t, dir, "sample.docx", docXML)

	t.Run("headings tabs and breaks", func(t *testing.T) {
		got, err := ExtractFile(context.Background(), path, DefaultLimits())
		if err != nil {
			t.Fatalf("ExtractFile: %v", err)
		}
		want := "# Project Overview\n\n## Details\n\nCol1\tCol2\nSecond line"
		if got != want {
			t.Fatalf("ExtractFile() =\n%q\nwant:\n%q", got, want)
		}
	})

	t.Run("xml decompression limit", func(t *testing.T) {
		// Highly compressible repeated text inside word/document.xml.
		big := `<w:document xmlns:w="http://schemas.openxmlformats.org/wordprocessingml/2006/main"><w:body><w:p><w:r><w:t>` +
			strings.Repeat("A", 10000) +
			`</w:t></w:r></w:p></w:body></w:document>`
		bombPath := writeTestDOCX(t, dir, "bomb.docx", big)

		lim := DefaultLimits()
		lim.MaxXMLBytes = 512
		if _, err := ExtractFile(context.Background(), bombPath, lim); err == nil {
			t.Fatalf("expected error when word/document.xml exceeds MaxXMLBytes")
		}
	})

	t.Run("output cap", func(t *testing.T) {
		lim := DefaultLimits()
		lim.MaxOutputBytes = 15
		got, err := ExtractFile(context.Background(), path, lim)
		if err != nil {
			t.Fatalf("ExtractFile: %v", err)
		}
		body, ok := strings.CutSuffix(got, truncatedMarker)
		if !ok || len(body) > 15 {
			t.Fatalf("output %q should be at most 15 bytes plus the truncation marker", got)
		}
	})

	t.Run("missing document.xml", func(t *testing.T) {
		emptyPath := writeTestDOCX(t, dir, "empty.docx", "")
		if _, err := ExtractFile(context.Background(), emptyPath, DefaultLimits()); err == nil {
			t.Fatalf("expected error for docx missing word/document.xml")
		}
	})
}

func TestExtractDOCXTextBox(t *testing.T) {
	path := writeTestDOCX(t, t.TempDir(), "box.docx", `<w:document xmlns:w="http://schemas.openxmlformats.org/wordprocessingml/2006/main"><w:body>`+
		`<w:p><w:r><w:t>Before</w:t></w:r><w:r><w:txbxContent><w:p><w:r><w:t>BOX</w:t></w:r></w:p></w:txbxContent></w:r><w:r><w:t>After</w:t></w:r></w:p>`+
		`</w:body></w:document>`)
	got, err := ExtractFile(context.Background(), path, DefaultLimits())
	if err != nil || !strings.Contains(got, "Before") || !strings.Contains(got, "BOX") || !strings.Contains(got, "After") {
		t.Fatalf("got %q, %v", got, err)
	}
}

func makeMinimalPDF(text string) []byte {
	stream := fmt.Sprintf("BT /F1 12 Tf 72 720 Td (%s) Tj ET\n", text)
	var b bytes.Buffer
	b.WriteString("%PDF-1.4\n")

	offsets := make([]int, 0, 5)
	addObj := func(body string) {
		offsets = append(offsets, b.Len())
		fmt.Fprintf(&b, "%d 0 obj\n%s\nendobj\n", len(offsets), body)
	}

	addObj("<< /Type /Catalog /Pages 2 0 R >>")
	addObj("<< /Type /Pages /Kids [3 0 R] /Count 1 >>")
	addObj("<< /Type /Page /Parent 2 0 R /MediaBox [0 0 612 792] /Contents 4 0 R /Resources << /Font << /F1 5 0 R >> >> >>")
	addObj(fmt.Sprintf("<< /Length %d >>\nstream\n%sendstream", len(stream), stream))
	addObj("<< /Type /Font /Subtype /Type1 /BaseFont /Helvetica >>")

	xrefOffset := b.Len()
	fmt.Fprintf(&b, "xref\n0 %d\n0000000000 65535 f \n", len(offsets)+1)
	for _, off := range offsets {
		fmt.Fprintf(&b, "%010d 00000 n \n", off)
	}
	fmt.Fprintf(&b, "trailer\n<< /Size %d /Root 1 0 R >>\nstartxref\n%d\n%%%%EOF\n", len(offsets)+1, xrefOffset)
	return b.Bytes()
}

func TestExtractPDF(t *testing.T) {
	dir := t.TempDir()
	pdfPath := filepath.Join(dir, "hello.pdf")
	if err := os.WriteFile(pdfPath, makeMinimalPDF("Hello Tether PDF"), 0o600); err != nil {
		t.Fatalf("write pdf: %v", err)
	}

	t.Run("missing pdftotext binary", func(t *testing.T) {
		t.Setenv("PATH", "")
		_, err := ExtractFile(context.Background(), pdfPath, DefaultLimits())
		if err == nil || !strings.Contains(err.Error(), "pdftotext not found") {
			t.Fatalf("expected pdftotext not found error, got: %v", err)
		}
	})

	if _, err := exec.LookPath("pdftotext"); err != nil {
		t.Skip("pdftotext not installed; skipping live PDF extraction tests")
	}

	t.Run("extract minimal pdf", func(t *testing.T) {
		got, err := ExtractFile(context.Background(), pdfPath, DefaultLimits())
		if err != nil {
			t.Fatalf("ExtractFile: %v", err)
		}
		if !strings.Contains(got, "Hello Tether PDF") {
			t.Fatalf("expected extracted text to contain %q, got %q", "Hello Tether PDF", got)
		}
	})

	t.Run("missing pdf file", func(t *testing.T) {
		if _, err := ExtractFile(context.Background(), filepath.Join(dir, "nope.pdf"), DefaultLimits()); err == nil {
			t.Fatalf("expected error for missing pdf file")
		}
	})

	t.Run("output byte cap", func(t *testing.T) {
		lim := DefaultLimits()
		lim.MaxOutputBytes = 5
		got, err := ExtractFile(context.Background(), pdfPath, lim)
		if err != nil {
			t.Fatalf("ExtractFile: %v", err)
		}
		body, ok := strings.CutSuffix(got, truncatedMarker)
		if !ok || len(body) > 5 {
			t.Fatalf("output %q should be at most 5 bytes plus the truncation marker", got)
		}
	})
}

func TestExtractFileLimitsAndErrors(t *testing.T) {
	dir := t.TempDir()

	txtPath := filepath.Join(dir, "plain.txt")
	if err := os.WriteFile(txtPath, []byte("hello"), 0o600); err != nil {
		t.Fatalf("write txt: %v", err)
	}
	if _, err := ExtractFile(context.Background(), txtPath, DefaultLimits()); err == nil {
		t.Fatalf("expected error for unsupported extension")
	}

	docxPath := writeTestDOCX(t, dir, "small.docx", `<w:document xmlns:w="http://schemas.openxmlformats.org/wordprocessingml/2006/main"><w:body><w:p><w:r><w:t>hi</w:t></w:r></w:p></w:body></w:document>`)
	lim := DefaultLimits()
	lim.MaxFileBytes = 10
	if _, err := ExtractFile(context.Background(), docxPath, lim); err == nil {
		t.Fatalf("expected error when file exceeds MaxFileBytes")
	}

	ctx, cancel := context.WithCancel(context.Background())
	cancel()
	if _, err := ExtractFile(ctx, docxPath, DefaultLimits()); err == nil {
		t.Fatalf("expected error for cancelled context")
	}
}
