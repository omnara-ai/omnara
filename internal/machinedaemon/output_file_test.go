package machinedaemon

import (
	"bytes"
	"encoding/json"
	"errors"
	"io"
	"math"
	"os"
	"path/filepath"
	"runtime"
	"strings"
	"testing"
	"time"
	"unicode/utf8"

	"github.com/omnara-ai/omnara/internal/machinedaemon/localstore"
	"github.com/omnara-ai/omnara/internal/processaction"
	"github.com/stretchr/testify/require"
)

func (o *processOutput) Slice(cursor int64, maxBytes int) (string, int64, int64, bool, error) {
	window, err := o.Window(cursor, maxBytes, 0)
	return window.Output, window.Start, window.Next, window.Truncated, err
}

func TestTerminalResultMakesOutputReadFailureExplicit(t *testing.T) {
	t.Parallel()

	path := filepath.Join(t.TempDir(), "output.buf")
	data := []byte("captured")
	require.NoError(t, writeProcessOutputFile(path, data, 0))
	require.NoError(t, os.Remove(path))
	exitCode := 0
	result, exit := captureTerminalResult(
		&localProcessRunner{output: processOutput{path: path, endOffset: int64(len(data)), closed: true}},
		processRunnerExit{State: "exited", ExitCode: &exitCode},
		nil,
		processaction.MaxObservationBytes,
		0,
	)
	require.Equal(t, "output_capture_failed", exit.StateReasonCode, "terminal exit did not retain output failure: %+v",
		exit)
	require.NotEmpty(t, exit.StateReasonMessage, "terminal exit did not retain output failure: %+v", exit)
	require.Error(t, exit.WaitErr, "terminal exit did not retain output failure: %+v", exit)
	var observation struct {
		Output    string `json:"output"`
		Error     string `json:"error"`
		Truncated bool   `json:"truncated"`
	}
	require.NoError(t, json.Unmarshal(result, &observation))
	require.Empty(t, observation.Output, "terminal result hid output failure: %s", result)
	require.NotEmpty(t, observation.Error, "terminal result hid output failure: %s", result)
	require.True(t, observation.Truncated, "terminal result hid output failure: %s", result)
}

func TestTerminalResultRetainsPrimaryReasonAndOutputFailure(t *testing.T) {
	t.Parallel()

	captureErr := errors.New("disk full")
	result, exit := captureTerminalResult(
		nil,
		processRunnerExit{
			State:              "failed",
			StateReasonCode:    "timeout",
			StateReasonMessage: "process timed out",
		},
		captureErr,
		0,
		0,
	)
	require.Equal(t, "timeout", exit.StateReasonCode, "terminal exit lost one failure: %+v", exit)
	require.Equal(t, "process timed out; output capture failed: disk full", exit.StateReasonMessage,
		"terminal exit lost one failure: %+v", exit)
	require.ErrorIs(t, exit.WaitErr, captureErr, "terminal exit lost one failure: %+v", exit)
	var observation struct {
		Error     string `json:"error"`
		Truncated bool   `json:"truncated"`
	}
	require.NoError(t, json.Unmarshal(result, &observation))
	require.Equal(t, exit.StateReasonMessage, observation.Error, "terminal result lost one failure: %s", result)
	require.True(t, observation.Truncated, "terminal result lost one failure: %s", result)
}

func TestProcessOutputSliceCannotOverflowAtProtocolBoundary(t *testing.T) {
	t.Parallel()

	output := newTestProcessOutput(t)
	_, err := output.Write([]byte("bounded"))
	require.NoError(t, err)
	got, start, next, truncated, err := output.Slice(0, math.MaxInt)
	require.NoError(t, err)
	require.Equal(t, "bounded", got, "slice")
	require.Equal(t, int64(0), start, "slice")
	require.Equal(t, int64(len("bounded")), next, "slice")
	require.False(t, truncated, "slice")
}

