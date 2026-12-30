package webaccess

import (
	"bufio"
	"bytes"
	"context"
	"crypto/tls"
	"errors"
	"fmt"
	"io"
	"net"
	"net/http"
	"net/http/cookiejar"
	"net/url"
	"strings"
	"sync"
	"time"

	"github.com/omnara-ai/omnara/internal/outboundhttp"
	"github.com/omnara-ai/omnara/internal/ssrf"
	"github.com/omnara-ai/omnara/internal/webpdf"
	"golang.org/x/net/publicsuffix"
	"golang.org/x/sync/semaphore"
)

const (
	fetchMaxBodyBytes = 5_242_880 // 5MB raw download cap
	fetchMaxRedirects = 5
	maxDownloads      = 16
	maxInFlight       = 32
	maxPendingPDFs    = 16
	maxBufferedPDFs   = 3
	fetchMaxPDFBytes  = webpdf.MaxInputBytes
	MaxExtractedBytes = webpdf.MaxTextBytes
)

const (
	DefaultFetchTimeoutSeconds = 30
	MaxFetchTimeoutSeconds     = 120
)

type FetcherOptions struct {
	// AllowLoopback opens loopback targets and disables the http→https
	// upgrade for local development (wired from the same dev flag as the MCP
	// transport).
	AllowLoopback bool
	UserAgent     string
	Allowlist     *ssrf.Allowlist
}

// Fetcher retrieves model-controlled URLs. Every connection — including
// each redirect hop — dials through the SSRF guard with the validated IP
// pinned, so DNS rebinding and redirect tricks cannot reach unlisted private addresses.
type Fetcher struct {
	client            *http.Client
	network           *semaphore.Weighted
	inFlight          *semaphore.Weighted
	pdfBodies         *semaphore.Weighted
	parsers           *semaphore.Weighted
	pdf               *semaphore.Weighted
	pdfBinary         string
	pendingPDFs       *semaphore.Weighted
	userAgent         string
	allowInsecureHTTP bool
	allowlist         *ssrf.Allowlist
}

type FetchRequest struct {
	URL            string
	Format         string // "markdown" (default) or "text"
	TimeoutSeconds int    // clamped 1..120, default 30
}

type FetchResult struct {
	URL          string      `json:"url"`
	FinalURL     string      `json:"final_url"`
	Title        string      `json:"title,omitempty"`
	StatusCode   int         `json:"status_code"`
	ContentType  string      `json:"content_type"`
	Content      string      `json:"-"`
	PreviewStart int         `json:"-"`
	Bytes        int64       `json:"bytes"`
	Truncated    bool        `json:"truncated"`
	Observation  Observation `json:"-"`
}

func NewFetcher(opts FetcherOptions) *Fetcher {
	userAgent := opts.UserAgent
	if userAgent == "" {
		userAgent = "omnara-agent/1.0"
	}
	return &Fetcher{
		network:           semaphore.NewWeighted(maxDownloads),
		inFlight:          semaphore.NewWeighted(maxInFlight),
		pdfBodies:         semaphore.NewWeighted(maxBufferedPDFs),
		parsers:           semaphore.NewWeighted(2),
		pdf:               semaphore.NewWeighted(1),
		pendingPDFs:       semaphore.NewWeighted(maxPendingPDFs),
		client:            newSSRFHTTPClient(opts.AllowLoopback, opts.Allowlist),
		userAgent:         userAgent,
		allowInsecureHTTP: opts.AllowLoopback,
		allowlist:         opts.Allowlist,
	}
}

func newSSRFHTTPClient(allowLoopback bool, allowlist *ssrf.Allowlist) *http.Client {
	opts := outboundhttp.PublicClientOptions{AllowLoopback: allowLoopback, Allowlist: allowlist}
	if allowLoopback {
		opts.PlainHTTP = ssrf.PlainHTTPUnrestricted
	}
	return outboundhttp.NewPublicClient(opts)
}

