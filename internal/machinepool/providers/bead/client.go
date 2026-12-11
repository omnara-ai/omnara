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
)

const (
	envdPort             = 49983
	maxStartFrameBytes   = 64 * 1024
	connectEndStreamFlag = 0x02
	sandboxStateRunning  = "running"
	sandboxStatePaused   = "paused"
)

type apiClient interface {
	CreateSandbox(context.Context, string, createSandboxRequest) (sandbox, error)
	FindSandboxes(ctx context.Context, metadata map[string]string) ([]sandbox, error)
	GetSandbox(ctx context.Context, id string) (sandbox, bool, error)
	DeleteSandbox(ctx context.Context, id string) error
	ConnectSandbox(context.Context, string) (sandbox, error)
	ListProcesses(context.Context, sandbox) ([]process, error)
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

type process struct {
	Tag string `json:"tag"`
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

func newRESTClient(apiBaseURL, token string, client *http.Client) *restClient {
	return &restClient{apiBaseURL: apiBaseURL, token: token, httpClient: client, lifecycleClient: client}
}

func (c *restClient) CreateSandbox(ctx context.Context, key string, input createSandboxRequest) (sandbox, error) {
	var out sandbox
	headers := c.apiKey()
	headers["Idempotency-Key"] = key
	_, err := c.do(ctx, http.MethodPost, c.apiURL("/v2/sandboxes"), headers, input, &out)
	return out, err
}

func (c *restClient) FindSandboxes(ctx context.Context, metadata map[string]string) ([]sandbox, error) {
	values := url.Values{"state": {sandboxStateRunning + "," + sandboxStatePaused}, "limit": {"2"}}
	if len(metadata) == 0 {
		values.Set("limit", "1")
		_, err := c.do(ctx, http.MethodGet, c.apiURL("/v2/sandboxes?"+values.Encode()), c.apiKey(), nil, nil)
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
		headers, err := c.do(ctx, http.MethodGet, c.apiURL("/v2/sandboxes?"+values.Encode()), c.apiKey(), nil, &page)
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
	_, err := c.do(ctx, http.MethodGet, c.apiURL("/sandboxes/"+url.PathEscape(id)), c.apiKey(), nil, &out)
	if isNotFound(err) {
		return sandbox{}, false, nil
	}
	return out, err == nil, err
}

func (c *restClient) DeleteSandbox(ctx context.Context, id string) error {
	_, err := c.do(ctx, http.MethodDelete, c.apiURL("/sandboxes/"+url.PathEscape(id)), c.apiKey(), nil, nil)
	if isNotFound(err) {
		return nil
	}
	return err
}

func (c *restClient) ListProcesses(ctx context.Context, target sandbox) ([]process, error) {
	commandURL, err := c.commandURL(target, "/process.Process/List")
	if err != nil {
		return nil, err
	}
	var out struct {
		Processes []process `json:"processes"`
	}
	_, err = c.do(
		ctx,
		http.MethodPost,
		commandURL,
		envdHeaders(target),
		map[string]any{},
		&out,
	)
	return out.Processes, err
}

func (c *restClient) StartProcess(ctx context.Context, target sandbox, input startProcessRequest) error {
	commandURL, err := c.commandURL(target, "/process.Process/Start")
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

	response, err := c.httpClient.Do(request)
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
	return readStartEvent(response.Body)
}

func readStartEvent(stream io.Reader) error {
	for {
		var header [5]byte
		if _, err := io.ReadFull(stream, header[:]); err != nil {
			return fmt.Errorf("bead process start ended before the process started: %w", err)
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
			return errors.New("bead process start ended before the process started")
		}
		var frame struct {
			Event struct {
				Start *struct {
					Pid uint32 `json:"pid"`
				} `json:"start"`
			} `json:"event"`
		}
		if err := json.Unmarshal(payload, &frame); err != nil {
			return fmt.Errorf("decode bead process start frame: %w", err)
		}
		if frame.Event.Start != nil {
			return nil
		}
	}
}

func (c *restClient) do(
	ctx context.Context,
	method, requestURL string,
	headers map[string]string,
	body, out any,
) (http.Header, error) {
	client := c.httpClient
	if method != http.MethodGet && strings.HasPrefix(requestURL, c.apiBaseURL+"/") {
		client = c.lifecycleClient
	}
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

func (c *restClient) apiKey() map[string]string {
	return map[string]string{"X-Api-Key": c.token}
}

func (c *restClient) apiURL(path string) string {
	return c.apiBaseURL + path
}

func (c *restClient) commandURL(target sandbox, path string) (string, error) {
	if target.EnvdAccessToken == "" || target.Domain == "" {
		return "", errors.New("bead sandbox is missing its command endpoint or access token")
	}
	hostLabel := fmt.Sprintf("%d-%s", envdPort, target.SandboxID)
	if target.SandboxID == "" || providers.ValidateDNSLabel(hostLabel) != nil {
		return "", errors.New("invalid bead sandbox id for command endpoint")
	}
	domain := strings.ToLower(target.Domain)
	for label := range strings.SplitSeq(domain, ".") {
		if providers.ValidateDNSLabel(label) != nil {
			return "", errors.New("invalid bead sandbox command domain")
		}
	}
	api, err := url.Parse(c.apiBaseURL)
	if err != nil {
		return "", errors.New("invalid bead API URL")
	}
	configuredDomain := strings.TrimPrefix(strings.ToLower(api.Hostname()), "api.")
	if domain != "bead.run" && !strings.HasSuffix(domain, ".bead.run") &&
		domain != configuredDomain && !strings.HasSuffix(domain, "."+configuredDomain) {
		return "", errors.New("bead sandbox command domain does not match the provider")
	}
	return "https://" + hostLabel + "." + domain + path, nil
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
	_, err := c.do(ctx, http.MethodPost,
		c.apiURL("/v2/sandboxes/"+url.PathEscape(id)+"/connect"), c.apiKey(),
		connectSandboxRequest{Timeout: sessionTimeoutSeconds}, &out)
	return out, err
}
