package skillsync

import (
	"archive/tar"
	"bytes"
	"compress/gzip"
	"context"
	"crypto/sha256"
	"encoding/hex"
	"fmt"
	"net/http"
	"net/http/httptest"
	"os"
	"path/filepath"
	"sync"
	"sync/atomic"
	"testing"
	"time"

	"github.com/omnara-ai/omnara/internal/daemonprotocol"
	"github.com/omnara-ai/omnara/internal/machinedaemon/localstore"
	"github.com/stretchr/testify/require"
)

func buildSkillArchive(t *testing.T, body string) ([]byte, string) {
	t.Helper()
	skillMd := "---\nname: canary\ndescription: test skill\n---\n" + body
	var buf bytes.Buffer
	gz := gzip.NewWriter(&buf)
	tw := tar.NewWriter(gz)
	files := []struct {
		name    string
		content string
	}{{"canary/SKILL.md", skillMd}, {"canary/payload.txt", body}}
	for _, f := range files {
		require.NoError(t, tw.WriteHeader(&tar.Header{
			Name: f.name,
			Mode: 0o644,
			Size: int64(len(f.content)),
		}), "write tar header")
		_, err := tw.Write([]byte(f.content))
		require.NoError(t, err, "write tar body")
	}
	require.NoError(t, tw.Close(), "close tar")
	require.NoError(t, gz.Close(), "close gzip")
	sum := sha256.Sum256(buf.Bytes())
	return buf.Bytes(), "sha256:" + hex.EncodeToString(sum[:])
}

const testMachineToken = "opaque-machine-token"

type blockingSender struct {
	reports chan daemonprotocol.SkillReport
	release chan struct{}
}

func (s blockingSender) SendSkillReport(ctx context.Context, report daemonprotocol.SkillReport) error {
	select {
	case s.reports <- report:
	case <-ctx.Done():
		return ctx.Err()
	}
	select {
	case <-s.release:
		return nil
	case <-ctx.Done():
		return ctx.Err()
	}
}

func TestManagerOwnsDownloadTimeoutAndUsesInjectedTransport(t *testing.T) {
	transport := &http.Transport{}
	manager := NewManager(localstore.MachineStore{}, nil, transport, "https://api.example.com", testMachineToken, nil)
	require.Equal(t, downloadHTTPTimeout, manager.httpClient.Timeout, "download timeout")
	if manager.httpClient.Transport != transport {
		t.Fatal("manager did not retain the injected transport")
	}
}

func newTestManager(t *testing.T, archive []byte, downloads *atomic.Int64) (*Manager, string) {
	t.Helper()
	server := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		if r.Header.Get("Authorization") != "Bearer "+testMachineToken {
			http.Error(w, "unauthorized", http.StatusUnauthorized)
			return
		}
		downloads.Add(1)
		_, _ = w.Write(archive)
	}))
	t.Cleanup(server.Close)
	store, err := localstore.Machine(t.TempDir(), "inst-1", "mach-1")
	require.NoError(t, err, "create machine store")
	m := NewManager(store, nil, server.Client().Transport, server.URL, testMachineToken, nil)
	dir, err := store.SkillDir("skl_test", "skr_test")
	require.NoError(t, err, "skill dir")
	return m, dir
}

