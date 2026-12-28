package testutil

import (
	"bytes"
	"fmt"
	"os"
	"os/exec"
	"path/filepath"
	"testing"
)

func PDFBinary(t *testing.T) string {
	t.Helper()
	if binary := os.Getenv("OMNARA_TEST_PDF_BINARY"); binary != "" {
		return binary
	}
	binary := filepath.Join(t.TempDir(), "webpdf.exe")
	build := exec.CommandContext(t.Context(), "go", "build", "-o", binary,
		"github.com/omnara-ai/omnara/internal/webpdf/testdata/child")
	if output, err := build.CombinedOutput(); err != nil {
		t.Fatalf("build PDF reader: %v\n%s", err, output)
	}
	return binary
}

func SamplePDF() []byte {
	var buf bytes.Buffer
	buf.WriteString("%PDF-1.4\n")
	text := "BT /F1 18 Tf 25 100 Td (Native PDF text) Tj ET"
	var offsets []int
	for i, object := range []string{
		"<< /Type /Catalog /Pages 2 0 R >>",
		"<< /Type /Pages /Count 1 /Kids [3 0 R] >>",
		"<< /Type /Page /Parent 2 0 R /MediaBox [0 0 300 200] /Contents 4 0 R " +
			"/Resources << /Font << /F1 5 0 R >> >> >> >>",
		fmt.Sprintf("<< /Length %d >>\nstream\n%s\nendstream", len(text), text),
		"<< /Type /Font /Subtype /Type1 /BaseFont /Helvetica >>",
	} {
		offsets = append(offsets, buf.Len())
		fmt.Fprintf(&buf, "%d 0 obj\n%s\nendobj\n", i+1, object)
	}
	pos := buf.Len()
	buf.WriteString("xref\n0 6\n0000000000 65535 f \n")
	for _, offset := range offsets {
		fmt.Fprintf(&buf, "%010d 00000 n \n", offset)
	}
	fmt.Fprintf(&buf, "trailer\n<< /Size 6 /Root 1 0 R >>\nstartxref\n%d\n%%%%EOF\n", pos)
	return buf.Bytes()
}
