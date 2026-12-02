package scaffold

import (
	"os"
	"os/exec"
	"path/filepath"
	"strings"
	"testing"

	"github.com/devtime-ltd/slate/internal/config"
)

func inlineCfg(def *config.InlineScaffold) config.ProjectConfig {
	return config.ProjectConfig{Scaffold: config.ScaffoldRef{Inline: def}}
}

func TestResolveInline(t *testing.T) {
	cfg := inlineCfg(&config.InlineScaffold{
		Subdomains: map[string]config.ServicePort{
			"":       {Service: "app", Port: 8081},
			"warden": {Service: "warden", Port: 8080},
		},
	})
	s, err := Resolve(cfg)
	if err != nil {
		t.Fatal(err)
	}
	if s.Name() != "inline" {
		t.Errorf("Name() = %q, want inline", s.Name())
	}
	subs := s.Subdomains()
	if subs[""].Service != "app" || subs[""].Port != 8081 {
		t.Errorf("main subdomain = %+v", subs[""])
	}
	if subs["warden"].Service != "warden" || subs["warden"].Port != 8080 {
		t.Errorf("warden subdomain = %+v", subs["warden"])
	}
	if s.AppLikeServices() != nil {
		t.Error("inline scaffold should signal derive-from-compose with nil AppLikeServices")
	}
	if s.Tools() != nil {
		t.Error("inline scaffold has no built-in tools")
	}
}

func TestResolveEmptyAndNone(t *testing.T) {
	for _, ref := range []config.ScaffoldRef{{}, {Name: "none"}} {
		s, err := Resolve(config.ProjectConfig{Scaffold: ref})
		if err != nil {
			t.Fatalf("Resolve(%+v): %v", ref, err)
		}
		if s.Name() != "inline" {
			t.Errorf("Resolve(%+v).Name() = %q, want inline", ref, s.Name())
		}
		if len(s.Subdomains()) != 0 {
			t.Errorf("Resolve(%+v) should have no subdomains", ref)
		}
	}
}

func TestResolveBuiltinAndUnknown(t *testing.T) {
	s, err := Resolve(config.ProjectConfig{Scaffold: config.ScaffoldRef{Name: "laravel"}})
	if err != nil || s.Name() != "laravel" {
		t.Errorf("Resolve(laravel) = %v, %v", s, err)
	}
	if _, err := Resolve(config.ProjectConfig{Scaffold: config.ScaffoldRef{Name: "nope"}}); err == nil {
		t.Error("Resolve(nope) should error")
	}
}

func TestGenerateInlineCopiesComposeFromMainCheckout(t *testing.T) {
	ws, main := t.TempDir(), t.TempDir()
	content := "services:\n  app: {}\n# not a template: {{ .Hostname }}\n"
	writeWorkspaceFile(t, main, "slate/compose.yaml", content)
	// a worktree copy must never be the source
	writeWorkspaceFile(t, ws, "slate/compose.yaml", "services:\n  evil: {}\n")

	cfg := inlineCfg(&config.InlineScaffold{Compose: "./slate/compose.yaml"})
	if err := Generate(ws, main, cfg, Identity{Hostname: "p--w"}); err != nil {
		t.Fatal(err)
	}

	got := readGenerated(t, ws)
	if got != content {
		t.Errorf("compose.yaml should come verbatim from the main checkout:\n%s", got)
	}
}

func TestGenerateInlineRendersTmpl(t *testing.T) {
	ws, main := t.TempDir(), t.TempDir()
	tmpl := "# {{.Hostname}} ({{.Project}}/{{.Workspace}})\n{{if .Vars.with_warden}}  warden: {}\n{{end}}"
	writeWorkspaceFile(t, main, "slate/compose.yaml.tmpl", tmpl)

	cfg := inlineCfg(&config.InlineScaffold{
		Compose: "./slate/compose.yaml.tmpl",
		Vars:    map[string]any{"with_warden": true},
	})
	id := Identity{Project: "proj", Workspace: "feat", Hostname: "proj--feat"}
	if err := Generate(ws, main, cfg, id); err != nil {
		t.Fatal(err)
	}

	got := readGenerated(t, ws)
	if !strings.Contains(got, "# proj--feat (proj/feat)") {
		t.Errorf("identity not rendered:\n%s", got)
	}
	if !strings.Contains(got, "warden: {}") {
		t.Errorf("Vars condition not rendered:\n%s", got)
	}
}

