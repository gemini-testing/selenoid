package service

import (
	"context"
	"errors"
	"fmt"
	"log"
	"net"
	"net/url"
	"os"
	"path/filepath"
	"slices"
	"strconv"
	"strings"
	"time"

	"github.com/aerokube/selenoid/info"
	"github.com/docker/docker/api/types"

	"github.com/aerokube/selenoid/config"
	"github.com/aerokube/selenoid/session"
	ctr "github.com/docker/docker/api/types/container"
	"github.com/docker/docker/api/types/mount"
	"github.com/docker/docker/api/types/network"
	"github.com/docker/docker/api/types/strslice"
	"github.com/docker/docker/api/types/versions"
	"github.com/docker/docker/client"
	"github.com/docker/docker/pkg/stdcopy"
	"github.com/docker/go-connections/nat"
	"github.com/docker/go-units"
)

const (
	sysAdmin               = "SYS_ADMIN"
	protectedFileTarget    = "/run/selenoid/browser-secret"
	overrideVideoOutputDir = "OVERRIDE_VIDEO_OUTPUT_DIR"
)

var (
	ErrBrowserContainerStart = errors.New("browser container startup failed")
	ErrVideoRecorderStart    = errors.New("video recorder startup failed")
)

var ports = struct {
	VNC, Devtools, Fileserver, Clipboard string
}{
	VNC:        "5900",
	Devtools:   "7070",
	Fileserver: "8080",
	Clipboard:  "9090",
}

// MemLimit - memory limit for Docker container
type MemLimit int64

func (limit *MemLimit) String() string {
	return units.HumanSize(float64(*limit))
}

func (limit *MemLimit) Set(s string) error {
	v, err := units.RAMInBytes(s)
	if err != nil {
		return fmt.Errorf("set memory limit: %v", err)
	}
	*limit = MemLimit(v)
	return nil
}

// CpuLimit - CPU limit for Docker container
type CpuLimit int64

func (limit *CpuLimit) String() string {
	return strconv.FormatFloat(float64(*limit/1000000000), 'f', -1, 64)
}

func (limit *CpuLimit) Set(s string) error {
	v, err := strconv.ParseFloat(s, 64)
	if err != nil {
		return fmt.Errorf("set cpu limit: %v", err)
	}
	*limit = CpuLimit(v * 1000000000)
	return nil
}

// Docker - docker container manager
type Docker struct {
	ServiceBase
	Environment
	session.Caps
	LogConfig *ctr.LogConfig
	Client    *client.Client
}

type portConfig struct {
	SeleniumPort   nat.Port
	FileserverPort nat.Port
	ClipboardPort  nat.Port
	DevtoolsPort   nat.Port
	VNCPort        nat.Port
	PortBindings   nat.PortMap
	ExposedPorts   map[nat.Port]struct{}
}

type containerStartMode uint8

const (
	startForSession containerStartMode = iota
	startForPool
)

// StartWithCancel - Starter interface implementation
func (d *Docker) StartWithCancel() (*StartedService, error) {
	return d.start(context.Background(), startForSession, func(u *url.URL) error {
		return wait(u.String(), d.StartupTimeout)
	}, func(id string) error {
		return removeContainer(context.Background(), d.Client, d.RequestId, id, d.Environment)
	})
}

