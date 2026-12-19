package document

import (
	"bytes"
	"errors"
	"fmt"
	"image/jpeg"
	"os/exec"
	"strings"
	"testing"

	"mail-mcp/internal/domain"
)

func samplePDF() []byte {
	stream := "BT /F1 14 Tf 30 80 Td (Only page one) Tj ET"
	objects := []string{
		"<< /Type /Catalog /Pages 2 0 R >>",
		"<< /Type /Pages /Count 2 /Kids [3 0 R 4 0 R] >>",
		"<< /Type /Page /Parent 2 0 R /MediaBox [0 0 200 100] /Resources << /Font << /F1 5 0 R >> >> /Contents 6 0 R >>",
		"<< /Type /Page /Parent 2 0 R /MediaBox [0 0 200 100] /Resources << >> >>",
		"<< /Type /Font /Subtype /Type1 /BaseFont /Helvetica >>",
		fmt.Sprintf("<< /Length %d >>\nstream\n%s\nendstream", len(stream), stream),
	}
	var buf, xref bytes.Buffer
	buf.WriteString("%PDF-1.4\n")
	for i, obj := range objects {
		fmt.Fprintf(&xref, "%010d 00000 n \n", buf.Len())
		fmt.Fprintf(&buf, "%d 0 obj\n%s\nendobj\n", i+1, obj)
	}
	fmt.Fprintf(&buf, "xref\n0 7\n0000000000 65535 f \n%strailer\n<< /Size 7 /Root 1 0 R >>\nstartxref\n%d\n%%%%EOF\n", xref.String(), buf.Len())
	return buf.Bytes()
}

func TestPDFPages(t *testing.T) {
	if _, err := exec.LookPath("pdfinfo"); err != nil {
		t.Skip("requires poppler-utils")
	}
	file := domain.AttachmentFile{Format: "pdf", Data: samplePDF()}
	read := func(page int, view string) (Page, error) {
		return Read(t.Context(), file, domain.AttachmentRequest{Page: page, View: view})
	}
	first, err := read(1, "text")
	if err != nil || first.Pages != 2 || first.NextPage != 2 || !strings.Contains(first.Text, "Only page one") || len(first.Image) != 0 {
		t.Fatalf("first page: %v", err)
	}
	second, err := read(2, "text")
	if err != nil || second.Text != "" || second.Warning == "" || len(second.Image) != 0 || second.NextPage != 0 {
		t.Fatalf("blank page: %v", err)
	}
	if _, err = read(3, "text"); !errors.Is(err, ErrPage) {
		t.Fatalf("page 3: %v", err)
	}
	picture, err := read(1, "image")
	if err != nil {
		t.Fatal(err)
	}
	cfg, err := jpeg.DecodeConfig(bytes.NewReader(picture.Image))
	if err != nil || cfg.Width > 1800 || picture.Text != "" {
		t.Fatal("invalid rendered preview")
	}
	file.Data = []byte("%PDF-1.4\nprivate")
	if _, err = read(1, "text"); !errors.Is(err, errInvalid) {
		t.Fatal("bad PDF accepted or raw error returned")
	}
}
