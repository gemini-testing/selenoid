package main

import (
	"archive/zip"
	"bytes"
	"context"
	"crypto/rand"
	"encoding/hex"
	"encoding/json"
	"errors"
	"fmt"
	"io"
	"log"
	"net"
	"net/http"
	"net/http/httputil"
	"net/url"
	"os"
	"path"
	"path/filepath"
	"regexp"
	"strings"
	"sync"
	"time"

	"github.com/aerokube/selenoid/info"
	"github.com/aerokube/selenoid/wsdriver"

	"github.com/aerokube/selenoid/event"
	"github.com/aerokube/selenoid/jsonerror"
	"github.com/aerokube/selenoid/service"
	"github.com/aerokube/selenoid/session"
	"github.com/docker/docker/api/types/container"
	"github.com/docker/docker/pkg/stdcopy"
	"github.com/imdario/mergo"
	"golang.org/x/net/websocket"
)

const slash = "/"

var (
	httpClient = &http.Client{
		CheckRedirect: func(req *http.Request, via []*http.Request) error {
			return http.ErrUseLastResponse
		},
	}
	num     uint64
	numLock sync.RWMutex
)

type request struct {
	*http.Request
}

type sess struct {
	addr string
	id   string
}

type ReverseProxyOpts struct {
	status          string
	useOriginalPath bool
}

// TODO There is simpler way to do this
func (r request) localaddr() string {
	addr := r.Context().Value(http.LocalAddrContextKey).(net.Addr).String()
	_, port, _ := net.SplitHostPort(addr)
	return net.JoinHostPort("127.0.0.1", port)
}

func (r request) session(id string) *sess {
	return &sess{r.localaddr(), id}
}

func (s *sess) url() string {
	return fmt.Sprintf("http://%s/wd/hub/session/%s", s.addr, s.id)
}

func (s *sess) Delete(requestId uint64) {
	log.Printf("[%d] [SESSION_TIMED_OUT] [%s]", requestId, s.id)
	r, err := http.NewRequest(http.MethodDelete, s.url(), nil)
	if err != nil {
		log.Printf("[%d] [DELETE_FAILED] [%s] [%v]", requestId, s.id, err)
		return
	}
	ctx, cancel := context.WithTimeout(context.Background(), sessionDeleteTimeout)
	defer cancel()
	resp, err := httpClient.Do(r.WithContext(ctx))
	if resp != nil {
		defer resp.Body.Close()
	}
	if err == nil && resp.StatusCode == http.StatusOK {
		return
	}
	if err != nil {
		log.Printf("[%d] [DELETE_FAILED] [%s] [%v]", requestId, s.id, err)
	} else {
		log.Printf("[%d] [DELETE_FAILED] [%s] [%s]", requestId, s.id, resp.Status)
	}
}

func serial() uint64 {
	numLock.Lock()
	defer numLock.Unlock()
	id := num
	num++
	return id
}

func getSerial() uint64 {
	numLock.RLock()
	defer numLock.RUnlock()
	return num
}

