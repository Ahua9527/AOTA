package cli

import (
	"flag"
	"fmt"
	"io/fs"
	"os"
	"path/filepath"
	"strings"

	"github.com/Ahua9527/AOTA/skills"
)

func (a *App) runSkill(args []string) error {
	return a.dispatch(args, "skill", "aota skill <print|install> [flags]", map[string]func([]string) error{
		"print": a.runSkillPrint, "show": a.runSkillPrint, "install": a.runSkillInstall,
	})
}

func (a *App) runSkillPrint(args []string) error {
	if a.Global.Help {
		fmt.Fprintln(a.Stdout, "Usage: aota skill print [--file SKILL.md]")
		return nil
	}
	fsFlags := flag.NewFlagSet("skill print", flag.ContinueOnError)
	rel := fsFlags.String("file", "SKILL.md", "")
	if _, err := parseFlagsInterspersed(fsFlags, args); err != nil {
		return err
	}
	clean := filepath.ToSlash(filepath.Clean(*rel))
	if strings.HasPrefix(clean, "..") || filepath.IsAbs(clean) {
		return &UsageError{Code: "INVALID_PATH", Message: "invalid relative skill file path"}
	}
	data, err := fs.ReadFile(skills.FS, "aota/"+clean)
	if err != nil {
		return &UsageError{Code: "SKILL_FILE_NOT_FOUND", Message: fmt.Sprintf("embedded skill file %q not found", clean)}
	}
	return a.emit(map[string]any{"file": clean, "content": string(data)}, "%s", data)
}

func (a *App) runSkillInstall(args []string) error {
	if a.Global.Help {
		fmt.Fprintln(a.Stdout, "Usage: aota skill install [--target auto|agents|claude|codex|cursor|magpie|all] [--dir <path>] [--force]")
		return nil
	}
	fsFlags := flag.NewFlagSet("skill install", flag.ContinueOnError)
	target, dir, force := fsFlags.String("target", "auto", ""), fsFlags.String("dir", "", ""), fsFlags.Bool("force", false, "")
	if _, err := parseFlagsInterspersed(fsFlags, args); err != nil {
		return err
	}
	destDirs, err := resolveSkillInstallDirs(*target, *dir)
	if err != nil {
		return err
	}
	if !*force {
		for _, destDir := range destDirs {
			if _, err := os.Stat(filepath.Join(destDir, "SKILL.md")); err == nil {
				return &UsageError{Code: "ALREADY_EXISTS", Message: fmt.Sprintf("skill already installed at %s (pass --force to overwrite)", destDir)}
			}
		}
	}
	var written []string
	for _, destDir := range destDirs {
		files, err := writeEmbeddedSkill(destDir)
		if err != nil {
			return fmt.Errorf("install skill to %s: %w", destDir, err)
		}
		written = append(written, files...)
	}
	payload := map[string]any{"installed_dir": destDirs[0], "installed_dirs": destDirs, "files": written}
	return a.emit(payload, "Installed AOTA skill to %s (%d files)\n", strings.Join(destDirs, ", "), len(written))
}

type skillTargetSpec struct {
	name       string
	detectRel  []string
	installRel []string
}

var skillTargets = []skillTargetSpec{
	{name: "agents", installRel: []string{".agents", "skills", "aota"}},
	{name: "claude", detectRel: []string{".claude"}, installRel: []string{".claude", "skills", "aota"}},
	{name: "codex", detectRel: []string{".codex"}, installRel: []string{".codex", "skills", "aota"}},
	{name: "cursor", detectRel: []string{".cursor"}, installRel: []string{".cursor", "skills", "aota"}},
	{name: "magpie", detectRel: []string{".config", "magpie"}, installRel: []string{".config", "magpie", "library", "skills", "aota"}},
}

func joinHomePath(home string, elems []string) string {
	parts := make([]string, 0, len(elems)+1)
	parts = append(parts, home)
	parts = append(parts, elems...)
	return filepath.Join(parts...)
}

func resolveSkillInstallDirs(target, dir string) ([]string, error) {
	if destDir := strings.TrimSpace(dir); destDir != "" {
		return []string{destDir}, nil
	}
	home, err := os.UserHomeDir()
	if err != nil {
		return nil, fmt.Errorf("resolve home directory: %w", err)
	}
	t := strings.ToLower(strings.TrimSpace(target))
	if t == "" || t == "auto" {
		var dirs []string
		for _, spec := range skillTargets {
			if len(spec.detectRel) == 0 {
				dirs = append(dirs, joinHomePath(home, spec.installRel))
				continue
			}
			if st, err := os.Stat(joinHomePath(home, spec.detectRel)); err == nil && st.IsDir() {
				dirs = append(dirs, joinHomePath(home, spec.installRel))
			}
		}
		return dirs, nil
	}
	if t == "all" {
		dirs := make([]string, 0, len(skillTargets))
		for _, spec := range skillTargets {
			dirs = append(dirs, joinHomePath(home, spec.installRel))
		}
		return dirs, nil
	}
	for _, spec := range skillTargets {
		if spec.name == t {
			return []string{joinHomePath(home, spec.installRel)}, nil
		}
	}
	return nil, &UsageError{Code: "INVALID_TARGET", Message: fmt.Sprintf("unknown --target %q", target)}
}

func writeEmbeddedSkill(destDir string) ([]string, error) {
	var written []string
	err := fs.WalkDir(skills.FS, "aota", func(p string, d fs.DirEntry, wErr error) error {
		if wErr != nil {
			return wErr
		}
		rel := strings.TrimPrefix(strings.TrimPrefix(p, "aota"), "/")
		if rel == "" || d.IsDir() {
			return os.MkdirAll(filepath.Join(destDir, filepath.FromSlash(rel)), 0o755)
		}
		content, err := fs.ReadFile(skills.FS, p)
		if err != nil {
			return err
		}
		out := filepath.Join(destDir, filepath.FromSlash(rel))
		if err := os.MkdirAll(filepath.Dir(out), 0o755); err != nil {
			return err
		}
		if err := os.WriteFile(out, content, 0o644); err != nil {
			return err
		}
		written = append(written, out)
		return nil
	})
	return written, err
}