func TestManagerIsNotIdleUntilInstallReportIsSent(t *testing.T) {
	archive, digest := buildSkillArchive(t, "v1")
	downloadStarted := make(chan struct{}, 1)
	downloadRelease := make(chan struct{})
	releaseDownload := sync.OnceFunc(func() { close(downloadRelease) })
	server := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, _ *http.Request) {
		downloadStarted <- struct{}{}
		<-downloadRelease
		_, _ = w.Write(archive)
	}))
	t.Cleanup(server.Close)
	t.Cleanup(releaseDownload)
	store, err := localstore.Machine(t.TempDir(), "inst-1", "mach-1")
	require.NoError(t, err, "create machine store")
	reportRelease := make(chan struct{})
	releaseReport := sync.OnceFunc(func() { close(reportRelease) })
	t.Cleanup(releaseReport)
	sender := blockingSender{reports: make(chan daemonprotocol.SkillReport, 1), release: reportRelease}
	m := NewManager(store, sender, server.Client().Transport, server.URL, testMachineToken, nil)
	require.True(t, m.Idle(), "new manager must be idle")
	offerDone := make(chan struct{})
	go func() {
		defer close(offerDone)
		m.HandleOffer(context.Background(), daemonprotocol.SkillOffer{
			RequestID:         "r1",
			SkillID:           "skl_test",
			RevisionID:        "skr_test",
			Digest:            digest,
			DownloadToken:     "download-token",
			DownloadExpiresAt: time.Now().Add(time.Minute).Unix(),
		})
	}()
	select {
	case <-downloadStarted:
	case <-time.After(time.Second):
		t.Fatal("skill download did not start")
	}
	require.False(t, m.Idle(), "manager must not be idle during installation")
	releaseDownload()
	select {
	case report := <-sender.reports:
		require.Equal(t, daemonprotocol.SkillStateReady, report.State, "skill report = %+v, want ready", report)
	case <-time.After(time.Second):
		t.Fatal("skill report was not sent")
	}
	require.False(t, m.Idle(), "manager must not be idle while sending the install report")
	releaseReport()
	select {
	case <-offerDone:
	case <-time.After(time.Second):
		t.Fatal("offer handling did not finish after the install report")
	}
	require.True(t, m.Idle(), "manager did not become idle after sending the install report")
}

func TestDownloadStatusErrorIncludesResponseBody(t *testing.T) {
	server := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, _ *http.Request) {
		http.Error(w, "invalid token", http.StatusForbidden)
	}))
	defer server.Close()
	store, err := localstore.Machine(t.TempDir(), "inst-1", "mach-1")
	require.NoError(t, err, "create machine store")
	m := NewManager(store, nil, server.Client().Transport, server.URL, testMachineToken, nil)
	_, err = m.download(context.Background(), daemonprotocol.SkillOffer{SkillID: "skl_test", RevisionID: "skr_test"})
	require.Error(t, err, "download error")
	require.Contains(t, err.Error(), "invalid token", "download error")
}

func TestDownloadUsesOfferCapabilityAndDaemonToken(t *testing.T) {
	requests := make(chan *http.Request, 1)
	server := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		requests <- r.Clone(r.Context())
		_, _ = w.Write([]byte("archive"))
	}))
	defer server.Close()
	store, err := localstore.Machine(t.TempDir(), "inst-1", "mach-1")
	require.NoError(t, err, "create machine store")
	m := NewManager(store, nil, server.Client().Transport, server.URL, testMachineToken, nil)
	_, err = m.download(context.Background(), daemonprotocol.SkillOffer{
		SkillID:           "skl_test",
		RevisionID:        "skr_test",
		DownloadToken:     "download-capability",
		DownloadExpiresAt: 12345,
	})
	require.NoError(t, err, "download")
	req := <-requests
	if got := req.Header.Get("Authorization"); got != "Bearer "+testMachineToken {
		t.Fatalf("authorization = %q", got)
	}
	query := req.URL.Query()
	require.Equal(t, "skr_test", query.Get("revision_id"), "download query = %v", query)
	require.Equal(t, "12345", query.Get("expires_at"), "download query = %v", query)
	require.Equal(t, "download-capability", query.Get("download_token"), "download query = %v", query)
}

func TestDownloadDoesNotFollowRedirects(t *testing.T) {
	var redirectedRequests atomic.Int32
	target := httptest.NewServer(http.HandlerFunc(func(http.ResponseWriter, *http.Request) {
		redirectedRequests.Add(1)
	}))
	defer target.Close()
	source := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		http.Redirect(w, r, target.URL, http.StatusTemporaryRedirect)
	}))
	defer source.Close()
	store, err := localstore.Machine(t.TempDir(), "inst-1", "mach-1")
	require.NoError(t, err, "create machine store")
	m := NewManager(store, nil, source.Client().Transport, source.URL, testMachineToken, nil)

	_, err = m.download(context.Background(), daemonprotocol.SkillOffer{SkillID: "skl_test", RevisionID: "skr_test"})
	require.Error(t, err, "expected redirect response to fail")
	require.Equal(t, int32(0), redirectedRequests.Load(), "redirected requests")
}