func create(w http.ResponseWriter, r *http.Request) {
	sessionStartTime := time.Now()
	requestId := serial()
	if id := r.Header.Get("X-Request-ID"); safeIdentifier.MatchString(id) {
		log.Printf("[%d] [REQUEST_ID] [%s]", requestId, id)
	}
	user, remote := info.RequestInfo(r)
	body, err := io.ReadAll(r.Body)
	_ = r.Body.Close()
	if err != nil {
		log.Printf("[%d] [ERROR_READING_REQUEST] [%v]", requestId, err)
		jsonerror.InvalidArgument(err).Encode(w)
		queue.Drop()
		return
	}
	var browser struct {
		Caps    session.Caps `json:"desiredCapabilities"`
		W3CCaps struct {
			Caps       session.Caps    `json:"alwaysMatch"`
			FirstMatch []*session.Caps `json:"firstMatch"`
		} `json:"capabilities"`
	}
	err = json.Unmarshal(body, &browser)
	if err != nil {
		log.Printf("[%d] [BAD_JSON_FORMAT] [%v]", requestId, err)
		jsonerror.InvalidArgument(err).Encode(w)
		queue.Drop()
		return
	}
	if browser.W3CCaps.Caps.BrowserName() != "" && browser.Caps.BrowserName() == "" {
		browser.Caps = browser.W3CCaps.Caps
	}
	firstMatchCaps := browser.W3CCaps.FirstMatch
	if len(firstMatchCaps) == 0 {
		firstMatchCaps = append(firstMatchCaps, &session.Caps{})
	}
	var caps session.Caps
	var starter service.Starter
	var ok bool
	var sessionTimeout time.Duration
	var finalVideoName, finalLogName string
	var code, reason string
	for i, fmc := range firstMatchCaps {
		caps = browser.Caps
		_ = mergo.Merge(&caps, *fmc)
		caps.ProcessExtensionCapabilities()
		sessionTimeout, err = getSessionTimeout(caps.SessionTimeout, maxTimeout, timeout)
		if err != nil {
			log.Printf("[%d] [BAD_SESSION_TIMEOUT] [%s]", requestId, err)
			writeInvalidCapabilities(w, err)
			queue.Drop()
			return
		}
		resolution, err := getScreenResolution(caps.ScreenResolution)
		if err != nil {
			log.Printf("[%d] [BAD_SCREEN_RESOLUTION] [%s]", requestId, err)
			writeInvalidCapabilities(w, err)
			queue.Drop()
			return
		}
		caps.ScreenResolution = resolution
		videoScreenSize, err := getVideoScreenSize(caps.VideoScreenSize, resolution)
		if err != nil {
			log.Printf("[%d] [BAD_VIDEO_SCREEN_SIZE] [%s]", requestId, err)
			writeInvalidCapabilities(w, err)
			queue.Drop()
			return
		}
		caps.VideoScreenSize = videoScreenSize
		finalVideoName = caps.VideoName
		if caps.Video && !disableDocker {
			caps.VideoName = getTemporaryFileName(videoOutputDir, videoFileExtension)
		}
		finalLogName = caps.LogName
		if logOutputDir != "" && (saveAllLogs || caps.Log) {
			caps.LogName = getTemporaryFileName(logOutputDir, logFileExtension)
		}
		starter, ok = manager.Find(caps, requestId)
		if ok {
			break
		}
		// A later firstMatch entry can still succeed. Keep the first rejection
		// for a matching browser rather than reporting an unrelated version.
		if pool, pooled := manager.(*service.ContainerPool); pooled && reason == "" {
			_, fields := pool.CheckCapabilities(caps)
			if len(fields) == 0 {
				continue
			}
			code, reason = reuseRejection(fields, caps.ScreenResolution)
			if len(firstMatchCaps) > 1 {
				reason = fmt.Sprintf("firstMatch[%d]: %s", i, reason)
			}
		}
	}
	if !ok {
		if reason == "" {
			code = "ENVIRONMENT_NOT_AVAILABLE"
			reason = unavailableBrowser(caps, len(firstMatchCaps))
		}
		log.Printf("[%d] [ENVIRONMENT_NOT_AVAILABLE] [%s] [%q]", requestId, code, reason)
		w.Header().Set(sessionErrorHeader, code)
		jsonerror.InvalidArgument(errors.New(reason)).Encode(w)
		queue.Drop()
		return
	}
	startedService, err := starter.StartWithCancel()
	if err != nil {
		log.Printf("[%d] [SERVICE_STARTUP_FAILED] [%v]", requestId, err)
		writeServiceStartupError(w, err)
		queue.Drop()
		return
	}
	u := startedService.Url
	var stopVideo func() error
	var videoErr error
	cancel := func() {
		if stopVideo != nil {
			videoErr = stopVideo()
		}
		startedService.Cancel()
	}
	created, webdriverAttempted := false, false
	defer func() {
		if created {
			return
		}
		if startedService.ReleaseContainer == nil {
			queue.Drop()
			cancel()
			return
		}
		cancel()
		if startedService.RecordVideo != nil && caps.Video {
			_ = os.Remove(filepath.Join(videoOutputDir, caps.VideoName))
		}
		var reason error
		if webdriverAttempted {
			reason = errors.New("could not confirm WebDriver session creation")
		}
		_ = startedService.ReleaseContainer(reason, queue.Drop)
	}()
	if caps.Video && startedService.RecordVideo != nil {
		ctx, done := context.WithTimeout(r.Context(), serviceStartupTimeout)
		stopVideo, err = startedService.RecordVideo(ctx, requestId, caps)
		done()
		if err != nil {
			writeServiceStartupError(w, err)
			return
		}
	}
	host := "localhost"
	if startedService.Origin != "" {
		host = startedService.Origin
	}

	var resp *http.Response
	i := 1
	webdriverAttempted = true
	for ; ; i++ {
		r.URL.Host, r.URL.Path = u.Host, path.Join(u.Path, r.URL.Path)
		newBody := removeSelenoidOptions(body)
		req, _ := http.NewRequest(http.MethodPost, r.URL.String(), bytes.NewReader(newBody))
		contentType := r.Header.Get("Content-Type")
		if len(contentType) > 0 {
			req.Header.Set("Content-Type", contentType)
		}
		req.Host = host
		ctx, done := context.WithTimeout(r.Context(), newSessionAttemptTimeout)
		defer done()
		log.Printf("[%d] [SESSION_ATTEMPTED] [%s] [%d]", requestId, u.String(), i)
		rsp, err := httpClient.Do(req.WithContext(ctx))
		select {
		case <-ctx.Done():
			if rsp != nil {
				_ = rsp.Body.Close()
			}
			switch ctx.Err() {
			case context.DeadlineExceeded:
				log.Printf("[%d] [SESSION_ATTEMPT_TIMED_OUT] [%s]", requestId, newSessionAttemptTimeout)
				if !reuseContainers && i < retryCount {
					continue
				}
				writeSessionTimeout(w, requestId, u.String(), http.StatusInternalServerError)
			case context.Canceled:
				log.Printf("[%d] [CLIENT_DISCONNECTED] [%s] [%s] [%.2fs]", requestId, user, remote, info.SecondsSince(sessionStartTime))
			}
			return
		default:
		}
		if err != nil {
			if rsp != nil {
				_ = rsp.Body.Close()
			}
			log.Printf("[%d] [SESSION_FAILED] [%s] [%s]", requestId, u.String(), err)
			jsonerror.SessionNotCreated(err).Encode(w)
			return
		}
		if rsp.StatusCode == http.StatusNotFound && u.Path == "" {
			_ = rsp.Body.Close()
			u.Path = "/wd/hub"
			continue
		}
		resp = rsp
		break
	}
	defer resp.Body.Close()
	var s struct {
		Value struct {
			ID string `json:"sessionId"`
		}
		ID string `json:"sessionId"`
	}
	location := resp.Header.Get("Location")
	if location != "" {
		l, err := url.Parse(location)
		if err == nil {
			fragments := strings.Split(l.Path, slash)
			s.ID = fragments[len(fragments)-1]
			u := &url.URL{
				Scheme: "http",
				Host:   hostname,
				Path:   path.Join("/wd/hub/session", s.ID),
			}
			w.Header().Add("Location", u.String())
			w.WriteHeader(resp.StatusCode)
		}
	} else {
		body, err := io.ReadAll(resp.Body)
		if err != nil {
			if errors.Is(err, context.DeadlineExceeded) {
				writeSessionTimeout(w, requestId, u.String(), resp.StatusCode)
				return
			}
			log.Printf("[%d] [ERROR_READING_RESPONSE] [%v]", requestId, err)
			w.WriteHeader(resp.StatusCode)
			return
		}
		if resp.StatusCode == http.StatusInternalServerError {
			if kind := driverErrorKind(body); kind != "" {
				log.Printf("[%d] [SESSION_FAILED] [%s] [%d] [%s]", requestId, u.String(), resp.StatusCode, kind)
				w.Header().Set(sessionErrorHeader, "WEBDRIVER_SESSION_FAILED")
				w.Header().Set("Content-Type", "application/json; charset=utf-8")
				w.WriteHeader(resp.StatusCode)
				_, _ = w.Write(body)
				return
			}
		}
		newBody, sessionId, err := processBody(body, r.Host)
		if err != nil {
			log.Printf("[%d] [ERROR_PROCESSING_RESPONSE] [%v]", requestId, err)
			w.WriteHeader(resp.StatusCode)
			return
		}
		resp.Body = io.NopCloser(bytes.NewReader(newBody))
		resp.ContentLength = int64(len(newBody))
		w.WriteHeader(resp.StatusCode)
		_, _ = w.Write(newBody)
		s.ID = sessionId
	}
	if s.ID == "" {
		log.Printf("[%d] [SESSION_FAILED] [%s] [%s]", requestId, u.String(), resp.Status)
		return
	}
	sess := &session.Session{
		Quota:     user,
		Caps:      caps,
		URL:       u,
		Container: startedService.Container,
		HostPort:  startedService.HostPort,
		Origin:    startedService.Origin,
		Timeout:   sessionTimeout,
		TimeoutCh: onTimeout(sessionTimeout, func() {
			request{r}.session(s.ID).Delete(requestId)
		}),
		Started: time.Now()}
	cancelAndRenameFiles := func() {
		cancel()
		sessionId := preprocessSessionId(s.ID)
		e := event.Event{
			RequestId: requestId,
			SessionId: sessionId,
			Session:   sess,
		}
		if videoErr != nil {
			_ = os.Remove(filepath.Join(videoOutputDir, caps.VideoName))
		} else if caps.Video && !disableDocker {
			oldVideoName := filepath.Join(videoOutputDir, caps.VideoName)
			if finalVideoName == "" {
				finalVideoName = sessionId + videoFileExtension
				e.Session.Caps.VideoName = finalVideoName
			}
			newVideoName := filepath.Join(videoOutputDir, finalVideoName)
			err := os.Rename(oldVideoName, newVideoName)
			if err != nil {
				videoErr = fmt.Errorf("could not save video for session %s", s.ID)
				log.Printf("[%d] [VIDEO_ERROR] [%s]", requestId, fmt.Sprintf("Failed to rename %s to %s: %v", oldVideoName, newVideoName, err))
			} else {
				createdFile := event.CreatedFile{
					Event: e,
					Name:  newVideoName,
					Type:  "video",
				}
				event.FileCreated(createdFile)
			}
		}
		if logOutputDir != "" && (saveAllLogs || caps.Log) {
			//The following logic will fail if -capture-driver-logs is enabled and a session is requested in driver mode.
			//Specifying both -log-output-dir and -capture-driver-logs in that case is considered a misconfiguration.
			oldLogName := filepath.Join(logOutputDir, caps.LogName)
			if finalLogName == "" {
				finalLogName = sessionId + logFileExtension
				e.Session.Caps.LogName = finalLogName
			}
			newLogName := filepath.Join(logOutputDir, finalLogName)
			err := os.Rename(oldLogName, newLogName)
			if err != nil {
				log.Printf("[%d] [LOG_ERROR] [%s]", requestId, fmt.Sprintf("Failed to rename %s to %s: %v", oldLogName, newLogName, err))
			} else {
				createdFile := event.CreatedFile{
					Event: e,
					Name:  newLogName,
					Type:  "log",
				}
				event.FileCreated(createdFile)
			}
		}
		event.SessionStopped(event.StoppedSession{Event: e})
	}
	sess.Cancel = cancelAndRenameFiles
	if reuseContainers {
		sess.ReleaseContainer = func(reason error, capacityReleased func()) error {
			releaseErr := startedService.ReleaseContainer(reason, capacityReleased)
			return errors.Join(videoErr, releaseErr)
		}
		sess.Lifetime, sess.End = context.WithCancel(context.Background())
	}
	sessions.Put(s.ID, sess)
	queue.Create()
	created = true
	log.Printf("[%d] [SESSION_CREATED] [%s] [%d] [%.2fs]", requestId, s.ID, i, info.SecondsSince(sessionStartTime))
}

