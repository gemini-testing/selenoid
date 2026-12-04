package service

import (
	"context"
	"encoding/json"
	"fmt"
	"net/http"
	"net/http/httptest"
	"net/url"
	"sync/atomic"
	"testing"
	"time"

	"github.com/aerokube/selenoid/config"
	"github.com/aerokube/selenoid/session"
	ctr "github.com/docker/docker/api/types/container"
	"github.com/docker/docker/client"
	"github.com/stretchr/testify/require"
)

func TestAndroidSlotRecoversAfterPackageManagerAndReplacementFail(t *testing.T) {
	var removalAttempts, probeAttempts atomic.Int32
	mux := http.NewServeMux()
	server := httptest.NewServer(mux)
	defer server.Close()
	endpoint, err := url.Parse(server.URL)
	require.NoError(t, err)
	mux.HandleFunc("GET /status", func(w http.ResponseWriter, _ *http.Request) { fmt.Fprint(w, `{"value":{"ready":true}}`) })
	mux.HandleFunc("POST /v1.41/containers/old/exec", func(w http.ResponseWriter, r *http.Request) {
		var args struct{ Cmd []string }
		if err := json.NewDecoder(r.Body).Decode(&args); err != nil || len(args.Cmd) != 3 {
			t.Error("missing Android probe command")
		}
		w.WriteHeader(http.StatusCreated)
		fmt.Fprint(w, `{"Id":"probe"}`)
	})
	mux.HandleFunc("POST /v1.41/exec/probe/start", func(w http.ResponseWriter, _ *http.Request) { w.WriteHeader(200) })
	mux.HandleFunc("GET /v1.41/exec/probe/json", func(w http.ResponseWriter, _ *http.Request) {
		probeAttempts.Add(1)
		fmt.Fprint(w, `{"Running":false,"ExitCode":1}`)
	})
	mux.HandleFunc("DELETE /v1.41/containers/old", func(w http.ResponseWriter, _ *http.Request) {
		if removalAttempts.Add(1) == 1 {
			http.Error(w, "temporarily unavailable", 503)
			return
		}
		w.WriteHeader(http.StatusNoContent)
	})
	mux.HandleFunc("POST /v1.41/containers/create", func(w http.ResponseWriter, _ *http.Request) { w.WriteHeader(201); fmt.Fprint(w, `{"Id":"new"}`) })
	mux.HandleFunc("POST /v1.41/containers/new/start", func(w http.ResponseWriter, _ *http.Request) { w.WriteHeader(204) })
	mux.HandleFunc("GET /v1.41/containers/new/json", func(w http.ResponseWriter, _ *http.Request) {
		fmt.Fprintf(w, `{"Id":"new","Config":{},"NetworkSettings":{"IPAddress":"127.0.0.1","Ports":{}}}`)
	})
	cli, err := client.NewClientWithOpts(client.WithHost(server.URL), client.WithVersion("1.41"), client.WithHTTPClient(server.Client()))
	require.NoError(t, err)
	defer cli.Close()
	ctx, cancel := context.WithCancelCause(context.Background())
	pool := &ContainerPool{
		ctx: ctx, fail: cancel, idle: make(chan int, 2),
		docker: &Docker{
			Client: cli, LogConfig: &ctr.LogConfig{},
			ServiceBase: ServiceBase{Service: &config.Browser{Image: "test-browser", Port: endpoint.Port()}},
			Environment: Environment{InDocker: true, SessionDeleteTimeout: time.Second, StartupTimeout: time.Second},
		},
		slots: []*StartedService{
			{Url: endpoint, Container: &session.Container{ID: "old"}},
			{Url: endpoint, Container: &session.Container{ID: "healthy"}},
		},
	}
	defer func() { cancel(nil); pool.repairs.Wait() }()
	pool.idle <- 1
	released := make(chan struct{})
	err = pool.release(0, nil, true, func() { close(released) })
	require.Error(t, err)
	require.NoError(t, ctx.Err())
	require.Equal(t, int32(1), probeAttempts.Load())
	select {
	case <-released:
		t.Fatal("broken slot advertised capacity")
	default:
	}
	require.Equal(t, 1, <-pool.idle)
	select {
	case <-released:
	case <-time.After(5 * time.Second):
		t.Fatal("replacement never restored capacity")
	}
	require.Equal(t, 0, <-pool.idle)
	require.Equal(t, "new", pool.slots[0].Container.ID)
	require.Equal(t, "healthy", pool.slots[1].Container.ID)
}

