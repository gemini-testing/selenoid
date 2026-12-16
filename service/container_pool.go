package service

import (
	"context"
	"encoding/json"
	"errors"
	"fmt"
	"log"
	"net/http"
	"net/url"
	"slices"
	"strings"
	"sync"
	"time"

	"github.com/aerokube/selenoid/session"
	"github.com/docker/docker/errdefs"
)

const DefaultScreenResolution = "1920x1080x24"

// ContainerPool runs one configured WebDriver image in a fixed number of slots.
type ContainerPool struct {
	docker         *Docker
	defaultVersion string
	ctx            context.Context
	cancel         context.CancelFunc
	slots          []*StartedService
	idle           chan int
	// Each checked-out slot has one owner. Close waits for any replacements.
	lifecycle sync.RWMutex
	repairs   sync.WaitGroup
}

func StartContainerPool(parent context.Context, manager *DefaultManager, caps session.Caps, size int) (*ContainerPool, error) {
	// Use Selenoid's default resolution because the pool starts before any session request.
	caps.ScreenResolution = DefaultScreenResolution
	starter, ok := manager.Find(caps, 0)
	docker, isDocker := starter.(*Docker)
	if !ok || !isDocker || size < 1 {
		return nil, errors.New("expected a Docker browser and a positive pool size")
	}
	ctx, cancel := context.WithCancel(parent)
	p := &ContainerPool{
		docker:         docker,
		defaultVersion: manager.Config.Browsers[caps.Name].Default,
		ctx:            ctx,
		cancel:         cancel,
		slots:          make([]*StartedService, size),
		idle:           make(chan int, size),
	}
	startErrs := make([]error, size)
	var starts sync.WaitGroup
	for i := range p.slots {
		starts.Go(func() {
			p.slots[i], startErrs[i] = p.start()
			if startErrs[i] == nil {
				p.idle <- i
			}
		})
	}
	starts.Wait()
	if err := errors.Join(append(startErrs, context.Cause(ctx))...); err != nil {
		return nil, errors.Join(err, p.Close())
	}
	return p, nil
}

func (p *ContainerPool) start() (*StartedService, error) {
	ctx, cancel := context.WithTimeout(p.ctx, p.docker.StartupTimeout)
	defer cancel()
	return p.docker.start(ctx, startForPool, func(u *url.URL) error { return waitWebDriver(ctx, u) }, p.remove)
}

func (p *ContainerPool) Close() error {
	p.cancel()
	p.lifecycle.Lock()
	defer p.lifecycle.Unlock()
	p.repairs.Wait()
	errs := make([]error, len(p.slots))
	var removals sync.WaitGroup
	for i, container := range p.slots {
		if container != nil {
			removals.Go(func() {
				errs[i] = errors.Join(p.removeRecorder(container), p.remove(container.Container.ID))
			})
		}
	}
	removals.Wait()
	return errors.Join(errs...)
}

func (p *ContainerPool) remove(id string) error {
	ctx, cancel := context.WithTimeout(context.Background(), p.docker.SessionDeleteTimeout)
	defer cancel()
	for {
		err := removeContainer(ctx, p.docker.Client, p.docker.RequestId, id, p.docker.Environment)
		if !errdefs.IsConflict(err) {
			if err != nil {
				return fmt.Errorf("remove container %s: %w", id, err)
			}
			return nil
		}
		// Docker may already be removing an AutoRemove container.
		select {
		case <-ctx.Done():
			return fmt.Errorf("remove container %s: %w", id, ctx.Err())
		case <-time.After(200 * time.Millisecond):
		}
	}
}

func (p *ContainerPool) release(slot int, sessionErr error, capacityReleased func()) error {
	p.lifecycle.RLock()
	defer p.lifecycle.RUnlock()
	if err := context.Cause(p.ctx); err != nil {
		capacityReleased()
		return err
	}
	container := p.slots[slot]
	if sessionErr == nil && container.recorderID != "" {
		sessionErr = errors.New("video recorder still needs removal")
	}
	var preparationErr error
	if sessionErr == nil {
		ctx, cancel := context.WithTimeout(p.ctx, p.docker.SessionDeleteTimeout)
		sessionErr = waitWebDriver(ctx, container.Url)
		cancel()
		preparationErr = sessionErr
	}
	if sessionErr != nil {
		log.Printf("[-] [REPLACING_CONTAINER] [%s] [%v]", container.Container.ID, sessionErr)
		if err := p.replace(slot); err != nil {
			err = fmt.Errorf("replace container %s: %w", container.Container.ID, err)
			log.Printf("[-] [CONTAINER_REPLACEMENT_FAILED] [slot=%d] [%v]", slot, err)
			p.repairs.Go(func() {
				defer capacityReleased()
				p.recoverSlot(slot)
			})
			return errors.Join(preparationErr, err)
		}
	}
	p.idle <- slot
	capacityReleased()
	return preparationErr
}

func (p *ContainerPool) recoverSlot(slot int) {
	for delay := time.Second; ; delay = min(2*delay, 30*time.Second) {
		select {
		case <-p.ctx.Done():
			return
		case <-time.After(delay):
		}
		if err := p.replace(slot); err != nil {
			log.Printf("[-] [CONTAINER_REPLACEMENT_FAILED] [slot=%d] [%v]", slot, err)
			continue
		}
		p.idle <- slot
		return
	}
}

func (p *ContainerPool) replace(slot int) error {
	previous := p.slots[slot]
	if previous != nil {
		if err := p.removeRecorder(previous); err != nil {
			return err
		}
		if err := p.remove(previous.Container.ID); err != nil {
			return err
		}
		p.slots[slot] = nil
	}
	replacement, err := p.start()
	p.slots[slot] = replacement
	return err
}