func TestProcessOutputReplacesInvalidUTF8WithoutChangingByteCursors(
	t *testing.T,
) {
	t.Parallel()

	output := newTestProcessOutput(t)
	_, err := output.Write([]byte("a\xe2\x82"))
	require.NoError(t, err, "write partial UTF-8")
	got, start, next, truncated, err := output.Slice(1, 2)
	require.NoError(t, err)
	require.Equal(t, "\uFFFD", got, "slice")
	require.Equal(t, int64(1), start, "slice")
	require.Equal(t, int64(3), next, "slice")
	require.False(t, truncated, "slice")
}

func TestProcessOutputReplacesNULWithoutChangingByteCursors(t *testing.T) {
	t.Parallel()

	output := newTestProcessOutput(t)
	_, err := output.Write([]byte("a\x00b\x00\x00c\xff"))
	require.NoError(t, err, "write NUL output")
	got, start, next, truncated, err := output.Slice(1, 5)
	require.NoError(t, err)
	require.Equal(t, "␀b␀␀c", got, "slice")
	require.Equal(t, int64(1), start, "slice")
	require.Equal(t, int64(6), next, "slice")
	require.True(t, truncated, "slice")
	got, start, next, truncated, err = output.Slice(next, 64)
	require.NoError(t, err)
	if got != "\uFFFD" || start != 6 || next != 7 || truncated {
		t.Fatalf("tail slice=%q start=%d next=%d truncated=%v", got, start, next, truncated)
	}
}

func TestProcessOutputCompactionPublishesOneAtomicGeneration(t *testing.T) {
	path := filepath.Join(t.TempDir(), "output.buf")
	oldData := []byte("old-window")
	require.NoError(t, writeProcessOutputFile(path, oldData, 0), "write initial output")

	injected := errors.New("injected replacement failure")
	newData := []byte("new-window")
	_, err := replaceProcessOutputFile(path, 30, int64(len(newData)), func(candidate *os.File) error {
		require.NoError(t, writeFull(candidate, newData))
		info, err := candidate.Stat()
		require.NoError(t, err)
		if info.Mode().Perm() != 0o600 {
			t.Fatalf("replacement mode = %o, want 600", info.Mode().Perm())
		}
		body := make([]byte, info.Size())
		_, err = candidate.ReadAt(body, 0)
		require.NoError(t, err)
		data, baseOffset, decodeErr := decodeTestProcessOutputFile(body)
		require.NoError(t, decodeErr, "decode replacement candidate")
		require.Equal(t, string(newData), string(data), "replacement candidate data=%q", data)
		require.Equal(t, int64(30), baseOffset, "replacement candidate data=%q", data)
		require.Equal(t, 30+int64(len(newData)), baseOffset+int64(len(data)), "replacement candidate data=%q", data)
		return injected
	})
	require.ErrorIs(t, err, injected, "replacement error = %v, want injected failure", err)
	data, baseOffset, err := readTestProcessOutputFile(path)
	require.NoError(t, err, "read output after failed replacement")
	require.Equal(t, string(oldData), string(data), "failed replacement mixed generations: data=%q", data)
	require.Equal(t, int64(0), baseOffset, "failed replacement mixed generations: data=%q", data)
	require.Equal(t, int64(len(oldData)), baseOffset+int64(len(data)), "failed replacement mixed generations: data=%q",
		data)

	require.NoError(t, writeProcessOutputFile(path, newData, 30), "publish compacted output")
	data, baseOffset, err = readTestProcessOutputFile(path)
	require.NoError(t, err, "read compacted output")
	require.Equal(t, string(newData), string(data), "compacted output data=%q", data)
	require.Equal(t, int64(30), baseOffset, "compacted output data=%q", data)
	require.Equal(t, 30+int64(len(newData)), baseOffset+int64(len(data)), "compacted output data=%q", data)
}

func TestProcessOutputOpenRequiresMatchingDurableCursorRange(t *testing.T) {
	path := filepath.Join(t.TempDir(), "output.buf")
	require.NoError(t, writeProcessOutputFile(path, []byte("abc"), 30), "write initial output")
	file, err := openProcessOutputAppendFile(path, 30, 33)
	require.NoError(t, err, "open matching process output")
	require.NoError(t, file.Close(), "close matching process output")
	if file, err := openProcessOutputAppendFile(path, 31, 33); err == nil {
		_ = file.Close()
		t.Fatal("open with a conflicting live cursor range succeeded")
	}
}

