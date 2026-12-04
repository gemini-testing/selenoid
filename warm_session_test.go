package main

import (
	"context"
	"fmt"
	"net/http"
	"net/http/httptest"
	"net/url"
	"strings"
	"testing"
	"time"

	"github.com/aerokube/selenoid/protect"
	"github.com/aerokube/selenoid/session"
	"github.com/gorilla/websocket"
)

func TestDeleteCancelsOutstandingCommandAndReplacesSlot(t *testing.T) {
	for name, path := range map[string]string{
		"webdriver": "/wd/hub/session/deleting/source",
		"clipboard": "/clipboard/deleting/",
		"download":  "/download/deleting/file",
		"devtools":  "/devtools/deleting/",
		"bidi":      "/session/deleting",
	} {
		t.Run(name, func(t *testing.T) {
			checkDeleteWithOutstandingCommand(t, path)
		})
	}
}

func checkDeleteWithOutstandingCommand(t *testing.T, path string) {
	t.Helper()
	oldMode, oldQueue := reuseContainers, queue
	reuseContainers = true
	queue = protect.New(1, false)
	defer func() { reuseContainers, queue = oldMode, oldQueue }()
	entered, finish, clientDone := make(chan struct{}), make(chan struct{}), make(chan struct{})
	useWebSocket := strings.HasPrefix(path, "/devtools/") || strings.HasPrefix(path, "/session/")
	connected := make(chan error, 1)
	driver := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		if websocket.IsWebSocketUpgrade(r) {
			conn, err := (&websocket.Upgrader{}).Upgrade(w, r, nil)
			if err != nil {
				t.Error(err)
				return
			}
			defer conn.Close()
			close(entered)
			<-finish
			return
		}
		if r.Method == http.MethodGet {
			close(entered)
			<-finish
		}
		fmt.Fprint(w, `{"value":null}`)
	}))
	defer driver.Close()
	defer close(finish)
	endpoint, _ := url.Parse(driver.URL)
	queue.Protect(func(http.ResponseWriter, *http.Request) { queue.Create() })(httptest.NewRecorder(), httptest.NewRequest("POST", "/session", nil))
	life, end := context.WithCancel(context.Background())
	defer end()
	const id = "deleting"
	var reason error
	sessions.Put(id, &session.Session{
		URL: endpoint, TimeoutCh: make(chan struct{}), Lifetime: life, End: end,
		HostPort: session.HostPort{Clipboard: endpoint.Host, Fileserver: endpoint.Host, Devtools: endpoint.Host, BiDi: endpoint.Host},
		Cancel:   func() {}, Timeout: time.Minute,
		ReleaseContainer: func(err error, done func()) error {
			reason = err
			done()
			return nil
		},
	})
	defer sessions.Remove(id)
	go func() {
		defer close(clientDone)
		if useWebSocket {
			conn, _, err := websocket.DefaultDialer.Dial("ws"+strings.TrimPrefix(srv.URL, "http")+path, nil)
			connected <- err
			if err == nil {
				defer conn.Close()
				_, _, _ = conn.ReadMessage()
			}
			return
		}
		resp, err := http.Get(srv.URL + path)
		if err == nil {
			resp.Body.Close()
		}
	}()
	select {
	case <-entered:
	case <-time.After(2 * time.Second):
		t.Fatal("command did not reach driver")
	}
	if useWebSocket {
		select {
		case err := <-connected:
			if err != nil {
				t.Fatal(err)
			}
		case <-time.After(2 * time.Second):
			t.Fatal("WebSocket upgrade did not reach client")
		}
	}
	w := httptest.NewRecorder()
	deleteReusableSession(w, id)
	if reason == nil || w.Code != 200 {
		t.Fatalf("replacement reason=%v, DELETE status=%d", reason, w.Code)
	}
	select {
	case <-clientDone:
	case <-time.After(time.Second):
		t.Fatal("proxy did not cancel command")
	}
}

func TestDriverDisconnectMarksCommandUnconfirmed(t *testing.T) {
	previousMode := reuseContainers
	reuseContainers = true
	defer func() { reuseContainers = previousMode }()
	driver := httptest.NewServer(http.HandlerFunc(func(http.ResponseWriter, *http.Request) { panic(http.ErrAbortHandler) }))
	defer driver.Close()
	endpoint, err := url.Parse(driver.URL)
	if err != nil {
		t.Fatal(err)
	}
	life, end := context.WithCancel(context.Background())
	defer end()
	s := &session.Session{URL: endpoint, TimeoutCh: make(chan struct{}), Lifetime: life, End: end, Timeout: time.Minute}
	const id = "disconnecting"
	sessions.Put(id, s)
	defer sessions.Remove(id)
	response, err := http.Get(srv.URL + "/wd/hub/session/" + id + "/source")
	if err != nil {
		t.Fatal(err)
	}
	response.Body.Close()
	s.Lock.Lock()
	defer s.Lock.Unlock()
	close(s.TimeoutCh)
	if response.StatusCode != http.StatusBadGateway || !s.CommandInterrupted {
		t.Fatalf("status=%d, command interrupted=%v", response.StatusCode, s.CommandInterrupted)
	}
}
