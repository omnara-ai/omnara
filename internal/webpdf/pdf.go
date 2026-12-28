package webpdf

import (
	"bytes"
	"context"
	"encoding/json"
	"errors"
	"fmt"
	"io"
	"os"
	"os/exec"
	"strings"
	"time"

	pdferrors "github.com/klippa-app/go-pdfium/errors"
	"github.com/klippa-app/go-pdfium/requests"
	"github.com/klippa-app/go-pdfium/webassembly"
	"github.com/omnara-ai/omnara/internal/textutil"
	"github.com/tetratelabs/wazero"
	"github.com/tetratelabs/wazero/api"
	"github.com/tetratelabs/wazero/experimental"
)

const (
	MaxInputBytes = 16 * 1024 * 1024
	MaxTextBytes  = 2 * 1024 * 1024
	maxPages      = 200
	timeout       = 15 * time.Second
	childArg      = "--web-pdf-text"
	exitEncrypted = 10
	exitNoText    = 11
	exitInvalid   = 12
	exitReader    = 13
	exitPageLimit = 14
)

var (
	ErrEncrypted = errors.New("PDF requires a password or has unsupported encryption")
	ErrNoText    = errors.New("PDF has no extractable text; it may be scanned")
	ErrPageLimit = fmt.Errorf("no text found in the first %d PDF pages", maxPages)
	ErrInvalid   = errors.New("PDF could not be decoded")
	ErrReader    = errors.New("PDF reader unavailable")
)

type Document struct {
	Text    string
	Partial bool
}

func RunChild() {
	if len(os.Args) != 2 || os.Args[1] != childArg {
		return
	}
	if err := run(); err != nil {
		switch {
		case errors.Is(err, ErrEncrypted):
			os.Exit(exitEncrypted)
		case errors.Is(err, ErrNoText):
			os.Exit(exitNoText)
		case errors.Is(err, ErrInvalid):
			os.Exit(exitInvalid)
		case errors.Is(err, ErrPageLimit):
			os.Exit(exitPageLimit)
		default:
			os.Exit(exitReader)
		}
	}
	os.Exit(0)
}

func run() error {
	if err := limitProcess(); err != nil {
		return err
	}
	b, err := io.ReadAll(io.LimitReader(os.Stdin, MaxInputBytes+1))
	if err != nil || len(b) > MaxInputBytes {
		return ErrInvalid
	}
	ctx, cancel := context.WithTimeout(context.Background(), timeout)
	defer cancel()
	doc, err := read(ctx, b)
	if err != nil {
		return err
	}
	return json.NewEncoder(os.Stdout).Encode(doc)
}

func Extract(ctx context.Context, binary string, body []byte) (Document, error) {
	if len(body) > MaxInputBytes {
		return Document{}, ErrInvalid
	}
	if binary == "" {
		var err error
		binary, err = os.Executable()
		if err != nil {
			return Document{}, ErrReader
		}
	}
	ctx, cancel := context.WithTimeout(ctx, timeout)
	defer cancel()
	cmd := exec.CommandContext(ctx, binary, childArg)
	cmd.Env = []string{"GOMEMLIMIT=384MiB", "GOMAXPROCS=1"}
	cmd.Stdin = bytes.NewReader(body)
	output, err := cmd.Output()
	if ctx.Err() != nil {
		return Document{}, ctx.Err()
	}
	if err != nil {
		var exit *exec.ExitError
		if errors.As(err, &exit) {
			switch exit.ExitCode() {
			case exitEncrypted:
				return Document{}, ErrEncrypted
			case exitNoText:
				return Document{}, ErrNoText
			case exitPageLimit:
				return Document{}, ErrPageLimit
			case exitInvalid:
				return Document{}, ErrInvalid
			}
		}
		return Document{}, ErrReader
	}
	var result Document
	if err := json.Unmarshal(output, &result); err != nil || len(result.Text) > MaxTextBytes || result.Text == "" {
		return Document{}, ErrReader
	}
	return result, nil
}

func read(ctx context.Context, b []byte) (Document, error) {
	rc := wazero.NewRuntimeConfig().WithCoreFeatures(api.CoreFeaturesV2 | experimental.CoreFeaturesExceptionHandling).
		WithMemoryLimitPages(2048).WithCloseOnContextDone(true)
	pool, err := webassembly.Init(webassembly.Config{
		Context: ctx, RuntimeConfig: rc, FSConfig: wazero.NewFSConfig(), MaxTotal: 1, MaxIdle: 1,
		Stdout: io.Discard, Stderr: io.Discard,
	})
	if err != nil {
		return Document{}, err
	}
	defer func() { _ = pool.Close() }()
	inst, err := pool.GetInstance(timeout)
	if err != nil {
		return Document{}, err
	}
	defer func() { _ = inst.Close() }()
	doc, err := inst.OpenDocument(&requests.OpenDocument{File: &b})
	if err != nil {
		if errors.Is(err, pdferrors.ErrPassword) || errors.Is(err, pdferrors.ErrSecurity) {
			return Document{}, ErrEncrypted
		}
		return Document{}, ErrInvalid
	}
	defer func() { _, _ = inst.FPDF_CloseDocument(&requests.FPDF_CloseDocument{Document: doc.Document}) }()
	pc, err := inst.FPDF_GetPageCount(&requests.FPDF_GetPageCount{Document: doc.Document})
	if err != nil {
		return Document{}, ErrInvalid
	}
	return collect(ctx, pc.PageCount, func(index int) (string, error) {
		page, err := inst.GetPageText(&requests.GetPageText{
			Page: requests.Page{ByIndex: &requests.PageByIndex{Document: doc.Document, Index: index}},
		})
		if err != nil {
			return "", err
		}
		return page.Text, nil
	})
}

func collect(ctx context.Context, pages int, page func(int) (string, error)) (Document, error) {
	var b strings.Builder
	if pages <= 0 {
		return Document{}, ErrInvalid
	}
	partial, readable, readFailure := pages > maxPages, false, false
	for i := range min(pages, maxPages) {
		if err := ctx.Err(); err != nil {
			return Document{}, err
		}
		value, err := page(i)
		if ctx.Err() != nil {
			return Document{}, ctx.Err()
		}
		if errors.Is(err, context.Canceled) || errors.Is(err, context.DeadlineExceeded) {
			return Document{}, err
		}
		value = strings.TrimSpace(strings.ReplaceAll(strings.ToValidUTF8(value, "�"), "\x00", ""))
		if err != nil || value == "" {
			readFailure = readFailure || err != nil
			partial = true
			value = "[no readable text on this page]"
		} else {
			readable = true
		}
		header := fmt.Sprintf("\n\n[Page %d of %d]\n", i+1, pages)
		available := MaxTextBytes - b.Len() - len(header)
		if available <= 0 {
			partial = true
			break
		}
		b.WriteString(header)
		b.WriteString(textutil.TruncateBytes(value, available))
		if len(value) > available {
			partial = true
			break
		}
	}
	if !readable {
		if readFailure {
			return Document{}, ErrInvalid
		}
		if pages > maxPages {
			return Document{}, ErrPageLimit
		}
		return Document{}, ErrNoText
	}
	return Document{Text: strings.TrimSpace(b.String()), Partial: partial}, nil
}