func TestProcessOutputSliceRejectsChangedDurableCursorRange(t *testing.T) {
	t.Parallel()

	path := filepath.Join(t.TempDir(), "output.buf")
	require.NoError(t, writeProcessOutputFile(path, []byte("abc"), 0), "write process output")
	output := processOutput{path: path, endOffset: 3, closed: true}
	require.NoError(t, os.Truncate(path, processOutputHeaderSize+1), "truncate process output")
	if got, start, next, truncated, err := output.Slice(0,
		64); err == nil || got != "" || start != 0 || next != 0 || !truncated {
		t.Fatalf("changed slice=%q start=%d next=%d truncated=%t error=%v", got, start, next, truncated, err)
	}
}

func TestProcessOutputRecoveryRequiresPrivateFile(t *testing.T) {
	if runtime.GOOS == "windows" {
		t.Skip("Windows privacy is enforced by ACL rather than chmod")
	}
	path := filepath.Join(t.TempDir(), "output.buf")
	require.NoError(t, writeProcessOutputFile(path, []byte("private output"), 0), "write process output")
	require.NoError(t, os.Chmod(path, 0o644), "broaden process output permissions")
	_, _, err := readTestProcessOutputFile(path)
	require.Error(t, err, "recovery accepted broadly readable process output")
}

func TestProcessOutputRejectsCorruptSelfDescribingHeader(t *testing.T) {
	header, err := encodeProcessOutputHeader(7)
	require.NoError(t, err, "encode output")
	body := append(header, []byte("output")...)
	body[8] ^= 0xff
	_, _, err = decodeTestProcessOutputFile(body)
	require.Error(t, err, "corrupt output cursor header was accepted")
}

func TestReadProcessOutputSnapshotUsesDurableCursorRange(t *testing.T) {
	t.Parallel()

	dir := t.TempDir()
	path := filepath.Join(dir, localstore.OutputBufferFileName)
	require.NoError(t, writeProcessOutputFile(path, []byte("retained"), 17))
	root, err := os.OpenRoot(dir)
	require.NoError(t, err)
	defer func() { _ = root.Close() }()
	output, start, next, truncated, err := readProcessOutputSnapshot(root, 0, 64)
	require.NoError(t, err)
	require.Equal(t, "retained", output, "recovered slice")
	require.Equal(t, int64(17), start, "recovered slice")
	require.Equal(t, int64(25), next, "recovered slice")
	require.True(t, truncated, "recovered slice")
}

func TestProcessOutputSnapshotRacingAppendSeesAStablePrefix(t *testing.T) {
	dir := t.TempDir()
	path := filepath.Join(dir, "output.buf")
	require.NoError(t, writeProcessOutputFile(path, nil, 0))
	output := processOutput{
		path:         path,
		limit:        64 * 1024,
		syncBytes:    64 * 1024,
		syncInterval: time.Hour,
	}
	t.Cleanup(func() { _ = output.Close() })
	root, err := os.OpenRoot(dir)
	require.NoError(t, err)
	t.Cleanup(func() { _ = root.Close() })

	var expected []byte
	for i := range 200 {
		expected = append(expected, bytes.Repeat([]byte{byte('a' + i%26)}, 31)...)
	}
	writeDone := make(chan error, 1)
	go func() {
		for offset := 0; offset < len(expected); offset += 31 {
			if _, err := output.Write(expected[offset : offset+31]); err != nil {
				writeDone <- err
				return
			}
		}
		writeDone <- nil
	}()

	for {
		got, start, next, truncated, err := readProcessOutputSnapshot(root, 0, len(expected))
		require.NoError(t, err)
		require.Equal(t, int64(0), start, "snapshot start")
		require.Equal(t, int64(len(got)), next, "snapshot start")
		require.False(t, truncated, "snapshot start")
		require.LessOrEqual(t, len(got), len(expected), "snapshot start")
		require.True(t, bytes.Equal([]byte(got), expected[:len(got)]), "snapshot start")
		select {
		case err := <-writeDone:
			require.NoError(t, err)
			return
		default:
		}
	}
}

