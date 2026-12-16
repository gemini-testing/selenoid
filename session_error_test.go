package main

import (
	"bytes"
	"encoding/json"
	"fmt"
	"log"
	"net/http"
	"net/http/httptest"
	"strings"
	"testing"
	"time"

	"github.com/aerokube/selenoid/service"
	"github.com/aerokube/selenoid/session"
	"github.com/stretchr/testify/require"
)

func sessionAttempt(t *testing.T, data string) *httptest.ResponseRecorder {
	t.Helper()
	response := httptest.NewRecorder()
	request := httptest.NewRequest(http.MethodPost, "http://localhost/session", strings.NewReader(data))
	queue.Protect(create)(response, request)
	require.Zero(t, queue.Pending())
	require.Zero(t, queue.Used())
	return response
}

func TestExplainPoolCapabilities(t *testing.T) {
	previous := manager
	defer func() { manager = previous }()

	mux := http.NewServeMux()
	mux.Handle("/", testMux())
	mux.HandleFunc("GET /status", func(w http.ResponseWriter, _ *http.Request) { fmt.Fprint(w, `{"value":{"ready":true}}`) })
	mux.HandleFunc("POST /session", func(w http.ResponseWriter, _ *http.Request) {
		w.WriteHeader(400)
		fmt.Fprint(w, `{"value":{"error":"invalid argument","message":"reached driver"}}`)
	})
	mux.HandleFunc("DELETE /v1.29/containers/e90e34656806", func(w http.ResponseWriter, _ *http.Request) { w.WriteHeader(204) })
	updateMux(mux)
	defer updateMux(testMux())
	env := testEnvironment()
	env.SessionDeleteTimeout = time.Second
	pool, err := service.StartContainerPool(t.Context(), &service.DefaultManager{Environment: env, Config: testConfig(env), Client: cli}, session.Caps{Name: "firefox", Version: "33.0"}, 1)
	require.NoError(t, err)
	defer pool.Close()
	manager = pool

	for _, tc := range []struct {
		input, code string
		fields      []string
	}{
		{`{"desiredCapabilities":{"browserName":"firefox","version":"33","skin":"secret-skin","enableVNC":true,"timeZone":"secret-tz","env":["SECRET=hidden"],"labels":{"x":"private-label"}}}`, "UNSUPPORTED_REUSE_CAPABILITIES", []string{"enableVNC", "skin", "timeZone", "env"}},
		{`{"capabilities":{"alwaysMatch":{"browserName":"firefox","selenoid:options":{"env":["VERBOSE=1"],"labels":{"x":"private-label"}}}}}`, "", []string{"reached driver"}},
		{`{"capabilities":{"alwaysMatch":{"browserName":"firefox","browserVersion":"33.0","selenoid:options":{"screenResolution":"1280x720"}}}}`, "SCREEN_RESOLUTION_MISMATCH", []string{"1280x720x24", "1920x1080x24"}},
		{`{"capabilities":{"firstMatch":[{"browserName":"firefox","timeZone":"secret-tz"},{"browserName":"chrome"}]}}`, "UNSUPPORTED_REUSE_CAPABILITIES", []string{"timeZone"}},
		{`{"capabilities":{"alwaysMatch":{"browserName":"chrome","browserVersion":"150.0","enableVNC":true}}}`, "ENVIRONMENT_NOT_AVAILABLE", []string{"chrome", "150.0"}},
		{`{"capabilities":{"alwaysMatch":{"browserName":"internet explorer","browserVersion":"11"}}}`, "ENVIRONMENT_NOT_AVAILABLE", []string{"internet explorer", "11"}},
		{`{}`, "ENVIRONMENT_NOT_AVAILABLE", []string{"The requested browser is not available on this host."}},
		{`{"capabilities":{"alwaysMatch":{"appium:deviceName":"Pixel 9 (API 35)"}}}`, "ENVIRONMENT_NOT_AVAILABLE", []string{"Browser Pixel 9 (API 35) is not available on this host."}},
		{`{"capabilities":{"alwaysMatch":{"browserName":"firefox"},"firstMatch":[{"selenoid:options":{"enableVNC":true}},{}]}}`, "", []string{"reached driver"}},
	} {
		t.Run(tc.code, func(t *testing.T) {
			rsp := sessionAttempt(t, tc.input)
			require.Equal(t, 400, rsp.Code)
			require.Equal(t, tc.code, rsp.Header().Get("X-Selenoid-Error"))
			for _, field := range tc.fields {
				require.Contains(t, rsp.Body.String(), field)
			}
			require.NotContains(t, rsp.Body.String(), "secret")
			require.NotContains(t, rsp.Body.String(), "hidden")
			require.NotContains(t, rsp.Body.String(), "private-label")
			require.NotContains(t, rsp.Body.String(), "labels")
		})
	}
}

