package service

import (
	"encoding/json"
	"path/filepath"
	"slices"
	"testing"

	"github.com/aerokube/selenoid/config"
	"github.com/aerokube/selenoid/session"
	ctr "github.com/docker/docker/api/types/container"
	"github.com/docker/docker/api/types/mount"
)

func TestShouldReadProtectedFileFromBrowserConfig(t *testing.T) {
	var browser config.Browser
	if err := json.Unmarshal([]byte(`{"protectedFile":"/private/secret"}`), &browser); err != nil {
		t.Fatal(err)
	}
	docker := Docker{ServiceBase: ServiceBase{Service: &browser}}
	var host ctr.HostConfig
	if err := docker.configureProtectedFile(&host); err != nil {
		t.Fatal(err)
	}
	if len(host.Mounts) != 1 || host.Mounts[0].Source != "/private/secret" {
		t.Fatal("configured file path was not used")
	}
}

func TestShouldKeepConfiguredEnvironmentForProtectedBrowser(t *testing.T) {
	browser := config.Browser{Env: []string{"PROFILE_MARKER=1"}}
	caps := session.Caps{Env: []string{"SESSION_MARKER=1"}}
	for _, file := range []string{"", "/private/secret"} {
		browser.ProtectedFile = file
		env := getEnv(ServiceBase{Service: &browser}, caps)
		if !slices.Contains(env, "PROFILE_MARKER=1") {
			t.Fatal("configured browser environment was dropped")
		}
		if slices.Contains(env, "SESSION_MARKER=1") == (file != "") {
			t.Fatalf("unexpected session environment with protectedFile=%q", file)
		}
	}
}

func TestShouldDisableVerboseLoggingOnlyInProtectedBrowser(t *testing.T) {
	service := ServiceBase{Service: &config.Browser{
		ProtectedFile: "/private/secret",
		Env:           []string{"VERBOSE=1"},
	}}
	caps := session.Caps{Env: []string{"VERBOSE=", "VERBOSE=unexpected", "SESSION_MARKER=1"}}

	browserEnv := getBrowserEnv(service, caps)
	if !slices.Contains(browserEnv, "VERBOSE=") || slices.Contains(browserEnv, "VERBOSE=1") {
		t.Fatal("protected browser must use the requested logging setting")
	}
	if slices.Contains(browserEnv, "VERBOSE=unexpected") || slices.Contains(browserEnv, "SESSION_MARKER=1") {
		t.Fatal("protected browser received unsupported session variables")
	}

	recorderEnv := getEnv(service, caps)
	if !slices.Contains(recorderEnv, "VERBOSE=1") || slices.Contains(recorderEnv, "VERBOSE=") {
		t.Fatal("recorder logging settings changed")
	}

	caps.Env = []string{"VERBOSE=unexpected"}
	if !slices.Equal(getBrowserEnv(service, caps), recorderEnv) {
		t.Fatal("protected browser accepted an unsupported verbose setting")
	}
}

func TestShouldMountFileOnlyForProtectedBrowser(t *testing.T) {
	secret := filepath.Join(t.TempDir(), "secret")
	for _, file := range []string{"", secret} {
		browser := &config.Browser{ProtectedFile: file, Volumes: []string{"/test/profile:/profile:ro"}}
		docker := Docker{ServiceBase: ServiceBase{Service: browser}}
		host := ctr.HostConfig{Binds: browser.Volumes}
		if err := docker.configureProtectedFile(&host); err != nil {
			t.Fatal(err)
		}
		if !slices.Equal(host.Binds, browser.Volumes) {
			t.Fatal("configured browser volumes were changed")
		}
		if file == "" {
			if len(host.Mounts) != 0 {
				t.Fatal("ordinary browser received a protected mount")
			}
			continue
		}
		if len(host.Mounts) != 1 || !slices.Contains(host.SecurityOpt, "no-new-privileges") {
			t.Fatal("protected browser is missing mount or privilege restrictions")
		}
		fileMount := host.Mounts[0]
		if fileMount.Source != secret || fileMount.Target != protectedFileTarget || fileMount.Type != mount.TypeBind || !fileMount.ReadOnly {
			t.Fatal("protected file must use the dedicated read-only bind mount")
		}
	}
}

func TestShouldRejectSharedPIDNamespaceForProtectedBrowser(t *testing.T) {
	browser := &config.Browser{ProtectedFile: "/private/secret"}
	docker := Docker{ServiceBase: ServiceBase{Service: browser}, Environment: Environment{PidMode: "host"}}
	var host ctr.HostConfig
	if err := docker.configureProtectedFile(&host); err == nil {
		t.Fatal("protected browser was allowed to use the host PID namespace")
	}
}
