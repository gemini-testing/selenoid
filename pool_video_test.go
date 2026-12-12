package main

import (
	"encoding/json"
	"fmt"
	"io"
	"net/http"
	"os"
	"path/filepath"
	"slices"
	"strings"
	"sync/atomic"
	"testing"
	"time"

	"github.com/aerokube/selenoid/protect"
	"github.com/aerokube/selenoid/service"
	"github.com/aerokube/selenoid/session"
	"github.com/docker/docker/api/types/container"
	"github.com/stretchr/testify/require"
)

func TestPooledVideoFollowsEachSession(t *testing.T) {
	const protectedFile = "/private/browser.conf"
	previousMode, previousManager, previousQueue, previousDir, previousLogs := reuseContainers, manager, queue, videoOutputDir, saveAllLogs
	defer func() {
		reuseContainers, manager, queue, videoOutputDir, saveAllLogs = previousMode, previousManager, previousQueue, previousDir, previousLogs
	}()
	reuseContainers = true
	saveAllLogs = false
	videoOutputDir = t.TempDir()
	queue = protect.New(1, false)
	var starts, stops, created atomic.Int32
	var missingFile atomic.Bool
	var filename atomic.Value
	base := testMux()
	mux := http.NewServeMux()
	mux.Handle("/", base)
	mux.HandleFunc("/status", func(w http.ResponseWriter, _ *http.Request) { fmt.Fprint(w, `{"value":{"ready":true}}`) })
	mux.HandleFunc("/session", func(w http.ResponseWriter, _ *http.Request) {
		fmt.Fprintf(w, `{"value":{"sessionId":"lease-%d","capabilities":{}}}`, created.Add(1))
	})
	mux.HandleFunc("/session/", func(w http.ResponseWriter, _ *http.Request) { fmt.Fprint(w, `{"value":null}`) })
	mux.HandleFunc("/v1.29/containers/create", func(w http.ResponseWriter, r *http.Request) {
		var c struct {
			container.Config
			HostConfig container.HostConfig
		}
		if err := json.NewDecoder(r.Body).Decode(&c); err != nil {
			t.Error(err)
			return
		}
		if c.HostConfig.PidMode != "host" {
			t.Errorf("unexpected PID mode for %s: %q", c.Image, c.HostConfig.PidMode)
		}
		id := "e90e34656806"
		if c.Image == "aerokube/video-recorder" {
			id = "recorder"
			if len(c.HostConfig.Mounts) != 0 || strings.Contains(strings.Join(c.HostConfig.Binds, ","), protectedFile) {
				t.Error("recorder received the protected browser file")
			}
			if !slices.Contains(c.Env, "BROWSER_CONTAINER_ID=e90e34656806") || !slices.Contains(c.Env, "CODEC=libx264") || !slices.Contains(c.Env, "FRAME_RATE=15") || !slices.Contains(c.Env, "VIDEO_SIZE=640x480") {
				t.Errorf("unexpected recorder env: %v", c.Env)
			}
			for _, env := range c.Env {
				if name, ok := strings.CutPrefix(env, "FILE_NAME="); ok {
					filename.Store(name)
				}
			}
		} else {
			if mounts := c.HostConfig.Mounts; len(mounts) != 1 || mounts[0].Source != protectedFile || !mounts[0].ReadOnly {
				t.Error("pooled browser did not receive the protected file read-only")
			}
			if !slices.Contains(c.Env, "ENABLE_VIDEO=true") {
				t.Error("browser env did not include the configured ENABLE_VIDEO=true")
			}
		}
		w.WriteHeader(http.StatusCreated)
		fmt.Fprintf(w, `{"Id":"%s"}`, id)
	})
	mux.HandleFunc("/v1.29/containers/recorder/start", func(w http.ResponseWriter, _ *http.Request) { starts.Add(1); w.WriteHeader(204) })
	mux.HandleFunc("/v1.29/containers/recorder/kill", func(w http.ResponseWriter, _ *http.Request) { w.WriteHeader(204) })
	mux.HandleFunc("/v1.29/containers/recorder/wait", func(w http.ResponseWriter, _ *http.Request) {
		stops.Add(1)
		if !missingFile.Load() {
			if err := os.WriteFile(filepath.Join(videoOutputDir, filename.Load().(string)), []byte("finished recording"), 0600); err != nil {
				t.Error(err)
			}
		}
		fmt.Fprint(w, `{"StatusCode":0}`)
	})
	mux.HandleFunc("/v1.29/containers/recorder", func(w http.ResponseWriter, _ *http.Request) {
		http.Error(w, "automatic removal in progress", http.StatusConflict)
	})
	mux.HandleFunc("/v1.29/containers/e90e34656806", func(w http.ResponseWriter, _ *http.Request) { w.WriteHeader(204) })
	updateMux(mux)
	defer updateMux(testMux())
	env := testEnvironment()
	env.PidMode = "host"
	env.SessionDeleteTimeout = time.Second
	cfg := testConfig(env)
	browser := cfg.Browsers["firefox"].Versions["33.0"]
	browser.Env = []string{"ENABLE_VIDEO=true"}
	browser.ProtectedFile = protectedFile
	pool, err := service.StartContainerPool(t.Context(), &service.DefaultManager{Environment: env, Config: cfg, Client: cli}, session.Caps{Name: "firefox", Version: "33.0"}, 1)
	require.NoError(t, err)
	defer pool.Close()
	manager = pool
	for i, enabled := range []bool{true, false, true, true, false} {
		id := fmt.Sprintf("lease-%d", i+1)
		missingFile.Store(i == 3)
		args := fmt.Sprintf(`{"desiredCapabilities":{"browserName":"firefox","version":"33.0","enableVideo":%t,"videoScreenSize":"640x480","videoFrameRate":15,"videoCodec":"libx264"}}`, enabled)
		post, err := http.Post(srv.URL+"/wd/hub/session", "application/json", strings.NewReader(args))
		require.NoError(t, err)
		body, err := io.ReadAll(post.Body)
		post.Body.Close()
		require.NoError(t, err)
		require.Equal(t, 200, post.StatusCode, string(body))
		sess, ok := sessions.Get(id)
		require.True(t, ok)
		require.Equal(t, "e90e34656806", sess.Container.ID)
		require.Equal(t, enabled, starts.Load() > stops.Load())
		req, err := http.NewRequest(http.MethodDelete, srv.URL+"/wd/hub/session/"+id, nil)
		require.NoError(t, err)
		del, err := http.DefaultClient.Do(req)
		require.NoError(t, err)
		body, err = io.ReadAll(del.Body)
		del.Body.Close()
		require.NoError(t, err)
		if missingFile.Load() {
			require.Equal(t, 500, del.StatusCode, string(body))
			require.Contains(t, string(body), "video")
			continue
		}
		require.Equal(t, 200, del.StatusCode, string(body))
		require.Equal(t, starts.Load(), stops.Load())
		if enabled {
			require.FileExists(t, filepath.Join(videoOutputDir, preprocessSessionId(id)+".mp4"))
		} else {
			require.NoFileExists(t, filepath.Join(videoOutputDir, preprocessSessionId(id)+".mp4"))
		}
	}
	require.Equal(t, int32(3), starts.Load())
}