func TestProcessOutputSnapshotRacingReplacementSeesOneGeneration(t *testing.T) {
	dir := t.TempDir()
	path := filepath.Join(dir, "output.buf")
	oldData := []byte("complete-old-generation")
	newData := []byte("complete-new-generation")
	require.NoError(t, writeProcessOutputFile(path, oldData, 0))
	root, err := os.OpenRoot(dir)
	require.NoError(t, err)
	t.Cleanup(func() { _ = root.Close() })

	writeDone := make(chan error, 1)
	go func() {
		for range 8 {
			if err := writeProcessOutputFile(path, newData, 100); err != nil {
				writeDone <- err
				return
			}
			if err := writeProcessOutputFile(path, oldData, 0); err != nil {
				writeDone <- err
				return
			}
		}
		writeDone <- nil
	}()

	for {
		got, start, next, truncated, err := readProcessOutputSnapshot(root, 0, 1024)
		require.NoError(t, err)
		oldGeneration := got == string(oldData) &&
			start == 0 &&
			next == int64(len(oldData)) &&
			!truncated
		newGeneration := got == string(newData) &&
			start == 100 &&
			next == 100+int64(len(newData)) &&
			truncated
		if !oldGeneration && !newGeneration {
			t.Fatalf("mixed snapshot output=%q start=%d next=%d truncated=%t", got, start, next, truncated)
		}
		select {
		case err := <-writeDone:
			require.NoError(t, err)
			return
		default:
		}
	}
}

func TestProcessOutputBatchesSyncAndClosesDurably(t *testing.T) {
	path := filepath.Join(t.TempDir(), "output.buf")
	require.NoError(t, writeProcessOutputFile(path, nil, 0), "initialize process output")
	syncCalls := 0
	output := processOutput{
		path:         path,
		limit:        1024,
		syncBytes:    6,
		syncInterval: time.Hour,
		syncFile: func(file *os.File) error {
			syncCalls++
			return file.Sync()
		},
	}
	_, err := output.Write([]byte("abc"))
	require.NoError(t, err, "write first output chunk")
	require.Equal(t, 0, syncCalls, "sync calls after sub-threshold write")
	_, err = output.Write([]byte("def"))
	require.NoError(t, err, "write threshold output chunk")
	require.Equal(t, 1, syncCalls, "sync calls at byte threshold")
	_, err = output.Write([]byte("g"))
	require.NoError(t, err, "write terminal output chunk")
	require.Equal(t, 1, syncCalls, "sync calls before terminal close")
	require.NoError(t, output.Close(), "close process output")
	require.Equal(t, 2, syncCalls, "sync calls after terminal close")
	_, err = output.Write([]byte("after-close"))
	require.Error(t, err, "closed process output accepted another write")
	got, start, next, truncated, err := output.Slice(0, 64)
	require.NoError(t, err, "read closed process output")
	if got != "abcdefg" || start != 0 || next != 7 || truncated {
		t.Fatalf("closed output slice=%q start=%d next=%d truncated=%v", got, start, next, truncated)
	}
	data, baseOffset, err := readTestProcessOutputFile(path)
	require.NoError(t, err, "read closed process output")
	require.Equal(t, "abcdefg", string(data), "closed output data=%q", data)
	require.Equal(t, int64(0), baseOffset, "closed output data=%q", data)
	require.Equal(t, int64(7), baseOffset+int64(len(data)), "closed output data=%q", data)
}