func (d *Docker) start(ctx context.Context, mode containerStartMode, ready func(*url.URL) error, remove func(string) error) (*StartedService, error) {
	portConfig, err := getPortConfig(d.Service, d.Caps, d.Environment)
	if err != nil {
		return nil, fmt.Errorf("configuring ports: %v", err)
	}
	mem, err := getMemory(d.Service, d.Environment)
	if err != nil {
		return nil, fmt.Errorf("invalid memory limit: %v", err)
	}
	cpu, err := getCpu(d.Service, d.Environment)
	if err != nil {
		return nil, fmt.Errorf("invalid CPU limit: %v", err)
	}
	selenium := portConfig.SeleniumPort
	fileserver := portConfig.FileserverPort
	clipboard := portConfig.ClipboardPort
	vnc := portConfig.VNCPort
	devtools := portConfig.DevtoolsPort
	requestId := d.RequestId
	image := d.Service.Image
	log.Printf("[%d] [CREATING_CONTAINER] [%s]", requestId, image)
	hostConfig := ctr.HostConfig{
		Binds:        d.Service.Volumes,
		AutoRemove:   true,
		PortBindings: portConfig.PortBindings,
		LogConfig:    getLogConfig(*d.LogConfig, d.Caps),
		NetworkMode:  ctr.NetworkMode(d.Network),
		Tmpfs:        d.Service.Tmpfs,
		ShmSize:      getShmSize(d.Service),
		Privileged:   d.Privileged,
		Resources: ctr.Resources{
			Memory:   mem,
			NanoCPUs: cpu,
		},
		ExtraHosts: getExtraHosts(d.Service, d.Caps),
	}
	hostConfig.PublishAllPorts = d.Service.PublishAllPorts
	if len(d.Caps.DNSServers) > 0 {
		hostConfig.DNS = d.Caps.DNSServers
	}
	if !d.Privileged {
		hostConfig.CapAdd = strslice.StrSlice{sysAdmin}
	}
	if len(d.ApplicationContainers) > 0 {
		hostConfig.Links = d.ApplicationContainers
	}
	if len(d.Service.Sysctl) > 0 {
		hostConfig.Sysctls = d.Service.Sysctl
	}
	if d.Environment.PidMode != "" {
		hostConfig.PidMode = ctr.PidMode(d.Environment.PidMode)
	}
	if err := d.configureProtectedFile(&hostConfig); err != nil {
		return nil, err
	}
	cl := d.Client
	cfg := &ctr.Config{
		Image:        image.(string),
		Env:          getBrowserEnv(d.ServiceBase, d.Caps),
		ExposedPorts: portConfig.ExposedPorts,
		Labels:       getLabels(d.Service, d.Caps),
	}
	hn := getContainerHostname(d.Caps)
	if hn != "" {
		cfg.Hostname = hn
	}
	container, err := cl.ContainerCreate(ctx,
		cfg,
		&hostConfig,
		&network.NetworkingConfig{}, nil, "")
	if err != nil {
		return nil, fmt.Errorf("%w: create container: %w", ErrBrowserContainerStart, err)
	}
	browserContainerStartTime := time.Now()
	browserContainerId := container.ID
	cleanupFailedStart := func(startErr error) (*StartedService, error) {
		cleanupErr := remove(browserContainerId)
		if mode == startForPool && cleanupErr != nil {
			// The pool keeps ownership until it can confirm removal.
			return &StartedService{Container: &session.Container{ID: browserContainerId}}, errors.Join(startErr, cleanupErr)
		}
		return nil, errors.Join(startErr, cleanupErr)
	}

	videoContainerId := ""
	log.Printf("[%d] [STARTING_CONTAINER] [%s] [%s]", requestId, image, browserContainerId)
	err = cl.ContainerStart(ctx, browserContainerId, ctr.StartOptions{})
	if err != nil {
		return cleanupFailedStart(fmt.Errorf("%w: start container: %w", ErrBrowserContainerStart, err))
	}
	log.Printf("[%d] [CONTAINER_STARTED] [%s] [%s] [%.2fs]", requestId, image, browserContainerId, info.SecondsSince(browserContainerStartTime))

	if len(d.AdditionalNetworks) > 0 {
		for _, networkName := range d.AdditionalNetworks {
			err = cl.NetworkConnect(ctx, networkName, browserContainerId, nil)
			if err != nil {
				return nil, fmt.Errorf("failed to connect container %s to network %s: %v", browserContainerId, networkName, err)
			}
		}
	}

	stat, err := cl.ContainerInspect(ctx, browserContainerId)
	if err != nil {
		return cleanupFailedStart(fmt.Errorf("inspect container %s: %w", browserContainerId, err))
	}
	servicePort := d.Service.Port
	pc := map[string]nat.Port{
		servicePort:      selenium,
		ports.VNC:        vnc,
		ports.Devtools:   devtools,
		ports.Fileserver: fileserver,
		ports.Clipboard:  clipboard,
	}
	hostPort := getHostPort(d.Environment, servicePort, d.Caps, stat, pc)
	u := &url.URL{Scheme: "http", Host: hostPort.Selenium, Path: d.Service.Path}

	if d.Video {
		videoContainerId, err = startVideoContainer(ctx, cl, requestId, stat, d.Environment, d.ServiceBase, d.Caps)
		if err != nil {
			return cleanupFailedStart(err)
		}
	}

	serviceStartTime := time.Now()
	err = ready(u)
	if err != nil {
		if videoContainerId != "" {
			stopVideoContainer(ctx, cl, requestId, videoContainerId, d.Environment)
		}
		return cleanupFailedStart(fmt.Errorf("wait: %w", err))
	}
	log.Printf("[%d] [SERVICE_STARTED] [%s] [%s] [%.2fs]", requestId, image, browserContainerId, info.SecondsSince(serviceStartTime))
	log.Printf("[%d] [PROXY_TO] [%s] [%s]", requestId, browserContainerId, u.String())

	var publishedPortsInfo map[string]string
	if d.Service.PublishAllPorts {
		publishedPortsInfo = getContainerPorts(stat)
	}

	var origin string
	if stat.Config != nil {
		origin = net.JoinHostPort(stat.Config.Hostname, d.Service.Port)
	}

	s := StartedService{
		Url: u,
		Container: &session.Container{
			ID:        browserContainerId,
			IPAddress: getContainerIP(d.Environment.Network, stat),
			Ports:     publishedPortsInfo,
		},
		HostPort: hostPort,
		Origin:   origin,
	}
	if mode == startForPool {
		s.startRecorder = func(ctx context.Context, requestID uint64, caps session.Caps) (string, error) {
			return startVideoContainer(ctx, cl, requestID, stat, d.Environment, d.ServiceBase, caps)
		}
		return &s, nil
	}
	s.Cancel = func() {
		if videoContainerId != "" {
			stopVideoContainer(ctx, cl, requestId, videoContainerId, d.Environment)
		}
		defer remove(browserContainerId)
		if d.LogOutputDir != "" && (d.SaveAllLogs || d.Log) {
			d.copyLogs(ctx, requestId, browserContainerId, d.LogName, "")
		}
	}
	return &s, nil
}

