package opensandbox

import (
	"bufio"
	"bytes"
	"context"
	"encoding/json"
	"errors"
	"fmt"
	"io"
	"net"
	"net/http"
	"net/url"
	"strings"
	"time"

	"github.com/omnara-ai/omnara/internal/machinepool/providers"
)

const (
	execdPort              = 44772
	maxSSEEventBytes       = 32 * 1024 * 1024
	execdAPIHeader         = "OPEN-SANDBOX-API-KEY"
	sandboxStatePending    = "Pending"
	sandboxStateRunning    = "Running"
	sandboxStatePausing    = "Pausing"
	sandboxStatePaused     = "Paused"
	sandboxStateResuming   = "Resuming"
	sandboxStateStopping   = "Stopping"
	sandboxStateTerminated = "Terminated"
	sandboxStateFailed     = "Failed"
)

var discoverableSandboxStates = [...]string{
	sandboxStatePending,
	sandboxStateRunning,
	sandboxStatePausing,
	sandboxStatePaused,
	sandboxStateResuming,
	sandboxStateStopping,
	sandboxStateFailed,
}

type apiClient interface {
	GetTemplate(ctx context.Context, id string) (template, error)
	CreateSandbox(ctx context.Context, request createSandboxRequest) (sandbox, error)
	ListSandboxes(ctx context.Context, metadata map[string]string) ([]sandbox, error)
	GetSandbox(ctx context.Context, id string) (sandbox, bool, error)
	DeleteSandbox(ctx context.Context, id string) error
	RenewExpiration(ctx context.Context, id string, expiresAt time.Time) error
	PauseSandbox(ctx context.Context, id string) error
	ResumeSandbox(ctx context.Context, id string) error
	GetEndpoint(ctx context.Context, sandboxID string, port int) (execdEndpoint, error)
	StartCommand(ctx context.Context, target execdEndpoint, request runCommandRequest) error
	RunCommand(ctx context.Context, target execdEndpoint, request runCommandRequest) error
}

type template struct {
	TemplateID     string            `json:"templateId"`
	Status         templateStatus    `json:"status"`
	ResourceLimits map[string]string `json:"resourceLimits,omitempty"`
}

type templateStatus struct {
	Phase   string `json:"phase"`
	Message string `json:"message,omitempty"`
}

type sandbox struct {
	ID       string            `json:"id"`
	Status   sandboxStatus     `json:"status"`
	Metadata map[string]string `json:"metadata,omitempty"`
}

type sandboxStatus struct {
	State   string `json:"state"`
	Reason  string `json:"reason,omitempty"`
	Message string `json:"message,omitempty"`
}

type imageSpec struct {
	URI string `json:"uri"`
}

type createSandboxRequest struct {
	Image          *imageSpec        `json:"image,omitempty"`
	SnapshotID     string            `json:"snapshotId,omitempty"`
	TemplateID     string            `json:"templateId,omitempty"`
	Timeout        int               `json:"timeout"`
	ResourceLimits map[string]string `json:"resourceLimits,omitempty"`
	Entrypoint     []string          `json:"entrypoint,omitempty"`
	Metadata       map[string]string `json:"metadata,omitempty"`
}

type listSandboxesResponse struct {
	Items      []sandbox      `json:"items"`
	Pagination paginationInfo `json:"pagination"`
}

type paginationInfo struct {
	Page        int  `json:"page"`
	PageSize    int  `json:"pageSize"`
	TotalItems  int  `json:"totalItems"`
	TotalPages  int  `json:"totalPages"`
	HasNextPage bool `json:"hasNextPage"`
}

type endpointResponse struct {
	Endpoint string            `json:"endpoint"`
	Headers  map[string]string `json:"headers,omitempty"`
}

type execdEndpoint struct {
	URL     string
	Headers map[string]string
}

type runCommandRequest struct {
	Command    string            `json:"command,omitempty"`
	Argv       []string          `json:"argv,omitempty"`
	Cwd        string            `json:"cwd,omitempty"`
	Background bool              `json:"background,omitempty"`
	Timeout    int64             `json:"timeout,omitempty"`
	Envs       map[string]string `json:"envs,omitempty"`
}