func TestUnavailableBrowserLog(t *testing.T) {
	previous := manager
	defer func() { manager = previous }()
	manager = &service.DefaultManager{Config: testConfig(testEnvironment())}

	req := httptest.NewRequest(http.MethodPost, "http://localhost/session", strings.NewReader(`{"capabilities":{"alwaysMatch":{"browserName":"Chrome/Dev\nLinux","browserVersion":"149+beta\r1"}}}`))
	rsp := httptest.NewRecorder()
	var output bytes.Buffer
	old := log.Writer()
	log.SetOutput(&output)
	queue.Protect(create)(rsp, req)
	log.SetOutput(old)

	require.Equal(t, http.StatusBadRequest, rsp.Code)
	require.JSONEq(t, `{"value":{"error":"invalid argument","message":"Browser Chrome/Dev\nLinux (version 149+beta\r1) is not available on this host."}}`, rsp.Body.String())
	require.NotContains(t, output.String(), "Dev\nLinux")
	require.NotContains(t, output.String(), "beta\r1")
	require.Contains(t, output.String(), `Chrome/Dev\nLinux`)
	require.Contains(t, output.String(), `149+beta\r1`)
}

func TestInvalidCapabilities(t *testing.T) {
	for _, tc := range []struct{ field, example string }{
		{"screenResolution", "1920x1080x24"},
		{"videoScreenSize", "1920x1080"},
		{"sessionTimeout", "30s"},
	} {
		t.Run(tc.field, func(t *testing.T) {
			var output bytes.Buffer
			old := log.Writer()
			log.SetOutput(&output)
			defer log.SetOutput(old)

			input := fmt.Sprintf(`{"capabilities":{"alwaysMatch":{"browserName":"chrome","selenoid:options":{"%s":"private-data"}}}}`, tc.field)
			rsp := sessionAttempt(t, input)
			// Session timers can still log while we read the buffer.
			log.SetOutput(old)

			require.Equal(t, http.StatusBadRequest, rsp.Code)
			require.Equal(t, "INVALID_CAPABILITIES", rsp.Header().Get("X-Selenoid-Error"))
			require.Contains(t, rsp.Body.String(), "invalid argument")
			require.Contains(t, rsp.Body.String(), tc.field)
			require.Contains(t, rsp.Body.String(), tc.example)
			require.NotContains(t, rsp.Body.String(), "private-data")
			require.NotContains(t, output.String(), "private-data")
		})
	}
}