func removeSelenoidOptions(input []byte) []byte {
	body := make(map[string]interface{})
	_ = json.Unmarshal(input, &body)
	const selenoidOptions = "selenoid:options"
	if raw, ok := body["desiredCapabilities"]; ok {
		if dc, ok := raw.(map[string]interface{}); ok {
			delete(dc, selenoidOptions)
			removeSafariBrowserNameForIOSNativeApp(dc)
		}
	}
	if raw, ok := body["capabilities"]; ok {
		if c, ok := raw.(map[string]interface{}); ok {
			if raw, ok := c["alwaysMatch"]; ok {
				if am, ok := raw.(map[string]interface{}); ok {
					delete(am, selenoidOptions)
					removeSafariBrowserNameForIOSNativeApp(am)
				}
			}
			if raw, ok := c["firstMatch"]; ok {
				if fm, ok := raw.([]interface{}); ok {
					for _, raw := range fm {
						if c, ok := raw.(map[string]interface{}); ok {
							delete(c, selenoidOptions)
							removeSafariBrowserNameForIOSNativeApp(c)
						}
					}
				}
			}
		}
	}
	ret, _ := json.Marshal(body)
	return ret
}

// In order to support iOS native app testing, we need to remove the browserName capability before forwarding to Appium
func removeSafariBrowserNameForIOSNativeApp(caps map[string]interface{}) {
	browserName, _ := caps["browserName"].(string)
	if browserName != "safari" {
		return
	}
	if _, ok := caps["appium:bundleId"]; ok {
		log.Printf("[-] [IOS_NATIVE_APP] [Removing browserName before forwarding to Appium: appium:bundleId present]")
		delete(caps, "browserName")
		return
	}
	if _, ok := caps["appium:app"]; ok {
		log.Printf("[-] [IOS_NATIVE_APP] [Removing browserName before forwarding to Appium: appium:app present]")
		delete(caps, "browserName")
	}
}