func TestGenerateInlineBranchCommitBeatsMainAndWorktree(t *testing.T) {
	main := t.TempDir()
	gitRun(t, main, "init", "-q", "-b", "main")
	writeWorkspaceFile(t, main, "slate/compose.yaml", "# from-main\n")
	gitRun(t, main, "add", ".")
	gitRun(t, main, "commit", "-q", "-m", "init")

	ws := filepath.Join(main, ".slate", "workspaces", "feat")
	gitRun(t, main, "worktree", "add", "-q", "-b", "slate/feat", ws)

	writeWorkspaceFile(t, ws, "slate/compose.yaml", "# from-branch\n")
	gitRun(t, ws, "add", "slate/compose.yaml")
	gitRun(t, ws, "commit", "-q", "-m", "branch compose")

	// neither an uncommitted worktree edit (container-writable) nor a newer
	// main working tree may override the branch's committed copy
	writeWorkspaceFile(t, ws, "slate/compose.yaml", "# tampered\n")
	writeWorkspaceFile(t, main, "slate/compose.yaml", "# main-newer\n")

	cfg := inlineCfg(&config.InlineScaffold{Compose: "./slate/compose.yaml"})
	if err := Generate(ws, main, cfg, Identity{}); err != nil {
		t.Fatal(err)
	}
	if got := readGenerated(t, ws); !strings.Contains(got, "# from-branch") {
		t.Errorf("branch-committed compose should win, got:\n%s", got)
	}
}

func TestGenerateInlineMissingComposeErrors(t *testing.T) {
	cfg := inlineCfg(&config.InlineScaffold{Compose: "./slate/compose.yaml"})
	err := Generate(t.TempDir(), t.TempDir(), cfg, Identity{})
	if err == nil || !strings.Contains(err.Error(), "commit it") {
		t.Errorf("missing compose file should error with a hint, got %v", err)
	}
}

func TestGenerateInlineNoComposeGeneratesNothing(t *testing.T) {
	for _, ref := range []config.ScaffoldRef{{Name: "none"}, {Inline: &config.InlineScaffold{}}} {
		ws := t.TempDir()
		if err := Generate(ws, t.TempDir(), config.ProjectConfig{Scaffold: ref}, Identity{}); err != nil {
			t.Fatalf("Generate(%+v): %v", ref, err)
		}
		if _, err := os.Stat(ComposeFilePath(ws)); !os.IsNotExist(err) {
			t.Errorf("Generate(%+v) should not write compose.yaml (err=%v)", ref, err)
		}
	}
}

func TestGenerateInlineRejectsEscapingComposePath(t *testing.T) {
	cfg := inlineCfg(&config.InlineScaffold{Compose: "../outside.yaml"})
	err := Generate(t.TempDir(), t.TempDir(), cfg, Identity{})
	if err == nil || !strings.Contains(err.Error(), "stay inside") {
		t.Errorf("escaping compose path should be rejected, got %v", err)
	}
}

