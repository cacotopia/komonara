package opensandbox

import (
	"context"
	"encoding/json"
	"net/http"
	"net/http/httptest"
	"strings"
	"testing"
	"time"

	"github.com/stretchr/testify/assert"
	"github.com/stretchr/testify/require"
)

func testRESTClient(t *testing.T, handler http.HandlerFunc) (*restClient, *httptest.Server) {
	t.Helper()
	server := httptest.NewServer(handler)
	t.Cleanup(server.Close)
	return newRESTClient(server.URL+"/v1", "http", "api-key", server.Client()), server
}

func TestRESTClientUsesOpenSandboxEndpoints(t *testing.T) {
	var startRequest, runRequest runCommandRequest
	var endpointHost string
	commandCalls := 0
	client, _ := testRESTClient(t, func(w http.ResponseWriter, r *http.Request) {
		if strings.HasPrefix(r.URL.Path, "/v1/") {
			assert.Equal(t, "api-key", r.Header.Get("Open-Sandbox-Api-Key"), r.URL.Path)
		}
		switch r.Method + " " + r.URL.Path {
		case "GET /v1/templates/tpl_1":
			_, _ = w.Write([]byte(`{"templateId":"tpl_1","status":{"phase":"Succeeded"},` +
				`"resourceLimits":{"cpu":"2","memory":"2Gi"}}`))
		case "POST /v1/sandboxes":
			var body map[string]any
			assert.NoError(t, json.NewDecoder(r.Body).Decode(&body))
			assert.Equal(t, map[string]any{
				"image":          map[string]any{"uri": "ubuntu:24.04"},
				"timeout":        float64(600),
				"resourceLimits": map[string]any{"cpu": "2", "memory": "2048Mi"},
				"entrypoint":     []any{"tail", "-f", "/dev/null"},
				"metadata":       map[string]any{"omnara-machine": "mch_x"},
			}, body)
			w.WriteHeader(http.StatusAccepted)
			_, _ = w.Write([]byte(`{"id":"sbx1","status":{"state":"Pending"},"metadata":{"omnara-machine":"mch_x"}}`))
		case "GET /v1/sandboxes":
			assert.Equal(t, "omnara-machine=mch_x", r.URL.Query().Get("metadata"))
			assert.ElementsMatch(t, discoverableSandboxStates[:], r.URL.Query()["state"])
			if r.URL.Query().Get("page") == "1" {
				_, _ = w.Write([]byte(`{"items":[{"id":"sbx1","status":{"state":"Running"}}],` +
					`"pagination":{"page":1,"pageSize":200,"totalItems":2,"totalPages":2,"hasNextPage":true}}`))
				return
			}
			_, _ = w.Write([]byte(`{"items":[{"id":"sbx2","status":{"state":"Paused"}}],` +
				`"pagination":{"page":2,"pageSize":200,"totalItems":2,"totalPages":2,"hasNextPage":false}}`))
		case "GET /v1/sandboxes/sbx1":
			_, _ = w.Write([]byte(`{"id":"sbx1","status":{"state":"Running"},"metadata":{"omnara-machine":"mch_x"}}`))
		case "GET /v1/sandboxes/gone", "DELETE /v1/sandboxes/gone":
			w.WriteHeader(http.StatusNotFound)
		case "DELETE /v1/sandboxes/sbx1":
			w.WriteHeader(http.StatusNoContent)
		case "POST /v1/sandboxes/sbx1/renew-expiration":
			var body map[string]string
			assert.NoError(t, json.NewDecoder(r.Body).Decode(&body))
			expires, err := time.Parse(time.RFC3339, body["expiresAt"])
			assert.NoError(t, err)
			assert.True(t, time.Until(expires) > 29*24*time.Hour)
			_, _ = w.Write([]byte(`{"expiresAt":"` + body["expiresAt"] + `"}`))
		case "POST /v1/sandboxes/sbx1/pause", "POST /v1/sandboxes/sbx1/resume":
			w.WriteHeader(http.StatusAccepted)
		case "GET /v1/sandboxes/sbx1/endpoints/44772":
			endpointHost = r.Host
			_, _ = w.Write([]byte(`{"endpoint":"` + r.Host +
				`","headers":{"X-EXECD-ACCESS-TOKEN":"execd-token"}}`))
		case "POST /command":
			assert.Equal(t, "execd-token", r.Header.Get("X-Execd-Access-Token"))
			assert.Empty(t, r.Header.Get("Open-Sandbox-Api-Key"))
			var request runCommandRequest
			assert.NoError(t, json.NewDecoder(r.Body).Decode(&request))
			commandCalls++
			if request.Background {
				startRequest = request
			} else {
				runRequest = request
			}
			_, _ = w.Write([]byte(`data: {"type":"init","text":"cmd-1"}` + "\n\n" +
				`data: {"type":"execution_complete","exit_code":0}` + "\n\n"))
		default:
			t.Errorf("unexpected request %s", r.Method+" "+r.URL.Path)
			w.WriteHeader(http.StatusTeapot)
		}
	})

	ctx := t.Context()
	detail, err := client.GetTemplate(ctx, "tpl_1")
	require.NoError(t, err)
	assert.Equal(t, templateSucceeded, detail.Status.Phase)

	created, err := client.CreateSandbox(ctx, createSandboxRequest{
		Image:          &imageSpec{URI: "ubuntu:24.04"},
		Timeout:        createTimeoutSeconds,
		ResourceLimits: map[string]string{"cpu": "2", "memory": "2048Mi"},
		Entrypoint:     []string{"tail", "-f", "/dev/null"},
		Metadata:       map[string]string{"omnara-machine": "mch_x"},
	})
	require.NoError(t, err)
	assert.Equal(t, "sbx1", created.ID)

	listed, err := client.ListSandboxes(ctx, map[string]string{"omnara-machine": "mch_x"})
	require.NoError(t, err)
	require.Len(t, listed, 2)
	assert.Equal(t, "sbx2", listed[1].ID)

	target, found, err := client.GetSandbox(ctx, "sbx1")
	require.NoError(t, err)
	require.True(t, found)
	assert.Equal(t, sandboxStateRunning, target.Status.State)

	_, found, err = client.GetSandbox(ctx, "gone")
	require.NoError(t, err)
	assert.False(t, found)
	require.NoError(t, client.DeleteSandbox(ctx, "gone"))
	require.NoError(t, client.DeleteSandbox(ctx, "sbx1"))

	require.NoError(t, client.RenewExpiration(ctx, "sbx1", time.Now().Add(30*24*time.Hour)))
	require.NoError(t, client.PauseSandbox(ctx, "sbx1"))
	require.NoError(t, client.ResumeSandbox(ctx, "sbx1"))

	endpoint, err := client.GetEndpoint(ctx, "sbx1", execdPort)
	require.NoError(t, err)
	assert.Equal(t, "http://"+endpointHost, endpoint.URL)
	assert.Equal(t, map[string]string{"X-EXECD-ACCESS-TOKEN": "execd-token"}, endpoint.Headers)

	require.NoError(t, client.StartCommand(ctx, endpoint, runCommandRequest{
		Argv: []string{"/bin/sh", "-c", "echo ready"},
		Envs: map[string]string{"KEY": "value"},
	}))
	assert.True(t, startRequest.Background)
	assert.Equal(t, []string{"/bin/sh", "-c", "echo ready"}, startRequest.Argv)
	assert.Equal(t, map[string]string{"KEY": "value"}, startRequest.Envs)

	require.NoError(t, client.RunCommand(ctx, endpoint, runCommandRequest{
		Argv:    []string{"/bin/sh", "-c", "exit 0"},
		Timeout: 5000,
	}))
	assert.False(t, runRequest.Background)
	assert.Equal(t, int64(5000), runRequest.Timeout)
	assert.Equal(t, 2, commandCalls)
}