func TestProcessOutputCompactionClosesReplacesAndReopens(t *testing.T) {
	path := filepath.Join(t.TempDir(), "output.buf")
	require.NoError(t, writeProcessOutputFile(path, nil, 0), "initialize process output")
	output := processOutput{path: path, limit: 8, syncBytes: 1024, syncInterval: time.Hour}
	_, err := output.Write([]byte("abcde"))
	require.NoError(t, err, "write output before compaction")
	_, err = output.Write([]byte("fghijk"))
	require.NoError(t, err, "compact process output")
	_, err = output.Write([]byte("lm"))
	require.NoError(t, err, "append after compaction")
	require.NoError(t, output.Close(), "close compacted process output")
	got, start, next, truncated, err := output.Slice(0, 64)
	require.NoError(t, err, "slice compacted process output")
	if got != "defghijklm" || start != 3 || next != 13 || !truncated {
		t.Fatalf("compacted slice=%q start=%d next=%d truncated=%v", got, start, next, truncated)
	}
	data, baseOffset, err := readTestProcessOutputFile(path)
	require.NoError(t, err, "read compacted process output")
	require.Equal(t, "defghijklm", string(data), "compacted output data=%q", data)
	require.Equal(t, int64(3), baseOffset, "compacted output data=%q", data)
	require.Equal(t, int64(13), baseOffset+int64(len(data)), "compacted output data=%q", data)
}

func TestProcessOutputCompactionRetainsPublishedGenerationAfterSyncFailure(
	t *testing.T,
) {
	path := filepath.Join(t.TempDir(), "output.buf")
	require.NoError(t, writeProcessOutputFile(path, nil, 0), "initialize process output")
	injected := errors.New("injected post-publication sync failure")
	output := processOutput{
		path:         path,
		limit:        8,
		syncBytes:    1024,
		syncInterval: time.Hour,
		replaceFile: func(
			path string,
			baseOffset, dataLength int64,
			writeData func(*os.File) error,
		) (bool, error) {
			published, err := replaceProcessOutputFile(path, baseOffset, dataLength, writeData)
			if err != nil {
				return published, err
			}
			return published, injected
		},
	}
	t.Cleanup(func() { _ = output.Close() })
	_, err := output.Write([]byte("abcde"))
	require.NoError(t, err, "write before compaction")
	if written, err := output.Write([]byte("fghijk")); written != 6 || !errors.Is(err, injected) {
		t.Fatalf("post-publication failure written=%d error=%v", written, err)
	}
	got, start, next, truncated, err := output.Slice(0, 64)
	require.ErrorIs(t, err, injected, "published generation error = %v", err)
	if got != "defghijk" || start != 3 || next != 11 || !truncated {
		t.Fatalf("published slice=%q start=%d next=%d truncated=%t", got, start, next, truncated)
	}
}

func TestProcessOutputSyncFailureIsSticky(t *testing.T) {
	path := filepath.Join(t.TempDir(), "output.buf")
	require.NoError(t, writeProcessOutputFile(path, nil, 0), "initialize process output")
	injected := errors.New("injected sync failure")
	output := processOutput{
		path:      path,
		limit:     1024,
		syncBytes: 1,
		syncFile: func(*os.File) error {
			return injected
		},
	}
	n, err := output.Write([]byte("abc"))
	require.Equal(t, 3, n, "write after sync failure n")
	require.ErrorIs(t, err, injected, "write after sync failure n")
	got, start, next, truncated, err := output.Slice(0, 64)
	require.ErrorIs(t, err, injected, "slice after sync failure error=%v", err)
	if got != "abc" || start != 0 || next != 3 || !truncated {
		t.Fatalf("slice after sync failure=%q start=%d next=%d truncated=%v", got, start, next, truncated)
	}
	n, err = output.Write([]byte("def"))
	require.Equal(t, 0, n, "write after sticky failure n")
	require.ErrorIs(t, err, injected, "write after sticky failure n")
	require.ErrorIs(t, output.Close(), injected, "close after sticky sync failure error")
	got, start, next, truncated, err = output.Slice(0, 64)
	require.ErrorIs(t, err, injected, "reopen after sticky sync failure error=%v", err)
	if got != "abc" || start != 0 || next != 3 || !truncated {
		t.Fatalf("reopened sticky slice=%q start=%d next=%d truncated=%v", got, start, next, truncated)
	}
}