func (d *Docker) copyLogs(ctx context.Context, requestId uint64, browserContainerId, logName, since string) {
	r, err := d.Client.ContainerLogs(ctx, browserContainerId, ctr.LogsOptions{
		Timestamps: true,
		Since:      since,
		ShowStdout: true,
		ShowStderr: true,
	})
	if err != nil {
		log.Printf("[%d] [FAILED_TO_COPY_LOGS] [%s] [Failed to capture container logs: %v]", requestId, browserContainerId, err)
		return
	}
	defer r.Close()
	filename := filepath.Join(d.LogOutputDir, logName)
	f, err := os.Create(filename)
	if err != nil {
		log.Printf("[%d] [FAILED_TO_COPY_LOGS] [%s] [Failed to create log file %s: %v]", requestId, browserContainerId, filename, err)
		return
	}
	defer f.Close()
	_, err = stdcopy.StdCopy(f, f, r)
	if err != nil {
		log.Printf("[%d] [FAILED_TO_COPY_LOGS] [%s] [Failed to copy data to log file %s: %v]", requestId, browserContainerId, filename, err)
	}
}

func getPortConfig(service *config.Browser, caps session.Caps, env Environment) (*portConfig, error) {
	selenium, err := nat.NewPort("tcp", service.Port)
	if err != nil {
		return nil, fmt.Errorf("new selenium port: %v", err)
	}
	fileserver, err := nat.NewPort("tcp", ports.Fileserver)
	if err != nil {
		return nil, fmt.Errorf("new fileserver port: %v", err)
	}
	clipboard, err := nat.NewPort("tcp", ports.Clipboard)
	if err != nil {
		return nil, fmt.Errorf("new clipboard port: %v", err)
	}
	exposedPorts := map[nat.Port]struct{}{selenium: {}, fileserver: {}, clipboard: {}}
	var vnc nat.Port
	if caps.VNC {
		vnc, err = nat.NewPort("tcp", ports.VNC)
		if err != nil {
			return nil, fmt.Errorf("new vnc port: %v", err)
		}
		exposedPorts[vnc] = struct{}{}
	}
	devtools, err := nat.NewPort("tcp", ports.Devtools)
	if err != nil {
		return nil, fmt.Errorf("new devtools port: %v", err)
	}
	exposedPorts[devtools] = struct{}{}

	portBindings := nat.PortMap{}
	if env.IP != "" || !env.InDocker {
		portBindings[selenium] = []nat.PortBinding{{HostIP: "0.0.0.0"}}
		portBindings[fileserver] = []nat.PortBinding{{HostIP: "0.0.0.0"}}
		portBindings[clipboard] = []nat.PortBinding{{HostIP: "0.0.0.0"}}
		portBindings[devtools] = []nat.PortBinding{{HostIP: "0.0.0.0"}}
		if caps.VNC {
			portBindings[vnc] = []nat.PortBinding{{HostIP: "0.0.0.0"}}
		}
	}
	return &portConfig{
		SeleniumPort:   selenium,
		FileserverPort: fileserver,
		ClipboardPort:  clipboard,
		VNCPort:        vnc,
		DevtoolsPort:   devtools,
		PortBindings:   portBindings,
		ExposedPorts:   exposedPorts}, nil
}

