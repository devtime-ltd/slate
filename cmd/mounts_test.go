package cmd

import (
	"os"
	"path/filepath"
	"strconv"
	"strings"
	"testing"

	"github.com/devtime-ltd/slate/internal/compose"
	"github.com/devtime-ltd/slate/internal/config"
)

// fakeDocker front-runs PATH with a docker stub that logs each invocation and
// answers `compose config` with configJSON.
func fakeDocker(t *testing.T, configJSON string) (argsLog string) {
	t.Helper()
	bin := t.TempDir()
	argsLog = filepath.Join(bin, "args")
	script := "#!/bin/sh\necho \"$@\" >> " + argsLog + "\ncase \" $* \" in *\" config \"*) cat <<'EOF'\n" + configJSON + "\nEOF\n;; esac\n"
	if err := os.WriteFile(filepath.Join(bin, "docker"), []byte(script), 0o755); err != nil {
		t.Fatal(err)
	}
	t.Setenv("PATH", bin+string(os.PathListSeparator)+os.Getenv("PATH"))
	return argsLog
}

// workspaceWithAPlantedMount is a workspace whose resolved compose config
// mounts a path that a symlink inside the worktree redirects to the host.
func workspaceWithAPlantedMount(t *testing.T) (wsDir, argsLog string) {
	t.Helper()
	mainRoot := newTestProject(t)
	if err := os.WriteFile(filepath.Join(config.DataDir(), "entrypoint.sh"), nil, 0o755); err != nil {
		t.Fatal(err)
	}
	if err := createWorkspace("ws", "", baseSpec{}, false, false, false, true); err != nil {
		t.Fatal(err)
	}
	wsDir = filepath.Join(mainRoot, ".slate", "workspaces", "ws")
	if err := os.Symlink(t.TempDir(), filepath.Join(wsDir, "conf")); err != nil {
		t.Fatal(err)
	}
	source := strconv.Quote(filepath.Join(wsDir, "conf", "nginx.conf"))
	argsLog = fakeDocker(t, `{"services": {"web": {"volumes": [{"type": "bind", "source": `+source+`, "target": "/etc/nginx/nginx.conf"}]}}}`)
	return wsDir, argsLog
}

func dockerRan(t *testing.T, argsLog, subcommand string) bool {
	t.Helper()
	data, _ := os.ReadFile(argsLog)
	for _, line := range strings.Split(string(data), "\n") {
		if strings.Contains(" "+line+" ", " "+subcommand+" ") {
			return true
		}
	}
	return false
}

func TestUpStartsNothingWhileAMountPassesThroughASymlink(t *testing.T) {
	wsDir, argsLog := workspaceWithAPlantedMount(t)
	env, err := compose.NewEnv("ws", wsDir, "proj--ws")
	if err != nil {
		t.Fatal(err)
	}

	err = runWorkspaceLifecycle(env, "ws", wsDir, "proj--ws", config.ProjectConfig{}, config.DefaultGlobal(), provisionOpts{})
	if err == nil || !strings.Contains(err.Error(), "the symlink conf:") {
		t.Fatalf("want the planted link refused, got %v", err)
	}
	if dockerRan(t, argsLog, "up") {
		t.Error("compose up must not run once the check has failed")
	}
}

func TestRestartStartsNothingWhileAMountPassesThroughASymlink(t *testing.T) {
	_, argsLog := workspaceWithAPlantedMount(t)

	err := runRestart(restartCmd, []string{"ws"})
	if err == nil || !strings.Contains(err.Error(), "the symlink conf:") {
		t.Fatalf("want the planted link refused, got %v", err)
	}
	if dockerRan(t, argsLog, "restart") {
		t.Error("compose restart must not run once the check has failed")
	}
}
