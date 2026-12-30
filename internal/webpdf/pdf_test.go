package webpdf

import (
	"context"
	"os"
	"os/exec"
	"strings"
	"testing"
	"unicode/utf8"

	"github.com/omnara-ai/omnara/internal/testutil"
	"github.com/stretchr/testify/require"
)

func TestChildMemoryFailure(t *testing.T) {
	if os.Args[len(os.Args)-1] == "pdf-runtime-exit" {
		os.Exit(2)
	}
	cmd := exec.CommandContext(t.Context(), os.Args[0], "-test.run=^TestChildMemoryFailure$", "--", "pdf-runtime-exit")
	var exit *exec.ExitError
	require.ErrorAs(t, cmd.Run(), &exit)
	const virtualAlloc = "runtime: VirtualAlloc of 65536 bytes failed with errno="
	for _, tc := range []struct {
		stderr string
		want   error
	}{
		{"panic: cannot allocate memory\n\ngoroutine 1", ErrMemoryLimit},
		{"fatal error: runtime: out of memory\n", ErrMemoryLimit},
		{"fatal error: runtime: cannot allocate memory\n", ErrMemoryLimit},
		{virtualAlloc + "1455\nfatal error: out of memory\n", ErrMemoryLimit},
		{virtualAlloc + "8\r\nfatal error: out of memory\r\n", ErrMemoryLimit},
		{virtualAlloc + "487\nfatal error: runtime: failed to commit pages\n", ErrReader},
		{virtualAlloc + "8\nunrelated\nfatal error: out of memory\n", ErrReader},
		{"panic: not out of memory\n", ErrReader},
		{"panic: unrelated\n\nfatal error: runtime: out of memory", ErrReader},
		{"", ErrReader},
	} {
		exit.Stderr = []byte(tc.stderr)
		require.ErrorIs(t, childError(exit), tc.want)
	}
}

func TestChildExtraction(t *testing.T) {
	binary := testutil.PDFBinary(t)
	body := testutil.SamplePDF()
	ctx, cancel := context.WithCancel(t.Context())
	cancel()
	_, err := Extract(ctx, binary, body)
	require.ErrorIs(t, err, context.Canceled)
	expired, stop := context.WithTimeout(t.Context(), 0)
	defer stop()
	_, err = Extract(expired, binary, body)
	require.ErrorIs(t, err, context.DeadlineExceeded)
	doc, err := Extract(t.Context(), binary, body)
	require.NoError(t, err)
	require.False(t, doc.Partial)
	require.Contains(t, doc.Text, "[Page 1 of 1]")
	require.Contains(t, doc.Text, "Native PDF text")
}

func TestPDFPageAndTextLimits(t *testing.T) {
	doc, err := collect(t.Context(), maxPages+1, func(i int) (string, error) {
		require.Less(t, i, maxPages)
		if i == 0 {
			return "", nil
		}
		return "ok", nil
	})
	require.NoError(t, err)
	require.True(t, doc.Partial)
	require.Contains(t, doc.Text, "[no readable text on this page]")
	require.Contains(t, doc.Text, "[Page 200 of 201]")
	_, err = collect(t.Context(), 1, func(int) (string, error) { return "", nil })
	require.ErrorIs(t, err, ErrNoText)
	doc, err = collect(t.Context(), 1, func(int) (string, error) { return strings.Repeat("界", MaxTextBytes/3+1), nil })
	require.NoError(t, err)
	require.True(t, doc.Partial)
	require.True(t, utf8.ValidString(doc.Text))
	require.LessOrEqual(t, len(doc.Text), MaxTextBytes)
}

func TestPageFailuresAndPageLimit(t *testing.T) {
	for _, tc := range []struct {
		name          string
		pages         int
		readErr, want error
	}{
		{"empty document", 0, nil, ErrInvalid},
		{"failed read", 2, ErrReader, ErrInvalid},
		{"no text", maxPages, nil, ErrNoText},
		{"beyond limit", maxPages + 1, nil, ErrPageLimit},
		{"last page canceled", 1, context.Canceled, context.Canceled},
	} {
		t.Run(tc.name, func(t *testing.T) {
			_, err := collect(t.Context(), tc.pages, func(i int) (string, error) {
				require.Less(t, i, maxPages)
				return "", tc.readErr
			})
			require.ErrorIs(t, err, tc.want)
		})
	}
	doc, err := collect(t.Context(), 2, func(i int) (string, error) {
		if i == 0 {
			return "", ErrInvalid
		}
		return "Evidence", nil
	})
	require.NoError(t, err)
	require.True(t, doc.Partial)
	require.Contains(t, doc.Text, "Evidence")
}