func TestRESTClientDoesNotExposeErrorBodies(t *testing.T) {
	client, _ := testRESTClient(t, func(w http.ResponseWriter, _ *http.Request) {
		w.WriteHeader(http.StatusUnauthorized)
		_, _ = w.Write([]byte(`{"code":"AUTH_FAILED","message":"secret details"}`))
	})
	_, _, err := client.GetSandbox(t.Context(), "sbx1")
	require.Equal(t, http.StatusUnauthorized, apiStatusCode(err))
	assert.Equal(t, "AUTH_FAILED", apiErrorCode(err))
	assert.NotContains(t, err.Error(), "secret details")
}

func TestReadCommandEvents(t *testing.T) {
	t.Run("sse foreground success", func(t *testing.T) {
		stream := strings.NewReader(": comment\n" +
			"data: {\"type\":\"init\",\"text\":\"cmd-1\"}\n\n" +
			"data: {\"type\":\"stdout\",\"text\":\"hello\"}\n\n" +
			"data: {\"type\":\"execution_complete\",\"exit_code\":0}\n\n")
		require.NoError(t, readCommandEvents(stream, false))
	})
	t.Run("ndjson background ack", func(t *testing.T) {
		stream := strings.NewReader("{\"type\":\"init\",\"text\":\"cmd-1\"}\n" +
			"{\"type\":\"execution_complete\"}\n")
		require.NoError(t, readCommandEvents(stream, true))
	})
	t.Run("error event reports status", func(t *testing.T) {
		stream := strings.NewReader(
			`{"type":"error","error":{"ename":"CommandExecError","evalue":"exit 7","exit_code":7}}` + "\n")
		err := readCommandEvents(stream, false)
		require.ErrorContains(t, err, "status 7")
		assert.NotContains(t, err.Error(), "exit 7")
	})
	t.Run("error event with name", func(t *testing.T) {
		stream := strings.NewReader(`{"type":"error","error":{"ename":"CommandTimeout"}}` + "\n")
		err := readCommandEvents(stream, false)
		require.ErrorContains(t, err, "CommandTimeout")
	})
	t.Run("foreground nonzero completion", func(t *testing.T) {
		stream := strings.NewReader(`{"type":"execution_complete","exit_code":9}` + "\n")
		err := readCommandEvents(stream, false)
		require.ErrorContains(t, err, "status 9")
	})
	t.Run("background completion ignores exit code", func(t *testing.T) {
		stream := strings.NewReader(`{"type":"execution_complete","exit_code":9}` + "\n")
		require.NoError(t, readCommandEvents(stream, true))
	})
	t.Run("stream ends without completion", func(t *testing.T) {
		stream := strings.NewReader("data: {\"type\":\"init\",\"text\":\"cmd-1\"}\n\n")
		require.ErrorContains(t, readCommandEvents(stream, false), "without a completion event")
	})
	t.Run("empty stream", func(t *testing.T) {
		require.ErrorContains(t, readCommandEvents(strings.NewReader(""), false), "was empty")
	})
}

