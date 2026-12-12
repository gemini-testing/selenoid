package service

import (
	"encoding/json"
	"slices"
	"testing"

	"github.com/aerokube/selenoid/config"
	"github.com/aerokube/selenoid/session"
	ctr "github.com/docker/docker/api/types/container"
	"github.com/docker/docker/api/types/mount"
	"github.com/stretchr/testify/require"
)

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
	for _, tc := range []struct {
		profile    string
		wantSource string
	}{
		{profile: `{}`},
		{profile: `{"protectedFile":"/private/secret"}`, wantSource: "/private/secret"},
	} {
		browser := config.Browser{Volumes: []string{"/test/profile:/profile:ro"}}
		require.NoError(t, json.Unmarshal([]byte(tc.profile), &browser))

		docker := Docker{ServiceBase: ServiceBase{Service: &browser}}
		host := ctr.HostConfig{Binds: slices.Clone(browser.Volumes)}
		require.NoError(t, docker.configureProtectedFile(&host))
		require.Equal(t, browser.Volumes, host.Binds)

		if tc.wantSource == "" {
			require.Empty(t, host.Mounts)
			continue
		}
		require.Contains(t, host.SecurityOpt, "no-new-privileges")
		require.Equal(t, []mount.Mount{{
			Type: mount.TypeBind, Source: tc.wantSource, Target: protectedFileTarget, ReadOnly: true,
		}}, host.Mounts)
	}
}

func TestShouldRejectInvalidProtectedFileConfig(t *testing.T) {
	for _, tc := range []struct {
		name      string
		file      string
		env       Environment
		wantError string
	}{
		{
			name: "privileged mode", file: "/private/secret",
			env: Environment{Privileged: true}, wantError: "privileged mode",
		},
		{
			name: "another container's PID namespace", file: "/private/secret",
			env: Environment{PidMode: "container:other"}, wantError: "unsupported PID mode",
		},
		{
			name: "relative path", file: "private/secret",
			wantError: "absolute host file path",
		},
	} {
		t.Run(tc.name, func(t *testing.T) {
			browser := &config.Browser{ProtectedFile: tc.file}
			docker := Docker{ServiceBase: ServiceBase{Service: browser}, Environment: tc.env}
			var host ctr.HostConfig
			require.ErrorContains(t, docker.configureProtectedFile(&host), tc.wantError)
			require.Empty(t, host.Mounts)
		})
	}
}