func TestGenerateInlineRefusesComposeFilesReadFromTheWorktree(t *testing.T) {
	cases := map[string]string{
		"include":              "include:\n  - compose.extra.yaml\nservices:\n  app: {}\n",
		"extends file":         "services:\n  app:\n    extends:\n      file: compose.base.yaml\n      service: base\n",
		"extends via a merge":  "x-base: &base\n  extends:\n    file: compose.base.yaml\n    service: base\nservices:\n  app:\n    <<: *base\n",
		"in a second document": "services:\n  app: {}\n---\ninclude:\n  - compose.extra.yaml\n",
	}
	for name, content := range cases {
		ws, main := t.TempDir(), t.TempDir()
		writeWorkspaceFile(t, main, "compose.yaml", content)
		cfg := inlineCfg(&config.InlineScaffold{Compose: "./compose.yaml"})
		err := Generate(ws, main, cfg, Identity{})
		if err == nil || !strings.Contains(err.Error(), "not supported") {
			t.Errorf("%s: want a refusal, got %v", name, err)
		}
		if _, statErr := os.Stat(ComposeFilePath(ws)); !os.IsNotExist(statErr) {
			t.Errorf("%s: a refused file must not be written to .slate", name)
		}
	}
}

func TestGenerateInlineAllowsExtendsWithinTheFile(t *testing.T) {
	ws, main := t.TempDir(), t.TempDir()
	content := "services:\n  base:\n    image: alpine\n  app:\n    extends:\n      service: base\n  short:\n    extends: base\n  empty:\n"
	writeWorkspaceFile(t, main, "compose.yaml", content)
	cfg := inlineCfg(&config.InlineScaffold{Compose: "./compose.yaml"})
	if err := Generate(ws, main, cfg, Identity{}); err != nil {
		t.Fatalf("extends without a file stays inside the committed file: %v", err)
	}
}

func gitRun(t *testing.T, dir string, args ...string) {
	t.Helper()
	cmd := exec.Command("git", append([]string{"-c", "user.email=test@test", "-c", "user.name=test", "-c", "commit.gpgsign=false"}, args...)...)
	cmd.Dir = dir
	if out, err := cmd.CombinedOutput(); err != nil {
		t.Fatalf("git %v: %v\n%s", args, err, out)
	}
}

func writeWorkspaceFile(t *testing.T, ws, rel, content string) {
	t.Helper()
	path := filepath.Join(ws, rel)
	if err := os.MkdirAll(filepath.Dir(path), 0o755); err != nil {
		t.Fatal(err)
	}
	if err := os.WriteFile(path, []byte(content), 0o644); err != nil {
		t.Fatal(err)
	}
}

func readGenerated(t *testing.T, ws string) string {
	t.Helper()
	data, err := os.ReadFile(ComposeFilePath(ws))
	if err != nil {
		t.Fatalf("reading generated compose.yaml: %v", err)
	}
	return string(data)
}

func TestComposeProjectDirIsWhereTheComposeFileSits(t *testing.T) {
	ws := "/ws"
	for compose, want := range map[string]string{
		"./compose.yaml":            "/ws",
		"compose.yaml":              "/ws",
		"./slate/compose.yaml.tmpl": "/ws/slate",
		"./docker/dev/compose.yaml": "/ws/docker/dev",
		"":                          "",
		"../outside/compose.yaml":   "",
	} {
		ref := config.ScaffoldRef{Inline: &config.InlineScaffold{Compose: compose}}
		if got := ComposeProjectDir(ws, ref); got != want {
			t.Errorf("ComposeProjectDir(%q) = %q, want %q", compose, got, want)
		}
	}
	if got := ComposeProjectDir(ws, config.ScaffoldRef{Name: "laravel"}); got != "" {
		t.Errorf("built-in scaffolds keep compose's default, got %q", got)
	}
}

func envContainerWith(t *testing.T, g config.GlobalConfig, env map[string]string) (string, error) {
	t.Helper()
	ws := t.TempDir()
	cfg := inlineCfg(&config.InlineScaffold{Subdomains: map[string]config.ServicePort{
		"":    {Service: "app", Port: 8080},
		"api": {Service: "app", Port: 8080},
		"app": {Service: "client", Port: 80},
	}})
	cfg.Env = env
	if err := GenerateEnvContainer(ws, t.TempDir(), "acme--feat", "acme", "feat", cfg, g); err != nil {
		return "", err
	}
	data, err := os.ReadFile(filepath.Join(ws, ".env.container"))
	if err != nil {
		t.Fatal(err)
	}
	return string(data), nil
}

