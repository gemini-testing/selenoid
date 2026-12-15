package service

import (
	"testing"

	"github.com/aerokube/selenoid/session"
	"github.com/stretchr/testify/require"
)

func TestShouldAcceptSessionLabelsInContainerPool(t *testing.T) {
	caps := session.Caps{ScreenResolution: "1920x1080x24"}
	pool := ContainerPool{docker: &Docker{Caps: caps}}

	caps.Labels = map[string]string{"taskId": "123"}
	require.True(t, pool.acceptsContainerOptions(caps))
}
