package ciworkflows_test

import (
	"os"
	"os/exec"
	"path/filepath"
	"strings"
	"testing"
)

const packThePolicies = "Pack the policies"

// TestPackThePolicies runs the steps that pack a policy repo, which are the same in CI, a preview
// and a release: the archive to upload has policies/ with the repo's policies and data files, and a
// policy that doesn't compile fails the step. A policy directory without policies yet passes in CI,
// with a notice, unless something else is wrong with it, and fails a release or preview.
func TestPackThePolicies(t *testing.T) {
	if _, err := exec.LookPath("opa"); err != nil && os.Getenv("REQUIRE_OPA") != "" {
		t.Fatal(err)
	}
	need(t, "opa", "tar")
	const buildTool = "Build cmd/policy-bundle"
	build, pack := script(t, "release-policies.yml", "publish", buildTool), script(t, "release-policies.yml", "publish", packThePolicies)
	for file, job := range map[string]string{"preview.yml": "policies", policies: "opa"} {
		want := pack
		if file == policies { // only CI lets a repo without policies pass
			want = strings.Replace(pack, " --dir ", " --allow-no-policies --dir ", 1)
		}
		if script(t, file, job, buildTool) != build || script(t, file, job, packThePolicies) != want {
			t.Errorf("%s: job %s doesn't pack the policies as release-policies.yml does", file, job)
		}
	}
	root, err := filepath.Abs(filepath.Join("..", ".."))
	if err != nil {
		t.Fatal(err)
	}
	// caller is a policy repo's workspace, with this repo checked out in it.
	caller := func(t *testing.T, data string) string {
		dir := t.TempDir()
		writeFile(t, filepath.Join(dir, "rego", "data.json"), data)
		if err := os.Symlink(root, filepath.Join(dir, ".ccf-workflows")); err != nil {
			t.Fatal(err)
		}
		return dir
	}

	for _, tc := range []struct{ name, policy, want string }{
		{"packs", "package compliance_framework.p\n\ntitle := \"p\"\n", "policies/data.json\npolicies/p.rego\n"},
		{"doesn't compile", "package compliance_framework.p\n\ntitle := undefined_function(1)\n", ""},
	} {
		t.Run(tc.name, func(t *testing.T) {
			dir := caller(t, "{}\n")
			writeFile(t, filepath.Join(dir, "rego", "p.rego"), tc.policy)
			// One script: each run has a RUNNER_TEMP of its own, and the steps share one.
			r := run(t, dir, build+"\n"+pack, "POLICY_DIR=rego")
			if _, err := os.Lstat(filepath.Join(dir, ".ccf-workflows")); !os.IsNotExist(err) {
				t.Errorf("the clone is still in the workspace: %v", err)
			}
			archive := filepath.Join(r.temp, "bundle.tar.gz")
			if tc.want == "" {
				if _, err := os.Stat(archive); !r.failed || !os.IsNotExist(err) || !strings.Contains(r.out, "::error::opa build") {
					t.Fatalf("failed=%v, archive: %v; output:\n%s", r.failed, err, r.out)
				}
				return
			}
			if r.failed {
				t.Fatalf("output:\n%s", r.out)
			}
			list, err := exec.Command("tar", "-tzf", archive).Output()
			if err != nil || string(list) != tc.want {
				t.Fatalf("the archive holds:\n%s\nwant:\n%s\n%v", list, tc.want, err)
			}
		})
	}

	ciPack := script(t, policies, "opa", packThePolicies)
	for _, tc := range []struct {
		name, pack, data string
		failed           bool
		want             string
	}{
		{"no policies yet, CI", ciPack, "{}", false, "::notice::rego: no policies yet, nothing to pack"},
		{"no policies yet, release", pack, "{}", true, "::error::rego has no policies"},
		{"no policies and bad data, CI", ciPack, "[1]", true, "::error::opa build"},
	} {
		t.Run(tc.name, func(t *testing.T) {
			dir := caller(t, tc.data)
			r := run(t, dir, build+"\n"+tc.pack, "POLICY_DIR=rego")
			if r.failed != tc.failed || !strings.Contains(r.out, tc.want) {
				t.Errorf("failed=%v, want %v with %q; output:\n%s", r.failed, tc.failed, tc.want, r.out)
			}
			if _, err := os.Stat(filepath.Join(r.temp, "bundle.tar.gz")); !os.IsNotExist(err) {
				t.Errorf("an archive is left: %v", err)
			}
		})
	}
}
