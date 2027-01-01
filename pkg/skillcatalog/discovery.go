package skillcatalog

import (
	"bufio"
	"bytes"
	"context"
	"io"
	"io/fs"
	"os"
	"path/filepath"
	"slices"
	"strings"

	"gopkg.in/yaml.v3"
)

// Options describes the selected CLI's effective filesystem roots.
type Options struct {
	// Provider is the base CLI, independent of a launch profile's display name.
	Provider string
	// Home is the native user's absolute home, including shared .agents skills.
	Home string
	// ConfigHome overrides CODEX_HOME or CLAUDE_CONFIG_DIR for the selected account.
	ConfigHome string
	// Directories lists explicit workspaces in native priority order.
	Directories []string
}

// Discover is a bounded, read-only fallback for drafts and inactive sessions.
// A missing or unreadable individual skill does not hide other installed skills.
func Discover(ctx context.Context, opts Options) ([]Skill, error) {
	if err := ctx.Err(); err != nil {
		return nil, err
	}
	if !filepath.IsAbs(opts.Home) || opts.ConfigHome != "" && !filepath.IsAbs(opts.ConfigHome) {
		return nil, fs.ErrInvalid
	}
	d := discovery{ctx: ctx, remaining: 2048, prefix: "/"}
	var project, personal []string
	home := func(name string) string { return filepath.Join(opts.Home, name) }
	config := opts.ConfigHome
	if config == "" {
		config = home("." + opts.Provider)
	}
	switch opts.Provider {
	case "codex":
		d.prefix = "$"
		project = []string{".agents/skills", ".codex/skills"}
		personal = []string{home(".agents/skills"), filepath.Join(config, "skills")}
		d.codexConfig(config, opts.Home)
	case "claude":
		project = []string{".claude/skills"}
		personal = []string{filepath.Join(config, "skills")}
	case "cursor":
		project = []string{".cursor/skills", ".agents/skills", ".claude/skills", ".codex/skills", ".grok/skills"}
		for _, rel := range append(project, ".cursor/skills-cursor") {
			personal = append(personal, home(rel))
		}
	case "antigravity":
		project = []string{".agents/skills", ".agent/skills", ".gemini/skills"}
		personal = []string{home(".gemini/config/skills"), home(".gemini/antigravity-cli/skills"), home(".gemini/skills"), home(".agents/skills")}
	default:
		return nil, nil
	}
	// Resolve only names beneath each project root, even when a checkout
	// contains a symlink to an unrelated user's skill or configuration file.
	for _, dir := range opts.Directories[:min(len(opts.Directories), 32)] {
		if !filepath.IsAbs(dir) || ctx.Err() != nil {
			continue
		}
		root, err := os.OpenRoot(dir)
		if err != nil {
			continue
		}
		for _, rel := range project {
			d.scan(root, rel, "", false)
		}
		if opts.Provider == "claude" {
			d.scan(root, ".claude/commands", "", true)
		}
		root.Close()
	}
	for _, path := range personal {
		d.scan(nil, path, "", false)
	}
	switch opts.Provider {
	case "codex":
		d.codexPlugins(config)
	case "claude":
		d.scan(nil, filepath.Join(config, "commands"), "", true)
		d.claudePlugins(config, opts.Directories)
	case "antigravity":
		d.antigravityPlugins(home(".gemini/config"))
	}
	if err := ctx.Err(); err != nil {
		return nil, err
	}
	return d.catalog.Skills(), nil
}

type discovery struct {
	// ctx cancels pending reads between entries.
	ctx context.Context
	// prefix is the literal invoker for the selected CLI.
	prefix string
	// catalog deduplicates native and plugin skills.
	catalog Catalog
	// remaining limits total inspected directory entries per request.
	remaining int
	// disabled records absolute paths explicitly turned off by Codex.
	disabled map[string]bool
	// plugins lists enabled Codex plugin IDs.
	plugins []string
}

func (d *discovery) entries(root *os.Root, path string) []string {
	if d.remaining <= 0 || d.ctx.Err() != nil || len(d.catalog.items) >= maxSkills {
		return nil
	}
	f := openEntry(root, path, fs.ModeDir)
	if f == nil {
		return nil
	}
	defer f.Close()
	names, _ := f.Readdirnames(d.remaining)
	d.remaining -= len(names)
	slices.Sort(names)
	return names
}

