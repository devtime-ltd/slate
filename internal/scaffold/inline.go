package scaffold

import (
	"errors"
	"fmt"
	"io"
	"os"
	"path/filepath"
	"sort"
	"strings"

	"gopkg.in/yaml.v3"

	"github.com/devtime-ltd/slate/internal/config"
	"github.com/devtime-ltd/slate/internal/safeio"
	"github.com/devtime-ltd/slate/internal/workspace"
)

type inlineScaffold struct {
	def *config.InlineScaffold
}

func (s *inlineScaffold) Name() string                    { return "inline" }
func (s *inlineScaffold) DefaultFiles() map[string]string { return nil }
func (s *inlineScaffold) Tools() map[string]config.Tool   { return nil }
func (s *inlineScaffold) AppLikeServices() []string       { return nil }

func (s *inlineScaffold) DefaultEnv(hostname string, globalCfg config.GlobalConfig) map[string]string {
	return nil
}

func (s *inlineScaffold) Subdomains() map[string]Subdomain {
	out := make(map[string]Subdomain, len(s.def.Subdomains))
	for prefix, sp := range s.def.Subdomains {
		out[prefix] = Subdomain{Service: sp.Service, Port: sp.Port}
	}
	return out
}

// ComposeProjectDir is the directory an inline scaffold's compose file sits
// in within the workspace. Compose resolves the file's relative paths against
// it, so they mean what they mean without slate. "" keeps compose's default.
func ComposeProjectDir(workspaceDir string, ref config.ScaffoldRef) string {
	if ref.Inline == nil || ref.Inline.Compose == "" {
		return ""
	}
	rel := filepath.Clean(ref.Inline.Compose)
	if !filepath.IsLocal(rel) {
		return ""
	}
	return filepath.Join(workspaceDir, filepath.Dir(rel))
}

// generateInline sources .slate/compose.yaml from the file named in slate.yml.
// No compose path (including legacy `none`) generates nothing.
func generateInline(workspaceDir, mainRoot string, cfg config.ProjectConfig, id Identity) error {
	def := cfg.Scaffold.Inline
	if def == nil || def.Compose == "" {
		return nil
	}

	rel := filepath.Clean(def.Compose)
	if !filepath.IsLocal(rel) {
		return fmt.Errorf("scaffold compose path %q must be relative and stay inside the project", def.Compose)
	}

	// Trusted sources only: the branch's committed copy (containers cannot
	// commit), else the main checkout. Never the container-writable worktree.
	data, ok := workspace.CommittedFile(mainRoot, workspaceDir, rel)
	if !ok {
		var err error
		data, err = os.ReadFile(filepath.Join(mainRoot, rel))
		if err != nil {
			return fmt.Errorf("scaffold compose file %s: %w (commit it on this branch or add it to the main checkout)", def.Compose, err)
		}
	}

	content := string(data)
	if strings.HasSuffix(rel, ".tmpl") {
		rendered, err := renderCompose(content, mainRoot, cfg, id)
		if err != nil {
			return fmt.Errorf("rendering %s: %w", def.Compose, err)
		}
		content = rendered
	}

	if err := refuseExternalComposeFiles(content); err != nil {
		return fmt.Errorf("scaffold compose file %s: %w", def.Compose, err)
	}

	slateFd, err := safeio.OpenDir(filepath.Join(workspaceDir, ".slate"))
	if err != nil {
		return fmt.Errorf("opening .slate: %w", err)
	}
	defer slateFd.Close()
	return safeio.WriteFileAt(slateFd, filepath.Base(ComposeFilePath(workspaceDir)), []byte(content), 0o644)
}

// refuseExternalComposeFiles rejects the compose keys that read further
// compose files. Compose would take those from the worktree's working copy,
// which containers can write, and never from committed content.
func refuseExternalComposeFiles(content string) error {
	const why = "compose would read that file from the worktree's working copy, which containers can write; keep the services in this one file"
	dec := yaml.NewDecoder(strings.NewReader(content))
	for {
		var doc struct {
			Include  any `yaml:"include"`
			Services map[string]struct {
				Extends any `yaml:"extends"`
			} `yaml:"services"`
		}
		if err := dec.Decode(&doc); errors.Is(err, io.EOF) {
			return nil
		} else if err != nil {
			return err
		}
		if doc.Include != nil {
			return fmt.Errorf("include: is not supported (%s)", why)
		}
		names := make([]string, 0, len(doc.Services))
		for name := range doc.Services {
			names = append(names, name)
		}
		sort.Strings(names)
		for _, name := range names {
			if extends, ok := doc.Services[name].Extends.(map[string]any); ok {
				if _, external := extends["file"]; external {
					return fmt.Errorf("service %s: extends with a file: is not supported (%s)", name, why)
				}
			}
		}
	}
}
