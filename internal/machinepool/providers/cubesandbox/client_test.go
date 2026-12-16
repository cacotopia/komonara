package cubesandbox

import (
	"context"
	"encoding/binary"
	"encoding/json"
	"io"
	"net"
	"net/http"
	"net/http/httptest"
	"strings"
	"testing"

	"github.com/stretchr/testify/assert"
	"github.com/stretchr/testify/require"
)

func testRESTClient(t *testing.T, handler http.HandlerFunc) *restClient {
	t.Helper()
	server := httptest.NewServer(handler)
	t.Cleanup(server.Close)
	baseTransport, ok := http.DefaultTransport.(*http.Transport)
	require.True(t, ok)
	transport := baseTransport.Clone()
	// Redirect every dial, including the wildcard envd sandbox domains, to
	// the in-process test server.
	transport.DialContext = func(ctx context.Context, network, _ string) (net.Conn, error) {
		return (&net.Dialer{}).DialContext(ctx, network, server.Listener.Addr().String())
	}
	return newRESTClient(server.URL, "http", "api-key", &http.Client{Transport: transport})
}

func connectFrame(flags byte, payload string) []byte {
	frame := make([]byte, 5, 5+len(payload))
	frame[0] = flags
	binary.BigEndian.PutUint32(frame[1:], uint32(len(payload)))
	return append(frame, payload...)
}

func TestRESTClientUsesCubeEndpoints(t *testing.T) {
	var startBody startProcessRequest
	client := testRESTClient(t, func(w http.ResponseWriter, r *http.Request) {
		route := r.Method + " " + r.URL.Path
		if strings.HasPrefix(r.Host, "49983-") {
			assert.Equal(t, "envd-token", r.Header.Get("X-Access-Token"), route)
		} else {
			assert.Equal(t, "api-key", r.Header.Get("X-Api-Key"), route)
		}
		switch route {
		case "GET /templates/claude":
			_, _ = w.Write([]byte(`{"templateID":"tpl-claude","status":"READY"}`))
		case "POST /v2/sandboxes":
			var body map[string]any
			assert.NoError(t, json.NewDecoder(r.Body).Decode(&body))
			assert.Equal(t, map[string]any{
				"templateID": "claude",
				"timeout":    float64(300),
				"cpu":        float64(2000),
				"memory":     float64(2048),
				"metadata":   map[string]any{"omnara-machine": "mch_x"},
				"network":    map[string]any{"allowPublicTraffic": false},
			}, body)
			w.WriteHeader(http.StatusCreated)
			_, _ = w.Write([]byte(`{"sandboxID":"sbx1","envdAccessToken":"envd-token","domain":"cube.app"}`))
		case "GET /v2/sandboxes":
			assert.Equal(t, "running,paused", r.URL.Query().Get("state"))
			assert.Equal(t, "2", r.URL.Query().Get("limit"))
			assert.Equal(t, "omnara-machine=mch_x", r.URL.Query().Get("metadata"))
			_, _ = w.Write([]byte(`[{"sandboxID":"sbx1","state":"running","metadata":{"omnara-machine":"mch_x"}}]`))
		case "GET /sandboxes/sbx1":
			_, _ = w.Write([]byte(`{"sandboxID":"sbx1","state":"running","cpuCount":2,"memoryMB":2048,` +
				`"envdAccessToken":"envd-token","domain":"cube.app"}`))
		case "GET /sandboxes/gone", "DELETE /sandboxes/gone":
			w.WriteHeader(http.StatusNotFound)
		case "DELETE /sandboxes/sbx1":
			w.WriteHeader(http.StatusNoContent)
		case "POST /sandboxes/sbx1/timeout":
			var body map[string]int
			assert.NoError(t, json.NewDecoder(r.Body).Decode(&body))
			assert.Equal(t, map[string]int{"timeout": maxTimeoutSeconds}, body)
			w.WriteHeader(http.StatusNoContent)
		case "POST /process.Process/List":
			_, _ = w.Write([]byte(`{"processes":[{"pid":7,"tag":"omnara-daemon","config":{"cmd":"/bin/sh"}}]}`))
		case "POST /process.Process/Start":
			assert.Equal(t, "application/connect+json", r.Header.Get("Content-Type"))
			raw, err := io.ReadAll(r.Body)
			assert.NoError(t, err)
			assert.Equal(t, uint32(len(raw)-5), binary.BigEndian.Uint32(raw[1:5]))
			assert.NoError(t, json.Unmarshal(raw[5:], &startBody))
			_, _ = w.Write(connectFrame(0, `{"event":{"start":{"pid":42}}}`))
		default:
			t.Errorf("unexpected request %s", route)
			w.WriteHeader(http.StatusTeapot)
		}
	})

	ctx := context.Background()
	detail, err := client.GetTemplate(ctx, "claude")
	require.NoError(t, err)
	assert.Equal(t, templateReady, detail.Status)

	created, err := client.CreateSandbox(ctx, createSandboxRequest{
		TemplateID: "claude", Timeout: createTimeoutSeconds, CPUMilli: 2000, MemoryMB: 2048,
		Metadata: map[string]string{"omnara-machine": "mch_x"},
	})
	require.NoError(t, err)
	assert.Equal(t, "sbx1", created.SandboxID)

	found, err := client.FindSandboxes(ctx, map[string]string{"omnara-machine": "mch_x"})
	require.NoError(t, err)
	require.Len(t, found, 1)

	target, ok, err := client.GetSandbox(ctx, "sbx1")
	require.NoError(t, err)
	require.True(t, ok)

	gone, goneFound, err := client.GetSandbox(ctx, "gone")
	require.NoError(t, err)
	assert.False(t, goneFound)
	assert.Empty(t, gone.SandboxID)
	require.NoError(t, client.DeleteSandbox(ctx, "gone"))

	processes, err := client.ListProcesses(ctx, target)
	require.NoError(t, err)
	require.Len(t, processes, 1)
	require.NoError(t, client.StartProcess(ctx, target, startProcessRequest{Tag: daemonProcessTag}))
	assert.Equal(t, daemonProcessTag, startBody.Tag)
}

