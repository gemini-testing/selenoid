package service

import (
	"context"
	"fmt"
	"net/http"
	"net/http/httptest"
	"net/url"
	"sync/atomic"
	"testing"
	"time"

	"github.com/aerokube/selenoid/config"
	"github.com/aerokube/selenoid/session"
	"github.com/docker/docker/client"
	"github.com/stretchr/testify/require"
)

func TestPoolReleaseWaitsForReadyDriver(t *testing.T) {
	var attempts atomic.Int32
	server := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		if r.Method != http.MethodGet || r.URL.Path != "/wd/hub/status" {
			t.Errorf("unexpected request while releasing Android slot: %s %s", r.Method, r.URL.Path)
			w.WriteHeader(http.StatusServiceUnavailable)
			return
		}
		switch attempts.Add(1) {
		case 1:
			http.Error(w, "unavailable", http.StatusServiceUnavailable)
		case 2:
			fmt.Fprint(w, "invalid response")
		case 3:
			fmt.Fprint(w, `{"value":{"ready":false}}`)
		default:
			fmt.Fprint(w, `{"value":{"ready":true}}`)
		}
	}))
	defer server.Close()
	endpoint, err := url.Parse(server.URL + "/wd/hub")
	require.NoError(t, err)
	cli, err := client.NewClientWithOpts(client.WithHost(server.URL), client.WithVersion("1.41"), client.WithHTTPClient(server.Client()))
	require.NoError(t, err)
	defer cli.Close()
	ctx, cancel := context.WithCancel(context.Background())
	caps := session.Caps{Name: "android-phone", Version: "15.2"}
	pool := &ContainerPool{
		ctx: ctx,
		docker: &Docker{
			ServiceBase: ServiceBase{Service: &config.Browser{PlatformName: "Android"}},
			Environment: Environment{SessionDeleteTimeout: 3 * time.Second},
			Caps:        caps,
			Client:      cli,
		},
		slots: []*StartedService{{Url: endpoint, Container: &session.Container{ID: "browser"}}},
		idle:  make(chan int, 1),
	}
	defer func() { cancel(); pool.repairs.Wait() }()
	pool.idle <- 0
	starter, ok := pool.Find(caps, 0)
	require.True(t, ok)
	service, err := starter.StartWithCancel()
	require.NoError(t, err)
	require.NoError(t, service.ReleaseContainer(nil, func() {}))
	require.Equal(t, int32(4), attempts.Load())
	require.Len(t, pool.idle, 1)
}
