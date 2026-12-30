//go:build !telos_testfake

package cli

import (
	"fmt"
	"os/exec"

	"github.com/telos-org/telos/internal/executor"
	"github.com/telos-org/telos/internal/game"
	"github.com/telos-org/telos/internal/platform"
	"github.com/telos-org/telos/internal/sessionapi"
)

func createAgentExecutor(workspace string, cfg sessionapi.SessionConfig) (game.AgentExecutor, error) {
	if err := ValidatePiModel(cfg.Model); err != nil {
		return nil, err
	}
	if _, err := exec.LookPath("pi"); err != nil {
		return nil, fmt.Errorf("Local runs use the pi coding agent, but `pi` is not on your PATH. Install it with `npm install -g @earendil-works/pi-coding-agent`, then run `pi` and use `/login` to configure model credentials.")
	}
	p := platform.NewLocalPlatform(workspace)
	return executor.NewPiExecutor(p, cfg.Model, cfg.Thinking, cfg.AgentTimeoutSec), nil
}