func processBody(input []byte, host string) ([]byte, string, error) {
	body := make(map[string]interface{})
	sessionId := ""
	err := json.Unmarshal(input, &body)
	if err != nil {
		return nil, sessionId, fmt.Errorf("parse body response: %v", err)
	}
	// handle jsonwp response from older browsers (chrome < 75)
	if rawId, ok := body["sessionId"]; ok {
		if si, ok := rawId.(string); ok {
			sessionId = si
		}
	} else {
		if raw, ok := body["value"]; ok {
			if v, ok := raw.(map[string]interface{}); ok {
				if raw, ok := v["capabilities"]; ok {
					if c, ok := raw.(map[string]interface{}); ok {
						sessionId = v["sessionId"].(string)
						c["se:cdp"] = fmt.Sprintf("ws://%s/devtools/%s/", host, sessionId)
						c["se:wsdriver"] = fmt.Sprintf("ws://%s/wsdriver/%s/", host, sessionId)
						c["se:wsdriverVersion"] = "1"
						if rbv, ok := c["browserVersion"]; ok {
							if bv, ok := rbv.(string); ok {
								c["se:cdpVersion"] = bv
							}
						}

						if c["webSocketUrl"] != nil {
							u, err := url.Parse(c["webSocketUrl"].(string))
							if err != nil {
								return nil, sessionId, fmt.Errorf("parse 'websocketUrl' from response: %v", err)
							} else {
								u.Host = host
								c["webSocketUrl"] = u.String()
							}
						}
					}
				}
			}
		}
	}
	ret, err := json.Marshal(body)
	if err != nil {
		return nil, sessionId, fmt.Errorf("marshal response: %v", err)
	}
	return ret, sessionId, nil
}

