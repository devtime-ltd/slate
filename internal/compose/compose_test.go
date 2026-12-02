package compose

import (
	"os"
	"os/exec"
	"path/filepath"
	"reflect"
	"slices"
	"strconv"
	"strings"
	"testing"

	"github.com/devtime-ltd/slate/internal/workspace"
)

func TestAppLikeFromConfigJSON(t *testing.T) {
	data := []byte(`{"services": {
		"abc":     {"volumes": [{"type": "bind", "source": "/x", "target": "/app"}]},
		"app":     {"volumes": [{"type": "bind", "source": "/x", "target": "/app"}]},
		"zed":     {"volumes": [{"type": "bind", "source": "/x", "target": "/app"}]},
		"mysql":   {"volumes": [{"type": "volume", "target": "/var/lib/mysql"}]},
		"mailpit": {}
	}}`)

	got, err := appLikeFromConfigJSON(data)
	if err != nil {
		t.Fatal(err)
	}
	want := []string{"app", "abc", "zed"}
	if !slices.Equal(got, want) {
		t.Errorf("got %v, want %v (app first, rest sorted)", got, want)
	}
}

func TestAppLikeFromConfigJSONNoAppBinds(t *testing.T) {
	got, err := appLikeFromConfigJSON([]byte(`{"services": {"db": {"volumes": [{"type": "volume", "target": "/data"}]}}}`))
	if err != nil {
		t.Fatal(err)
	}
	if len(got) != 0 {
		t.Errorf("got %v, want empty", got)
	}
}

func TestAppLikeFromConfigJSONInvalid(t *testing.T) {
	if _, err := appLikeFromConfigJSON([]byte("not json")); err == nil {
		t.Error("invalid JSON should error")
	}
}

func composeArgs(t *testing.T, env Env) []string {
	t.Helper()
	return buildComposeCmd(env, false, false, "config").Args
}

func flagValue(args []string, flag string) (string, bool) {
	for i, a := range args {
		if a == flag && i+1 < len(args) {
			return args[i+1], true
		}
	}
	return "", false
}

func TestComposeRunsInTheProjectDirOfAnInlineScaffold(t *testing.T) {
	ws := t.TempDir()
	args := composeArgs(t, Env{WorkspaceDir: ws, ProjectDir: ws})

	if got, _ := flagValue(args, "--project-directory"); got != ws {
		t.Errorf("--project-directory = %q, want %q in %v", got, ws, args)
	}
	if got, _ := flagValue(args, "-f"); got != filepath.Join(ws, ".slate", "compose.yaml") {
		t.Errorf("-f = %q, want the generated copy under .slate", got)
	}
}

func TestComposeNeverInterpolatesFromTheProjectDirEnv(t *testing.T) {
	ws := t.TempDir()
	if err := os.WriteFile(filepath.Join(ws, ".env"), []byte("LEAK=1\n"), 0o644); err != nil {
		t.Fatal(err)
	}
	args := composeArgs(t, Env{WorkspaceDir: ws, ProjectDir: ws})
	if got, _ := flagValue(args, "--env-file"); got != os.DevNull {
		t.Errorf("--env-file = %q, want %s while .env.container is absent, in %v", got, os.DevNull, args)
	}

	envContainer := filepath.Join(ws, ".env.container")
	if err := os.WriteFile(envContainer, []byte("A=1\n"), 0o644); err != nil {
		t.Fatal(err)
	}
	args = composeArgs(t, Env{WorkspaceDir: ws, ProjectDir: ws})
	if got, _ := flagValue(args, "--env-file"); got != envContainer {
		t.Errorf("--env-file = %q, want %q", got, envContainer)
	}
}

func TestComposeKeepsItsProjectDirForBuiltInScaffolds(t *testing.T) {
	args := composeArgs(t, Env{WorkspaceDir: t.TempDir()})
	if _, ok := flagValue(args, "--project-directory"); ok {
		t.Errorf("no project directory override expected in %v", args)
	}
	if got, _ := flagValue(args, "--env-file"); got != os.DevNull {
		t.Errorf("--env-file = %q, want %s so .slate/.env is never read, in %v", got, os.DevNull, args)
	}
}