func (f *Fetcher) redirectPolicy(format string) func(*http.Request, []*http.Request) error {
	return func(req *http.Request, via []*http.Request) error {
		if req.URL.User != nil {
			return &ProviderError{Code: ErrorCodeFetchInvalidURL, Message: "URL credentials are not supported"}
		}
		if len(via) >= fetchMaxRedirects {
			return &ProviderError{
				Code:    ErrorCodeFetchTooManyHops,
				Message: fmt.Sprintf("stopped after %d redirects", fetchMaxRedirects),
			}
		}
		if req.URL.Scheme != "http" && req.URL.Scheme != "https" {
			return &ProviderError{
				Code:    ErrorCodeFetchInvalidURL,
				Message: fmt.Sprintf("redirect to unsupported scheme %q", req.URL.Scheme),
			}
		}
		if ssrf.URLPort(req.URL) == 0 {
			return &ProviderError{Code: ErrorCodeFetchInvalidURL, Message: "invalid redirect port"}
		}
		if !f.allowInsecureHTTP && req.URL.Scheme == "http" && !allowsPlainHTTP(req.URL, f.allowlist) {
			return &ProviderError{
				Code:    ErrorCodeFetchInvalidURL,
				Message: "redirect to insecure http url is not allowed",
			}
		}
		req.Header.Del("Referer")
		_, fragment, explicit := strings.Cut(req.Response.Header.Get("Location"), "#")
		switch {
		case !explicit:
			previous := via[len(via)-1].URL
			req.URL.Fragment, req.URL.RawFragment = previous.Fragment, previous.RawFragment
		case fragment == "":
			req.URL.Fragment, req.URL.RawFragment = "", ""
		}
		req.Header.Set("Accept", acceptHeader(format, req.URL.Fragment))
		return nil
	}
}

func (f *Fetcher) Fetch(ctx context.Context, req FetchRequest) (result FetchResult, err error) {
	o := &Observation{Provider: "direct", Stage: "validation"}
	defer func() { result.Observation = o.finish(err) }()
	target, err := normalizeFetchURL(req.URL, f.allowInsecureHTTP, f.allowlist)
	if err != nil {
		return FetchResult{}, err
	}
	timeout := req.TimeoutSeconds
	if timeout <= 0 {
		timeout = DefaultFetchTimeoutSeconds
	}
	ctx, cancel := context.WithTimeout(ctx, time.Duration(min(timeout, MaxFetchTimeoutSeconds))*time.Second)
	defer cancel()
	client := *f.client
	client.CheckRedirect = f.redirectPolicy(req.Format)
	client.Jar, err = cookiejar.New(&cookiejar.Options{PublicSuffixList: publicsuffix.List})
	if err != nil {
		return FetchResult{}, err
	}
	for i := 0; ; i++ {
		result, delay, err := f.fetchOnce(ctx, &client, target, req, o)
		if err == nil || i > 0 || delay < 0 {
			return result, err
		}
		if waitErr := waitAfterFailure(ctx, delay, err, o); waitErr != nil {
			if ctx.Err() != nil {
				return FetchResult{}, canceledError(ctx, waitErr)
			}
			return FetchResult{}, waitErr
		}
	}
}