const (
	tag    = "tag"
	labels = "labels"
)

func getLogConfig(logConfig ctr.LogConfig, caps session.Caps) ctr.LogConfig {
	if logConfig.Config != nil {
		_, ok := logConfig.Config[tag]
		if caps.TestName != "" && !ok {
			logConfig.Config[tag] = caps.TestName
		}
		_, ok = logConfig.Config[labels]
		if len(caps.Labels) > 0 && !ok {
			var joinedLabels []string
			for k, v := range caps.Labels {
				joinedLabels = append(joinedLabels, fmt.Sprintf("%s=%s", k, v))
			}
			logConfig.Config[labels] = strings.Join(joinedLabels, ",")
		}
	}
	return logConfig
}

func getTimeZone(service ServiceBase, caps session.Caps) *time.Location {
	timeZone := time.Local
	if caps.TimeZone != "" {
		tz, err := time.LoadLocation(caps.TimeZone)
		if err != nil {
			log.Printf("[%d] [BAD_TIMEZONE] [%s]", service.RequestId, caps.TimeZone)
		} else {
			timeZone = tz
		}
	}
	return timeZone
}

func getBrowserEnv(service ServiceBase, caps session.Caps) []string {
	env := getEnv(service, caps)
	// Some browser images enable verbose driver logs unless VERBOSE is explicitly empty.
	if service.Service.ProtectedFile != "" && slices.Contains(caps.Env, "VERBOSE=") {
		env = slices.DeleteFunc(env, func(value string) bool { return strings.HasPrefix(value, "VERBOSE=") })
		env = append(env, "VERBOSE=")
	}
	return env
}

func getEnv(service ServiceBase, caps session.Caps) []string {
	env := []string{
		fmt.Sprintf("TZ=%s", getTimeZone(service, caps)),
		fmt.Sprintf("SCREEN_RESOLUTION=%s", caps.ScreenResolution),
		fmt.Sprintf("ENABLE_VNC=%v", caps.VNC),
		fmt.Sprintf("ENABLE_VIDEO=%v", caps.Video),
	}
	if caps.Skin != "" {
		env = append(env, fmt.Sprintf("SKIN=%s", caps.Skin))
	}
	if caps.VideoCodec != "" {
		env = append(env, fmt.Sprintf("CODEC=%s", caps.VideoCodec))
	}
	env = append(env, service.Service.Env...)
	// Session variables can affect the browser entrypoint before it drops privileges.
	if service.Service.ProtectedFile == "" {
		env = append(env, caps.Env...)
	}
	return env
}

