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

	"github.com/aerokube/selenoid/session"
)

func TestPoolReleaseWaitsForReadyDriver(t *testing.T) {
	var attempts atomic.Int32
	server := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		if r.Method != http.MethodGet || r.URL.Path != "/wd/hub/status" {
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
	if err != nil {
		t.Fatal(err)
	}
	pool := &ContainerPool{
		ctx:    context.Background(),
		docker: &Docker{Environment: Environment{SessionDeleteTimeout: 3 * time.Second}},
		slots:  []*StartedService{{Url: endpoint, Container: &session.Container{ID: "browser"}}},
		idle:   make(chan int, 1),
	}
	if err := pool.release(0, nil, false, func() {}); err != nil {
		t.Fatal(err)
	}
	if attempts.Load() != 4 || len(pool.idle) != 1 {
		t.Fatalf("status attempts=%d, idle=%d", attempts.Load(), len(pool.idle))
	}
}
