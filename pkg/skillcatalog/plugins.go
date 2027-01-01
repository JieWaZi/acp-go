package skillcatalog

import (
	"encoding/json"
	"os"
	"path/filepath"
	"slices"
	"strings"

	"github.com/pelletier/go-toml/v2"
)

const (
	configLimit = 512 << 10
	maxPlugins  = 128
)

func (d *discovery) codexConfig(home, userHome string) {
	var cfg struct {
		// Skills contains per-file visibility overrides.
		Skills struct {
			// Config contains the native skills.config array.
			Config []struct {
				// Path points to the skill document or its directory.
				Path string
				// Enabled overrides default discovery.
				Enabled *bool
			}
		}
		// Plugins is keyed by name@marketplace.
		Plugins map[string]struct {
			// Enabled selects an installed plugin.
			Enabled bool
		}
	}
	if toml.Unmarshal(read(nil, filepath.Join(home, "config.toml"), configLimit), &cfg) != nil {
		return
	}
	d.disabled = make(map[string]bool)
	for _, skill := range cfg.Skills.Config {
		if skill.Enabled != nil && !*skill.Enabled {
			if strings.HasPrefix(skill.Path, "~/") {
				skill.Path = filepath.Join(userHome, skill.Path[2:])
			}
			if !filepath.IsAbs(skill.Path) {
				continue
			}
			d.disabled[filepath.Clean(skill.Path)] = true
			if resolved, err := filepath.EvalSymlinks(skill.Path); err == nil {
				d.disabled[resolved] = true
			}
		}
	}
	for id, p := range cfg.Plugins {
		if p.Enabled {
			d.plugins = append(d.plugins, id)
		}
	}
	slices.Sort(d.plugins)
}

func (d *discovery) codexPlugins(home string) {
	for i, id := range d.plugins {
		if i >= maxPlugins || d.ctx.Err() != nil || d.remaining <= 0 {
			return
		}
		name, market, ok := strings.Cut(id, "@")
		if !ok || !safeName.MatchString(market) || !safeName.MatchString(name) {
			continue
		}
		root := filepath.Join(home, "plugins", "cache", market, name)
		versions := d.entries(nil, root)
		// Prefer the most recently installed copy. Do not expose removed skills
		// left in older cached versions of the same plugin.
		var latest os.FileInfo
		for _, version := range versions {
			info, err := os.Stat(filepath.Join(root, version))
			if err == nil && info.IsDir() && (latest == nil || info.ModTime().After(latest.ModTime())) {
				latest = info
			}
		}
		if latest != nil {
			d.scan(nil, filepath.Join(root, latest.Name(), "skills"), name, false)
		}
	}
}

type claudeInstall struct {
	// Scope distinguishes account-wide and workspace-specific installs.
	Scope string
	// InstallPath is supplied only by the selected account's installation registry.
	InstallPath string
	// ProjectPath limits a project install to a descendant working directory.
	ProjectPath string
}

func (d *discovery) claudePlugins(home string, dirs []string) {
	var registry struct {
		// Plugins lists the local installations by marketplace key.
		Plugins map[string][]claudeInstall
	}
	if json.Unmarshal(read(nil, filepath.Join(home, "plugins", "installed_plugins.json"), configLimit), &registry) != nil {
		return
	}
	var settings struct {
		// EnabledPlugins merges configuration in native priority order.
		EnabledPlugins map[string]bool
	}
	if data := read(nil, filepath.Join(home, "settings.json"), configLimit); data != nil && json.Unmarshal(data, &settings) != nil {
		return
	}
	if len(dirs) > 0 && filepath.IsAbs(dirs[0]) {
		if root, err := os.OpenRoot(dirs[0]); err == nil {
			for _, file := range []string{".claude/settings.json", ".claude/settings.local.json"} {
				if data := read(root, file, configLimit); data != nil && json.Unmarshal(data, &settings) != nil {
					root.Close()
					return
				}
			}
			root.Close()
		}
	}
	var enabled []string
	for id, on := range settings.EnabledPlugins {
		if on {
			enabled = append(enabled, id)
		}
	}
	slices.Sort(enabled)
	for i, id := range enabled {
		if i >= maxPlugins || d.ctx.Err() != nil || d.remaining <= 0 {
			return
		}
		name, _, _ := strings.Cut(id, "@")
		if !safeName.MatchString(name) {
			continue
		}
		var chosen *claudeInstall
		for _, install := range registry.Plugins[id] {
			if !filepath.IsAbs(install.InstallPath) {
				continue
			}
			if install.Scope != "user" && install.Scope != "managed" {
				if len(dirs) == 0 || !filepath.IsAbs(install.ProjectPath) {
					continue
				}
				rel, err := filepath.Rel(install.ProjectPath, dirs[0])
				if err != nil || !filepath.IsLocal(rel) {
					continue
				}
			}
			if chosen == nil || len(install.ProjectPath) > len(chosen.ProjectPath) {
				chosen = &install
			}
		}
		if chosen != nil {
			var manifest struct {
				// Name is the plugin's registered prefix, if different from its key.
				Name string
			}
			if json.Unmarshal(read(nil, filepath.Join(chosen.InstallPath, ".claude-plugin", "plugin.json"), 64<<10), &manifest) == nil && safeName.MatchString(manifest.Name) {
				name = manifest.Name
			}
			d.scan(nil, filepath.Join(chosen.InstallPath, "skills"), name, false)
			d.scan(nil, filepath.Join(chosen.InstallPath, "commands"), name, true)
		}
	}
}

func (d *discovery) antigravityPlugins(config string) {
	var cfg struct {
		// Plugins can explicitly enable or disable an installed plugin.
		Plugins map[string]struct {
			// Enabled overrides the manifest default.
			Enabled *bool
		}
	}
	if data := read(nil, filepath.Join(config, "config.json"), configLimit); data != nil && json.Unmarshal(data, &cfg) != nil {
		return
	}
	plugins := filepath.Join(config, "plugins")
	for i, folder := range d.entries(nil, plugins) {
		if i >= maxPlugins || d.ctx.Err() != nil || d.remaining <= 0 {
			return
		}
		enabled := cfg.Plugins[folder].Enabled
		if enabled != nil && !*enabled {
			continue
		}
		root := filepath.Join(plugins, folder)
		for _, file := range []string{".antigravity-plugin/plugin.json", ".gemini-plugin/plugin.json", "plugin.json"} {
			data := read(nil, filepath.Join(root, file), 64<<10)
			if data == nil {
				continue
			}
			var manifest *struct {
				// Disabled opts an installed plugin out by default.
				Disabled bool
			}
			if json.Unmarshal(data, &manifest) == nil && manifest != nil && (!manifest.Disabled || enabled != nil) {
				d.scan(nil, filepath.Join(root, "skills"), "", false)
			}
			break
		}
	}
}