func TestInstallSkipsDownloadWhenDigestUnchanged(t *testing.T) {
	archive, digest := buildSkillArchive(t, "v1")
	var downloads atomic.Int64
	m, _ := newTestManager(t, archive, &downloads)

	offer := daemonprotocol.SkillOffer{
		RequestID:  "r1",
		SkillID:    "skl_test",
		RevisionID: "skr_test",
		Digest:     digest,
	}
	for _, requestID := range []string{"r1", "r2"} {
		offer.RequestID = requestID
		report := m.install(context.Background(), offer)
		require.Equal(t, daemonprotocol.SkillStateReady, report.State, "install %s failed: %+v", requestID, report)
	}
	require.Equal(t, int64(1), downloads.Load(), "downloads")
}

func TestInstallSerializesConcurrentOffersForSameRevision(t *testing.T) {
	archive, digest := buildSkillArchive(t, "v1")
	var downloads atomic.Int64
	requestStarted := make(chan struct{}, 2)
	releaseDownload := make(chan struct{})
	server := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, _ *http.Request) {
		downloads.Add(1)
		requestStarted <- struct{}{}
		<-releaseDownload
		_, _ = w.Write(archive)
	}))
	defer server.Close()

	store, err := localstore.Machine(t.TempDir(), "inst-1", "mach-1")
	require.NoError(t, err, "create machine store")
	m := NewManager(store, nil, server.Client().Transport, server.URL, testMachineToken, nil)
	offer := daemonprotocol.SkillOffer{SkillID: "skl_test", RevisionID: "skr_test", Digest: digest}

	const concurrentInstalls = 8
	start := make(chan struct{})
	reports := make(chan daemonprotocol.SkillReport, concurrentInstalls)
	var ready sync.WaitGroup
	var done sync.WaitGroup
	ready.Add(concurrentInstalls)
	done.Add(concurrentInstalls)
	for i := range concurrentInstalls {
		go func() {
			defer done.Done()
			ready.Done()
			<-start
			current := offer
			current.RequestID = fmt.Sprintf("r%d", i)
			reports <- m.install(context.Background(), current)
		}()
	}
	ready.Wait()
	close(start)

	select {
	case <-requestStarted:
	case <-time.After(time.Second):
		close(releaseDownload)
		t.Fatal("first download did not start")
	}
	select {
	case <-requestStarted:
		close(releaseDownload)
		t.Fatal("a duplicate download started before the first install completed")
	case <-time.After(100 * time.Millisecond):
	}
	close(releaseDownload)
	done.Wait()
	close(reports)

	for report := range reports {
		require.Equal(t, daemonprotocol.SkillStateReady, report.State, "concurrent install failed: %+v", report)
	}
	require.Equal(t, int64(1), downloads.Load(), "downloads")
}

