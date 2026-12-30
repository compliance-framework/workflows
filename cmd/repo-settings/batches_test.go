package main

import (
	"slices"
	"strings"
	"testing"

	"github.com/compliance-framework/workflows/internal/manifest"
)

// TestSelectReposByBatch: the default selection is today's (every core repo) until a batch is active; an
// explicit list may name a repo of an inactive batch (settings come before activation), never an unknown one.
func TestSelectReposByBatch(t *testing.T) {
	for _, tc := range []struct {
		active []int
		list   string
		want   []string
		err    string
	}{
		{nil, "", []string{"api", "gooci", "agent", "ui", "agent-action", "helm-charts", "workflows", "hidden"}, ""},
		{[]int{1}, "", []string{"api", "gooci", "agent", "ui", "agent-action", "helm-charts", "workflows", "hidden", "plugin-one", "plugin-one-policies", "plugin-template"}, ""},
		{nil, "plugin-two,plugin-three-policies,plugin-one", []string{"plugin-one", "plugin-two", "plugin-three-policies"}, ""},
		{nil, "hidden", []string{"hidden"}, ""},
		{nil, "plugin-two,plugin-nope", nil, "not in the manifest: plugin-nope"},
	} {
		m, err := manifest.Load("../../internal/manifest/testdata/batches.yaml")
		if err != nil {
			t.Fatal(err)
		}
		m.ActiveBatches = tc.active
		got, err := selectRepos(m, tc.list)
		if tc.err != "" {
			if err == nil || !strings.Contains(err.Error(), tc.err) {
				t.Errorf("active_batches %v, %q: err = %v, want one containing %q", tc.active, tc.list, err, tc.err)
			}
			continue
		}
		if err != nil || !slices.Equal(got, tc.want) {
			t.Errorf("active_batches %v, %q: got %v, %v; want %v", tc.active, tc.list, got, err, tc.want)
		}
	}
}

// TestSelectReposByBatchReposYAML: every batch of repos.yaml is active (1, 2, 3 and 4), so the selection is
// the core repos and the private one plus every batch's repos (30, 27, 19 and 3), in manifest order. The inactive-batch paths
// are covered on testdata/batches.yaml above.
func TestSelectReposByBatchReposYAML(t *testing.T) {
	m, err := manifest.Load("../../repos.yaml")
	if err != nil {
		t.Fatal(err)
	}
	if all, err := m.SelectSettings(nil); err != nil || len(all) != len(m.Repos) { // the active and the private repos
		t.Fatalf("active_batches %v: want every batch of repos.yaml active", m.ActiveBatches)
	}
	want := []string{"api", "gooci", "agent", "ui", "agent-action", "helm-charts", "workflows", "demo-inbox", "ccf-plugin-harness", "ccf-plugin-roadmap"}
	for _, r := range m.Repos {
		if r.Batch != 0 {
			want = append(want, r.Name)
		}
	}
	if got, err := selectRepos(m, ""); err != nil || len(got) != 89 || !slices.Equal(got, want) {
		t.Errorf("repos.yaml: got %v, %v; want %v", got, err, want)
	}
}
