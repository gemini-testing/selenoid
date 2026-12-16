package service

import (
	"testing"

	"github.com/aerokube/selenoid/config"
	"github.com/aerokube/selenoid/session"
	"github.com/stretchr/testify/require"
)

func TestShouldAcceptSessionLabelsInContainerPool(t *testing.T) {
	caps := session.Caps{Name: "chrome", Version: "1", ScreenResolution: "1920x1080x24"}
	pool := ContainerPool{docker: &Docker{Caps: caps}}

	caps.Labels = map[string]string{"taskId": "123"}
	_, ok := pool.Find(caps, 1)
	require.True(t, ok)
}

func TestShouldIgnoreOnlyVerboseForPooledSessions(t *testing.T) {
	pool := ContainerPool{docker: &Docker{Caps: session.Caps{Name: "chrome", Version: "1"}}, defaultVersion: "1"}
	pool.docker.Service = &config.Browser{}

	for _, caps := range []session.Caps{
		{Platform: "Android", Env: []string{"VERBOSE=1"}},
		{Platform: "Linux", Env: []string{"VERBOSE=0"}},
		{Env: []string{"VERBOSE="}},
	} {
		caps.Name = "chrome"
		_, ok := pool.Find(caps, 1)
		require.True(t, ok, caps.Platform)
	}
	matches, unsupported := pool.CheckCapabilities(session.Caps{Name: "chrome", Env: []string{"VERBOSE=1", "LANG=fr"}})
	require.True(t, matches)
	require.Equal(t, []string{"env"}, unsupported)
}
