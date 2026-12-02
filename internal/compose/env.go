package compose

import (
	"fmt"
	"os"
	"path/filepath"

	"github.com/devtime-ltd/slate/internal/config"
	"github.com/devtime-ltd/slate/internal/scaffold"
	"github.com/devtime-ltd/slate/internal/workspace"
)

func ProjectName(hostname string) string {
	return "slate__" + hostname
}

func NewEnv(name, wsDir, hostname string) (Env, error) {
	entrypoint := filepath.Join(config.DataDir(), "entrypoint.sh")
	if _, err := os.Stat(entrypoint); err != nil {
		return Env{}, fmt.Errorf("slate entrypoint missing. Run `slate setup` first")
	}

	mainRoot, err := workspace.MainRoot()
	if err != nil {
		return Env{}, err
	}
	// not fatal: stopping, removing and inspecting a workspace must survive a broken slate.yml
	ref, err := config.TrustedScaffold(mainRoot, wsDir)
	if err != nil {
		fmt.Fprintf(os.Stderr, "  warning: slate.yml could not be read (%v); an inline compose file's relative paths may not resolve\n", err)
	}
	return Env{
		MainRoot:       mainRoot,
		WorkspaceDir:   wsDir,
		WorkspaceName:  name,
		ComposeProject: ProjectName(hostname),
		ProjectDir:     scaffold.ComposeProjectDir(wsDir, ref),
	}, nil
}
