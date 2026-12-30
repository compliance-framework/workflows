package ciworkflows_test

import (
	"path/filepath"
	"strings"
	"testing"

	"github.com/compliance-framework/workflows/internal/manifest"
)

// TestFindPlugin: a policy repo without scenarios passes, and one with them names its plugin and the version.
func TestFindPlugin(t *testing.T) {
	need(t, "jq", "yq")
	const (
		checks = "scenarios/checks.json"
		pin    = "scenarios/plugin.yaml"
		commit = "7d93744215c0c0d76731096941a12d411a221a40"
	)
	src := script(t, policies, "plugin", "Find the plugin")
	for _, tc := range []struct {
		name          string
		files         map[string]string
		version, want string
		failed        bool
	}{
		{name: "no scenarios", want: "not run with their plugin"},
		{name: "a release", files: map[string]string{checks: `{"plugin":"plugin-x"}`, pin: "version: v1.2.3\n"}, version: "v1.2.3"},
		{name: "a commit", files: map[string]string{checks: `{"plugin":"plugin-x"}`, pin: "version: " + commit + "\nrun: granular\n"}, version: commit},
		{name: "a branch", files: map[string]string{checks: `{"plugin":"plugin-x"}`, pin: "version: main\n"}, want: "a release of the plugin or a full commit", failed: true},
		{name: "another repo", files: map[string]string{checks: `{"plugin":"../x"}`, pin: "version: v1.2.3\n"}, want: "the name of the plugin's repo", failed: true},
		{name: "no version", files: map[string]string{checks: `{"plugin":"plugin-x"}`}, want: "needs checks.json", failed: true},
		{name: "no checks", files: map[string]string{pin: "version: v1.2.3\n"}, want: "needs checks.json", failed: true},
	} {
		t.Run(tc.name, func(t *testing.T) {
			dir := t.TempDir()
			for name, content := range tc.files {
				writeFile(t, filepath.Join(dir, name), content)
			}
			r := run(t, dir, src)
			if r.failed != tc.failed || !strings.Contains(r.out, tc.want) || r.outputs["version"] != tc.version {
				t.Fatalf("failed=%v, want %v; outputs %v; output:\n%s", r.failed, tc.failed, r.outputs, r.out)
			}
		})
	}
}

// TestFindPolicyRepos: the policy repos of a plugin come from repos.yaml by their name, and those without scenarios are left out.
func TestFindPolicyRepos(t *testing.T) {
	need(t, "jq", "yq", "git")
	src := script(t, goPlugin, "policies", "Find the policy repos")
	github := t.TempDir()
	for name, file := range map[string]string{
		"plugin-x-policies": "scenarios/checks.json", "plugin-x-more-policies": "scenarios/checks.json", "plugin-x-none-policies": "README.md",
	} {
		dir := filepath.Join(github, "compliance-framework", name)
		writeFile(t, filepath.Join(dir, file), "{}\n")
		git(t, dir, "init", "-q")
		git(t, dir, "add", ".")
		git(t, dir, "commit", "-q", "-m", "x")
	}
	// The repos of plugin-x-y are its own, and not those of plugin-x: a clone of one would fail here.
	const repos = `repos:
  - {name: plugin-x, kind: go-plugin}
  - {name: plugin-x-y, kind: go-plugin}
  - {name: plugin-x-policies, kind: policies}
  - {name: plugin-x-more-policies, kind: policies}
  - {name: plugin-x-none-policies, kind: policies}
  - {name: plugin-x-y-policies, kind: policies}
`
	for _, tc := range []struct {
		name, plugin string
		emulator     bool
		found, want  string
	}{
		{"with scenarios", "plugin-x", true, "plugin-x-policies plugin-x-more-policies", "plugin-x-none-policies has no scenarios/checks.json"},
		{"no emulator", "plugin-x", false, "", "No emulator/go.mod"},
		{"no policy repo", "plugin-z", true, "", ""},
	} {
		t.Run(tc.name, func(t *testing.T) {
			dir := t.TempDir()
			writeFile(t, filepath.Join(dir, ".ccf-workflows", "repos.yaml"), repos)
			if tc.emulator {
				writeFile(t, filepath.Join(dir, "emulator", "go.mod"), "module x\n")
			}
			r := run(t, dir, src, "PLUGIN="+tc.plugin, "GITHUB=file://"+github)
			if r.failed || r.outputs["found"] != tc.found || !strings.Contains(r.out, tc.want) {
				t.Fatalf("failed=%v; found %q, want %q; output:\n%s", r.failed, r.outputs["found"], tc.found, r.out)
			}
		})
	}
}

// TestFindPolicyReposBadManifest: a repos.yaml that can't be read is not taken for a plugin without policies.
func TestFindPolicyReposBadManifest(t *testing.T) {
	need(t, "jq", "yq")
	dir := t.TempDir()
	writeFile(t, filepath.Join(dir, ".ccf-workflows", "repos.yaml"), "repos: [\n")
	writeFile(t, filepath.Join(dir, "emulator", "go.mod"), "module x\n")
	if r := run(t, dir, script(t, goPlugin, "policies", "Find the policy repos"), "PLUGIN=plugin-x"); !r.failed {
		t.Fatalf("the step passed; output:\n%s", r.out)
	}
}

// TestEveryPolicyRepoHasAPlugin: the names in repos.yaml say which plugin a policy repo belongs to.
func TestEveryPolicyRepoHasAPlugin(t *testing.T) {
	m, err := manifest.Load(filepath.Join("..", "..", "repos.yaml"))
	if err != nil {
		t.Fatal(err)
	}
	for _, r := range m.Repos {
		if r.Kind != "policies" || r.Name == "policy-template" { // the template of the policies alone has no plugin
			continue
		}
		found := false
		for _, p := range m.Repos {
			found = found || p.Kind == "go-plugin" && strings.HasPrefix(r.Name, p.Name+"-")
		}
		if !found {
			t.Errorf("%s begins with the name of no plugin", r.Name)
		}
	}
}

// TestCheckPluginWithPolicies: every policy repo is checked, also after one that failed, and one failure fails the step.
func TestCheckPluginWithPolicies(t *testing.T) {
	src := script(t, goPlugin, "policies", "Check the plugin with its policies")
	path := fakeBin(t, "go", "#!/usr/bin/env bash\necho \"checks $*\"\n[[ \"$*\" != *bad-policies* ]]\n")
	for found, failed := range map[string]bool{"a-policies b-policies": false, "bad-policies b-policies": true} {
		r := run(t, t.TempDir(), src, "FOUND="+found, path)
		if r.failed != failed || !strings.Contains(r.out, "repos/b-policies") || failed != strings.Contains(r.out, "could not be judged: bad-policies") {
			t.Errorf("%s: failed=%v, want %v; output:\n%s", found, r.failed, failed, r.out)
		}
	}
}
