package main

import (
	"context"
	"encoding/json"
	"errors"
	"fmt"
	"io"
	"net/http"
	"os"
	"path/filepath"

	"github.com/aerokube/selenoid/jsonerror"
	"github.com/aerokube/selenoid/session"
)

func trackSessionCommand(s *session.Session, r *http.Request) (*http.Request, func(confirmed bool)) {
	if s.Lifetime == nil {
		return r, func(bool) {}
	}
	s.Lock.Lock()
	if s.Lifetime.Err() != nil {
		s.Lock.Unlock()
		return nil, nil
	}
	s.ActiveCommands++
	ctx, cancel := context.WithCancel(r.Context())
	stop := context.AfterFunc(s.Lifetime, cancel)
	s.Lock.Unlock()

	return r.WithContext(ctx), func(confirmed bool) {
		s.Lock.Lock()
		s.ActiveCommands--
		if !confirmed || ctx.Err() != nil {
			s.CommandInterrupted = true
		}
		s.Lock.Unlock()
		stop()
		cancel()
	}
}

// Retain the slot until the driver is ready for the next session.
func deleteReusableSession(w http.ResponseWriter, id string) {
	s, ok := sessions.Get(id)
	if !ok {
		jsonerror.InvalidSessionID(errors.New("unknown session")).Encode(w)
		return
	}
	s.Lock.Lock()
	if s.Lifetime.Err() != nil {
		s.Lock.Unlock()
		jsonerror.InvalidSessionID(errors.New("session is ending")).Encode(w)
		return
	}
	interrupted := s.ActiveCommands > 0 || s.CommandInterrupted
	s.End()
	select {
	case <-s.TimeoutCh:
	default:
		close(s.TimeoutCh)
	}
	s.Lock.Unlock()

	ctx, cancel := context.WithTimeout(context.Background(), sessionDeleteTimeout)
	defer cancel()
	endpoint := s.URL.JoinPath("session", id)
	req, err := http.NewRequestWithContext(ctx, http.MethodDelete, endpoint.String(), nil)
	if err == nil {
		req.Host = s.Origin
		err = endWebDriverSession(req)
	}
	sessions.Remove(id)
	s.Cancel()
	if enableFileUpload {
		_ = os.RemoveAll(filepath.Join(os.TempDir(), id))
	}
	reason := err
	if reason == nil && interrupted {
		reason = errors.New("session ended with an unconfirmed command")
	}
	releaseErr := s.ReleaseContainer(reason, queue.Release)
	if err := errors.Join(err, releaseErr); err != nil {
		jsonerror.UnknownError(err).Encode(w)
		return
	}
	w.Header().Set("Content-Type", "application/json")
	io.WriteString(w, `{"value":null}`)
}

func endWebDriverSession(req *http.Request) error {
	resp, err := httpClient.Do(req)
	if err != nil {
		return fmt.Errorf("delete WebDriver session: %w", err)
	}
	defer resp.Body.Close()
	var result struct {
		Value  json.RawMessage `json:"value"`
		Status int             `json:"status"`
	}
	if resp.StatusCode != http.StatusOK || json.NewDecoder(resp.Body).Decode(&result) != nil ||
		result.Status != 0 || string(result.Value) != "null" {
		return fmt.Errorf("WebDriver did not confirm session deletion (HTTP %d)", resp.StatusCode)
	}
	return nil
}