func newEnvProject(t *testing.T, mainSlateYml, branchSlateYml string) (mainRoot, wsDir string) {
	t.Helper()
	dataDir := t.TempDir()
	t.Setenv("SLATE_DATA_DIR", dataDir)
	if err := os.WriteFile(filepath.Join(dataDir, "entrypoint.sh"), nil, 0o755); err != nil {
		t.Fatal(err)
	}

	mainRoot = t.TempDir()
	git := func(dir string, args ...string) {
		t.Helper()
		cmd := exec.Command("git", append([]string{"-c", "user.email=test@test", "-c", "user.name=test", "-c", "commit.gpgsign=false"}, args...)...)
		cmd.Dir = dir
		if out, err := cmd.CombinedOutput(); err != nil {
			t.Fatalf("git %v: %v\n%s", args, err, out)
		}
	}
	git(mainRoot, "init", "-q", "-b", "main")
	if err := os.WriteFile(filepath.Join(mainRoot, "slate.yml"), []byte(mainSlateYml), 0o644); err != nil {
		t.Fatal(err)
	}
	git(mainRoot, "add", ".")
	git(mainRoot, "commit", "-q", "-m", "init")

	wsDir = filepath.Join(mainRoot, ".slate", "workspaces", "feat")
	git(mainRoot, "worktree", "add", "-q", "-b", "slate/feat", wsDir)
	if branchSlateYml != "" {
		if err := os.WriteFile(filepath.Join(wsDir, "slate.yml"), []byte(branchSlateYml), 0o644); err != nil {
			t.Fatal(err)
		}
		git(wsDir, "commit", "-q", "-am", "branch config")
	}

	workspace.SetMainRootOverride(mainRoot)
	t.Cleanup(func() { workspace.SetMainRootOverride("") })
	return mainRoot, wsDir
}

func TestNewEnvTakesTheProjectDirFromCommittedConfig(t *testing.T) {
	_, wsDir := newEnvProject(t, "scaffold: laravel\n", "scaffold:\n  compose: ./docker/compose.yaml\n")
	// a container rewriting the working copy must not move the project directory
	if err := os.WriteFile(filepath.Join(wsDir, "slate.yml"), []byte("scaffold:\n  compose: ./elsewhere/compose.yaml\n"), 0o644); err != nil {
		t.Fatal(err)
	}

	env, err := NewEnv("feat", wsDir, "proj--feat")
	if err != nil {
		t.Fatal(err)
	}
	if want := filepath.Join(wsDir, "docker"); env.ProjectDir != want {
		t.Errorf("ProjectDir = %q, want %q", env.ProjectDir, want)
	}
}

func TestNewEnvSurvivesABrokenMainSlateYml(t *testing.T) {
	mainRoot, wsDir := newEnvProject(t, "scaffold: laravel\n", "")
	if err := os.WriteFile(filepath.Join(mainRoot, "slate.yml"), []byte("scaffold: [\n"), 0o644); err != nil {
		t.Fatal(err)
	}
	// the branch's committed copy is still readable, so it wins
	env, err := NewEnv("feat", wsDir, "proj--feat")
	if err != nil {
		t.Fatalf("teardown commands must still get an Env: %v", err)
	}
	if env.ProjectDir != "" {
		t.Errorf("ProjectDir = %q, want compose's default for a built-in scaffold", env.ProjectDir)
	}
}

func TestMountSourcesFromConfigJSON(t *testing.T) {
	data := []byte(`{
		"services": {
			"web": {"volumes": [
				{"type": "bind", "source": "/ws", "target": "/app"},
				{"type": "bind", "source": "/ws/docker/nginx.conf", "target": "/etc/nginx/nginx.conf"},
				{"type": "volume", "source": "data", "target": "/data"}
			]}
		},
		"secrets": {"token": {"file": "/ws/secrets/token"}, "external": {"external": true}},
		"configs": {"site": {"file": "/ws/docker/site.conf"}}
	}`)
	got, err := mountSourcesFromConfigJSON(data)
	if err != nil {
		t.Fatal(err)
	}
	want := []mountSource{
		{"config site", "/ws/docker/site.conf"},
		{"secret token", "/ws/secrets/token"},
		{"service web", "/ws"},
		{"service web", "/ws/docker/nginx.conf"},
	}
	if !reflect.DeepEqual(got, want) {
		t.Errorf("got %v, want %v", got, want)
	}
}

func bindConfig(source string) []byte {
	return []byte(`{"services": {"web": {"volumes": [{"type": "bind", "source": ` + strconv.Quote(source) + `, "target": "/x"}]}}}`)
}

func symlink(t *testing.T, target, link string) {
	t.Helper()
	if err := os.Symlink(target, link); err != nil {
		t.Fatal(err)
	}
}

