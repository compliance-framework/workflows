package policybundle

import (
	"archive/tar"
	"bytes"
	"compress/gzip"
	"context"
	"maps"
	"os"
	"os/exec"
	"path/filepath"
	"slices"
	"strings"
	"testing"

	policymanager "github.com/compliance-framework/agent/policy-manager"
	"github.com/hashicorp/go-hclog"
)

// openPort finds a violation only if the data file's ports reach it.
const openPort = `package compliance_framework.open_port

title := "No public port is open"

violation[{"id": "open_port"}] if {
	some port in data.ports
	port == input.port
	input.cidr in data.cidrs
}
`

const openPortTest = `package compliance_framework.open_port

test_no_input if count(violation) == 0
`

// requireOPA returns the opa binary. Without one the test is skipped, but in CI's policy-bundle job,
// which runs these tests with each OPA version, it fails.
func requireOPA(t *testing.T) string {
	t.Helper()
	opa, err := exec.LookPath("opa")
	if err != nil {
		if os.Getenv("REQUIRE_OPA") != "" {
			t.Fatal(err)
		}
		t.Skip("opa not installed")
	}
	return opa
}

// fakeOPA is an opa that accepts everything.
func fakeOPA(t *testing.T) string {
	t.Helper()
	file := filepath.Join(t.TempDir(), "opa")
	if err := os.WriteFile(file, []byte("#!/bin/sh\n"), 0o755); err != nil {
		t.Fatal(err)
	}
	return file
}

func policyDir(t *testing.T, name string, files map[string]string) string {
	t.Helper()
	dir := filepath.Join(t.TempDir(), name)
	for p, content := range files {
		file := filepath.Join(dir, p)
		if err := os.MkdirAll(filepath.Dir(file), 0o755); err != nil {
			t.Fatal(err)
		}
		if err := os.WriteFile(file, []byte(content), 0o600); err != nil {
			t.Fatal(err)
		}
	}
	return dir
}

func archive(t *testing.T, headers []*tar.Header, contents map[string]string) string {
	t.Helper()
	var b bytes.Buffer
	gz := gzip.NewWriter(&b)
	tw := tar.NewWriter(gz)
	for _, h := range headers {
		h.Mode, h.Size = 0o644, int64(len(contents[h.Name]))
		if err := tw.WriteHeader(h); err != nil {
			t.Fatal(err)
		}
		if _, err := tw.Write([]byte(contents[h.Name])); err != nil {
			t.Fatal(err)
		}
	}
	if err := tw.Close(); err != nil {
		t.Fatal(err)
	}
	if err := gz.Close(); err != nil {
		t.Fatal(err)
	}
	file := filepath.Join(t.TempDir(), "bundle.tar.gz")
	if err := os.WriteFile(file, b.Bytes(), 0o600); err != nil {
		t.Fatal(err)
	}
	return file
}

func TestPack(t *testing.T) {
	opa := requireOPA(t)
	for _, tc := range []struct {
		name, dir string
		files     map[string]string
		want      []string // besides p.rego and p_test.rego
	}{
		{name: "no data file"},
		{name: "data at the top", files: map[string]string{"data.json": `{"ports": [22]}`}, want: []string{"data.json"}},
		{name: "data in a subfolder", files: map[string]string{"sub/data.json": `{"ports": [22]}`, "sub/deep/data.yml": "a: 1\n"}, want: []string{"sub/data.json", "sub/deep/data.yml"}},
		{name: "empty data", files: map[string]string{"data.json": "{}"}, want: []string{"data.json"}},
		{name: "json and yaml", files: map[string]string{"data.json": `{"ports": [22]}`, "data.yaml": "cidrs: [0.0.0.0/0]\n"}, want: []string{"data.json", "data.yaml"}},
		{name: "another directory name", dir: "bundle", files: map[string]string{"data.json": `{"ports": [22]}`, "lib/h.rego": "package ccf_libs.h\n"}, want: []string{"data.json", "lib/h.rego"}},
		{name: "files OPA doesn't read", files: map[string]string{"README.md": "x", "notdata.json": "{", "data.json.bak": "{", ".manifest": `{"roots": ["compliance_framework"]}`, "sub/.manifest": "{}"}},
	} {
		t.Run(tc.name, func(t *testing.T) {
			if tc.dir == "" {
				tc.dir = Folder
			}
			files := map[string]string{"p.rego": openPort, "p_test.rego": openPortTest}
			maps.Copy(files, tc.files)
			dir := policyDir(t, tc.dir, files)
			// A data file beside the directory isn't the bundle's.
			if err := os.WriteFile(filepath.Join(filepath.Dir(dir), "data.json"), []byte(`{"outside": true}`), 0o600); err != nil {
				t.Fatal(err)
			}
			out := filepath.Join(t.TempDir(), "bundle.tar.gz")
			c, err := Pack(context.Background(), opa, dir, out)
			if err != nil {
				t.Fatal(err)
			}
			got, err := readArchive(out)
			if err != nil {
				t.Fatal(err)
			}
			want := []string{"policies/p.rego", "policies/p_test.rego"}
			for _, p := range tc.want {
				want = append(want, "policies/"+p)
			}
			slices.Sort(want)
			if names := slices.Sorted(maps.Keys(got)); !slices.Equal(names, want) {
				t.Errorf("packed %v, want %v", names, want)
			}
			for name, b := range got {
				if src := files[strings.TrimPrefix(name, Folder+"/")]; string(b) != src {
					t.Errorf("%s is %q, want the source's %q", name, b, src)
				}
			}
			if n := len(files) - len(got); len(c.LeftOut) != n {
				t.Errorf("left out %v, want %d files", c.LeftOut, n)
			}
			again := filepath.Join(t.TempDir(), "again.tar.gz")
			if _, err := Pack(context.Background(), opa, dir, again); err != nil {
				t.Fatal(err)
			}
			a, _ := os.ReadFile(out)
			if b, _ := os.ReadFile(again); len(a) == 0 || !bytes.Equal(a, b) {
				t.Error("packing twice gave different bytes")
			}
		})
	}
}