type restClient struct {
	baseURL        string
	endpointScheme string
	token          string
	httpClient     *http.Client
}

func newRESTClient(baseURL, endpointScheme, token string, client *http.Client) *restClient {
	return &restClient{
		baseURL:        baseURL,
		endpointScheme: endpointScheme,
		token:          token,
		httpClient:     client,
	}
}

func (c *restClient) GetTemplate(ctx context.Context, id string) (template, error) {
	var out template
	err := c.do(ctx, http.MethodGet, c.apiURL("/templates/"+url.PathEscape(id)), nil, &out)
	return out, err
}

func (c *restClient) CreateSandbox(ctx context.Context, request createSandboxRequest) (sandbox, error) {
	var out sandbox
	err := c.do(ctx, http.MethodPost, c.apiURL("/sandboxes"), request, &out)
	return out, err
}

func (c *restClient) ListSandboxes(ctx context.Context, metadata map[string]string) ([]sandbox, error) {
	var out []sandbox
	for page := 1; ; page++ {
		values := url.Values{
			"page":     {fmt.Sprintf("%d", page)},
			"pageSize": {"200"},
		}
		if len(metadata) > 0 {
			filter := url.Values{}
			for key, value := range metadata {
				filter.Set(key, value)
			}
			values.Set("metadata", filter.Encode())
		}
		for _, state := range discoverableSandboxStates {
			values.Add("state", state)
		}
		var response listSandboxesResponse
		if err := c.do(ctx, http.MethodGet, c.apiURL("/sandboxes?"+values.Encode()), nil, &response); err != nil {
			return nil, err
		}
		out = append(out, response.Items...)
		if !response.Pagination.HasNextPage {
			return out, nil
		}
		if page >= 100 {
			return nil, errors.New("opensandbox sandbox list did not finish paginating")
		}
	}
}

func (c *restClient) GetSandbox(ctx context.Context, id string) (sandbox, bool, error) {
	var out sandbox
	err := c.do(ctx, http.MethodGet, c.apiURL("/sandboxes/"+url.PathEscape(id)), nil, &out)
	if isNotFound(err) {
		return sandbox{}, false, nil
	}
	return out, err == nil, err
}

func (c *restClient) DeleteSandbox(ctx context.Context, id string) error {
	err := c.do(ctx, http.MethodDelete, c.apiURL("/sandboxes/"+url.PathEscape(id)), nil, nil)
	if isNotFound(err) {
		return nil
	}
	return err
}

func (c *restClient) RenewExpiration(ctx context.Context, id string, expiresAt time.Time) error {
	return c.do(
		ctx,
		http.MethodPost,
		c.apiURL("/sandboxes/"+url.PathEscape(id)+"/renew-expiration"),
		map[string]string{"expiresAt": expiresAt.UTC().Format(time.RFC3339)},
		nil,
	)
}

func (c *restClient) PauseSandbox(ctx context.Context, id string) error {
	return c.do(
		ctx,
		http.MethodPost,
		c.apiURL("/sandboxes/"+url.PathEscape(id)+"/pause"),
		nil,
		nil,
	)
}

func (c *restClient) ResumeSandbox(ctx context.Context, id string) error {
	return c.do(
		ctx,
		http.MethodPost,
		c.apiURL("/sandboxes/"+url.PathEscape(id)+"/resume"),
		nil,
		nil,
	)
}

func (c *restClient) GetEndpoint(ctx context.Context, sandboxID string, port int) (execdEndpoint, error) {
	var response endpointResponse
	err := c.do(
		ctx,
		http.MethodGet,
		c.apiURL(fmt.Sprintf("/sandboxes/%s/endpoints/%d", url.PathEscape(sandboxID), port)),
		nil,
		&response,
	)
	if err != nil {
		return execdEndpoint{}, err
	}
	resolved, err := c.resolveEndpointURL(response.Endpoint)
	if err != nil {
		return execdEndpoint{}, err
	}
	headers := make(map[string]string, len(response.Headers))
	for key, value := range response.Headers {
		headers[key] = value
	}
	return execdEndpoint{URL: resolved, Headers: headers}, nil
}