func (f *Fetcher) fetchOnce(
	ctx context.Context, client *http.Client, target string, req FetchRequest, o *Observation,
) (FetchResult, time.Duration, error) {
	o.Stage = "queue"
	if err := f.inFlight.Acquire(ctx, 1); err != nil {
		return FetchResult{}, -1, canceledError(ctx, err)
	}
	defer f.inFlight.Release(1)
	if err := f.network.Acquire(ctx, 1); err != nil {
		return FetchResult{}, -1, canceledError(ctx, err)
	}
	releaseNetwork := sync.OnceFunc(func() { f.network.Release(1) })
	defer releaseNetwork()
	resp, err := f.request(ctx, client, target, req.Format, o)
	if err != nil {
		return fetchFailure(ctx, err)
	}
	defer func() { _ = resp.Body.Close() }()
	o.Stage, o.Status = "response", resp.StatusCode
	if resp.StatusCode < 200 || resp.StatusCode >= 300 {
		delay, err := statusError(resp)
		return FetchResult{}, delay, err
	}
	o.Stage = "download"
	reader := bufio.NewReader(resp.Body)
	pdf, err := checkResponseBody(reader, resp.ContentLength)
	if err != nil {
		return fetchFailure(ctx, err)
	}
	finalURL := target
	if resp.Request != nil && resp.Request.URL != nil {
		finalURL = resp.Request.URL.String()
	}
	contentTypes := resp.Header.Values("Content-Type")
	var extracted extractedContent
	if pdf {
		releaseNetwork()
		extracted, err = f.fetchPDF(ctx, reader, o)
	} else {
		mt, label, parseErr := parseContentType(contentTypes)
		if parseErr != nil {
			o.Stage = "extract"
			return fetchFailure(ctx, parseErr)
		}
		var body []byte
		body, err = readBody(reader, fetchMaxBodyBytes, o)
		releaseNetwork()
		if err == nil {
			extracted, err = f.extract(ctx, body, mt, label, finalURL, req.Format, o)
		}
	}
	if ctx.Err() != nil {
		return FetchResult{}, -1, canceledError(ctx, ctx.Err())
	}
	if err != nil {
		return fetchFailure(ctx, err)
	}
	o.RecoveryMethod = extracted.RecoveryMethod
	content, start := extracted.boundedContent()
	truncated := resp.StatusCode == http.StatusPartialContent || extracted.Truncated ||
		len(content) < len(extracted.Content)
	o.ExtractedBytes, o.Truncated = len(content), truncated
	return FetchResult{
		URL: req.URL, FinalURL: finalURL, Title: extracted.Title, StatusCode: resp.StatusCode,
		ContentType: strings.Join(contentTypes, ", "), Content: content, Bytes: o.Bytes,
		Truncated: truncated, PreviewStart: start,
	}, -1, nil
}

func (f *Fetcher) request(
	ctx context.Context, client *http.Client, target, format string, o *Observation,
) (*http.Response, error) {
	req, err := http.NewRequestWithContext(ctx, http.MethodGet, target, nil)
	if err != nil {
		return nil, &ProviderError{Code: ErrorCodeFetchInvalidURL, Message: "invalid URL"}
	}
	req.Header.Set("User-Agent", f.userAgent)
	req.Header.Set("Accept", acceptHeader(format, req.URL.Fragment))
	req.Header.Set("Accept-Language", "en-US,en;q=0.9")
	o.startAttempt()
	return client.Do(req)
}

func statusError(resp *http.Response) (time.Duration, error) {
	status := resp.StatusCode
	delay := retryAfter(resp.Header.Get("Retry-After"), time.Now())
	switch status {
	case http.StatusTooManyRequests:
		delay = max(delay, time.Second)
		if delay > time.Second {
			return -1, throttled(ErrorCodeFetchRateLimited, delay)
		}
		return delay, throttled(ErrorCodeFetchRateLimited, delay)
	case http.StatusRequestTimeout, http.StatusBadGateway, http.StatusServiceUnavailable, http.StatusGatewayTimeout:
		return delay, &ProviderError{Code: ErrorCodeFetchFailed,
			Message: fmt.Sprintf("temporary HTTP %d from origin", status), Retryable: true}
	case http.StatusUnauthorized, http.StatusForbidden, http.StatusPaymentRequired:
		return -1, &ProviderError{Code: ErrorCodeFetchDenied,
			Message: fmt.Sprintf("HTTP %d: access restricted; use an authorized source", status)}
	default:
		return -1, &ProviderError{Code: ErrorCodeFetchFailed,
			Message: fmt.Sprintf("HTTP %d: check the URL or use another source", status)}
	}
}

func oversizedBody(limit int64) error {
	return &ProviderError{Code: ErrorCodeFetchTooLarge,
		Message: fmt.Sprintf("response exceeded the %d byte limit", limit)}
}