// Docker resolves a bind source on the host each time a container starts, so
// a link planted from inside a container would mount whatever it points at.
func TestStartIsRefusedWhenAMountPassesThroughASymlink(t *testing.T) {
	ws, host := t.TempDir(), t.TempDir()
	if err := os.MkdirAll(filepath.Join(ws, "docker", "real"), 0o755); err != nil {
		t.Fatal(err)
	}
	symlink(t, host, filepath.Join(ws, "docker", "conf"))
	symlink(t, filepath.Join(host, "id_ed25519"), filepath.Join(ws, "docker", "real", "token"))
	env := Env{WorkspaceDir: ws}

	cases := map[string]struct {
		config []byte
		link   string
	}{
		"a directory on the way": {bindConfig(filepath.Join(ws, "docker", "conf", "nginx.conf")), filepath.Join("docker", "conf")},
		"the source itself":      {bindConfig(filepath.Join(ws, "docker", "real", "token")), filepath.Join("docker", "real", "token")},
		"a secret's file":        {[]byte(`{"secrets": {"token": {"file": ` + strconv.Quote(filepath.Join(ws, "docker", "real", "token")) + `}}}`), filepath.Join("docker", "real", "token")},
		"a config's file":        {[]byte(`{"configs": {"site": {"file": ` + strconv.Quote(filepath.Join(ws, "docker", "conf", "site.conf")) + `}}}`), filepath.Join("docker", "conf")},
	}
	for name, tc := range cases {
		err := checkMountSources(env, tc.config)
		if err == nil || !strings.Contains(err.Error(), "the symlink "+tc.link+":") {
			t.Errorf("%s: want the link %s named, got %v", name, tc.link, err)
		}
	}
}

func TestStartIsRefusedWhenTheComposeDirectoryIsASymlink(t *testing.T) {
	ws, host := t.TempDir(), t.TempDir()
	symlink(t, host, filepath.Join(ws, "docker"))

	err := checkMountSources(Env{WorkspaceDir: ws, ProjectDir: filepath.Join(ws, "docker")}, []byte(`{}`))
	if err == nil || !strings.Contains(err.Error(), "the symlink docker:") {
		t.Fatalf("want the compose directory refused, got %v", err)
	}
}

func TestStartAllowsMountsWithNoSymlinkInsideTheWorkspace(t *testing.T) {
	ws, host := t.TempDir(), t.TempDir()
	if err := os.MkdirAll(filepath.Join(ws, "docker", "conf"), 0o755); err != nil {
		t.Fatal(err)
	}
	symlink(t, t.TempDir(), filepath.Join(host, "link"))
	env := Env{WorkspaceDir: ws, ProjectDir: filepath.Join(ws, "docker")}

	for name, source := range map[string]string{
		"the workspace root":          ws,
		"a real directory":            filepath.Join(ws, "docker", "conf"),
		"a path compose will create":  filepath.Join(ws, "docker", "cache", "composer"),
		"a link outside the worktree": filepath.Join(host, "link", "file"),
	} {
		if err := checkMountSources(env, bindConfig(source)); err != nil {
			t.Errorf("%s: %v", name, err)
		}
	}
}

// compose reports paths as spelled on its command line, which need not be the
// spelling slate holds for the workspace.
func TestMountCheckMatchesEitherSpellingOfTheWorkspacePath(t *testing.T) {
	realWs, host := t.TempDir(), t.TempDir()
	realWs, err := filepath.EvalSymlinks(realWs)
	if err != nil {
		t.Fatal(err)
	}
	symlink(t, host, filepath.Join(realWs, "conf"))
	spelled := filepath.Join(t.TempDir(), "ws")
	symlink(t, realWs, spelled)

	err = checkMountSources(Env{WorkspaceDir: spelled}, bindConfig(filepath.Join(realWs, "conf", "nginx.conf")))
	if err == nil || !strings.Contains(err.Error(), "the symlink conf:") {
		t.Fatalf("want the link found through the resolved workspace path, got %v", err)
	}
}

func TestCheckMountSourcesReadsTheConfigWithTheFileMounts(t *testing.T) {
	ws, host := t.TempDir(), t.TempDir()
	if err := os.MkdirAll(filepath.Join(ws, ".slate", "files"), 0o755); err != nil {
		t.Fatal(err)
	}
	if err := os.WriteFile(filepath.Join(ws, ".slate", "compose.files.yaml"), nil, 0o644); err != nil {
		t.Fatal(err)
	}
	planted := filepath.Join(ws, ".slate", "files", "file_0")
	symlink(t, filepath.Join(host, "id_ed25519"), planted)

	bin := t.TempDir()
	argsLog := filepath.Join(bin, "args")
	script := "#!/bin/sh\necho \"$@\" > " + argsLog + "\ncat <<'EOF'\n" + string(bindConfig(planted)) + "\nEOF\n"
	if err := os.WriteFile(filepath.Join(bin, "docker"), []byte(script), 0o755); err != nil {
		t.Fatal(err)
	}
	t.Setenv("PATH", bin+string(os.PathListSeparator)+os.Getenv("PATH"))

	err := CheckMountSources(Env{WorkspaceDir: ws, ComposeProject: "slate__p--ws"})
	if err == nil || !strings.Contains(err.Error(), filepath.Join(".slate", "files", "file_0")) {
		t.Fatalf("want the planted file mount refused, got %v", err)
	}
	args, _ := os.ReadFile(argsLog)
	if !strings.Contains(string(args), "compose.files.yaml") || !strings.Contains(string(args), "config --format json") {
		t.Errorf("config should be resolved with the file mounts override, ran: %s", args)
	}
}