func preprocessSessionId(sid string) string {
	if ggrHost != nil {
		return ggrHost.Sum() + sid
	}
	return sid
}

const (
	videoFileExtension = ".mp4"
	logFileExtension   = ".log"
)

var (
	fullFormat  = regexp.MustCompile(`^([0-9]+x[0-9]+)x(8|16|24)$`)
	shortFormat = regexp.MustCompile(`^[0-9]+x[0-9]+$`)
)

func getScreenResolution(input string) (string, error) {
	if input == "" {
		return service.DefaultScreenResolution, nil
	}
	if fullFormat.MatchString(input) {
		return input, nil
	}
	if shortFormat.MatchString(input) {
		return fmt.Sprintf("%sx24", input), nil
	}
	return "", errors.New("Invalid screenResolution. Use WxH (e.g. 1920x1080) or WxHxD (e.g. 1920x1080x24).")
}

func shortenScreenResolution(screenResolution string) string {
	return fullFormat.FindStringSubmatch(screenResolution)[1]
}

func getVideoScreenSize(videoScreenSize string, screenResolution string) (string, error) {
	if videoScreenSize != "" {
		if shortFormat.MatchString(videoScreenSize) {
			return videoScreenSize, nil
		}
		return "", errors.New("Invalid videoScreenSize. Use WxH (e.g. 1920x1080).")
	}
	return shortenScreenResolution(screenResolution), nil
}

func getSessionTimeout(sessionTimeout string, maxTimeout time.Duration, defaultTimeout time.Duration) (time.Duration, error) {
	if sessionTimeout != "" {
		st, err := time.ParseDuration(sessionTimeout)
		if err != nil {
			return 0, errors.New("Invalid sessionTimeout. Use a duration such as 30s or 5m.")
		}
		if st <= maxTimeout {
			return st, nil
		}
		return maxTimeout, nil
	}
	return defaultTimeout, nil
}

func getTemporaryFileName(dir string, extension string) string {
	filename := ""
	for {
		filename = generateRandomFileName(extension)
		_, err := os.Stat(filepath.Join(dir, filename))
		if err != nil {
			break
		}
	}
	return filename
}

func generateRandomFileName(extension string) string {
	randBytes := make([]byte, 16)
	_, _ = rand.Read(randBytes)
	return "selenoid" + hex.EncodeToString(randBytes) + extension
}

const vendorPrefix = "aerokube"

func proxy(w http.ResponseWriter, r *http.Request) {
	if !reuseContainers {
		forwardWebDriver(w, r)
		return
	}
	resource := strings.TrimPrefix(strings.TrimSuffix(r.URL.Path, slash), "/session/")
	id, _, command := strings.Cut(resource, slash)
	if !command && r.Method == http.MethodDelete {
		deleteReusableSession(w, id)
		return
	}
	s, ok := sessions.Get(id)
	if !ok {
		jsonerror.InvalidSessionID(errors.New("unknown session")).Encode(w)
		return
	}
	r, finish := trackSessionCommand(s, r)
	if r == nil {
		jsonerror.InvalidSessionID(errors.New("session is ending")).Encode(w)
		return
	}

	confirmed := false
	defer func() { finish(confirmed) }()
	confirmed = forwardWebDriver(w, r) == nil
}

