package service

import (
	"context"
	"fmt"
	"time"

	"github.com/docker/docker/api/types"
)

func (d *Docker) checkPackageManager(ctx context.Context, containerID string) error {
	cmd := []string{"sh", "-ec", `adb shell cmd package path android | grep -q '^package:'`}
	exec, err := d.Client.ContainerExecCreate(ctx, containerID, types.ExecConfig{Cmd: cmd})
	if err != nil {
		return fmt.Errorf("create Android package manager probe: %w", err)
	}
	if err := d.Client.ContainerExecStart(ctx, exec.ID, types.ExecStartCheck{Detach: true}); err != nil {
		return fmt.Errorf("start Android package manager probe: %w", err)
	}
	ticker := time.NewTicker(100 * time.Millisecond)
	defer ticker.Stop()
	for {
		state, err := d.Client.ContainerExecInspect(ctx, exec.ID)
		if err != nil {
			return fmt.Errorf("inspect Android package manager probe: %w", err)
		}
		if !state.Running {
			if state.ExitCode != 0 {
				return fmt.Errorf("Android package manager probe failed (exit %d)", state.ExitCode)
			}
			return nil
		}
		select {
		case <-ctx.Done():
			return ctx.Err()
		case <-ticker.C:
		}
	}
}
