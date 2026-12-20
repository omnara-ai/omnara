package bead

import (
	"bytes"
	"context"
	"encoding/binary"
	"encoding/json"
	"errors"
	"fmt"
	"io"
	"net/http"
	"net/url"
	"strings"

	"github.com/omnara-ai/omnara/internal/machinepool/providers"
	"github.com/omnara-ai/omnara/internal/outboundhttp"
)

const (
	envdPort             = 49983
	maxStartFrameBytes   = 64 * 1024
	connectEndStreamFlag = 0x02
	sandboxStateRunning  = "running"
	sandboxStatePaused   = "paused"
)

type apiClient interface {
	CreateSandbox(context.Context, string, createSandboxRequest) (string, error)
	FindSandboxes(ctx context.Context, metadata map[string]string) ([]sandbox, error)
	GetSandbox(ctx context.Context, id string) (sandbox, bool, error)
	DeleteSandbox(ctx context.Context, id string) error
	ConnectSandbox(context.Context, string) (sandbox, error)
	StartProcess(context.Context, sandbox, startProcessRequest) error
}

type sandbox struct {
	SandboxID       string            `json:"sandboxID"`
	State           string            `json:"state"`
	CPUCount        int               `json:"cpuCount"`
	MemoryMB        int               `json:"memoryMB"`
	Metadata        map[string]string `json:"metadata"`
	EnvdAccessToken string            `json:"envdAccessToken"`
	Domain          string            `json:"domain"`
}

type createSandboxRequest struct {
	TemplateID string                  `json:"templateID"`
	CPUCount   int                     `json:"cpuCount"`
	MemoryMB   int                     `json:"memoryMB"`
	Timeout    int                     `json:"timeout"`
	AutoPause  bool                    `json:"autoPause"`
	AutoResume sandboxAutoResumeConfig `json:"autoResume"`
	Metadata   map[string]string       `json:"metadata"`
}

type sandboxAutoResumeConfig struct {
	Enabled bool `json:"enabled"`
}

type connectSandboxRequest struct {
	Timeout int `json:"timeout"`
}

type startProcessRequest struct {
	Process processConfig `json:"process"`
	Tag     string        `json:"tag"`
	Stdin   bool          `json:"stdin"`
}

type processConfig struct {
	Cmd  string            `json:"cmd"`
	Args []string          `json:"args"`
	Envs map[string]string `json:"envs"`
}

type restClient struct {
	apiBaseURL, token string
	httpClient        *http.Client
	lifecycleClient   *http.Client
}

func newRESTClient(apiBaseURL, token string, client, lifecycleClient *http.Client) *restClient {
	return &restClient{
		apiBaseURL:      apiBaseURL,
		token:           token,
		httpClient:      outboundhttp.CloneWithoutRedirects(client),
		lifecycleClient: outboundhttp.CloneWithoutRedirects(lifecycleClient),
	}
}

func (c *restClient) CreateSandbox(ctx context.Context, key string, input createSandboxRequest) (string, error) {
	var out struct {
		SandboxID string `json:"sandboxID"`
	}
	headers := map[string]string{"Idempotency-Key": key}
	_, err := c.doAPI(ctx, http.MethodPost, "/v2/sandboxes", headers, input, &out)
	return out.SandboxID, err
}

func (c *restClient) FindSandboxes(ctx context.Context, metadata map[string]string) ([]sandbox, error) {
	values := url.Values{"state": {sandboxStateRunning + "," + sandboxStatePaused}, "limit": {"2"}}
	if len(metadata) == 0 {
		values.Set("limit", "1")
		_, err := c.doAPI(ctx, http.MethodGet, "/v2/sandboxes?"+values.Encode(), nil, nil, nil)
		return nil, err
	}
	filter := url.Values{}
	for key, value := range metadata {
		filter.Set(key, value)
	}
	values.Set("metadata", filter.Encode())
	var matches []sandbox
	seen := map[string]bool{}
	for {
		var page []sandbox
		headers, err := c.doAPI(ctx, http.MethodGet, "/v2/sandboxes?"+values.Encode(), nil, nil, &page)
		if err != nil {
			return nil, err
		}
		matches = append(matches, page...)
		next := headers.Get("X-Next-Token")
		if next == "" || len(matches) >= 2 {
			return matches, nil
		}
		if seen[next] {
			return nil, errors.New("bead sandbox list repeated a page token")
		}
		seen[next] = true
		values.Set("nextToken", next)
	}
}

func (c *restClient) GetSandbox(ctx context.Context, id string) (sandbox, bool, error) {
	var out sandbox
	_, err := c.doAPI(ctx, http.MethodGet, "/sandboxes/"+url.PathEscape(id), nil, nil, &out)
	if isNotFound(err) {
		return sandbox{}, false, nil
	}
	return out, err == nil, err
}

func (c *restClient) DeleteSandbox(ctx context.Context, id string) error {
	_, err := c.doAPI(ctx, http.MethodDelete, "/sandboxes/"+url.PathEscape(id), nil, nil, nil)
	if isNotFound(err) {
		return nil
	}
	return err
}