func forwardWebDriver(w http.ResponseWriter, r *http.Request) error {
	var forwardErr error
	done := make(chan func())
	go func() {
		(<-done)()
	}()
	cancel := func() {}
	defer func() {
		done <- cancel
	}()
	requestId := serial()
	(&httputil.ReverseProxy{
		Director: func(r *http.Request) {
			fragments := strings.Split(r.URL.Path, slash)
			id := fragments[2]
			sess, ok := sessions.Get(id)
			if ok {
				if len(fragments) >= 4 && fragments[3] == vendorPrefix {
					newFragments := []string{"", fragments[4], id}
					if len(fragments) >= 5 {
						newFragments = append(newFragments, fragments[5:]...)
					}
					r.URL.Host = (&request{r}).localaddr()
					r.URL.Path = path.Clean(strings.Join(newFragments, slash))
					return
				}
				sess.Lock.Lock()
				defer sess.Lock.Unlock()
				if sess.Lifetime != nil && sess.Lifetime.Err() != nil {
					r.URL.Path = paths.Error
					return
				}
				select {
				case <-sess.TimeoutCh:
				default:
					close(sess.TimeoutCh)
				}
				if r.Method == http.MethodDelete && len(fragments) == 3 {
					if enableFileUpload {
						_ = os.RemoveAll(filepath.Join(os.TempDir(), id))
					}
					cancel = sess.Cancel
					sessions.Remove(id)
					queue.Release()
					log.Printf("[%d] [SESSION_DELETED] [%s]", requestId, id)
				} else {
					sess.TimeoutCh = onTimeout(sess.Timeout, func() {
						request{r}.session(id).Delete(requestId)
					})
					if len(fragments) == 4 && fragments[len(fragments)-1] == "file" && enableFileUpload {
						r.Header.Set("X-Selenoid-File", filepath.Join(os.TempDir(), id))
						r.URL.Path = "/file"
						return
					}
				}
				seUploadPath, uploadPath := "/se/file", "/file"
				if strings.HasSuffix(r.URL.Path, seUploadPath) {
					r.URL.Path = strings.TrimSuffix(r.URL.Path, seUploadPath) + uploadPath
				}
				r.URL.Host, r.URL.Path = sess.URL.Host, path.Clean(sess.URL.Path+r.URL.Path)
				r.Host = "localhost"
				if sess.Origin != "" {
					r.Host = sess.Origin
				}
				return
			}
			r.URL.Path = paths.Error
		},
		ErrorHandler: func(w http.ResponseWriter, r *http.Request, err error) {
			forwardErr = err
			defaultErrorHandler(requestId)(w, r, err)
		},
	}).ServeHTTP(w, r)
	return forwardErr
}

func defaultErrorHandler(requestId uint64) func(http.ResponseWriter, *http.Request, error) {
	return func(w http.ResponseWriter, r *http.Request, err error) {
		user, remote := info.RequestInfo(r)
		log.Printf("[%d] [CLIENT_DISCONNECTED] [%s] [%s] [Error: %v]", requestId, user, remote, err)
		w.WriteHeader(http.StatusBadGateway)
	}
}

func reverseProxy(hostFn func(sess *session.Session) string, opts ReverseProxyOpts) func(http.ResponseWriter, *http.Request) {
	return func(w http.ResponseWriter, r *http.Request) {
		requestId := serial()
		sid, remainingPath := splitRequestPath(r.URL.Path)
		if opts.useOriginalPath {
			remainingPath = r.URL.Path
		}

		sess, ok := sessions.Get(sid)
		if ok {
			r, finish := trackSessionCommand(sess, r)
			if r == nil {
				jsonerror.InvalidSessionID(errors.New("session ended")).Encode(w)
				return
			}
			confirmed := false
			defer func() { finish(confirmed) }()
			renew := func() bool {
				sess.Lock.Lock()
				defer sess.Lock.Unlock()
				if !sessions.Ensure(sid, sess) || (sess.Lifetime != nil && sess.Lifetime.Err() != nil) {
					return false
				}
				select {
				case <-sess.TimeoutCh:
				default:
					close(sess.TimeoutCh)
				}
				sess.TimeoutCh = onTimeout(sess.Timeout, func() { request{r}.session(sid).Delete(requestId) })
				return true
			}
			if !renew() {
				jsonerror.InvalidSessionID(errors.New("session ended")).Encode(w)
				return
			}
			webSocketsDoneChannel := make(chan struct{})
			defer close(webSocketsDoneChannel)
			// Launch goroutine to update timeout timer once in "timeout / 2"
			// It will keep session, as long as cdp/vnc connection is established
			go func() {
				ticker := time.NewTicker(sess.Timeout / 2)
				defer ticker.Stop()
				for {
					select {
					case <-ticker.C:
						if !renew() {
							return
						}
					case <-webSocketsDoneChannel:
						return
					}
				}
			}()
			failed := false
			(&httputil.ReverseProxy{
				Director: func(r *http.Request) {
					r.URL.Scheme = "http"
					r.URL.Host = hostFn(sess)
					r.URL.Path = remainingPath
					log.Printf("[%d] [%s] [%s] [%s]", requestId, opts.status, sid, remainingPath)
				},
				ErrorHandler: func(w http.ResponseWriter, r *http.Request, err error) {
					failed = true
					defaultErrorHandler(requestId)(w, r, err)
				},
			}).ServeHTTP(w, r)
			confirmed = !failed
		} else {
			jsonerror.InvalidSessionID(fmt.Errorf("unknown session %s", sid)).Encode(w)
			log.Printf("[%d] [SESSION_NOT_FOUND] [%s]", requestId, sid)
		}
	}
}