func (d *Docker) configureProtectedFile(hostConfig *ctr.HostConfig) error {
	file := d.Service.ProtectedFile
	if file == "" {
		return nil
	}
	if d.Privileged {
		return fmt.Errorf("a protected browser cannot run in privileged mode")
	}
	if !slices.Contains([]string{"", "private", "host"}, d.PidMode) {
		return fmt.Errorf("unsupported PID mode for a protected browser: %q", d.PidMode)
	}
	if !filepath.IsAbs(file) {
		return fmt.Errorf("a protected browser requires an absolute host file path")
	}

	hostConfig.SecurityOpt = append(hostConfig.SecurityOpt, "no-new-privileges")
	// The recorder inherits Service.Volumes, so keep this mount on the browser host config.
	hostConfig.Mounts = append(hostConfig.Mounts, mount.Mount{
		Type: mount.TypeBind, Source: file, Target: protectedFileTarget, ReadOnly: true,
	})
	return nil
}

func getShmSize(service *config.Browser) int64 {
	if service.ShmSize > 0 {
		return service.ShmSize
	}
	return int64(268435456)
}

func getMemory(service *config.Browser, env Environment) (int64, error) {
	if service.Mem != "" {
		var mem MemLimit
		err := mem.Set(service.Mem)
		if err != nil {
			return 0, fmt.Errorf("parse memory limit: %v", err)
		}
		return int64(mem), nil
	}
	return env.Memory, nil
}

func getCpu(service *config.Browser, env Environment) (int64, error) {
	if service.Cpu != "" {
		var cpu CpuLimit
		err := cpu.Set(service.Cpu)
		if err != nil {
			return 0, fmt.Errorf("parse CPU limit: %v", err)
		}
		return int64(cpu), nil
	}
	return env.CPU, nil
}

func getContainerHostname(caps session.Caps) string {
	if caps.ContainerHostname != "" {
		return caps.ContainerHostname
	}
	return ""
}

func getExtraHosts(service *config.Browser, caps session.Caps) []string {
	extraHosts := service.Hosts
	if len(caps.HostsEntries) > 0 {
		extraHosts = append(caps.HostsEntries, extraHosts...)
	}
	return extraHosts
}

func getLabels(service *config.Browser, caps session.Caps) map[string]string {
	labels := make(map[string]string)
	if caps.TestName != "" {
		labels["name"] = caps.TestName
	}
	for k, v := range service.Labels {
		labels[k] = v
	}
	if len(caps.Labels) > 0 {
		for k, v := range caps.Labels {
			labels[k] = v
		}
	}
	return labels
}

func getHostPort(env Environment, servicePort string, caps session.Caps, stat types.ContainerJSON, pc map[string]nat.Port) session.HostPort {
	fn := func(containerPort string, port nat.Port) string {
		return ""
	}
	if env.IP == "" {
		if env.InDocker {
			containerIP := getContainerIP(env.Network, stat)
			fn = func(containerPort string, port nat.Port) string {
				return net.JoinHostPort(containerIP, containerPort)
			}
		} else {
			fn = func(containerPort string, port nat.Port) string {
				return net.JoinHostPort("127.0.0.1", stat.NetworkSettings.Ports[port][0].HostPort)
			}
		}
	} else {
		fn = func(containerPort string, port nat.Port) string {
			return net.JoinHostPort(env.IP, stat.NetworkSettings.Ports[port][0].HostPort)
		}
	}
	hp := session.HostPort{
		Selenium:   fn(servicePort, pc[servicePort]),
		BiDi:       fn(servicePort, pc[servicePort]),
		Fileserver: fn(ports.Fileserver, pc[ports.Fileserver]),
		Clipboard:  fn(ports.Clipboard, pc[ports.Clipboard]),
		Devtools:   fn(ports.Devtools, pc[ports.Devtools]),
	}

	if caps.VNC {
		hp.VNC = fn(ports.VNC, pc[ports.VNC])
	}

	return hp
}