func (p *ContainerPool) removeRecorder(container *StartedService) error {
	if container.recorderID != "" {
		if err := p.remove(container.recorderID); err != nil {
			return fmt.Errorf("remove video recorder: %w", err)
		}
		container.recorderID = ""
	}
	return nil
}

func (p *ContainerPool) recordVideo(ctx context.Context, container *StartedService, requestID uint64, caps session.Caps) (func() error, error) {
	p.lifecycle.RLock()
	defer p.lifecycle.RUnlock()
	if err := context.Cause(p.ctx); err != nil {
		return nil, err
	}
	id, err := container.startRecorder(ctx, requestID, caps)
	container.recorderID = id
	if err != nil {
		return nil, err
	}
	return func() error {
		p.lifecycle.RLock()
		defer p.lifecycle.RUnlock()
		if container.recorderID == "" {
			return errors.New("video recorder was removed before finalization")
		}
		stopped, err := stopVideoContainer(context.Background(), p.docker.Client, requestID, id, p.docker.Environment)
		if stopped {
			container.recorderID = ""
		}
		return err
	}, nil
}

func waitWebDriver(ctx context.Context, endpoint *url.URL) error {
	base := *endpoint
	status := base.JoinPath("status").String()
	ticker := time.NewTicker(200 * time.Millisecond)
	defer ticker.Stop()
	for {
		req, err := http.NewRequestWithContext(ctx, http.MethodGet, status, nil)
		if err != nil {
			return err
		}
		resp, err := http.DefaultClient.Do(req)
		if err == nil {
			var result struct {
				Value struct {
					Ready *bool `json:"ready"`
					Build struct {
						Version string `json:"version"`
					} `json:"build"`
				} `json:"value"`
			}
			err = json.NewDecoder(resp.Body).Decode(&result)
			resp.Body.Close()
			if resp.StatusCode == http.StatusNotFound && base.Path == "" {
				base.Path = "/wd/hub"
				status = base.JoinPath("status").String()
				continue
			}
			// Appium 1.x reports its build version without a W3C ready field.
			ready := result.Value.Ready
			if err == nil && resp.StatusCode == http.StatusOK && ((ready != nil && *ready) ||
				(ready == nil && strings.HasPrefix(result.Value.Build.Version, "1."))) {
				if endpoint.Path != base.Path {
					endpoint.Path = base.Path
				}
				return nil
			}
		}
		select {
		case <-ctx.Done():
			return fmt.Errorf("waiting for WebDriver %s: %w", status, ctx.Err())
		case <-ticker.C:
		}
	}
}

type reusedSessionStart func() (*StartedService, error)

func (start reusedSessionStart) StartWithCancel() (*StartedService, error) { return start() }

func (p *ContainerPool) Find(caps session.Caps, requestID uint64) (Starter, bool) {
	matches, unsupported := p.CheckCapabilities(caps)
	if !matches || len(unsupported) > 0 {
		return nil, false
	}

	return reusedSessionStart(func() (*StartedService, error) {
		var slot int
		select {
		case <-p.ctx.Done():
			return nil, context.Cause(p.ctx)
		case slot = <-p.idle:
		}
		p.lifecycle.RLock()
		defer p.lifecycle.RUnlock()
		if err := context.Cause(p.ctx); err != nil {
			return nil, err
		}
		container := p.slots[slot]
		s := *container
		s.RecordVideo = func(ctx context.Context, requestID uint64, caps session.Caps) (func() error, error) {
			return p.recordVideo(ctx, container, requestID, caps)
		}
		since := time.Now().UTC().Format(time.RFC3339Nano)
		s.Cancel = func() {
			if (p.docker.SaveAllLogs || caps.Log) && p.docker.LogOutputDir != "" {
				ctx, cancel := context.WithTimeout(context.Background(), p.docker.SessionDeleteTimeout)
				defer cancel()
				p.docker.copyLogs(ctx, requestID, s.Container.ID, caps.LogName, since)
			}
		}
		s.ReleaseContainer = func(err error, capacityReleased func()) error {
			return p.release(slot, err, capacityReleased)
		}
		return &s, nil
	}), true
}

// Match the pool's single browser version using the default and prefix rules from Config.Find.
// The session handler has already normalized browserVersion.
func (p *ContainerPool) matchesBrowser(caps session.Caps) bool {
	version := caps.Version
	if version == "" {
		version = p.defaultVersion
	}
	return caps.BrowserName() == p.docker.Name && version != "" && strings.HasPrefix(p.docker.Version, version)
}

// CheckCapabilities distinguishes a missing browser from options that cannot
// be changed once the container has started. Never include client values.
func (p *ContainerPool) CheckCapabilities(caps session.Caps) (browserMatches bool, unsupported []string) {
	if !p.matchesBrowser(caps) {
		return false, nil
	}
	reject := func(name string, incompatible bool) {
		if incompatible {
			unsupported = append(unsupported, name)
		}
	}
	reject("screenResolution", caps.ScreenResolution != p.docker.ScreenResolution)
	reject("enableVNC", caps.VNC)
	reject("skin", caps.Skin != "")
	reject("timeZone", caps.TimeZone != "")
	reject("containerHostname", caps.ContainerHostname != "")
	reject("applicationContainers", len(caps.ApplicationContainers) > 0)
	reject("additionalNetworks", len(caps.AdditionalNetworks) > 0)
	reject("hostsEntries", len(caps.HostsEntries) > 0)
	reject("dnsServers", len(caps.DNSServers) > 0)

	for _, env := range caps.Env {
		if !strings.HasPrefix(env, "VERBOSE=") && !slices.Contains(p.docker.Service.Env, env) {
			unsupported = append(unsupported, "env")
			break
		}
	}
	return true, unsupported
}