func (c *restClient) StartProcess(ctx context.Context, target sandbox, input startProcessRequest) error {
	commandURL, err := target.commandURL("/process.Process/Start")
	if err != nil {
		return err
	}
	message, err := json.Marshal(input)
	if err != nil {
		return fmt.Errorf("encode bead process start: %w", err)
	}
	var header [5]byte
	binary.BigEndian.PutUint32(header[1:], uint32(len(message)))
	request, err := http.NewRequestWithContext(
		ctx,
		http.MethodPost,
		commandURL,
		bytes.NewReader(append(header[:], message...)),
	)
	if err != nil {
		return fmt.Errorf("build bead process start: %w", err)
	}
	request.Header.Set("Content-Type", "application/connect+json")
	for key, value := range envdHeaders(target) {
		request.Header.Set(key, value)
	}

	response, err := c.lifecycleClient.Do(request)
	if err != nil {
		return fmt.Errorf("bead process start failed: %w", err)
	}
	defer func() { _ = response.Body.Close() }()
	if response.StatusCode < 200 || response.StatusCode >= 300 {
		return providers.WithResponse(
			apiError{StatusCode: response.StatusCode},
			providers.HTTPResponse{StatusCode: response.StatusCode, Header: response.Header},
		)
	}
	return readLauncherConfirmation(response.Body)
}

func readLauncherConfirmation(stream io.Reader) error {
	remaining := launcherConfirmation
	started := false
	for {
		var header [5]byte
		if _, err := io.ReadFull(stream, header[:]); err != nil {
			return fmt.Errorf("bead process stream ended before the launcher confirmed: %w", err)
		}
		length := binary.BigEndian.Uint32(header[1:])
		if length > maxStartFrameBytes {
			return fmt.Errorf("bead process start frame of %d bytes exceeds %d", length, maxStartFrameBytes)
		}
		payload := make([]byte, length)
		if _, err := io.ReadFull(stream, payload); err != nil {
			return fmt.Errorf("bead process start frame is truncated: %w", err)
		}
		if header[0]&connectEndStreamFlag != 0 {
			return errors.New("bead process stream ended before the launcher confirmed")
		}
		var frame struct {
			Event struct {
				Start *struct{} `json:"start"`
				End   *struct{} `json:"end"`
				Data  struct {
					Stdout []byte `json:"stdout"`
				} `json:"data"`
			} `json:"event"`
		}
		if err := json.Unmarshal(payload, &frame); err != nil {
			return fmt.Errorf("decode bead process start frame: %w", err)
		}
		if frame.Event.Start != nil {
			started = true
		}
		if frame.Event.End != nil {
			return errors.New("bead process ended before the launcher confirmed")
		}
		output := frame.Event.Data.Stdout
		matched := min(len(remaining), len(output))
		if string(output[:matched]) != remaining[:matched] {
			return errors.New("unexpected launcher output from bead process")
		}
		remaining = remaining[matched:]
		if started && remaining == "" {
			return nil
		}
	}
}

func (c *restClient) doAPI(
	ctx context.Context,
	method, path string,
	headers map[string]string,
	body, out any,
) (http.Header, error) {
	client := c.httpClient
	if method != http.MethodGet {
		client = c.lifecycleClient
	}
	if headers == nil {
		headers = make(map[string]string, 1)
	}
	headers["X-API-Key"] = c.token
	return doJSON(ctx, client, method, c.apiBaseURL+path, headers, body, out)
}

func doJSON(
	ctx context.Context,
	client *http.Client,
	method, requestURL string,
	headers map[string]string,
	body, out any,
) (http.Header, error) {
	response, err := providers.DoHTTPResponse(ctx, client, providers.Bead, method, requestURL, headers, body)
	if err != nil {
		return nil, err
	}
	if response.StatusCode < 200 || response.StatusCode >= 300 {
		return nil, providers.WithResponse(apiError{StatusCode: response.StatusCode}, response)
	}
	if out != nil {
		if err := json.Unmarshal(response.Body, out); err != nil {
			return nil, fmt.Errorf("decode bead response: %w", err)
		}
	}
	return response.Header, nil
}

func (target sandbox) commandURL(path string) (string, error) {
	if target.EnvdAccessToken == "" || target.Domain == "" {
		return "", errors.New("bead sandbox is missing its command endpoint or access token")
	}
	hostLabel := fmt.Sprintf("%d-%s", envdPort, target.SandboxID)
	if target.SandboxID == "" || providers.ValidateDNSLabel(hostLabel) != nil {
		return "", errors.New("invalid bead sandbox id for command endpoint")
	}
	// The sandbox response supplies both the credential and the domain for its port URL.
	// See https://docs.bead.run/network/public-url.
	host := hostLabel + "." + target.Domain
	if !validDNSName(host) {
		return "", errors.New("invalid bead sandbox command domain")
	}
	return (&url.URL{Scheme: "https", Host: strings.ToLower(host), Path: path}).String(), nil
}

func envdHeaders(target sandbox) map[string]string {
	return map[string]string{"X-Access-Token": target.EnvdAccessToken, "Connect-Protocol-Version": "1"}
}

type apiError struct {
	StatusCode int
}

func (e apiError) Error() string {
	return fmt.Sprintf("bead API returned HTTP %d", e.StatusCode)
}

func apiStatusCode(err error) int {
	var apiErr apiError
	if errors.As(err, &apiErr) {
		return apiErr.StatusCode
	}
	return 0
}

func isNotFound(err error) bool {
	return apiStatusCode(err) == http.StatusNotFound
}

func (c *restClient) ConnectSandbox(ctx context.Context, id string) (sandbox, error) {
	var out sandbox
	_, err := c.doAPI(ctx, http.MethodPost,
		"/v2/sandboxes/"+url.PathEscape(id)+"/connect", nil,
		connectSandboxRequest{Timeout: sessionTimeoutSeconds}, &out)
	return out, err
}