func requireVideoStartupError(t *testing.T, response *http.Response, body []byte) {
	t.Helper()
	require.Equal(t, http.StatusInternalServerError, response.StatusCode, string(body))
	require.JSONEq(t, `{"value":{"error":"session not created","message":"Failed to start video recording on this host. Retry the session, or set enableVideo to false if you can run without a recording."}}`, string(body))
	require.Equal(t, "VIDEO_CONTAINER_START_FAILED", response.Header.Get("X-Selenoid-Error"))
}

func TestVideoStartupErrorWithoutReuse(t *testing.T) {
	previousMode, previousManager, previousQueue, previousDir, previousLogs := reuseContainers, manager, queue, videoOutputDir, logOutputDir
	defer func() {
		reuseContainers, manager, queue, videoOutputDir, logOutputDir = previousMode, previousManager, previousQueue, previousDir, previousLogs
	}()
	reuseContainers = false
	videoOutputDir = t.TempDir()
	queue = protect.New(1, false)
	mux := http.NewServeMux()
	mux.Handle("/", testMux())
	mux.HandleFunc("/v1.29/containers/create", func(w http.ResponseWriter, r *http.Request) {
		var c container.Config
		if err := json.NewDecoder(r.Body).Decode(&c); err != nil {
			t.Error(err)
			return
		}
		if c.Image == "aerokube/video-recorder" {
			http.Error(w, "recorder unavailable", http.StatusServiceUnavailable)
			return
		}
		w.WriteHeader(http.StatusCreated)
		fmt.Fprint(w, `{"Id":"e90e34656806"}`)
	})
	mux.HandleFunc("/v1.29/containers/e90e34656806", func(w http.ResponseWriter, _ *http.Request) {
		http.Error(w, "browser cleanup failed", http.StatusInternalServerError)
	})
	updateMux(mux)
	defer updateMux(testMux())
	env := testEnvironment()
	manager = &service.DefaultManager{Environment: env, Config: testConfig(env), Client: cli}
	response, err := http.Post(srv.URL+"/wd/hub/session", "application/json", strings.NewReader(`{"desiredCapabilities":{"browserName":"firefox","version":"33.0","enableVideo":true}}`))
	require.NoError(t, err)
	defer response.Body.Close()
	body, err := io.ReadAll(response.Body)
	require.NoError(t, err)
	requireVideoStartupError(t, response, body)
	require.True(t, queue.HasCapacity())
}

