package compose

import (
	"encoding/json"
	"errors"
	"fmt"
	"os"
	"os/exec"
	"path/filepath"
	"runtime"
	"sort"
	"strings"

	"github.com/devtime-ltd/slate/internal/config"
	"github.com/devtime-ltd/slate/internal/scaffold"
)

type Env struct {
	MainRoot       string
	WorkspaceDir   string
	WorkspaceName  string
	ComposeProject string
	// ProjectDir overrides compose's project directory (inline scaffolds).
	ProjectDir string
}

func buildCmd(env Env, interactive bool, args ...string) *exec.Cmd {
	return buildComposeCmd(env, interactive, true, args...)
}

func buildComposeCmd(env Env, interactive, withOverride bool, args ...string) *exec.Cmd {
	uid, gid := "1000", "1000"
	if runtime.GOOS != "darwin" {
		uid = fmt.Sprintf("%d", os.Getuid())
		gid = fmt.Sprintf("%d", os.Getgid())
	}

	composeFile := scaffold.ComposeFilePath(env.WorkspaceDir)
	filesOverride := filepath.Join(env.WorkspaceDir, ".slate", "compose.files.yaml")

	cmdArgs := []string{"compose", "-f", composeFile}
	if _, err := os.Stat(filesOverride); withOverride && err == nil {
		cmdArgs = append(cmdArgs, "-f", filesOverride)
	}
	if env.ProjectDir != "" {
		cmdArgs = append(cmdArgs, "--project-directory", env.ProjectDir)
	}
	envFile := filepath.Join(env.WorkspaceDir, ".env.container")
	if !fileStatOK(envFile) {
		// without one compose interpolates from the project directory's .env
		envFile = os.DevNull
	}
	cmdArgs = append(cmdArgs, "--env-file", envFile)
	cmdArgs = append(cmdArgs, args...)

	cmd := exec.Command("docker", cmdArgs...)
	cmd.Dir = env.WorkspaceDir
	cmd.Stdout = os.Stdout
	cmd.Stderr = os.Stderr
	if interactive {
		cmd.Stdin = os.Stdin
	}
	cmd.Env = append(os.Environ(),
		"MAIN_ROOT="+env.MainRoot,
		"APP_UID="+uid,
		"APP_GID="+gid,
		"SLATE_ENTRYPOINT="+config.DataDir()+"/entrypoint.sh",
		"COMPOSE_PROJECT_NAME="+env.ComposeProject,
	)

	return cmd
}

func fileStatOK(path string) bool {
	_, err := os.Stat(path)
	return err == nil
}

func Run(env Env, args ...string) error {
	return buildCmd(env, false, args...).Run()
}

// DownProject tears down a compose project by name alone, resolving resources
// via their com.docker.compose.project labels. This works without the compose
// file, for workspaces whose directory no longer exists.
func DownProject(project string, args ...string) error {
	cmdArgs := append([]string{"compose", "-p", project, "down"}, args...)
	cmd := exec.Command("docker", cmdArgs...)
	// Compose falls back to any compose.yaml found in the CWD (or its
	// parents), which would scope `down -v` to that file's resources. Run
	// from an empty dir so it resolves purely by project label.
	if dir, err := os.MkdirTemp("", "slate-down-"); err == nil {
		defer os.RemoveAll(dir)
		cmd.Dir = dir
	}
	cmd.Stdout = os.Stdout
	cmd.Stderr = os.Stderr
	return cmd.Run()
}

func RunInteractive(env Env, args ...string) error {
	return buildCmd(env, true, args...).Run()
}

func Exec(env Env, service string, command ...string) error {
	args := []string{"exec", "-T", service}
	args = append(args, command...)
	return Run(env, args...)
}

// ExecPiped is like Exec (no TTY) but forwards stdin, so piped input works.
func ExecPiped(env Env, service string, command ...string) error {
	args := []string{"exec", "-T", service}
	args = append(args, command...)
	return buildCmd(env, true, args...).Run()
}

// AppLikeServices derives the services that bind-mount /app ("app" first) via
// `docker compose config`, which flattens anchors, merges, and interpolation.
// Base compose file only: a stale compose.files.yaml from a previous run could
// break config before GenerateFileMounts regenerates it.
func AppLikeServices(env Env) ([]string, error) {
	out, err := configJSON(env, false)
	if err != nil {
		return nil, err
	}
	return appLikeFromConfigJSON(out)
}

func configJSON(env Env, withOverride bool) ([]byte, error) {
	cmd := buildComposeCmd(env, false, withOverride, "config", "--format", "json")
	cmd.Stdout = nil
	cmd.Stderr = nil
	out, err := cmd.Output()
	if err != nil {
		var exitErr *exec.ExitError
		if errors.As(err, &exitErr) && len(exitErr.Stderr) > 0 {
			return nil, fmt.Errorf("resolving compose config: %s", strings.TrimSpace(string(exitErr.Stderr)))
		}
		return nil, fmt.Errorf("resolving compose config: %w", err)
	}
	return out, nil
}

// CheckMountSources refuses to start containers while a path docker would
// mount from inside the workspace passes through a symlink: docker resolves
// it on the host at every container start, and containers can write the worktree.
func CheckMountSources(env Env) error {
	out, err := configJSON(env, true)
	if err != nil {
		return err
	}
	return checkMountSources(env, out)
}