func TestResolveEndpointURL(t *testing.T) {
	client := &restClient{endpointScheme: "https"}
	for raw, want := range map[string]string{
		"gateway.example.com/sandboxes/abc/port/44772": "https://gateway.example.com/sandboxes/abc/port/44772",
		"127.0.0.1:44772":              "https://127.0.0.1:44772",
		"http://127.0.0.1:44772/":      "http://127.0.0.1:44772",
		"https://gateway.example.com/": "https://gateway.example.com",
	} {
		got, err := client.resolveEndpointURL(raw)
		require.NoError(t, err, raw)
		assert.Equal(t, want, got, raw)
	}
	for _, raw := range []string{"", "ftp://gateway.example.com", "user:pass@gateway.example.com"} {
		_, err := client.resolveEndpointURL(raw)
		require.Error(t, err, raw)
	}
}

func TestRunCommandContextCancellation(t *testing.T) {
	client, _ := testRESTClient(t, func(w http.ResponseWriter, r *http.Request) {
		<-r.Context().Done()
	})
	ctx, cancel := context.WithCancel(t.Context())
	cancel()
	err := client.RunCommand(ctx, execdEndpoint{URL: "http://127.0.0.1:1"}, runCommandRequest{Command: "echo hi"})
	require.Error(t, err)
}