func TestInstallRevisionChangeUsesNewPathAndRedownloads(t *testing.T) {
	archiveV1, digestV1 := buildSkillArchive(t, "v1")
	archiveV2, digestV2 := buildSkillArchive(t, "v2")

	var downloads atomic.Int64
	current := &atomic.Pointer[[]byte]{}
	current.Store(&archiveV1)
	server := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, _ *http.Request) {
		downloads.Add(1)
		_, _ = w.Write(*current.Load())
	}))
	defer server.Close()

	store, err := localstore.Machine(t.TempDir(), "inst-1", "mach-1")
	require.NoError(t, err, "create machine store")
	m := NewManager(store, nil, server.Client().Transport, server.URL, testMachineToken, nil)
	dirV1, err := store.SkillDir("skl_test", "skr_v1")
	require.NoError(t, err, "skill v1 dir")
	dirV2, err := store.SkillDir("skl_test", "skr_v2")
	require.NoError(t, err, "skill v2 dir")

	offer := daemonprotocol.SkillOffer{SkillID: "skl_test", RevisionID: "skr_v1"}
	offer.RequestID, offer.Digest = "r1", digestV1
	report := m.install(context.Background(), offer)
	require.Equal(t, daemonprotocol.SkillStateReady, report.State, "install v1 failed: %+v", report)
	current.Store(&archiveV2)
	offer.RequestID, offer.Digest, offer.RevisionID = "r2", digestV2, "skr_v2"
	report = m.install(context.Background(), offer)
	require.Equal(t, daemonprotocol.SkillStateReady, report.State, "install v2 failed: %+v", report)
	payload, err := os.ReadFile(filepath.Join(dirV2, "payload.txt"))
	require.NoError(t, err, "payload = %q", payload)
	require.Equal(t, "v2", string(payload), "payload = %q", payload)
	marker, _ := os.ReadFile(dirV2 + ".digest")
	require.Equal(t, digestV2, string(marker), "digest marker = %q", marker)
	require.Equal(t, int64(2), downloads.Load(), "downloads")
	v1Payload, err := os.ReadFile(filepath.Join(dirV1, "payload.txt"))
	require.NoError(t, err, "v1 payload = %q", v1Payload)
	require.Equal(t, "v1", string(v1Payload), "v1 payload = %q", v1Payload)
}

func TestInstallRevisionChangeRedownloadsEvenWhenDigestMatches(t *testing.T) {
	archive, digest := buildSkillArchive(t, "same content")
	var downloads atomic.Int64
	m, _ := newTestManager(t, archive, &downloads)

	for i, revisionID := range []string{"skr_v1", "skr_v2"} {
		report := m.install(context.Background(), daemonprotocol.SkillOffer{
			RequestID:  fmt.Sprintf("r%d", i+1),
			SkillID:    "skl_test",
			RevisionID: revisionID,
			Digest:     digest,
		})
		require.Equal(t, daemonprotocol.SkillStateReady, report.State, "install %s failed: %+v", revisionID, report)
	}
	require.Equal(t, int64(2), downloads.Load(), "downloads")
}

func TestInstallDigestMismatchFailsAndLeavesNoMarker(t *testing.T) {
	archive, _ := buildSkillArchive(t, "v1")
	var downloads atomic.Int64
	m, dir := newTestManager(t, archive, &downloads)

	report := m.install(context.Background(), daemonprotocol.SkillOffer{
		RequestID:  "r1",
		SkillID:    "skl_test",
		RevisionID: "skr_test",
		Digest:     "sha256:" + hex.EncodeToString(make([]byte, 32)),
	})
	require.Equal(t, daemonprotocol.SkillStateFailed, report.State, "report = %+v, want digest_mismatch failure", report)
	require.Equal(t, "digest_mismatch", report.ErrorCode, "report = %+v, want digest_mismatch failure", report)
	_, err := os.Stat(dir + ".digest")
	require.True(t, os.IsNotExist(err), "digest marker should not exist after failed install")
}

func TestInstallDistinguishesInvalidArchiveFromTransientDownloadFailure(t *testing.T) {
	for _, tc := range []struct {
		status int
		code   string
	}{
		{http.StatusConflict, daemonprotocol.SkillErrorInvalidArchive},
		{http.StatusServiceUnavailable, "download_failed"},
	} {
		t.Run(http.StatusText(tc.status), func(t *testing.T) {
			server := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, _ *http.Request) {
				http.Error(w, "download error", tc.status)
			}))
			defer server.Close()
			store, err := localstore.Machine(t.TempDir(), "inst-1", "mach-1")
			require.NoError(t, err)
			manager := NewManager(store, nil, server.Client().Transport, server.URL, testMachineToken, nil)
			report := manager.install(t.Context(), daemonprotocol.SkillOffer{
				RequestID: "r1", SkillID: "skl_test", RevisionID: "skr_test", Digest: "sha256:test",
			})
			require.Equal(t, daemonprotocol.SkillStateFailed, report.State)
			require.Equal(t, tc.code, report.ErrorCode)
		})
	}
}