func getContainerPorts(stat types.ContainerJSON) map[string]string {
	ns := stat.NetworkSettings

	var exposedPorts = make(map[string]string)

	if len(ns.Ports) > 0 {
		for port, portBindings := range ns.Ports {
			exposedPorts[port.Port()] = portBindings[0].HostPort
		}
	}
	return exposedPorts
}

func getContainerIP(networkName string, stat types.ContainerJSON) string {
	ns := stat.NetworkSettings
	if ns.IPAddress != "" {
		return stat.NetworkSettings.IPAddress
	}
	if len(ns.Networks) > 0 {
		var possibleAddresses []string
		for name, nt := range ns.Networks {
			if nt.IPAddress != "" {
				if name == networkName {
					return nt.IPAddress
				}
				possibleAddresses = append(possibleAddresses, nt.IPAddress)
			}
		}
		if len(possibleAddresses) > 0 {
			return possibleAddresses[0]
		}
	}
	return ""
}

// On failure, a nonempty ID means Docker still needs to confirm removal.
func startVideoContainer(ctx context.Context, cl *client.Client, requestId uint64, browserContainer types.ContainerJSON, environ Environment, service ServiceBase, caps session.Caps) (string, error) {
	videoContainerStartTime := time.Now()
	videoContainerImage := environ.VideoContainerImage
	env := getEnv(service, caps)
	env = append(env, fmt.Sprintf("FILE_NAME=%s", caps.VideoName))
	env = append(env, fmt.Sprintf("BROWSER_CONTAINER_ID=%s", browserContainer.ID))
	videoScreenSize := caps.VideoScreenSize
	if videoScreenSize != "" {
		env = append(env, fmt.Sprintf("VIDEO_SIZE=%s", videoScreenSize))
	}
	videoFrameRate := caps.VideoFrameRate
	if videoFrameRate > 0 {
		env = append(env, fmt.Sprintf("FRAME_RATE=%d", videoFrameRate))
	}
	hostConfig := &ctr.HostConfig{
		Binds:       append([]string{fmt.Sprintf("%s:/data:rw,z", getVideoOutputDir(environ))}, service.Service.Volumes...),
		AutoRemove:  true,
		NetworkMode: ctr.NetworkMode(environ.Network),
	}
	if environ.PidMode != "" {
		hostConfig.PidMode = ctr.PidMode(environ.PidMode)
	}
	browserContainerName := getContainerIP(environ.Network, browserContainer)
	if environ.Network == DefaultContainerNetwork {
		const defaultBrowserContainerName = "browser"
		hostConfig.Links = []string{fmt.Sprintf("%s:%s", browserContainer.ID, defaultBrowserContainerName)}
		browserContainerName = defaultBrowserContainerName
	}
	env = append(env, fmt.Sprintf("BROWSER_CONTAINER_NAME=%s", browserContainerName))
	log.Printf("[%d] [CREATING_VIDEO_CONTAINER] [%s]", requestId, videoContainerImage)
	videoContainer, err := cl.ContainerCreate(ctx,
		&ctr.Config{
			Image: videoContainerImage,
			Env:   env,
		},
		hostConfig,
		&network.NetworkingConfig{}, nil, "")
	if err != nil {
		log.Printf("[%d] [VIDEO_CONTAINER_CREATE_FAILED] [%s] [%v]", requestId, videoContainerImage, err)
		return "", fmt.Errorf("%w: create video container: %w", ErrVideoRecorderStart, err)
	}

	videoContainerId := videoContainer.ID
	log.Printf("[%d] [STARTING_VIDEO_CONTAINER] [%s] [%s]", requestId, videoContainerImage, videoContainerId)
	err = cl.ContainerStart(ctx, videoContainerId, ctr.StartOptions{})
	if err != nil {
		cleanup, cancel := context.WithTimeout(context.Background(), environ.SessionDeleteTimeout)
		defer cancel()
		log.Printf("[%d] [VIDEO_CONTAINER_START_FAILED] [%s] [start video container: %v]", requestId, videoContainerId, err)
		startErr := fmt.Errorf("%w: %w", ErrVideoRecorderStart, err)
		if cleanupErr := removeContainer(cleanup, cl, requestId, videoContainerId, environ); cleanupErr != nil {
			return videoContainerId, errors.Join(startErr, cleanupErr)
		}
		return "", startErr
	}
	log.Printf("[%d] [VIDEO_CONTAINER_STARTED] [%s] [%s] [%.2fs]", requestId, videoContainerImage, videoContainerId, info.SecondsSince(videoContainerStartTime))
	return videoContainerId, nil
}