func TestProcessOutputAsyncSyncFailureIsSticky(t *testing.T) {
	path := filepath.Join(t.TempDir(), "output.buf")
	require.NoError(t, writeProcessOutputFile(path, nil, 0), "initialize process output")
	injected := errors.New("injected async sync failure")
	syncAttempted := make(chan struct{}, 1)
	output := processOutput{
		path:         path,
		limit:        1024,
		syncBytes:    1024,
		syncInterval: time.Millisecond,
		syncFile: func(*os.File) error {
			syncAttempted <- struct{}{}
			return injected
		},
	}
	_, err := output.Write([]byte("abc"))
	require.NoError(t, err, "write before asynchronous sync")
	select {
	case <-syncAttempted:
	case <-time.After(time.Second):
		t.Fatal("asynchronous sync was not attempted")
	}
	output.mu.Lock()
	sticky := output.stickyErr
	output.mu.Unlock()
	require.ErrorIs(t, sticky, injected, "asynchronous sync error was not retained: %v", sticky)
	n, err := output.Write([]byte("def"))
	require.Equal(t, 0, n, "write after async sync failure n")
	require.ErrorIs(t, err, injected, "write after async sync failure n")
	require.ErrorIs(t, output.Close(), injected, "close after async sync failure error")
}

func TestProcessOutputCloseJoinsInFlightTimerSync(t *testing.T) {
	path := filepath.Join(t.TempDir(), "output.buf")
	require.NoError(t, writeProcessOutputFile(path, nil, 0), "initialize process output")
	syncStarted := make(chan struct{})
	releaseSync := make(chan struct{})
	output := processOutput{
		path:         path,
		limit:        1024,
		syncBytes:    1024,
		syncInterval: time.Millisecond,
		syncFile: func(file *os.File) error {
			close(syncStarted)
			<-releaseSync
			return file.Sync()
		},
	}
	_, err := output.Write([]byte("timer-race"))
	require.NoError(t, err, "write before timer race")
	select {
	case <-syncStarted:
	case <-time.After(time.Second):
		t.Fatal("timer sync did not start")
	}
	closeDone := make(chan error, 1)
	closeStarted := make(chan struct{})
	go func() {
		close(closeStarted)
		closeDone <- output.Close()
	}()
	<-closeStarted
	select {
	case err := <-closeDone:
		t.Fatalf("close returned before in-flight sync completed: %v", err)
	default:
	}
	close(releaseSync)
	select {
	case err := <-closeDone:
		require.NoError(t, err, "close after in-flight sync")
	case <-time.After(time.Second):
		t.Fatal("close did not join in-flight timer sync")
	}
	data, _, err := readTestProcessOutputFile(path)
	require.NoError(t, err, "read output after timer-close race")
	require.Equal(t, "timer-race", string(data), "output after timer-close race = %q", data)
}

func newTestProcessOutput(t *testing.T) *processOutput {
	t.Helper()
	path := filepath.Join(t.TempDir(), "output.buf")
	require.NoError(t, writeProcessOutputFile(path, nil, 0))
	output := &processOutput{path: path}
	t.Cleanup(func() { _ = output.Close() })
	return output
}

func readTestProcessOutputFile(
	path string,
) ([]byte, int64, error) {
	file, baseOffset, endOffset, err := openProcessOutputFile(path, os.O_RDONLY)
	if err != nil {
		return nil, 0, err
	}
	defer func() { _ = file.Close() }()
	length := endOffset - baseOffset
	if length < 0 || length > int64(math.MaxInt) {
		return nil, 0, errors.New("test process output length is invalid")
	}
	data := make([]byte, int(length))
	if len(data) > 0 {
		n, err := file.ReadAt(data, processOutputHeaderSize)
		if err != nil && !(errors.Is(err, io.EOF) && n == len(data)) {
			return nil, 0, err
		}
	}
	return data, baseOffset, nil
}

func decodeTestProcessOutputFile(body []byte) ([]byte, int64, error) {
	if len(body) < processOutputHeaderSize {
		return nil, 0, errors.New("process output header is truncated")
	}
	data := body[processOutputHeaderSize:]
	baseOffset, err := decodeProcessOutputHeader(body[:processOutputHeaderSize], int64(len(data)))
	if err != nil {
		return nil, 0, err
	}
	return data, baseOffset, nil
}