func TestRESTClientBuildsEnvdURLFromSandboxDomain(t *testing.T) {
	var seenPath string
	client := testRESTClient(t, func(w http.ResponseWriter, r *http.Request) {
		seenPath = r.URL.Path
		_, _ = w.Write([]byte(`{"processes":[]}`))
	})
	target := sandbox{SandboxID: "sbx9", Domain: "cube.app", EnvdAccessToken: "tok"}
	_, err := client.ListProcesses(context.Background(), target)
	require.NoError(t, err)
	assert.Equal(t, "/process.Process/List", seenPath)
}

func TestListProcessesClassifiesUnsupportedDeployments(t *testing.T) {
	client := testRESTClient(t, func(w http.ResponseWriter, _ *http.Request) {
		w.WriteHeader(http.StatusNotFound)
	})
	_, err := client.ListProcesses(context.Background(), sandbox{SandboxID: "sbx1", Domain: "cube.app"})
	require.ErrorIs(t, err, ErrProcessListUnsupported)

	client501 := testRESTClient(t, func(w http.ResponseWriter, _ *http.Request) {
		w.WriteHeader(http.StatusNotImplemented)
	})
	_, err = client501.ListProcesses(context.Background(), sandbox{SandboxID: "sbx1", Domain: "cube.app"})
	require.ErrorIs(t, err, ErrProcessListUnsupported)
}

func TestRESTClientDoesNotExposeErrorBodies(t *testing.T) {
	client := testRESTClient(t, func(w http.ResponseWriter, _ *http.Request) {
		w.WriteHeader(http.StatusUnauthorized)
		_, _ = w.Write([]byte(`{"message":"secret details"}`))
	})
	_, _, err := client.GetSandbox(context.Background(), "sbx1")
	require.Equal(t, http.StatusUnauthorized, apiStatusCode(err))
	assert.NotContains(t, err.Error(), "secret details")
}