func splitRequestPath(p string) (string, string) {
	fragments := strings.Split(p, slash)
	return fragments[2], slash + strings.Join(fragments[3:], slash)
}

func fileUpload(w http.ResponseWriter, r *http.Request) {
	var jsonRequest struct {
		File []byte `json:"file"`
	}
	err := json.NewDecoder(r.Body).Decode(&jsonRequest)
	if err != nil {
		jsonerror.InvalidArgument(err).Encode(w)
		return
	}
	z, err := zip.NewReader(bytes.NewReader(jsonRequest.File), int64(len(jsonRequest.File)))
	if err != nil {
		jsonerror.InvalidArgument(err).Encode(w)
		return
	}
	if len(z.File) != 1 {
		err := fmt.Errorf("expected there to be only 1 file. There were: %d", len(z.File))
		jsonerror.InvalidArgument(err).Encode(w)
		return
	}
	file := z.File[0]
	src, err := file.Open()
	if err != nil {
		jsonerror.InvalidArgument(err).Encode(w)
		return
	}
	defer src.Close()
	dir := r.Header.Get("X-Selenoid-File")
	err = os.MkdirAll(dir, 0755)
	if err != nil {
		jsonerror.UnknownError(err).Encode(w)
		return
	}
	fileName := filepath.Join(dir, file.Name)
	dst, err := os.OpenFile(fileName, os.O_WRONLY|os.O_CREATE, 0644)
	if err != nil {
		jsonerror.UnknownError(err).Encode(w)
		return
	}
	defer dst.Close()
	_, err = io.Copy(dst, src)
	if err != nil {
		jsonerror.UnknownError(err).Encode(w)
		return
	}

	reply := struct {
		V string `json:"value"`
	}{
		V: fileName,
	}
	_ = json.NewEncoder(w).Encode(reply)
}

func vnc(wsconn *websocket.Conn) {
	defer wsconn.Close()
	requestId := serial()
	sid, _ := splitRequestPath(wsconn.Request().URL.Path)
	sess, ok := sessions.Get(sid)
	if ok {
		vncHostPort := sess.HostPort.VNC
		if vncHostPort != "" {
			log.Printf("[%d] [VNC_ENABLED] [%s]", requestId, sid)
			var d net.Dialer
			conn, err := d.DialContext(wsconn.Request().Context(), "tcp", vncHostPort)
			if err != nil {
				log.Printf("[%d] [VNC_ERROR] [%v]", requestId, err)
				return
			}
			defer conn.Close()
			wsconn.PayloadType = websocket.BinaryFrame
			go func() {
				_, _ = io.Copy(wsconn, conn)
				_ = wsconn.Close()
				log.Printf("[%d] [VNC_SESSION_CLOSED] [%s]", requestId, sid)
			}()
			_, _ = io.Copy(conn, wsconn)
			log.Printf("[%d] [VNC_CLIENT_DISCONNECTED] [%s]", requestId, sid)
		} else {
			log.Printf("[%d] [VNC_NOT_ENABLED] [%s]", requestId, sid)
		}
	} else {
		log.Printf("[%d] [SESSION_NOT_FOUND] [%s]", requestId, sid)
	}
}

const (
	jsonParam = "json"
)