func sniffPDF(reader *bufio.Reader) (bool, error) {
	const signature = "%PDF-"
	for size := len(signature); size <= 512; {
		prefix, err := reader.Peek(size)
		if errors.Is(err, io.EOF) {
			return false, nil
		}
		if err != nil {
			return false, err
		}
		start := bytes.TrimLeft(bytes.TrimPrefix(prefix, []byte("\xef\xbb\xbf")), " \t\n\r\f\v")
		if len(start) >= len(signature) {
			return bytes.HasPrefix(start, []byte(signature)), nil
		}
		size += len(signature) - len(start)
	}
	return false, nil
}

func checkResponseBody(reader *bufio.Reader, size int64) (bool, error) {
	if size > fetchMaxPDFBytes {
		return false, oversizedBody(fetchMaxPDFBytes)
	}
	pdf, err := sniffPDF(reader)
	if err == nil && !pdf && size > fetchMaxBodyBytes {
		return false, oversizedBody(fetchMaxBodyBytes)
	}
	return pdf, err
}

func readBody(reader io.Reader, limit int64, o *Observation) ([]byte, error) {
	o.Stage = "download"
	body, err := io.ReadAll(io.LimitReader(reader, limit+1))
	o.Bytes = int64(len(body))
	if err != nil {
		return nil, err
	}
	if int64(len(body)) > limit {
		return nil, oversizedBody(limit)
	}
	return body, nil
}

func (f *Fetcher) fetchPDF(ctx context.Context, reader io.Reader, o *Observation) (extractedContent, error) {
	o.Stage, o.Method = "queue", "pdf"
	if !f.pendingPDFs.TryAcquire(1) {
		return extractedContent{}, &ProviderError{
			Code: ErrorCodePDFBusy, Message: "PDF queue is full. Retry later.", Retryable: true,
		}
	}
	if err := f.pdfBodies.Acquire(ctx, 1); err != nil {
		f.pendingPDFs.Release(1)
		return extractedContent{}, err
	}
	defer f.pdfBodies.Release(1)
	body, err := readBody(reader, fetchMaxPDFBytes, o)
	if err == nil {
		o.Stage = "queue"
		err = f.pdf.Acquire(ctx, 1)
	}
	f.pendingPDFs.Release(1)
	if err != nil {
		return extractedContent{}, err
	}
	defer f.pdf.Release(1)
	o.Stage = "extract"
	doc, err := webpdf.Extract(ctx, f.pdfBinary, body)
	if err != nil {
		return extractedContent{}, pdfError(ctx, err, o)
	}
	return extractedContent{Content: doc.Text, Truncated: doc.Partial}, nil
}

func acceptHeader(format, fragment string) string {
	if format == "text" {
		return "text/html,application/xhtml+xml,text/plain;q=0.9,application/json;q=0.8,*/*;q=0.5"
	}
	if fragment != "" && !strings.HasPrefix(fragment, "/") && !strings.HasPrefix(fragment, "!") {
		return "text/html,application/xhtml+xml;q=0.95,text/markdown;q=0.9,text/x-markdown;q=0.9," +
			"text/plain;q=0.8,application/json;q=0.8,*/*;q=0.5"
	}
	return "text/markdown,text/x-markdown;q=0.95,text/html;q=0.9,application/xhtml+xml;q=0.9," +
		"text/plain;q=0.8,application/json;q=0.8,*/*;q=0.5"
}

func allowsPlainHTTP(u *url.URL, allowlist *ssrf.Allowlist) bool {
	ip := ssrf.ClassifyURLHost(u.Hostname()).IP
	return ip != nil && allowlist.Contains(ip, ssrf.URLPort(u))
}

