package service

import (
	"context"
	"net/http"
	"testing"
	"time"

	"github.com/stretchr/testify/require"
)

func TestShouldClassifyBrowserContainerStartupErrors(t *testing.T) {
	const runtimeError = "runc create failed: mkdir /sys/fs/cgroup/perf_event/s_239: no such file or directory"
	for _, tc := range []struct {
		stage, route, want string
	}{
		{"create", "POST /v1.41/containers/create", "create container"},
		{"start", "POST /v1.41/containers/new/start", "start container"},
		{"inspect", "GET /v1.41/containers/new/json", "inspect container new"},
	} {
		t.Run(tc.stage, func(t *testing.T) {
			mux := http.NewServeMux()
			mux.HandleFunc(tc.route, func(w http.ResponseWriter, _ *http.Request) {
				http.Error(w, runtimeError, http.StatusInternalServerError)
			})
			docker, _ := newTestDocker(t, mux)

			_, err := docker.start(t.Context(), startForSession, nil, func(string) error { return context.DeadlineExceeded })
			require.ErrorContains(t, err, tc.want+": Error response from daemon: "+runtimeError)
			if tc.stage == "inspect" {
				require.NotErrorIs(t, err, ErrBrowserContainerStart)
			} else {
				require.ErrorIs(t, err, ErrBrowserContainerStart)
			}
			if tc.stage != "create" {
				require.ErrorIs(t, err, context.DeadlineExceeded)
			}
			require.NotErrorIs(t, err, ErrWebDriverStartupTimeout)
			require.NotErrorIs(t, err, ErrVideoRecorderStart)
		})
	}
}

func TestShouldClassifyOnlyExpiredWebDriverWait(t *testing.T) {
	err := wait("http://127.0.0.1:4444", 0)
	require.ErrorIs(t, err, ErrWebDriverStartupTimeout)
	require.ErrorIs(t, err, context.DeadlineExceeded)
	require.ErrorContains(t, err, "http://127.0.0.1:4444 does not respond in 0s")

	err = wait("http://[", time.Second)
	require.Error(t, err)
	require.NotErrorIs(t, err, ErrWebDriverStartupTimeout)
}
