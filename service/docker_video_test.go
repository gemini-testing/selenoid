package service

import (
	"bytes"
	"fmt"
	"log"
	"net/http"
	"net/http/httptest"
	"sync/atomic"
	"testing"
	"time"

	"github.com/aerokube/selenoid/config"
	"github.com/aerokube/selenoid/session"
	"github.com/docker/docker/api/types"
	"github.com/docker/docker/client"
	"github.com/stretchr/testify/require"
)

func TestStartVideoContainerLogsStartFailure(t *testing.T) {
	const runtimeError = "runc create failed: unable to apply cgroup configuration: mkdir /sys/fs/cgroup/perf_event/s_239: no such file or directory"
	mux := http.NewServeMux()
	mux.HandleFunc("POST /v1.41/containers/create", func(w http.ResponseWriter, _ *http.Request) {
		w.WriteHeader(http.StatusCreated)
		fmt.Fprint(w, `{"Id":"recorder"}`)
	})
	mux.HandleFunc("POST /v1.41/containers/recorder/start", func(w http.ResponseWriter, _ *http.Request) {
		w.Header().Set("Content-Type", "application/json")
		w.WriteHeader(http.StatusInternalServerError)
		fmt.Fprintf(w, `{"message":%q}`, runtimeError)
	})
	var removed atomic.Bool
	mux.HandleFunc("DELETE /v1.41/containers/recorder", func(w http.ResponseWriter, _ *http.Request) {
		removed.Store(true)
		w.WriteHeader(http.StatusNoContent)
	})
	server := httptest.NewServer(mux)
	defer server.Close()
	cli, err := client.NewClientWithOpts(client.WithHost(server.URL), client.WithVersion("1.41"), client.WithHTTPClient(server.Client()))
	require.NoError(t, err)
	defer cli.Close()

	var output bytes.Buffer
	originalOutput := log.Writer()
	log.SetOutput(&output)
	t.Cleanup(func() { log.SetOutput(originalOutput) })

	browser := types.ContainerJSON{
		ContainerJSONBase: &types.ContainerJSONBase{ID: "browser"},
		NetworkSettings:   &types.NetworkSettings{},
	}
	env := Environment{VideoContainerImage: "video-recorder", SessionDeleteTimeout: time.Second}
	id, err := startVideoContainer(t.Context(), cli, 7, browser, env, ServiceBase{Service: &config.Browser{}}, session.Caps{})
	require.Empty(t, id)
	require.ErrorContains(t, err, runtimeError)
	require.True(t, removed.Load())
	require.Contains(t, output.String(), "[7] [VIDEO_CONTAINER_START_FAILED] [recorder] [start video container: Error response from daemon: "+runtimeError+"]")
}

func TestStopVideoContainerCleanup(t *testing.T) {
	const waitSuccess = `{"StatusCode":255}`
	const waitFailure = `{"StatusCode":-1,"Error":{"Message":"wait failed while recorder may still be running"}}`

	for _, tc := range []struct {
		name         string
		version      string
		waitResponse string
		removeStatus int
		wantRemovals int32
		wantStopped  bool
		wantErrors   []string
	}{
		{
			name: "legacy API removes stopped recorder", version: "1.24", waitResponse: waitSuccess,
			removeStatus: http.StatusNoContent, wantRemovals: 1, wantStopped: true,
		},
		{
			name: "modern API uses automatic removal", version: "1.45", waitResponse: waitSuccess,
			removeStatus: http.StatusNoContent, wantStopped: true,
		},
		{
			name: "recorder auto-removed before Podman wait", version: "1.41",
			waitResponse: `{"StatusCode":-1,"Error":{"Message":"container recorder does not exist in database: no such container"}}`,
			removeStatus: http.StatusNotFound, wantStopped: true,
		},
		{
			name: "recorder auto-removed during Podman wait", version: "1.41",
			waitResponse: `{"StatusCode":-1,"Error":{"Message":"container has already been removed"}}`,
			removeStatus: http.StatusNotFound, wantStopped: true,
		},
		{
			name: "wait error triggers removal", version: "1.45", waitResponse: waitFailure,
			removeStatus: http.StatusNoContent, wantRemovals: 1, wantStopped: true,
			wantErrors: []string{"wait failed while recorder may still be running"},
		},
		{
			name: "wait error with failed removal keeps recorder", version: "1.45", waitResponse: waitFailure,
			removeStatus: http.StatusServiceUnavailable, wantRemovals: 1,
			wantErrors: []string{"wait failed while recorder may still be running", "recorder removal unavailable"},
		},
	} {
		t.Run(tc.name, func(t *testing.T) {
			var removals atomic.Int32
			mux := http.NewServeMux()
			path := "/v" + tc.version + "/containers/recorder"
			mux.HandleFunc("POST "+path+"/kill", func(w http.ResponseWriter, _ *http.Request) {
				w.WriteHeader(http.StatusNoContent)
			})
			mux.HandleFunc("POST "+path+"/wait", func(w http.ResponseWriter, _ *http.Request) {
				w.Header().Set("Content-Type", "application/json")
				fmt.Fprint(w, tc.waitResponse)
			})
			mux.HandleFunc("DELETE "+path, func(w http.ResponseWriter, _ *http.Request) {
				removals.Add(1)
				if tc.removeStatus == http.StatusNoContent {
					w.WriteHeader(tc.removeStatus)
					return
				}
				http.Error(w, "recorder removal unavailable", tc.removeStatus)
			})
			server := httptest.NewServer(mux)
			defer server.Close()
			cli, err := client.NewClientWithOpts(client.WithHost(server.URL), client.WithVersion(tc.version), client.WithHTTPClient(server.Client()))
			require.NoError(t, err)
			defer cli.Close()

			stopped, err := stopVideoContainer(t.Context(), cli, 0, "recorder", Environment{SessionDeleteTimeout: time.Second})
			require.Equal(t, tc.wantStopped, stopped)
			require.Equal(t, tc.wantRemovals, removals.Load())
			if len(tc.wantErrors) == 0 {
				require.NoError(t, err)
			}
			for _, message := range tc.wantErrors {
				require.ErrorContains(t, err, message)
			}
		})
	}
}