func TestPoolRetainsContainerWhenStartAndCleanupFail(t *testing.T) {
	for _, name := range []string{"startup", "replacement"} {
		t.Run(name, func(t *testing.T) {
			var creates, removals atomic.Int32
			mux := http.NewServeMux()
			server := httptest.NewServer(mux)
			defer server.Close()
			endpoint, err := url.Parse(server.URL)
			require.NoError(t, err)

			mux.HandleFunc("POST /v1.41/containers/create", func(w http.ResponseWriter, _ *http.Request) {
				w.WriteHeader(http.StatusCreated)
				if creates.Add(1) == 1 {
					fmt.Fprint(w, `{"Id":"failed"}`)
					return
				}
				if removals.Load() != 2 {
					t.Error("created a replacement before confirming removal of the failed container")
				}
				fmt.Fprint(w, `{"Id":"ready"}`)
			})
			mux.HandleFunc("POST /v1.41/containers/failed/start", func(w http.ResponseWriter, _ *http.Request) {
				http.Error(w, "start failed", http.StatusServiceUnavailable)
			})
			mux.HandleFunc("DELETE /v1.41/containers/failed", func(w http.ResponseWriter, _ *http.Request) {
				if removals.Add(1) == 1 {
					http.Error(w, "removal failed", http.StatusServiceUnavailable)
					return
				}
				w.WriteHeader(http.StatusNoContent)
			})
			mux.HandleFunc("POST /v1.41/containers/ready/start", func(w http.ResponseWriter, _ *http.Request) {
				w.WriteHeader(http.StatusNoContent)
			})
			mux.HandleFunc("GET /v1.41/containers/ready/json", func(w http.ResponseWriter, _ *http.Request) {
				fmt.Fprint(w, `{"Id":"ready","Config":{},"NetworkSettings":{"IPAddress":"127.0.0.1","Ports":{}}}`)
			})
			mux.HandleFunc("DELETE /v1.41/containers/ready", func(w http.ResponseWriter, _ *http.Request) {
				w.WriteHeader(http.StatusNoContent)
			})
			mux.HandleFunc("GET /status", func(w http.ResponseWriter, _ *http.Request) {
				fmt.Fprint(w, `{"value":{"ready":true}}`)
			})

			cli, err := client.NewClientWithOpts(client.WithHost(server.URL), client.WithVersion("1.41"), client.WithHTTPClient(server.Client()))
			require.NoError(t, err)
			defer cli.Close()
			ctx, cancel := context.WithCancelCause(context.Background())
			defer cancel(nil)
			cfg := config.NewConfig()
			cfg.Browsers["chrome"] = config.Versions{Versions: map[string]*config.Browser{
				"123": {Image: "test-browser", Port: endpoint.Port()},
			}}
			env := &Environment{InDocker: true, StartupTimeout: time.Second, SessionDeleteTimeout: time.Second}
			manager := &DefaultManager{Config: cfg, Client: cli, Environment: env}
			caps := session.Caps{Name: "chrome", Version: "123"}

			if name == "startup" {
				pool, err := StartContainerPool(ctx, cancel, manager, caps, 1)
				require.ErrorContains(t, err, "start container")
				require.Nil(t, pool)
				require.Equal(t, int32(1), creates.Load())
			} else {
				starter, ok := manager.Find(caps, 0)
				require.True(t, ok)
				pool := &ContainerPool{ctx: ctx, fail: cancel, docker: starter.(*Docker), slots: make([]*StartedService, 1)}
				defer func() { require.NoError(t, pool.Close()) }()
				require.ErrorContains(t, pool.replace(0), "start container")
				require.NoError(t, pool.replace(0))
				require.Equal(t, "ready", pool.slots[0].Container.ID)
				require.Equal(t, int32(2), creates.Load())
			}
			require.Equal(t, int32(2), removals.Load())
		})
	}
}
