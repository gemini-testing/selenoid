package main

import (
	"encoding/json"
	"errors"
	"fmt"
	"log"
	"net/http"
	"regexp"
	"strings"

	"github.com/aerokube/selenoid/jsonerror"
	"github.com/aerokube/selenoid/service"
	"github.com/aerokube/selenoid/session"
)

const sessionErrorHeader = "X-Selenoid-Error"

func writeServiceStartupError(w http.ResponseWriter, err error) {
	switch {
	case errors.Is(err, service.ErrVideoRecorderStart):
		w.Header().Set(sessionErrorHeader, "VIDEO_CONTAINER_START_FAILED")
		err = errors.New("Failed to start video recording on this host. Retry the session, or set enableVideo to false if you can run without a recording.")
	case errors.Is(err, service.ErrBrowserContainerStart):
		w.Header().Set(sessionErrorHeader, "BROWSER_CONTAINER_START_FAILED")
		// Existing agents use this phrase to stop hosts with a broken cgroup configuration.
		const cgroupFailure = "unable to apply cgroup configuration"
		if strings.Contains(err.Error(), cgroupFailure) {
			err = errors.New("Failed to start the browser container: " + cgroupFailure + ".")
		} else {
			err = errors.New("Failed to start the browser container. Check the requested container options or contact support if the problem persists.")
		}
	case errors.Is(err, service.ErrWebDriverStartupTimeout):
		w.Header().Set(sessionErrorHeader, "WEBDRIVER_STARTUP_TIMEOUT")
		err = fmt.Errorf("WebDriver did not become ready within %s. Retry the session.", serviceStartupTimeout)
	}
	jsonerror.SessionNotCreated(err).Encode(w)
}

func writeSessionTimeout(w http.ResponseWriter, requestID uint64, endpoint string, status int) {
	err := fmt.Errorf("WebDriver did not respond to POST /session within %s.", newSessionAttemptTimeout)
	log.Printf("[%d] [SESSION_FAILED] [%s] [%s]", requestID, endpoint, err)
	w.Header().Set(sessionErrorHeader, "WEBDRIVER_SESSION_TIMEOUT")
	response := jsonerror.UnknownError(err)
	// A partial success cannot identify a session, but an error status is still useful to the client.
	if status >= http.StatusBadRequest {
		response.Status = status
	}
	response.Encode(w)
}

func writeInvalidCapabilities(w http.ResponseWriter, err error) {
	w.Header().Set(sessionErrorHeader, "INVALID_CAPABILITIES")
	jsonerror.InvalidArgument(err).Encode(w)
}

func reuseRejection(fields []string, resolution string) (string, string) {
	if len(fields) == 1 && fields[0] == "screenResolution" {
		return "SCREEN_RESOLUTION_MISMATCH", fmt.Sprintf("Requested screenResolution %.32s does not match the prestarted container resolution %s.", resolution, service.DefaultScreenResolution)
	}
	return "UNSUPPORTED_REUSE_CAPABILITIES", "Container reuse does not support " + strings.Join(fields, ", ") + ". Remove the incompatible capabilities or use a browser without container reuse."
}

var safeIdentifier = regexp.MustCompile(`^[a-zA-Z0-9._-]{1,80}$`)

func unavailableBrowser(caps session.Caps, alternatives int) string {
	if alternatives > 1 {
		return "None of the requested browser and version combinations is available on this host."
	}
	name := caps.BrowserName()
	if name == "" {
		return "The requested browser is not available on this host."
	}
	if caps.Version != "" {
		return fmt.Sprintf("Browser %s (version %s) is not available on this host.", name, caps.Version)
	}
	return fmt.Sprintf("Browser %s is not available on this host.", name)
}

// Driver messages can contain credentials. Only the WebDriver error type belongs in the logs.
func driverErrorKind(body []byte) string {
	var response struct {
		Value struct {
			Error string
		}
	}
	if json.Unmarshal(body, &response) == nil {
		switch response.Value.Error {
		case "session not created", "unknown error":
			return response.Value.Error
		}
	}
	return ""
}