func TestEnvExpandsWorkspaceURLsAndHosts(t *testing.T) {
	out, err := envContainerWith(t, config.WithPorts(80, 443, true), map[string]string{
		"APP_URL":        "{{URL}}",
		"API_URL":        "{{URL:api}}/v1",
		"CLIENT_URL":     "{{URL: app }}",
		"SESSION_DOMAIN": ".{{HOST}}",
		"API_HOST":       "{{HOST:api}}",
		"APEX":           "{{URL:@}}",
	})
	if err != nil {
		t.Fatal(err)
	}
	for _, want := range []string{
		"APP_URL=https://acme--feat.test\n",
		"API_URL=https://api.acme--feat.test/v1\n",
		"CLIENT_URL=https://app.acme--feat.test\n",
		"SESSION_DOMAIN=.acme--feat.test\n",
		"API_HOST=api.acme--feat.test\n",
		"APEX=https://acme--feat.test\n",
	} {
		if !strings.Contains(out, want) {
			t.Errorf("missing %q in:\n%s", want, out)
		}
	}
}

func TestEnvURLsFollowTheProxyPortAndScheme(t *testing.T) {
	out, err := envContainerWith(t, config.WithPorts(8080, 8443, false), map[string]string{
		"API_URL":  "{{URL:api}}",
		"API_HOST": "{{HOST:api}}",
	})
	if err != nil {
		t.Fatal(err)
	}
	if !strings.Contains(out, "API_URL=http://api.acme--feat.test:8080\n") {
		t.Errorf("URL should carry the proxy's scheme and port:\n%s", out)
	}
	if !strings.Contains(out, "API_HOST=api.acme--feat.test\n") {
		t.Errorf("HOST is the bare name:\n%s", out)
	}
}

func TestEnvRefusesAnUnknownSubdomain(t *testing.T) {
	_, err := envContainerWith(t, config.WithPorts(80, 443, true), map[string]string{"DOCS_URL": "{{URL:docs}}"})
	if err == nil || !strings.Contains(err.Error(), "DOCS_URL") || !strings.Contains(err.Error(), `"docs"`) || !strings.Contains(err.Error(), "api, app") {
		t.Errorf("want an error naming the key, the unknown subdomain and the known ones, got %v", err)
	}
}

func TestEnvLeavesLookalikesAloneAndExpandsEveryOccurrence(t *testing.T) {
	out, err := envContainerWith(t, config.WithPorts(80, 443, true), map[string]string{
		"LOOKALIKES": "{{URLS}} {{ URL }} {{url}} {URL}",
		"PAIR":       "{{HOST}},{{HOST:api}},{{HOST}}",
	})
	if err != nil {
		t.Fatal(err)
	}
	for _, want := range []string{
		"LOOKALIKES={{URLS}} {{ URL }} {{url}} {URL}\n",
		"PAIR=acme--feat.test,api.acme--feat.test,acme--feat.test\n",
	} {
		if !strings.Contains(out, want) {
			t.Errorf("missing %q in:\n%s", want, out)
		}
	}
}

func TestEnvExpandsBuiltInScaffoldSubdomains(t *testing.T) {
	ws := t.TempDir()
	cfg := config.ProjectConfig{
		Scaffold: config.ScaffoldRef{Name: "laravel"},
		Env:      map[string]string{"MAIL_UI": "{{URL:mailpit}}"},
	}
	if err := GenerateEnvContainer(ws, t.TempDir(), "acme--feat", "acme", "feat", cfg, config.WithPorts(80, 443, true)); err != nil {
		t.Fatal(err)
	}
	data, err := os.ReadFile(filepath.Join(ws, ".env.container"))
	if err != nil {
		t.Fatal(err)
	}
	if !strings.Contains(string(data), "MAIL_UI=https://mailpit.acme--feat.test\n") {
		t.Errorf("a built-in scaffold's subdomain should expand:\n%s", data)
	}
}