func checkMountSources(env Env, configJSON []byte) error {
	const advice = "docker follows it on the host, so a container that repoints it could mount files from outside the workspace; make it a real file or directory"

	if env.ProjectDir != "" {
		if link, err := symlinkBelow(env.WorkspaceDir, env.ProjectDir); err != nil {
			return err
		} else if link != "" {
			return fmt.Errorf("the compose file's directory passes through the symlink %s: %s", link, advice)
		}
	}

	mounts, err := mountSourcesFromConfigJSON(configJSON)
	if err != nil {
		return err
	}
	for _, m := range mounts {
		link, err := symlinkBelow(env.WorkspaceDir, m.source)
		if err != nil {
			return err
		}
		if link != "" {
			return fmt.Errorf("%s mounts %s, which passes through the symlink %s: %s", m.owner, m.source, link, advice)
		}
	}
	return nil
}

type mountSource struct {
	owner  string
	source string
}

func mountSourcesFromConfigJSON(data []byte) ([]mountSource, error) {
	type fileBacked map[string]struct {
		File string `json:"file"`
	}
	var doc struct {
		Services map[string]struct {
			Volumes []struct {
				Type   string `json:"type"`
				Source string `json:"source"`
			} `json:"volumes"`
		} `json:"services"`
		Secrets fileBacked `json:"secrets"`
		Configs fileBacked `json:"configs"`
	}
	if err := json.Unmarshal(data, &doc); err != nil {
		return nil, fmt.Errorf("parsing compose config: %w", err)
	}

	var mounts []mountSource
	for name, svc := range doc.Services {
		for _, v := range svc.Volumes {
			if v.Type == "bind" {
				mounts = append(mounts, mountSource{"service " + name, v.Source})
			}
		}
	}
	for name, s := range doc.Secrets {
		if s.File != "" {
			mounts = append(mounts, mountSource{"secret " + name, s.File})
		}
	}
	for name, c := range doc.Configs {
		if c.File != "" {
			mounts = append(mounts, mountSource{"config " + name, c.File})
		}
	}
	sort.Slice(mounts, func(i, j int) bool {
		if mounts[i].owner != mounts[j].owner {
			return mounts[i].owner < mounts[j].owner
		}
		return mounts[i].source < mounts[j].source
	})
	return mounts, nil
}

// symlinkBelow names the first symlink on the way from root down to path,
// relative to root. A path outside root, or root itself, is not walked.
func symlinkBelow(root, path string) (string, error) {
	roots := []string{root}
	// compose reports paths as it was given them, which may be either spelling
	if real, err := filepath.EvalSymlinks(root); err == nil && real != root {
		roots = append(roots, real)
	}
	for _, r := range roots {
		rel, err := filepath.Rel(r, path)
		if err != nil || rel == "." || !filepath.IsLocal(rel) {
			continue
		}
		cur := r
		for _, part := range strings.Split(rel, string(filepath.Separator)) {
			cur = filepath.Join(cur, part)
			info, err := os.Lstat(cur)
			if errors.Is(err, os.ErrNotExist) {
				return "", nil
			}
			if err != nil {
				return "", fmt.Errorf("checking mount source %s: %w", path, err)
			}
			if info.Mode()&os.ModeSymlink != 0 {
				link, _ := filepath.Rel(r, cur)
				return link, nil
			}
		}
		return "", nil
	}
	return "", nil
}

func appLikeFromConfigJSON(data []byte) ([]string, error) {
	var doc struct {
		Services map[string]struct {
			Volumes []struct {
				Type   string `json:"type"`
				Target string `json:"target"`
			} `json:"volumes"`
		} `json:"services"`
	}
	if err := json.Unmarshal(data, &doc); err != nil {
		return nil, fmt.Errorf("parsing compose config: %w", err)
	}

	var names []string
	for name, svc := range doc.Services {
		for _, v := range svc.Volumes {
			if v.Type == "bind" && v.Target == "/app" {
				names = append(names, name)
				break
			}
		}
	}
	sort.Strings(names)
	for i, n := range names {
		if n == "app" && i != 0 {
			copy(names[1:i+1], names[:i])
			names[0] = "app"
			break
		}
	}
	return names, nil
}

// LiveServices lists the services that are running or restarting.
func LiveServices(env Env) ([]string, error) {
	cmd := buildCmd(env, false, "ps", "--services", "--status=running", "--status=restarting")
	cmd.Stdout = nil
	cmd.Stderr = nil
	out, err := cmd.Output()
	if err != nil {
		var exitErr *exec.ExitError
		if errors.As(err, &exitErr) && len(exitErr.Stderr) > 0 {
			return nil, fmt.Errorf("listing live services: %s", strings.TrimSpace(string(exitErr.Stderr)))
		}
		return nil, fmt.Errorf("listing live services: %w", err)
	}
	return strings.Fields(string(out)), nil
}

func Port(env Env, service string, containerPort int) (string, error) {
	cmd := buildCmd(env, false, "port", service, fmt.Sprintf("%d", containerPort))
	cmd.Stdout = nil
	cmd.Stderr = nil
	out, err := cmd.Output()
	if err != nil {
		return "", err
	}
	// Handle IPv6: skip [::] lines, parse last colon for port
	for _, line := range strings.Split(strings.TrimSpace(string(out)), "\n") {
		if strings.Contains(line, "[::]:") {
			continue
		}
		lastColon := strings.LastIndex(line, ":")
		if lastColon >= 0 {
			return line[lastColon+1:], nil
		}
	}
	return "", fmt.Errorf("could not parse port from: %s", out)
}