func TestPoolRecoversFromRecorderFailures(t *testing.T) {
	for _, failAt := range []string{"create", "start", "stop", "stop-removed"} {
		t.Run(failAt, func(t *testing.T) {
			previousMode, previousManager, previousQueue, previousDir, previousLogs := reuseContainers, manager, queue, videoOutputDir, saveAllLogs
			defer func() {
				reuseContainers, manager, queue, videoOutputDir, saveAllLogs = previousMode, previousManager, previousQueue, previousDir, previousLogs
			}()
			reuseContainers, saveAllLogs = true, false
			dir := t.TempDir()
			videoOutputDir = dir
			queue = protect.New(1, false)
			var browserCreates, sessionCreates, recorderRemoves atomic.Int32
			var allowRemoval atomic.Bool
			allowRemoval.Store(failAt == "stop-removed")
			mux := http.NewServeMux()
			mux.Handle("/", testMux())
			mux.HandleFunc("/status", func(w http.ResponseWriter, _ *http.Request) { fmt.Fprint(w, `{"value":{"ready":true}}`) })
			mux.HandleFunc("/session", func(w http.ResponseWriter, _ *http.Request) {
				fmt.Fprintf(w, `{"value":{"sessionId":"recorder-failure-%d","capabilities":{}}}`, sessionCreates.Add(1))
			})
			mux.HandleFunc("/session/", func(w http.ResponseWriter, _ *http.Request) { fmt.Fprint(w, `{"value":null}`) })
			mux.HandleFunc("/v1.29/containers/create", func(w http.ResponseWriter, r *http.Request) {
				var c container.Config
				if err := json.NewDecoder(r.Body).Decode(&c); err != nil {
					t.Error(err)
					w.WriteHeader(http.StatusBadRequest)
					return
				}
				id := "recorder"
				if c.Image != "aerokube/video-recorder" {
					id = "e90e34656806"
					browserCreates.Add(1)
					if slices.Contains(c.Env, "ENABLE_VIDEO=true") {
						t.Error("browser env included ENABLE_VIDEO=true without a browser setting")
					}
				} else if failAt == "create" {
					http.Error(w, "recorder unavailable", http.StatusServiceUnavailable)
					return
				} else {
					for _, env := range c.Env {
						if name, ok := strings.CutPrefix(env, "FILE_NAME="); ok {
							if err := os.WriteFile(filepath.Join(dir, name), []byte("unfinished recording"), 0600); err != nil {
								t.Error(err)
							}
							break
						}
					}
				}
				w.WriteHeader(http.StatusCreated)
				fmt.Fprintf(w, `{"Id":"%s"}`, id)
			})
			mux.HandleFunc("/v1.29/containers/recorder/start", func(w http.ResponseWriter, _ *http.Request) {
				if failAt == "start" {
					http.Error(w, "start failed", http.StatusServiceUnavailable)
					return
				}
				w.WriteHeader(http.StatusNoContent)
			})
			mux.HandleFunc("/v1.29/containers/recorder/kill", func(w http.ResponseWriter, _ *http.Request) {
				http.Error(w, "stop failed", http.StatusServiceUnavailable)
			})
			mux.HandleFunc("/v1.29/containers/recorder", func(w http.ResponseWriter, _ *http.Request) {
				recorderRemoves.Add(1)
				if !allowRemoval.Load() {
					http.Error(w, "removal failed", http.StatusServiceUnavailable)
					return
				}
				w.WriteHeader(http.StatusNoContent)
			})
			mux.HandleFunc("/v1.29/containers/e90e34656806", func(w http.ResponseWriter, _ *http.Request) { w.WriteHeader(http.StatusNoContent) })
			updateMux(mux)
			defer updateMux(testMux())
			env := testEnvironment()
			env.SessionDeleteTimeout = time.Second
			pool, err := service.StartContainerPool(t.Context(), &service.DefaultManager{Environment: env, Config: testConfig(env), Client: cli}, session.Caps{Name: "firefox", Version: "33.0"}, 1)
			require.NoError(t, err)
			defer pool.Close()
			manager = pool

			client := &http.Client{Timeout: 5 * time.Second}
			post := func(video bool, status int) {
				args := fmt.Sprintf(`{"desiredCapabilities":{"browserName":"firefox","version":"33.0","enableVideo":%t}}`, video)
				response, err := client.Post(srv.URL+"/wd/hub/session", "application/json", strings.NewReader(args))
				require.NoError(t, err)
				defer response.Body.Close()
				body, err := io.ReadAll(response.Body)
				require.NoError(t, err)
				require.Equal(t, status, response.StatusCode, string(body))
				if status == http.StatusInternalServerError {
					requireVideoStartupError(t, response, body)
				} else {
					require.Empty(t, response.Header.Get("X-Selenoid-Error"))
				}
			}
			deleteSession := func(id int32, status int) {
				req, err := http.NewRequest(http.MethodDelete, fmt.Sprintf("%s/wd/hub/session/recorder-failure-%d", srv.URL, id), nil)
				require.NoError(t, err)
				response, err := client.Do(req)
				require.NoError(t, err)
				defer response.Body.Close()
				require.Equal(t, status, response.StatusCode)
			}

			if strings.HasPrefix(failAt, "stop") {
				post(true, http.StatusOK)
				deleteSession(1, http.StatusInternalServerError)
			} else {
				post(true, http.StatusInternalServerError)
				require.Zero(t, sessionCreates.Load())
			}
			require.Equal(t, int32(1), browserCreates.Load())
			needsRecovery := failAt == "start" || failAt == "stop"
			if needsRecovery {
				require.False(t, queue.HasCapacity(), "slot advertised while recorder removal still fails")
				allowRemoval.Store(true)
				require.Eventually(t, queue.HasCapacity, 5*time.Second, 10*time.Millisecond)
				require.GreaterOrEqual(t, recorderRemoves.Load(), int32(2))
			}
			post(false, http.StatusOK)
			deleteSession(sessionCreates.Load(), http.StatusOK)
			files, err := os.ReadDir(dir)
			require.NoError(t, err)
			require.Empty(t, files, "failed recording should be removed")
			if !needsRecovery {
				require.Equal(t, int32(1), browserCreates.Load(), "healthy browser was replaced")
			}
		})
	}
}
