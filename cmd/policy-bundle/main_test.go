package main

import (
	"bytes"
	"context"
	"os"
	"path/filepath"
	"strings"
	"testing"
)

func TestRun(t *testing.T) {
	dir := t.TempDir()
	opa := filepath.Join(dir, "opa")
	policies := filepath.Join(dir, "rego")
	if err := os.Mkdir(policies, 0o755); err != nil {
		t.Fatal(err)
	}
	for name, content := range map[string]string{opa: "#!/bin/sh\n", filepath.Join(policies, "p.rego"): "package p\n", filepath.Join(policies, "README.md"): "x",
		filepath.Join(policies, "a\n::warning::b.rego"): "package a\n", filepath.Join(policies, "a\n::warning::b.md"): "x"} {
		if err := os.WriteFile(name, []byte(content), 0o755); err != nil {
			t.Fatal(err)
		}
	}
	output := filepath.Join(dir, "bundle.tar.gz")
	var b bytes.Buffer
	if err := run(context.Background(), []string{"--dir", policies, "--opa", opa, "--output", output}, &b); err != nil {
		t.Fatal(err)
	}
	want := `"policies/a\n::warning::b.rego"
"policies/p.rego"
Not policies or data, left out: ["README.md" "a\n::warning::b.md"]
Packed ` + policies + ": 2 policies, 0 tests, 0 data files.\n"
	if b.String() != want {
		t.Errorf("output:\n%s\nwant:\n%s", b.String(), want)
	}
	if _, err := os.Stat(output); err != nil {
		t.Error(err)
	}

	for want, args := range map[string][]string{
		"--output is required":       {"--dir", policies},
		"unexpected arguments: x":    {"--output", output, "x"},
		"executable file not found":  {"--dir", policies, "--opa", "no-such-opa", "--output", output},
		"no such file or directory":  {"--dir", filepath.Join(dir, "none"), "--output", output},
		"flag provided but not defi": {"--nope"},
	} {
		if err := run(context.Background(), args, &b); err == nil || !strings.Contains(err.Error(), want) {
			t.Errorf("%v: error %v, want %q", args, err, want)
		}
	}
}
