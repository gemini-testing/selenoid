package service

import (
	"testing"

	"github.com/aerokube/selenoid/config"
	"github.com/aerokube/selenoid/session"
	"github.com/stretchr/testify/require"
)

func TestShouldAcceptSessionLabelsInContainerPool(t *testing.T) {
	caps := session.Caps{ScreenResolution: "1920x1080x24"}
	pool := ContainerPool{docker: &Docker{Caps: caps}}

	caps.Labels = map[string]string{"taskId": "123"}
	require.True(t, pool.acceptsContainerOptions(caps))
}

func TestShouldIgnoreOnlyVerboseForPooledSessions(t *testing.T) {
	pool := ContainerPool{docker: &Docker{}}
	pool.docker.Service = &config.Browser{}

	for _, caps := range []session.Caps{
		{Platform: "Android", Env: []string{"VERBOSE=1"}},
		{Platform: "Linux", Env: []string{"VERBOSE=0"}},
		{Env: []string{"VERBOSE="}},
	} {
		require.True(t, pool.acceptsContainerOptions(caps), caps.Platform)
	}
	require.False(t, pool.acceptsContainerOptions(session.Caps{Env: []string{"VERBOSE=1", "LANG=fr"}}))
}