// TestAgentLoads evaluates a packed folder with the agent's own library: the data file reaches the
// policy, an operator's policy_data wins over it, and the keys only the file has stay.
func TestAgentLoads(t *testing.T) {
	dir := policyDir(t, "bundle", map[string]string{"p.rego": openPort, "p_test.rego": openPortTest, "data.json": `{"ports": [22], "cidrs": ["0.0.0.0/0"]}`})
	out := filepath.Join(t.TempDir(), "bundle.tar.gz")
	if _, err := Pack(context.Background(), fakeOPA(t), dir, out); err != nil {
		t.Fatal(err)
	}
	files, err := readArchive(out)
	if err != nil {
		t.Fatal(err)
	}
	image := t.TempDir()
	for name, b := range files {
		if err := os.MkdirAll(filepath.Dir(filepath.Join(image, name)), 0o755); err != nil {
			t.Fatal(err)
		}
		if err := os.WriteFile(filepath.Join(image, name), b, 0o600); err != nil {
			t.Fatal(err)
		}
	}
	for _, tc := range []struct {
		name       string
		policyData map[string]any
		port       int
		violations int
	}{
		{"defaults", nil, 22, 1},
		{"operator's ports", map[string]any{"ports": []any{2222}}, 22, 0},
		{"operator's ports, the file's cidrs", map[string]any{"ports": []any{2222}}, 2222, 1},
		{"operator's other key", map[string]any{"other": 1}, 22, 1},
	} {
		t.Run(tc.name, func(t *testing.T) {
			results, err := policymanager.New(context.Background(), hclog.NewNullLogger(), filepath.Join(image, Folder), tc.policyData).
				Execute(context.Background(), map[string]any{"port": tc.port, "cidr": "0.0.0.0/0"})
			if err != nil {
				t.Fatal(err)
			}
			if len(results) != 1 || len(results[0].Violations) != tc.violations {
				t.Fatalf("results %+v, want one with %d violations", results, tc.violations)
			}
		})
	}
}

