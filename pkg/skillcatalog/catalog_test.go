package skillcatalog

import (
	"context"
	"fmt"
	"os"
	"path/filepath"
	"reflect"
	"strings"
	"testing"
)

func put(t testing.TB, path, content string) {
	t.Helper()
	if err := os.MkdirAll(filepath.Dir(path), 0700); err != nil {
		t.Fatal(err)
	}
	if err := os.WriteFile(path, []byte(content), 0600); err != nil {
		t.Fatal(err)
	}
}

func names(skills []Skill) []string {
	var out []string
	for _, s := range skills {
		out = append(out, s.Name)
	}
	return out
}

func TestSkillVisibilityAndInvocation(t *testing.T) {
	home, project := t.TempDir(), t.TempDir()
	for dir, name := range map[string]string{
		".agents/skills/shared": "shared", ".codex/skills/.system/admin": "admin",
		".claude/skills/only-claude": "only-claude", ".cursor/skills-cursor/only-cursor": "only-cursor",
		".gemini/config/skills/only-agy": "only-agy", ".gemini/antigravity-cli/skills/extra": "extra",
		".agents/skills/hidden": "hidden\nuser-invocable: false",
	} {
		put(t, filepath.Join(home, dir, "SKILL.md"), "---\nname: "+name+"\ndescription: private\n---\nbody")
	}
	put(t, filepath.Join(project, ".agents/skills/shared/SKILL.md"), "---\nname: shared\ndescription: >-\n  local\n  skill\n---\n"+strings.Repeat("private", 10000))
	put(t, filepath.Join(project, ".claude/skills/local/SKILL.md"), "---\nname: local\n---\nbody")
	put(t, filepath.Join(project, ".claude/commands/explain.md"), "---\ndescription: Explain\n---\nbody")
	for provider, want := range map[string][]string{
		"codex": {"admin", "shared"}, "claude": {"explain", "local", "only-claude"},
		"cursor": {"admin", "local", "only-claude", "only-cursor", "shared"}, "antigravity": {"extra", "only-agy", "shared"}, "other": nil,
	} {
		skills, err := Discover(t.Context(), Options{Provider: provider, Home: home, Directories: []string{project}})
		if err != nil || !reflect.DeepEqual(names(skills), want) {
			t.Errorf("%s: %#v %v", provider, skills, err)
		}
		for _, s := range skills {
			if s.Name == "shared" && s.Description != "local skill" {
				t.Errorf("workspace priority: %#v", s)
			}
			if strings.HasPrefix(s.Invocation, "$") != (provider == "codex") || s.Invocation[1:] != s.Name {
				t.Errorf("invocation %q", s.Invocation)
			}
		}
	}
}

func TestSelectedConfigurationAndPlugins(t *testing.T) {
	home, account := t.TempDir(), t.TempDir()
	put(t, filepath.Join(home, ".claude/skills/foreign/SKILL.md"), "---\nname: foreign\n---")
	put(t, filepath.Join(account, "skills/own/SKILL.md"), "---\nname: own\n---")
	for _, name := range []string{"enabled", "disabled"} {
		put(t, filepath.Join(account, name, "skills/check/SKILL.md"), "---\nname: Some Display Name\n---")
	}
	put(t, filepath.Join(account, "settings.json"), `{"enabledPlugins":{"test@market":true,"off@market":false}}`)
	put(t, filepath.Join(account, "plugins/installed_plugins.json"), fmt.Sprintf(`{"plugins":{"test@market":[{"scope":"user","installPath":%q}],"off@market":[{"scope":"user","installPath":%q}]}}`, filepath.Join(account, "enabled"), filepath.Join(account, "disabled")))
	opts := Options{Provider: "claude", Home: home, ConfigHome: account}
	got, err := Discover(t.Context(), opts)
	if err != nil || !reflect.DeepEqual(names(got), []string{"own", "test:check"}) {
		t.Fatalf("%#v %v", got, err)
	}
	opts.Provider = "codex"
	put(t, filepath.Join(account, "config.toml"), fmt.Sprintf("[[skills.config]]\npath = %q\nenabled = false", filepath.Join(account, "skills/own/SKILL.md")))
	if got, err := Discover(t.Context(), opts); err != nil || len(got) != 0 {
		t.Fatalf("disabled skill: %#v %v", got, err)
	}
}