func (c *restClient) resolveEndpointURL(raw string) (string, error) {
	raw = strings.TrimSpace(raw)
	if raw == "" {
		return "", errors.New("opensandbox endpoint descriptor is missing its address")
	}
	candidate := raw
	if strings.Contains(raw, "://") {
		if !strings.HasPrefix(raw, "http://") && !strings.HasPrefix(raw, "https://") {
			return "", fmt.Errorf("opensandbox endpoint address %q must use http or https", raw)
		}
	} else {
		candidate = c.endpointScheme + "://" + raw
	}
	parsed, err := url.Parse(candidate)
	if err != nil || parsed.Host == "" || parsed.User != nil ||
		(parsed.Scheme != "http" && parsed.Scheme != "https") {
		return "", fmt.Errorf("opensandbox endpoint address %q is not a usable http(s) URL", raw)
	}
	return strings.TrimRight(candidate, "/"), nil
}

func (c *restClient) StartCommand(ctx context.Context, target execdEndpoint, request runCommandRequest) error {
	request.Background = true
	return c.runCommand(ctx, target, request)
}

func (c *restClient) RunCommand(ctx context.Context, target execdEndpoint, request runCommandRequest) error {
	request.Background = false
	return c.runCommand(ctx, target, request)
}

func (c *restClient) runCommand(
	ctx context.Context,
	target execdEndpoint,
	request runCommandRequest,
) error {
	raw, err := json.Marshal(request)
	if err != nil {
		return fmt.Errorf("encode opensandbox command: %w", err)
	}
	if target.URL == "" {
		return errors.New("opensandbox execd endpoint is empty")
	}
	req, err := http.NewRequestWithContext(ctx, http.MethodPost, target.URL+"/command", bytes.NewReader(raw))
	if err != nil {
		return fmt.Errorf("build opensandbox command request: %w", err)
	}
	for key, value := range target.Headers {
		req.Header.Set(key, value)
	}
	req.Header.Set("Content-Type", "application/json")
	req.Header.Set("Accept", "text/event-stream")
	response, err := c.httpClient.Do(req)
	if err != nil {
		return fmt.Errorf("opensandbox command request failed: %w", err)
	}
	defer func() { _ = response.Body.Close() }()
	if response.StatusCode < 200 || response.StatusCode >= 300 {
		return providers.WithResponse(
			apiError{StatusCode: response.StatusCode},
			providers.HTTPResponse{StatusCode: response.StatusCode, Header: response.Header},
		)
	}
	return readCommandEvents(response.Body, request.Background)
}

type commandStreamEvent struct {
	Type     string           `json:"type"`
	Text     string           `json:"text,omitempty"`
	ExitCode *int             `json:"exit_code,omitempty"`
	Error    *streamErrorBody `json:"error,omitempty"`
}

type streamErrorBody struct {
	EName    string `json:"ename,omitempty"`
	EValue   string `json:"evalue,omitempty"`
	ExitCode *int   `json:"exit_code,omitempty"`
}