func TestReadProcessOutputWindowKeepsHeadAndTail(t *testing.T) {
	t.Parallel()

	path := filepath.Join(t.TempDir(), "output.buf")
	data := []byte("0123456789abcdefghij")
	require.NoError(t, writeProcessOutputFile(path, data, 100))
	file, base, end, err := openProcessOutputFile(path, os.O_RDONLY)
	require.NoError(t, err)
	defer func() { _ = file.Close() }()

	window, err := readProcessOutputWindow(file, base, end, 0, 8, 3)
	require.NoError(t, err)
	require.Equal(t, outputWindow{
		Output: "012", Tail: "fghij", Start: 100, HeadEnd: 103, TailStart: 115, Next: 120, Truncated: true,
	}, window)

	window, err = readProcessOutputWindow(file, base, end, 110, 10, 3)
	require.NoError(t, err)
	require.Equal(t, outputWindow{Output: "abcdefghij", Start: 110, Next: 120}, window)

	window, err = readProcessOutputWindow(file, base, end, 110, 8, 0)
	require.NoError(t, err)
	require.Equal(t, outputWindow{Output: "abcdefgh", Start: 110, Next: 118, Truncated: true}, window)
}

func TestProcessOutputPagesKeepMultibyteCharactersWhole(t *testing.T) {
	t.Parallel()

	const text = "a日本語🚀é\n"
	output := newTestProcessOutput(t)
	_, err := output.Write([]byte(text))
	require.NoError(t, err)
	for maxBytes := utf8.UTFMax; maxBytes <= len(text); maxBytes++ {
		var got strings.Builder
		for cursor, truncated := int64(0), true; truncated; {
			var page string
			var next int64
			page, _, next, truncated, err = output.Slice(cursor, maxBytes)
			require.NoError(t, err)
			require.Greater(t, next, cursor, "max bytes %d", maxBytes)
			require.LessOrEqual(t, next-cursor, int64(maxBytes))
			got.WriteString(page)
			cursor = next
		}
		require.Equal(t, text, got.String(), "max bytes %d", maxBytes)
	}

	page, _, next, _, err := output.Slice(1, 2)
	require.NoError(t, err)
	require.Equal(t, "\uFFFD", page, "a page smaller than one character still advances")
	require.Equal(t, int64(3), next)
}

func TestProcessOutputHeadAndTailKeepMultibyteCharactersWhole(t *testing.T) {
	t.Parallel()

	text := strings.Repeat("語", 20)
	output := newTestProcessOutput(t)
	_, err := output.Write([]byte(text))
	require.NoError(t, err)

	window, err := output.Window(0, 15, 5)
	require.NoError(t, err)
	require.Equal(t, outputWindow{
		Output: "語", Tail: "語語語", HeadEnd: 3, TailStart: 51, Next: 60,
	}, window)
	omitted, _, _, _, err := output.Slice(window.HeadEnd, int(window.TailStart-window.HeadEnd))
	require.NoError(t, err)
	require.Equal(t, text, window.Output+omitted+window.Tail)
}

func TestOutputSettle(t *testing.T) {
	t.Parallel()

	legacy := newOutputSettle(processaction.OutputWait{})
	require.False(t, legacy.ready(outputWindow{}))
	require.True(t, legacy.ready(outputWindow{Output: "x", Next: 1}))

	exit := newOutputSettle(processaction.OutputWait{WaitForExit: true})
	require.False(t, exit.ready(outputWindow{Output: "x", Next: 1}))

	clock := time.Date(2026, 10, 20, 12, 0, 0, 0, time.UTC)
	quiet := newOutputSettle(processaction.OutputWait{WaitForExit: true, QuietMS: 1000})
	quiet.now = func() time.Time { return clock }
	require.False(t, quiet.ready(outputWindow{}))
	require.False(t, quiet.ready(outputWindow{Output: "x", Next: 1}))
	clock = clock.Add(999 * time.Millisecond)
	require.False(t, quiet.ready(outputWindow{Output: "x", Next: 1}))
	clock = clock.Add(time.Millisecond)
	require.True(t, quiet.ready(outputWindow{Output: "x", Next: 1}))
	require.False(t, quiet.ready(outputWindow{Output: "xy", Next: 2}))
}