func TestNoBodyNoUnsafeCommandsNoEscapingProject(t *testing.T) {
	project, home, other := t.TempDir(), t.TempDir(), t.TempDir()
	put(t, filepath.Join(other, "SKILL.md"), "---\nname: outside\n---")
	dir := filepath.Join(project, ".agents/skills")
	put(t, filepath.Join(dir, "safe/SKILL.md"), "---\nname: bad name\n---\nprivate")
	put(t, filepath.Join(dir, "bad name/SKILL.md"), "---\nname: /logout\n---")
	put(t, filepath.Join(dir, "over/SKILL.md"), "---\nname: over\ndescription: "+strings.Repeat("x", 100000)+"\n---")
	if err := os.Symlink(other, filepath.Join(dir, "linked")); err != nil {
		t.Skip(err)
	}
	opts := Options{Provider: "codex", Home: home, Directories: []string{project}}
	got, err := Discover(t.Context(), opts)
	if err != nil || len(got) != 1 || got[0].Name != "safe" || got[0].Description != "" {
		t.Fatalf("%#v %v", got, err)
	}
	ctx, cancel := context.WithCancel(t.Context())
	cancel()
	if _, err := Discover(ctx, opts); err != context.Canceled {
		t.Fatal(err)
	}
}

func TestDisabledCodexDocumentThroughSymlink(t *testing.T) {
	home := t.TempDir()
	doc := filepath.Join(home, "source", "SKILL.md")
	put(t, doc, "---\nname: not-visible\n---\n")
	cfg := filepath.Join(home, ".codex")
	put(t, filepath.Join(cfg, "config.toml"), fmt.Sprintf("[[skills.config]]\npath = %q\nenabled = false", doc))
	if err := os.MkdirAll(filepath.Join(cfg, "skills"), 0700); err != nil {
		t.Fatal(err)
	}
	if err := os.Symlink(filepath.Dir(doc), filepath.Join(cfg, "skills", "alias")); err != nil {
		t.Skip(err)
	}
	if got, err := Discover(t.Context(), Options{Provider: "codex", Home: home}); err != nil || len(got) != 0 {
		t.Fatalf("hidden skill reappeared as %v: %v", got, err)
	}
}

func BenchmarkDiscover100Skills(b *testing.B) {
	opts := Options{Provider: "codex", Home: b.TempDir()}
	body := strings.Repeat("x", 64<<10)
	for i := range 100 {
		name := fmt.Sprintf("skill-%03d", i)
		put(b, filepath.Join(opts.Home, ".codex", "skills", name, "SKILL.md"), "---\nname: "+name+"\ndescription: Check project\n---\n"+body)
	}
	b.ReportAllocs()
	for b.Loop() {
		skills, err := Discover(b.Context(), opts)
		if err != nil || len(skills) != 100 {
			b.Fatalf("read %d, %v", len(skills), err)
		}
	}
}

func TestNestedSkillDiscovery(t *testing.T) {
	home := t.TempDir()
	config := filepath.Join(home, ".codex")
	put(t, filepath.Join(config, "config.toml"), "[plugins.\"plugin@market\"]\nenabled=true")
	put(t, filepath.Join(config, "plugins/cache/market/plugin/v2/skills/group/subgroup/check/SKILL.md"), "---\nname: Display\ndescription: Checks\n---")
	put(t, filepath.Join(config, "skills/team/tools/help/SKILL.md"), "---\nname: ask\n---")
	put(t, filepath.Join(config, "skills/node_modules/bad/SKILL.md"), "---\nname: bad\n---")
	put(t, filepath.Join(config, "skills/a/b/c/d/e/SKILL.md"), "---\nname: too-deep\n---")
	got, err := Discover(t.Context(), Options{Provider: "codex", Home: home})
	if err != nil || !reflect.DeepEqual(names(got), []string{"ask", "plugin:check"}) {
		t.Fatalf("nested catalog = %v %v", got, err)
	}
}
