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
	"os/signal"
	"runtime"
	"strings"
	"syscall"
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
	MaxInputBytes       = 16 * 1024 * 1024
	MaxTextBytes        = 2 * 1024 * 1024
	maxPages            = 200
	maxCPUSeconds       = 12
	timeout             = 15 * time.Second
	childArg            = "--web-pdf-text"
	exitEncrypted       = 10
	exitNoText          = 11
	exitInvalid         = 12
	exitReader          = 13
	exitPageLimit       = 14
	exitProcessingLimit = 15
)

var (
	ErrEncrypted       = errors.New("PDF requires a password or has unsupported encryption")
	ErrNoText          = errors.New("PDF has no extractable text; it may be scanned")
	ErrPageLimit       = fmt.Errorf("no text found in the first %d PDF pages", maxPages)
	ErrProcessingLimit = errors.New("PDF extraction exceeded its processing time limit")
	ErrMemoryLimit     = errors.New("PDF reader ran out of memory")
	ErrTerminated      = errors.New("PDF extraction stopped before completion")
	ErrInvalid         = errors.New("PDF could not be decoded")
	ErrReader          = errors.New("PDF reader unavailable")

	childErrors = map[int]error{
		exitEncrypted:       ErrEncrypted,
		exitNoText:          ErrNoText,
		exitInvalid:         ErrInvalid,
		exitPageLimit:       ErrPageLimit,
		exitProcessingLimit: ErrProcessingLimit,
	}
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
		for code, cause := range childErrors {
			if errors.Is(err, cause) {
				os.Exit(code)
			}
		}
		os.Exit(exitReader)
	}
	os.Exit(0)
}

func limitProcess() error {
	if cpuLimitSignal != nil {
		ch := make(chan os.Signal, 1)
		signal.Notify(ch, cpuLimitSignal)
		go func() {
			<-ch
			os.Exit(exitProcessingLimit)
		}()
	}
	return setProcessLimits()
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
	if ctx.Err() != nil {
		return ErrProcessingLimit
	}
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
	childCtx, cancel := context.WithTimeout(ctx, timeout)
	defer cancel()
	cmd := exec.CommandContext(childCtx, binary, childArg)
	cmd.Env = []string{"GOMEMLIMIT=384MiB", "GOMAXPROCS=1"}
	cmd.Stdin = bytes.NewReader(body)
	output, err := cmd.Output()
	if ctx.Err() != nil {
		return Document{}, ctx.Err()
	}
	if childCtx.Err() != nil {
		return Document{}, ErrProcessingLimit
	}
	if err != nil {
		return Document{}, childError(err)
	}
	var result Document
	if err := json.Unmarshal(output, &result); err != nil || len(result.Text) > MaxTextBytes || result.Text == "" {
		return Document{}, ErrReader
	}
	return result, nil
}

func childError(err error) error {
	var exit *exec.ExitError
	if !errors.As(err, &exit) {
		return ErrReader
	}
	if cause, ok := childErrors[exit.ExitCode()]; ok {
		return cause
	}
	if exit.ExitCode() == 2 && memoryFailure(exit.Stderr) {
		return ErrMemoryLimit
	}
	if status, ok := exit.Sys().(syscall.WaitStatus); ok && status.Signaled() {
		switch os.Signal(status.Signal()) {
		case cpuLimitSignal:
			return ErrProcessingLimit
		case os.Kill:
			return ErrTerminated
		}
	}
	if runtime.GOOS == "windows" && exit.UserTime() >= maxCPUSeconds*time.Second {
		return ErrProcessingLimit
	}
	return ErrReader
}

func memoryFailure(stderr []byte) bool {
	line, rest, _ := bytes.Cut(stderr, []byte("\n"))
	message := strings.TrimSuffix(string(line), "\r")
	if strings.HasPrefix(message, "runtime: VirtualAlloc of ") {
		next, _, _ := bytes.Cut(rest, []byte("\n"))
		return strings.TrimSuffix(string(next), "\r") == "fatal error: out of memory"
	}
	if message == "panic: cannot allocate memory" {
		return true
	}
	return (strings.HasPrefix(message, "runtime: ") || strings.HasPrefix(message, "fatal error: ")) &&
		(strings.Contains(message, "out of memory") || strings.Contains(message, "cannot allocate memory"))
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