func readCommandEvents(stream io.Reader, background bool) error {
	scanner := bufio.NewScanner(stream)
	scanner.Buffer(make([]byte, 64*1024), maxSSEEventBytes)
	var dataLines []string
	firstLine := true
	events := 0
	dispatch := func(data string) error {
		if data == "" {
			return nil
		}
		events++
		var event commandStreamEvent
		if err := json.Unmarshal([]byte(data), &event); err != nil {
			return fmt.Errorf("decode opensandbox command event: %w", err)
		}
		switch event.Type {
		case "error":
			return commandStreamFailure(event)
		case "execution_complete":
			if !background && event.ExitCode != nil && *event.ExitCode != 0 {
				return fmt.Errorf("opensandbox command exited with status %d", *event.ExitCode)
			}
			return nil
		}
		return errCommandStreamContinue
	}
	for scanner.Scan() {
		line := scanner.Text()
		if firstLine {
			line = strings.TrimPrefix(line, "\ufeff")
			firstLine = false
		}
		if line == "" {
			if len(dataLines) == 0 {
				continue
			}
			err := dispatch(strings.Join(dataLines, "\n"))
			dataLines = nil
			if err == nil {
				return nil
			}
			if !errors.Is(err, errCommandStreamContinue) {
				return err
			}
			continue
		}
		if strings.HasPrefix(line, ":") {
			continue
		}
		if strings.HasPrefix(line, "{") {
			err := dispatch(line)
			if err == nil {
				return nil
			}
			if !errors.Is(err, errCommandStreamContinue) {
				return err
			}
			continue
		}
		field, value, _ := strings.Cut(line, ":")
		if field != "data" {
			continue
		}
		dataLines = append(dataLines, strings.TrimPrefix(value, " "))
	}
	if err := scanner.Err(); err != nil {
		return fmt.Errorf("read opensandbox command stream: %w", err)
	}
	if len(dataLines) > 0 {
		err := dispatch(strings.Join(dataLines, "\n"))
		if err == nil {
			return nil
		}
		if !errors.Is(err, errCommandStreamContinue) {
			return err
		}
	}
	if events == 0 {
		return errors.New("opensandbox command stream was empty")
	}
	return errors.New("opensandbox command stream ended without a completion event")
}

var errCommandStreamContinue = errors.New("continue command stream")

func commandStreamFailure(event commandStreamEvent) error {
	if event.Error != nil && event.Error.ExitCode != nil {
		return fmt.Errorf("opensandbox command failed with status %d", *event.Error.ExitCode)
	}
	if event.ExitCode != nil {
		return fmt.Errorf("opensandbox command failed with status %d", *event.ExitCode)
	}
	if event.Error != nil && event.Error.EName != "" {
		return fmt.Errorf("opensandbox command failed (%s)", event.Error.EName)
	}
	return errors.New("opensandbox command failed")
}

func (c *restClient) do(
	ctx context.Context,
	method, requestURL string,
	body, out any,
) error {
	headers := map[string]string{execdAPIHeader: c.token}
	response, err := providers.DoHTTPResponse(
		ctx,
		c.httpClient,
		providers.OpenSandbox,
		method,
		requestURL,
		headers,
		body,
	)
	if err != nil {
		return err
	}
	if response.StatusCode < 200 || response.StatusCode >= 300 {
		return providers.WithResponse(
			apiError{StatusCode: response.StatusCode, Code: openSandboxErrorCode(response.Body)},
			response,
		)
	}
	if out == nil || len(response.Body) == 0 {
		return nil
	}
	if err := json.Unmarshal(response.Body, out); err != nil {
		return fmt.Errorf("decode opensandbox response: %w", err)
	}
	return nil
}

func (c *restClient) apiURL(path string) string {
	return c.baseURL + path
}

func openSandboxErrorCode(body []byte) string {
	var response struct {
		Code string `json:"code"`
	}
	if err := json.Unmarshal(body, &response); err != nil {
		return ""
	}
	return response.Code
}

type apiError struct {
	StatusCode int
	Code       string
}

func (e apiError) Error() string {
	return fmt.Sprintf("opensandbox API returned HTTP %d", e.StatusCode)
}

func apiStatusCode(err error) int {
	var apiErr apiError
	if errors.As(err, &apiErr) {
		return apiErr.StatusCode
	}
	return 0
}

func apiErrorCode(err error) string {
	var apiErr apiError
	if errors.As(err, &apiErr) {
		return apiErr.Code
	}
	return ""
}

func isNotFound(err error) bool {
	return apiStatusCode(err) == http.StatusNotFound
}

func transientAPIError(err error) bool {
	status := apiStatusCode(err)
	return status == 0 || status == http.StatusRequestTimeout ||
		status == http.StatusTooManyRequests || status >= http.StatusInternalServerError
}

func isDialError(err error) bool {
	var dnsErr *net.DNSError
	var opErr *net.OpError
	return errors.As(err, &dnsErr) || errors.As(err, &opErr) && opErr.Op == "dial"
}