func ParseFetchURL(raw string) (*url.URL, error) {
	parsed, err := url.Parse(strings.TrimSpace(raw))
	if err != nil {
		var parseErr *url.Error
		if errors.As(err, &parseErr) {
			return nil, fmt.Errorf("invalid URL: %w", parseErr.Err)
		}
		return nil, errors.New("invalid URL")
	}
	if parsed.Scheme != "http" && parsed.Scheme != "https" {
		return nil, errors.New("url must use HTTP or HTTPS")
	}
	if parsed.User != nil {
		return nil, errors.New("URL credentials are not supported")
	}
	if parsed.Hostname() == "" {
		return nil, errors.New("url host is required")
	}
	if ssrf.URLPort(parsed) == 0 {
		return nil, errors.New("url port must be between 1 and 65535")
	}
	return parsed, nil
}

func normalizeFetchURL(raw string, allowInsecureHTTP bool, allowlist *ssrf.Allowlist) (string, error) {
	parsed, err := ParseFetchURL(raw)
	if err != nil {
		return "", &ProviderError{Code: ErrorCodeFetchInvalidURL, Message: err.Error()}
	}
	if parsed.Scheme == "http" && !allowInsecureHTTP && !allowsPlainHTTP(parsed, allowlist) {
		parsed.Scheme = "https"
	}
	return parsed.String(), nil
}

func fetchFailure(ctx context.Context, err error) (FetchResult, time.Duration, error) {
	interrupted := errors.Is(err, io.EOF) || errors.Is(err, io.ErrUnexpectedEOF)
	if ctx.Err() == nil && (interrupted || isTimeout(err)) {
		return FetchResult{}, 0, mapFetchError(err, ctx)
	}
	return FetchResult{}, -1, mapFetchError(err, ctx)
}

func mapFetchError(err error, ctx context.Context) error {
	var providerErr *ProviderError
	if errors.As(err, &providerErr) {
		return providerErr
	}
	if errors.Is(err, ssrf.ErrBlockedAddress) {
		return &ProviderError{Code: ErrorCodeFetchBlocked, Message: BlockedAddressGuidance}
	}
	if ctx.Err() != nil || errors.Is(err, context.Canceled) || isTimeout(err) {
		return canceledError(ctx, err)
	}
	var dnsErr *net.DNSError
	if errors.As(err, &dnsErr) {
		return &ProviderError{Code: ErrorCodeFetchDNS, Message: "could not resolve the host name"}
	}
	var tlsErr *tls.CertificateVerificationError
	if errors.As(err, &tlsErr) {
		return &ProviderError{Code: ErrorCodeFetchTLS, Message: "could not verify the server certificate"}
	}
	return &ProviderError{Code: ErrorCodeFetchFailed, Message: "connection to the origin failed"}
}

func pdfError(ctx context.Context, err error, o *Observation) error {
	switch {
	case errors.Is(err, context.DeadlineExceeded), errors.Is(err, context.Canceled):
		return canceledError(ctx, err)
	case errors.Is(err, webpdf.ErrEncrypted):
		o.Reason = "pdf_encrypted"
	case errors.Is(err, webpdf.ErrNoText):
		o.Reason = "pdf_no_text"
	case errors.Is(err, webpdf.ErrPageLimit):
		o.Reason = "pdf_page_limit"
	case errors.Is(err, webpdf.ErrProcessingLimit):
		o.Reason = "pdf_processing_limit"
	case errors.Is(err, webpdf.ErrMemoryLimit):
		o.Reason = "pdf_memory_limit"
		return &ProviderError{Code: ErrorCodeFetchFailed, Message: err.Error()}
	case errors.Is(err, webpdf.ErrTerminated):
		o.Reason = "pdf_terminated"
		return &ProviderError{Code: ErrorCodeFetchFailed, Message: err.Error()}
	case errors.Is(err, webpdf.ErrInvalid):
		o.Reason = "pdf_invalid"
	default:
		o.Stage, o.Reason = "internal", "pdf_reader_failed"
		return &ProviderError{Code: ErrorCodeFetchFailed, Message: webpdf.ErrReader.Error()}
	}
	return &ProviderError{Code: ErrorCodeFetchUnsupported, Message: err.Error()}
}