func TestDriverSessionError(t *testing.T) {
	previous := manager
	defer func() { manager = previous }()

	for _, tc := range []struct {
		kind, requestID string
		message         any
	}{
		{"session not created", "request-42", "Chrome failed to start: exited abnormally.\nCapabilities: private-data"},
		{"unknown error", "request-43", "Original error: The application at https://private-data was not installed"},
		{"session not created", "private-data/invalid", map[string]string{"details": "private-data"}},
	} {
		t.Run(tc.requestID, func(t *testing.T) {
			raw, err := json.Marshal(map[string]any{"value": map[string]any{"error": tc.kind, "message": tc.message, "stacktrace": "private-data"}})
			require.NoError(t, err)
			manager = &HTTPTest{Handler: HTTPResponse(string(raw), 500)}
			var output bytes.Buffer
			old := log.Writer()
			log.SetOutput(&output)
			defer log.SetOutput(old)

			rsp := httptest.NewRecorder()
			req := httptest.NewRequest(http.MethodPost, "http://localhost/session", strings.NewReader("{}"))
			req.Header.Set("X-Request-ID", tc.requestID)
			queue.Protect(create)(rsp, req)
			log.SetOutput(old)

			require.Zero(t, queue.Pending())
			require.Zero(t, queue.Used())
			require.Equal(t, 500, rsp.Code)
			require.Equal(t, "WEBDRIVER_SESSION_FAILED", rsp.Header().Get("X-Selenoid-Error"))
			require.Contains(t, rsp.Header().Get("Content-Type"), "application/json")
			require.Equal(t, string(raw)+"\n", rsp.Body.String())
			require.Contains(t, output.String(), "[SESSION_FAILED]")
			require.Contains(t, output.String(), tc.kind)
			if strings.HasPrefix(tc.requestID, "request-") {
				require.Contains(t, output.String(), tc.requestID)
			}
			require.NotContains(t, output.String(), "private-data")
		})
	}
}

func TestDriverSessionBodyTimeout(t *testing.T) {
	previous, oldTimeout := manager, newSessionAttemptTimeout
	defer func() { manager, newSessionAttemptTimeout = previous, oldTimeout }()
	newSessionAttemptTimeout = 100 * time.Millisecond
	for _, tc := range []struct{ sent, want int }{
		{http.StatusOK, http.StatusInternalServerError},
		{http.StatusBadRequest, http.StatusBadRequest},
		{http.StatusNotFound, http.StatusNotFound},
		{http.StatusServiceUnavailable, http.StatusServiceUnavailable},
	} {
		t.Run(http.StatusText(tc.sent), func(t *testing.T) {
			manager = &HTTPTest{Handler: http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
				w.WriteHeader(tc.sent)
				w.(http.Flusher).Flush()
				<-r.Context().Done()
			})}

			rsp := sessionAttempt(t, "{}")
			require.Equal(t, tc.want, rsp.Code)
			require.Equal(t, "WEBDRIVER_SESSION_TIMEOUT", rsp.Header().Get("X-Selenoid-Error"))
			require.Contains(t, rsp.Body.String(), "POST /session")
		})
	}
}

func TestPublicStartupError(t *testing.T) {
	for _, tc := range []struct {
		err          error
		code, reason string
	}{
		{service.ErrBrowserContainerStart, "BROWSER_CONTAINER_START_FAILED", "Failed to start the browser container. Check the requested container options or contact support if the problem persists."},
		{fmt.Errorf("%w: start container: runc create failed: unable to apply cgroup configuration: open /sys/fs/cgroup/perf_event/private-data", service.ErrBrowserContainerStart),
			"BROWSER_CONTAINER_START_FAILED", "unable to apply cgroup configuration"},
		{service.ErrWebDriverStartupTimeout, "WEBDRIVER_STARTUP_TIMEOUT", "WebDriver"},
	} {
		t.Run(tc.code, func(t *testing.T) {
			rsp := httptest.NewRecorder()
			writeServiceStartupError(rsp, fmt.Errorf("%w: private-data", tc.err))
			require.Equal(t, 500, rsp.Code)
			require.Equal(t, tc.code, rsp.Header().Get("X-Selenoid-Error"))
			require.Contains(t, rsp.Body.String(), tc.reason)
			require.NotContains(t, rsp.Body.String(), "/sys/fs/cgroup")
			require.NotContains(t, rsp.Body.String(), "private-data")
		})
	}
}