func logs(w http.ResponseWriter, r *http.Request) {
	requestId := serial()
	fileNameOrSessionID := strings.TrimPrefix(r.URL.Path, paths.Logs)
	if logOutputDir != "" && (fileNameOrSessionID == "" || strings.HasSuffix(fileNameOrSessionID, logFileExtension)) {
		if r.Method == http.MethodDelete {
			deleteFileIfExists(requestId, w, r, logOutputDir, paths.Logs, "DELETED_LOG_FILE")
			return
		}
		user, remote := info.RequestInfo(r)
		if _, ok := r.URL.Query()[jsonParam]; ok {
			listFilesAsJson(requestId, w, logOutputDir, "LOG_ERROR")
			return
		}
		log.Printf("[%d] [LOG_LISTING] [%s] [%s]", requestId, user, remote)
		fileServer := http.StripPrefix(paths.Logs, http.FileServer(http.Dir(logOutputDir)))
		fileServer.ServeHTTP(w, r)
		return
	}
	websocket.Handler(streamLogs).ServeHTTP(w, r)
}

func listFilesAsJson(requestId uint64, w http.ResponseWriter, dir string, errStatus string) {
	files, err := os.ReadDir(dir)
	if err != nil {
		log.Printf("[%d] [%s] [%s]", requestId, errStatus, fmt.Sprintf("Failed to list directory %s: %v", logOutputDir, err))
		w.WriteHeader(http.StatusInternalServerError)
		return
	}
	var ret []string
	for _, f := range files {
		ret = append(ret, f.Name())
	}
	w.Header().Add("Content-Type", "application/json")
	_ = json.NewEncoder(w).Encode(ret)
}

func streamLogs(wsconn *websocket.Conn) {
	defer wsconn.Close()
	requestId := serial()
	sid, _ := splitRequestPath(wsconn.Request().URL.Path)
	sess, ok := sessions.Get(sid)
	if ok && sess.Container != nil && sess.Lifetime == nil {
		log.Printf("[%d] [CONTAINER_LOGS] [%s]", requestId, sess.Container.ID)
		r, err := cli.ContainerLogs(wsconn.Request().Context(), sess.Container.ID, container.LogsOptions{
			ShowStdout: true,
			ShowStderr: true,
			Follow:     true,
		})
		if err != nil {
			log.Printf("[%d] [CONTAINER_LOGS_ERROR] [%v]", requestId, err)
			return
		}
		defer r.Close()
		wsconn.PayloadType = websocket.BinaryFrame
		_, _ = stdcopy.StdCopy(wsconn, wsconn, r)
		log.Printf("[%d] [CONTAINER_LOGS_DISCONNECTED] [%s]", requestId, sid)
	} else {
		log.Printf("[%d] [SESSION_NOT_FOUND] [%s]", requestId, sid)
	}
}

func status(w http.ResponseWriter, _ *http.Request) {
	w.Header().Set("Content-Type", "application/json")
	ready := limit > sessions.Len()
	if reuseContainers {
		ready = queue.HasCapacity()
	}
	_ = json.NewEncoder(w).Encode(
		map[string]interface{}{
			"value": map[string]interface{}{
				"message": fmt.Sprintf("Selenoid %s built at %s", gitRevision, buildStamp),
				"ready":   ready,
			},
		})
}

func welcome(w http.ResponseWriter, _ *http.Request) {
	w.WriteHeader(http.StatusOK)
	_, _ = w.Write([]byte(fmt.Sprintf("You are using Selenoid %s!", gitRevision)))
}

func wsdriverRoute(w http.ResponseWriter, r *http.Request) {
	sid, _ := splitRequestPath(r.URL.Path)
	sess, ok := sessions.Get(sid)
	if ok {
		var sessionUrl = request{r}.session(sid).url()
		var isSessionAliveFn = func() bool {
			sess.Lock.Lock()
			defer sess.Lock.Unlock()
			if !sessions.Ensure(sid, sess) || (sess.Lifetime != nil && sess.Lifetime.Err() != nil) {
				return false
			}
			select {
			case <-sess.TimeoutCh:
			default:
				close(sess.TimeoutCh)
			}
			requestId := serial()
			sess.TimeoutCh = onTimeout(sess.Timeout, func() {
				request{r}.session(sid).Delete(requestId)
			})
			return true
		}

		wsdriver.HandleConnection(w, r, sessionUrl, isSessionAliveFn)
	} else {
		jsonerror.InvalidSessionID(fmt.Errorf("unknown session %s", sid)).Encode(w)
		log.Printf("[%d] [SESSION_NOT_FOUND] [%s]", serial(), sid)
	}
}

func onTimeout(t time.Duration, f func()) chan struct{} {
	cancel := make(chan struct{})
	go func(cancel chan struct{}) {
		select {
		case <-time.After(t):
			f()
		case <-cancel:
		}
	}(cancel)
	return cancel
}