func TestPackFails(t *testing.T) {
	opa := requireOPA(t)
	for _, tc := range []struct {
		name  string
		files map[string]string
		links map[string]string
		want  string
	}{
		{name: "no directory", want: "no such file"},
		{name: "only tests and data", files: map[string]string{"p_test.rego": "package p\n\ntest_true if true\n", "data.json": "{}"}, want: "has no policies"},
		{name: "nothing to pack", files: map[string]string{"README.md": "x"}, want: "has no policies"},
		{name: "no policies, and data that isn't an object", files: map[string]string{"data.json": "[1]"}, want: "opa build"},
		{name: "a policy doesn't compile", files: map[string]string{"p.rego": openPort + "\nx if undefined_function(1)\n"}, want: "undefined function undefined_function"},
		{name: "data that isn't an object", files: map[string]string{"p.rego": openPort, "data.json": "[1]"}, want: "opa build"},
		{name: "one key in json and yaml", files: map[string]string{"p.rego": openPort, "data.json": `{"a": 1}`, "data.yaml": "a: 2\n"}, want: "opa build"},
		{name: "data that sets what a policy defines", files: map[string]string{"p.rego": openPort, "data.json": `{"compliance_framework": {"open_port": {"title": "x"}}}`}, want: "opa check"},
		{name: "linked data file", files: map[string]string{"p.rego": openPort, "x.json": "{}"}, links: map[string]string{"data.json": "x.json"}, want: "data.json is a link"},
		{name: "linked directory", files: map[string]string{"p.rego": openPort}, links: map[string]string{"lib": "."}, want: "lib is a link"},
	} {
		t.Run(tc.name, func(t *testing.T) {
			dir := policyDir(t, Folder, tc.files)
			for name, target := range tc.links {
				if err := os.Symlink(target, filepath.Join(dir, name)); err != nil {
					t.Fatal(err)
				}
			}
			out := filepath.Join(t.TempDir(), "bundle.tar.gz")
			if _, err := Pack(context.Background(), opa, dir, out); err == nil || !strings.Contains(err.Error(), tc.want) {
				t.Errorf("error %v, want %q", err, tc.want)
			}
			if _, err := os.Stat(out); !os.IsNotExist(err) {
				t.Errorf("an archive is left: %v", err)
			}
		})
	}

	t.Run("the directory is a link", func(t *testing.T) {
		dir := policyDir(t, "real", map[string]string{"p.rego": openPort})
		link := filepath.Join(filepath.Dir(dir), Folder)
		if err := os.Symlink("real", link); err != nil {
			t.Fatal(err)
		}
		if _, err := Read(link + "/"); err == nil || !strings.Contains(err.Error(), "is not a directory") {
			t.Errorf("error %v", err)
		}
	})

	t.Run("a link to another kind of file is left out", func(t *testing.T) {
		dir := policyDir(t, Folder, map[string]string{"p.rego": openPort, "README.md": "x"})
		if err := os.Symlink("README.md", filepath.Join(dir, "NOTES.md")); err != nil {
			t.Fatal(err)
		}
		if c, err := Read(dir); err != nil || !slices.Equal(c.LeftOut, []string{"NOTES.md", "README.md"}) {
			t.Errorf("left out %v, error %v", c.LeftOut, err)
		}
	})
}

func TestCheck(t *testing.T) {
	want := Contents{Files: map[string][]byte{"p.rego": []byte("p"), "data.json": []byte("{}")}}
	for _, tc := range []struct {
		name     string
		contents map[string]string
		want     []string // substrings of the error; none for success
	}{
		{"same", map[string]string{"policies/p.rego": "p", "policies/data.json": "{}"}, nil},
		{"no folder (opa build 1.23.0)", map[string]string{"p.rego": "p", "data.json": "{}"}, []string{"no policies/ folder", "policies/p.rego is missing", "policies/data.json is missing"}},
		{"data outside the folder (any opa build)", map[string]string{"policies/p.rego": "p", "data.json": "{}"}, []string{"policies/data.json is missing", "data.json is in the bundle, but not in"}},
		{"policy missing", map[string]string{"policies/data.json": "{}"}, []string{"policies/p.rego is missing"}},
		{"other content", map[string]string{"policies/p.rego": "q", "policies/data.json": "{}"}, []string{"policies/p.rego in the bundle differs"}},
		{"empty", nil, []string{"has no files"}},
	} {
		t.Run(tc.name, func(t *testing.T) {
			var headers []*tar.Header
			for _, name := range slices.Sorted(maps.Keys(tc.contents)) {
				headers = append(headers, &tar.Header{Typeflag: tar.TypeReg, Name: name})
			}
			err := Check(archive(t, headers, tc.contents), want)
			if (err != nil) != (len(tc.want) > 0) {
				t.Fatalf("error %v, want %q", err, tc.want)
			}
			for _, s := range tc.want {
				if !strings.Contains(err.Error(), s) {
					t.Errorf("error %v, want %q", err, s)
				}
			}
		})
	}

	// A repo without data files: none is asked for, and an invented one is refused.
	noData := Contents{Files: map[string][]byte{"p.rego": []byte("p")}}
	p, d := &tar.Header{Typeflag: tar.TypeReg, Name: "policies/p.rego"}, &tar.Header{Typeflag: tar.TypeReg, Name: "policies/data.json"}
	if err := Check(archive(t, []*tar.Header{p}, map[string]string{p.Name: "p"}), noData); err != nil {
		t.Error(err)
	}
	if err := Check(archive(t, []*tar.Header{p, d}, map[string]string{p.Name: "p", d.Name: "{}"}), noData); err == nil {
		t.Error("an invented data.json passed")
	}

	link := &tar.Header{Typeflag: tar.TypeSymlink, Name: "policies/p.rego", Linkname: "/etc/passwd"}
	for _, h := range []*tar.Header{link, {Typeflag: tar.TypeReg, Name: "../p.rego"}} {
		if err := Check(archive(t, []*tar.Header{h}, nil), noData); err == nil || !strings.Contains(err.Error(), "unexpected entry") {
			t.Errorf("%s: error %v", h.Name, err)
		}
	}
}