func (d *discovery) scan(root *os.Root, dir, plugin string, commands bool) {
	// Native plugin packages may group their skills more deeply than personal
	// and repository roots. The entry budget is shared across the whole walk.
	depth := 4
	if plugin != "" {
		depth = 9
	}
	d.walk(root, dir, plugin, commands, depth)
}

func (d *discovery) walk(root *os.Root, dir, plugin string, commands bool, depth int) {
	if depth == 0 {
		return
	}
	for _, entry := range d.entries(root, dir) {
		if d.ctx.Err() != nil || len(d.catalog.items) >= maxSkills {
			return
		}
		path := filepath.Join(dir, entry)
		if entry == ".system" && !commands && filepath.Base(dir) == "skills" {
			d.walk(root, path, plugin, false, depth-1)
			continue
		}
		if strings.HasPrefix(entry, ".") || entry == "node_modules" || entry == "venv" || entry == "__pycache__" {
			continue
		}
		name := entry
		if commands {
			if !strings.HasSuffix(entry, ".md") {
				continue
			}
			name = strings.TrimSuffix(entry, ".md")
		} else {
			path = filepath.Join(path, "SKILL.md")
		}
		abs := path
		if root != nil {
			abs = filepath.Join(root.Name(), path)
		}
		if d.disabled[abs] || d.disabled[filepath.Dir(abs)] {
			continue
		}
		header, ok := metadata(root, path, commands)
		if !ok {
			if !commands {
				d.walk(root, filepath.Dir(path), plugin, false, depth-1)
			}
			continue
		}
		if header.Invocable != nil && !*header.Invocable {
			continue
		}
		if len(d.disabled) != 0 {
			if resolved, err := filepath.EvalSymlinks(abs); err == nil && (d.disabled[resolved] || d.disabled[filepath.Dir(resolved)]) {
				continue
			}
		}
		if plugin != "" {
			name = plugin + ":" + name
		} else if !commands && safeName.MatchString(header.Name) {
			name = header.Name
		}
		d.catalog.Add(d.prefix, name, header.Description)
	}
}

type frontmatter struct {
	// Name identifies a skill when the document declares a safe token.
	Name string `yaml:"name"`
	// Description is the public summary.
	Description string `yaml:"description"`
	// Invocable can explicitly remove an internal skill from the picker.
	Invocable *bool `yaml:"user-invocable"`
}

// Skip devices and pipes before attempting to open a workspace entry.
func openEntry(root *os.Root, path string, kind fs.FileMode) *os.File {
	var info os.FileInfo
	var err error
	if root != nil {
		info, err = root.Stat(path)
	} else {
		info, err = os.Stat(path)
	}
	if err != nil || info.Mode().Type() != kind {
		return nil
	}
	var f *os.File
	if root != nil {
		f, err = root.Open(path)
	} else {
		f, err = os.Open(path)
	}
	if err != nil {
		return nil
	}
	return f
}

func read(root *os.Root, path string, limit int64) []byte {
	f := openEntry(root, path, 0)
	if f == nil {
		return nil
	}
	defer f.Close()
	data, err := io.ReadAll(io.LimitReader(f, limit+1))
	if err != nil || int64(len(data)) > limit {
		return nil
	}
	return data
}

func metadata(root *os.Root, path string, command bool) (frontmatter, bool) {
	var header frontmatter
	f := openEntry(root, path, 0)
	if f == nil {
		return header, false
	}
	defer f.Close()

	// Stop at the closing delimiter. A long instruction body must not scale
	// the memory cost of opening the menu.
	const maxHeader = 16 << 10
	lines := bufio.NewScanner(io.LimitReader(f, maxHeader))
	lines.Buffer(make([]byte, 1024), maxHeader)
	if !lines.Scan() || string(bytes.TrimSpace(bytes.TrimPrefix(lines.Bytes(), []byte("\xef\xbb\xbf")))) != "---" {
		return header, command && lines.Err() == nil
	}
	var body bytes.Buffer
	for lines.Scan() {
		if string(bytes.TrimSpace(lines.Bytes())) == "---" {
			err := yaml.Unmarshal(body.Bytes(), &header)
			return header, err == nil
		}
		body.Write(lines.Bytes())
		body.WriteByte('\n')
	}
	return header, false
}