func TestReadStartEvent(t *testing.T) {
	t.Run("waits for start", func(t *testing.T) {
		stream := strings.NewReader(string(connectFrame(0, `{"event":{"stdout":{"data":""}}}`)) +
			string(connectFrame(0, `{"event":{"start":{"pid":7}}}`)))
		require.NoError(t, readStartEvent(stream))
	})
	t.Run("rejects early end stream", func(t *testing.T) {
		stream := strings.NewReader(string(connectFrame(connectEndStreamFlag, `{}`)))
		require.Error(t, readStartEvent(stream))
	})
	t.Run("rejects oversized frames", func(t *testing.T) {
		frame := make([]byte, 5)
		binary.BigEndian.PutUint32(frame[1:], maxStartFrameBytes+1)
		require.Error(t, readStartEvent(strings.NewReader(string(frame))))
	})
}

func TestRESTClientPauseConnectAndWakeListener(t *testing.T) {
	var poke startProcessRequest
	client := testRESTClient(t, func(w http.ResponseWriter, r *http.Request) {
		route := r.Method + " " + r.URL.Path
		switch route {
		case "POST /sandboxes/sbx1/pause":
			w.WriteHeader(http.StatusNoContent)
		case "POST /sandboxes/sbx1/connect":
			var body map[string]any
			assert.NoError(t, json.NewDecoder(r.Body).Decode(&body))
			assert.Empty(t, body)
			_, _ = w.Write([]byte(`{"sandboxID":"sbx1","state":"running","domain":"cube.app"}`))
		case "POST /process.Process/Start":
			raw, err := io.ReadAll(r.Body)
			assert.NoError(t, err)
			assert.NoError(t, json.Unmarshal(raw[5:], &poke))
			_, _ = w.Write(connectFrame(0, `{"event":{"start":{"pid":5}}}`))
			_, _ = w.Write(connectFrame(0, `{"event":{"end":{"exitCode":0}}}`))
		default:
			t.Errorf("unexpected request %s", route)
			w.WriteHeader(http.StatusTeapot)
		}
	})
	ctx := t.Context()
	require.NoError(t, client.PauseSandbox(ctx, "sbx1"))

	target, err := client.ConnectSandbox(ctx, "sbx1")
	require.NoError(t, err)
	assert.Equal(t, sandboxStateRunning, target.State)

	err = client.PokeWakeListener(ctx, sandbox{
		SandboxID: "sbx1", Domain: "cube.app", EnvdAccessToken: "tok", EnvdVersion: "0.4.0",
	})
	require.NoError(t, err)
	assert.Equal(t, wakeProcessTag, poke.Tag)
	assert.Equal(t, "/bin/sh", poke.Process.Cmd)
	require.Len(t, poke.Process.Args, 2)
	assert.Equal(t, "-c", poke.Process.Args[0])
	assert.Contains(t, poke.Process.Args[1], "http://127.0.0.1:8377/")
}

func TestReadProcessExit(t *testing.T) {
	t.Run("waits for exit", func(t *testing.T) {
		stream := strings.NewReader(string(connectFrame(0, `{"event":{"start":{"pid":5}}}`)) +
			string(connectFrame(0, `{"event":{"data":{"stdout":"ok"}}}`)) +
			string(connectFrame(0, `{"event":{"end":{"exitCode":0}}}`)))
		require.NoError(t, readProcessExit(stream))
	})
	t.Run("accepts snake case exit code", func(t *testing.T) {
		stream := strings.NewReader(string(connectFrame(0, `{"event":{"end":{"exit_code":0}}}`)))
		require.NoError(t, readProcessExit(stream))
	})
	t.Run("rejects non-zero exit", func(t *testing.T) {
		stream := strings.NewReader(string(connectFrame(0, `{"event":{"end":{"exitCode":7}}}`)))
		require.ErrorContains(t, readProcessExit(stream), "status 7")
	})
	t.Run("rejects early end stream", func(t *testing.T) {
		stream := strings.NewReader(string(connectFrame(connectEndStreamFlag, `{}`)))
		require.Error(t, readProcessExit(stream))
	})
	t.Run("rejects oversized frames", func(t *testing.T) {
		frame := make([]byte, 5)
		binary.BigEndian.PutUint32(frame[1:], maxStartFrameBytes+1)
		require.Error(t, readProcessExit(strings.NewReader(string(frame))))
	})
}