func getVideoOutputDir(env Environment) string {
	videoOutputDirOverride := os.Getenv(overrideVideoOutputDir)
	if videoOutputDirOverride != "" {
		return videoOutputDirOverride
	}
	return env.VideoOutputDir
}

func stopVideoContainer(parent context.Context, cli *client.Client, requestId uint64, id string, env Environment) (stopped bool, err error) {
	log.Printf("[%d] [STOPPING_VIDEO_CONTAINER] [%s]", requestId, id)
	ctx, cancel := context.WithTimeout(parent, env.SessionDeleteTimeout)
	defer cancel()
	err = cli.ContainerKill(ctx, id, "TERM")
	if err == nil {
		waited, failed := cli.ContainerWait(ctx, id, ctr.WaitConditionNotRunning)
		select {
		case result := <-waited:
			if result.Error != nil {
				message := result.Error.Message
				// Podman can report automatic removal in the wait body instead of returning HTTP 404.
				if message != "container has already been removed" &&
					message != fmt.Sprintf("container %s does not exist in database: no such container", id) {
					err = fmt.Errorf("wait for video recorder: %s", message)
				}
			}
		case err = <-failed:
		case <-ctx.Done():
			err = ctx.Err()
		}
	}
	// The Docker SDK disables AutoRemove below API 1.25. On newer APIs, an
	// explicit removal can conflict with the daemon's automatic cleanup.
	if !client.IsErrNotFound(err) && (err != nil || versions.LessThan(cli.ClientVersion(), "1.25")) {
		cleanup, done := context.WithTimeout(context.Background(), env.SessionDeleteTimeout)
		defer done()
		cleanupErr := removeContainer(cleanup, cli, requestId, id, env)
		if stopErr := errors.Join(err, cleanupErr); stopErr != nil {
			log.Printf("[%d] [FAILED_TO_STOP_VIDEO_CONTAINER] [%s] [%v]", requestId, id, stopErr)
			return cleanupErr == nil, stopErr
		}
	}
	log.Printf("[%d] [STOPPED_VIDEO_CONTAINER] [%s]", requestId, id)
	return true, nil
}

func removeContainer(ctx context.Context, cli *client.Client, requestId uint64, id string, env Environment) error {
	log.Printf("[%d] [REMOVING_CONTAINER] [%s]", requestId, id)

	if env.GracefulShutdown {
		timeout := 5
		stopCtx := ctx
		if deadline, ok := ctx.Deadline(); ok {
			// Reserve time for forced removal if a graceful stop stalls.
			grace := time.Until(deadline) / 2
			timeout = min(timeout, max(0, int(grace.Seconds())))
			var cancel context.CancelFunc
			stopCtx, cancel = context.WithTimeout(ctx, grace)
			defer cancel()
		}
		err := cli.ContainerStop(stopCtx, id, ctr.StopOptions{Timeout: &timeout})
		if err != nil {
			log.Printf("[%d] [FAILED_TO_STOP_CONTAINER] [%s] [%v]", requestId, id, err)
		}
	}

	err := cli.ContainerRemove(ctx, id, ctr.RemoveOptions{Force: true, RemoveVolumes: true})
	if err != nil && !client.IsErrNotFound(err) {
		log.Printf("[%d] [FAILED_TO_REMOVE_CONTAINER] [%s] [%v]", requestId, id, err)
		return err
	}
	log.Printf("[%d] [CONTAINER_REMOVED] [%s]", requestId, id)
	return nil
}
