package service

import (
	"context"
	"errors"
	"fmt"
	"log"
	"net/http"
	"net/url"
	"time"

	"github.com/aerokube/selenoid/config"
	"github.com/aerokube/selenoid/session"
	"github.com/docker/docker/client"
)

var ErrWebDriverStartupTimeout = errors.New("WebDriver startup timed out")

// Environment - all settings that influence browser startup
type Environment struct {
	IP                   string
	InDocker             bool
	CPU                  int64
	Memory               int64
	Network              string
	PidMode              string
	GracefulShutdown     bool
	Hostname             string
	StartupTimeout       time.Duration
	SessionDeleteTimeout time.Duration
	CaptureDriverLogs    bool
	VideoOutputDir       string
	VideoContainerImage  string
	LogOutputDir         string
	SaveAllLogs          bool
	Privileged           bool
}

const (
	DefaultContainerNetwork = "default"
)

// ServiceBase - stores fields required by all services
type ServiceBase struct {
	RequestId uint64
	Service   *config.Browser
}

// StartedService - all started service properties
type StartedService struct {
	RecordVideo      func(context.Context, uint64, session.Caps) (stop func() error, err error)
	Url              *url.URL
	Container        *session.Container
	HostPort         session.HostPort
	Origin           string
	Cancel           func()
	ReleaseContainer func(reason error, capacityReleased func()) error

	startRecorder func(context.Context, uint64, session.Caps) (string, error)
	recorderID    string
}

// Starter - interface to create session with cancellation ability
type Starter interface {
	StartWithCancel() (*StartedService, error)
}

// Manager - interface to choose appropriate starter
type Manager interface {
	Find(caps session.Caps, requestId uint64) (Starter, bool)
}

// DefaultManager - struct for default implementation
type DefaultManager struct {
	Environment *Environment
	Client      *client.Client
	Config      *config.Config
}

// Find - default implementation Manager interface
func (m *DefaultManager) Find(caps session.Caps, requestId uint64) (Starter, bool) {
	browserName := caps.BrowserName()
	version := caps.Version
	log.Printf("[%d] [LOCATING_SERVICE] [%q] [%q]", requestId, browserName, version)
	service, version, ok := m.Config.Find(browserName, version)
	serviceBase := ServiceBase{RequestId: requestId, Service: service}
	if !ok {
		return nil, false
	}
	switch service.Image.(type) {
	case string:
		if m.Client == nil {
			return nil, false
		}
		log.Printf("[%d] [USING_DOCKER] [%q] [%q]", requestId, browserName, version)
		return &Docker{
			ServiceBase: serviceBase,
			Environment: *m.Environment,
			Caps:        caps,
			Client:      m.Client,
			LogConfig:   m.Config.ContainerLogs}, true
	case []interface{}:
		log.Printf("[%d] [USING_DRIVER] [%q] [%q]", requestId, browserName, version)
		return &Driver{ServiceBase: serviceBase, Environment: *m.Environment, Caps: caps}, true
	}
	return nil, false
}

func wait(u string, t time.Duration) error {
	ctx, cancel := context.WithTimeout(context.Background(), t)
	defer cancel()
	for {
		req, err := http.NewRequestWithContext(ctx, http.MethodHead, u, nil)
		if err != nil {
			return fmt.Errorf("%s does not respond in %v: %w", u, t, err)
		}
		req.Close = true
		resp, err := http.DefaultClient.Do(req)
		if resp != nil {
			_ = resp.Body.Close()
		}
		if err == nil {
			return nil
		}
		select {
		case <-ctx.Done():
			return fmt.Errorf("%w: %s does not respond in %v: %w", ErrWebDriverStartupTimeout, u, t, ctx.Err())
		case <-time.After(50 * time.Millisecond):
		}
	}
}
