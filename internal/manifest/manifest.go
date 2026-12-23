// Package manifest loads and validates the repo manifest (repos.yaml) that the shared
// workflows and tools operate on.
package manifest

import (
	"bytes"
	"errors"
	"fmt"
	"io"
	"os"
	"path"
	"time"

	"go.yaml.in/yaml/v3"
)

// DefaultPath is the default value of every tool's --manifest flag.
const DefaultPath = "repos.yaml"

// dateLayout is the ISO date format used for holidays.
const dateLayout = "2006-01-02"

// Kind says how a repo is built and released, and so which CI and release
// workflows apply to it.
type Kind string

// The repo kinds a manifest may use.
const (
	KindGoService Kind = "go-service"
	KindGoPlugin  Kind = "go-plugin"
	KindGoLib     Kind = "go-lib"
	KindPolicies  Kind = "policies"
	KindUI        Kind = "ui"
	KindHelm      Kind = "helm"
	KindAction    Kind = "action"
	// KindWorkflows is this repo, compliance-framework/workflows: the source of the
	// `uses: compliance-framework/workflows/...@<ref>` pins ccf-bump moves. It releases itself
	// (self-release.yml), so it must have release: false; no tool acts on it as a repo.
	KindWorkflows Kind = "workflows"
)

var validKinds = map[Kind]bool{
	KindGoService: true,
	KindGoPlugin:  true,
	KindGoLib:     true,
	KindPolicies:  true,
	KindUI:        true,
	KindHelm:      true,
	KindAction:    true,
	KindWorkflows: true,
}

// Repo is one repository entry in the manifest.
type Repo struct {
	// Name is the repo name within the organisation, e.g. "agent".
	Name string `yaml:"name"`
	// Kind selects the CI and release workflows for the repo; empty for a private one.
	Kind Kind `yaml:"kind"`
	// DependsOn lists the names of repos this repo consumes; they release first.
	DependsOn []string `yaml:"depends_on,omitempty"`
	// Release says whether the release tooling acts on this repo.
	Release bool `yaml:"release"`
	// Charts lists the chart names in a helm repo.
	Charts []string `yaml:"charts,omitempty"`
	// Batch is the rollout batch of a plugin or policy repo (1 or more); 0 marks a core repo,
	// which is always active. Tools act only on the active repos (ActiveRepos).
	Batch int `yaml:"batch,omitempty"`
	// SkipProbe keeps a go-plugin or policies repo out of the release train's gate: plugin-probe
	// can't load it (an effector serves agent/effector, not the collector runner).
	SkipProbe bool `yaml:"skip_probe,omitempty"`
	// Private says the repo is private on GitHub. Only repo-settings acts on it (SelectSettings): it
	// is never active, and it has no kind, dependencies, batch or release.
	Private bool `yaml:"private,omitempty"`
}

// Manifest is the parsed and validated manifest file.
type Manifest struct {
	// Holidays are ISO dates (YYYY-MM-DD) that are not working days.
	Holidays []string `yaml:"holidays,omitempty"`
	// IncludePatterns are repo name globs (path.Match syntax) to include.
	IncludePatterns []string `yaml:"include_patterns,omitempty"`
	// Exclude lists repo names that IncludePatterns must not pick up.
	Exclude []string `yaml:"exclude,omitempty"`
	// ActiveBatches are the batches whose repos the tools act on, on top of the core repos.
	ActiveBatches []int `yaml:"active_batches,omitempty"`
	// Repos are the repos, in file order.
	Repos []Repo `yaml:"repos"`
}

// rawRepo mirrors Repo but keeps release as a pointer, so a missing value is
// an error rather than a silent false.
type rawRepo struct {
	Name      string   `yaml:"name"`
	Kind      Kind     `yaml:"kind"`
	DependsOn []string `yaml:"depends_on"`
	Release   *bool    `yaml:"release"`
	Charts    []string `yaml:"charts"`
	Batch     *int     `yaml:"batch"`
	SkipProbe bool     `yaml:"skip_probe"`
	Private   bool     `yaml:"private"`
}

type rawManifest struct {
	Holidays        []string  `yaml:"holidays"`
	IncludePatterns []string  `yaml:"include_patterns"`
	Exclude         []string  `yaml:"exclude"`
	ActiveBatches   []int     `yaml:"active_batches"`
	Repos           []rawRepo `yaml:"repos"`
}

// Load reads and validates the manifest at path.
func Load(path string) (*Manifest, error) {
	data, err := os.ReadFile(path)
	if err != nil {
		return nil, fmt.Errorf("read manifest: %w", err)
	}
	m, err := Parse(data)
	if err != nil {
		return nil, fmt.Errorf("%s: %w", path, err)
	}
	return m, nil
}

// Parse decodes and validates a manifest. Unknown fields are rejected.
func Parse(data []byte) (*Manifest, error) {
	dec := yaml.NewDecoder(bytes.NewReader(data))
	dec.KnownFields(true)
	var raw rawManifest
	if err := dec.Decode(&raw); err != nil {
		if errors.Is(err, io.EOF) {
			return nil, errors.New("manifest is empty")
		}
		return nil, fmt.Errorf("decode manifest: %w", err)
	}
	if err := dec.Decode(new(yaml.Node)); !errors.Is(err, io.EOF) {
		return nil, errors.New("manifest must be a single YAML document")
	}

	m := &Manifest{
		Holidays:        raw.Holidays,
		IncludePatterns: raw.IncludePatterns,
		Exclude:         raw.Exclude,
		ActiveBatches:   raw.ActiveBatches,
		Repos:           make([]Repo, 0, len(raw.Repos)),
	}
	for i, r := range raw.Repos {
		if r.Release == nil {
			return nil, fmt.Errorf("repos[%d] (%q): release must be set to true or false", i, r.Name)
		}
		batch := 0
		if r.Batch != nil {
			if *r.Batch < 1 {
				return nil, fmt.Errorf("repos[%d] (%q): batch %d: batches are numbered from 1 (leave it out for a core repo)", i, r.Name, *r.Batch)
			}
			batch = *r.Batch
		}
		m.Repos = append(m.Repos, Repo{
			Name:      r.Name,
			Kind:      r.Kind,
			DependsOn: r.DependsOn,
			Release:   *r.Release,
			Charts:    r.Charts,
			Batch:     batch,
			SkipProbe: r.SkipProbe,
			Private:   r.Private,
		})
	}
	if err := m.Validate(); err != nil {
		return nil, err
	}
	return m, nil
}

// Validate checks the manifest's invariants: unique names, known kinds,
// dependencies that exist and form no cycle (and none on a helm repo from a
// non-helm repo, since helm repos release last), at most one workflows repo
// (release: false, outside the dependency graph), private repos with nothing but a name and
// release: false, ISO holidays, valid globs and the batch rules (validateBatches).
func (m *Manifest) Validate() error {
	if len(m.Repos) == 0 {
		return errors.New("manifest has no repos")
	}
	names := make(map[string]bool, len(m.Repos))
	for i, r := range m.Repos {
		if r.Name == "" {
			return fmt.Errorf("repos[%d]: name is required", i)
		}
		if names[r.Name] {
			return fmt.Errorf("repo %q is listed more than once", r.Name)
		}
		names[r.Name] = true
		if r.Private {
			if r.Release || r.Kind != "" || r.Batch != 0 || len(r.DependsOn) > 0 || len(r.Charts) > 0 || r.SkipProbe {
				return fmt.Errorf("repo %q: a private repo is managed by repo-settings only: it needs release: false and takes no kind, depends_on, batch, charts or skip_probe", r.Name)
			}
			continue
		}
		if !validKinds[r.Kind] {
			return fmt.Errorf("repo %q: unknown kind %q", r.Name, r.Kind)
		}
		if len(r.Charts) > 0 && r.Kind != KindHelm {
			return fmt.Errorf("repo %q: charts are only allowed on kind %q", r.Name, KindHelm)
		}
		if r.SkipProbe && r.Kind != KindGoPlugin && r.Kind != KindPolicies {
			return fmt.Errorf("repo %q: skip_probe is only allowed on kinds %q and %q (the train probes no other kind)", r.Name, KindGoPlugin, KindPolicies)
		}
		if r.Kind == KindWorkflows {
			if w := m.Workflows(); w != nil && w.Name != r.Name {
				return fmt.Errorf("repo %q: only one repo may be of kind %q (%q is)", r.Name, KindWorkflows, w.Name)
			}
			if r.Release || len(r.DependsOn) > 0 {
				return fmt.Errorf("repo %q: kind %q releases itself: it needs release: false and no depends_on", r.Name, KindWorkflows)
			}
		}
	}
	kinds := make(map[string]Kind, len(m.Repos))
	private := make(map[string]bool, len(m.Repos))
	for _, r := range m.Repos {
		kinds[r.Name], private[r.Name] = r.Kind, r.Private
	}
	for _, r := range m.Repos {
		seen := make(map[string]bool, len(r.DependsOn))
		for _, d := range r.DependsOn {
			if d == r.Name {
				return fmt.Errorf("repo %q depends on itself", r.Name)
			}
			if !names[d] {
				return fmt.Errorf("repo %q depends on unknown repo %q", r.Name, d)
			}
			if seen[d] {
				return fmt.Errorf("repo %q lists dependency %q more than once", r.Name, d)
			}
			if private[d] {
				return fmt.Errorf("repo %q depends on private repo %q, which no release tool acts on", r.Name, d)
			}
			if kinds[d] == KindWorkflows {
				return fmt.Errorf("repo %q depends on %q, but its shared-workflow pins are not release dependencies", r.Name, d)
			}
			if r.Kind != KindHelm && kinds[d] == KindHelm {
				return fmt.Errorf("repo %q depends on helm repo %q, but helm repos release last", r.Name, d)
			}
			seen[d] = true
		}
	}
	for _, h := range m.Holidays {
		if _, err := time.Parse(dateLayout, h); err != nil {
			return fmt.Errorf("holiday %q is not an ISO date (YYYY-MM-DD)", h)
		}
	}
	for _, p := range m.IncludePatterns {
		if _, err := path.Match(p, ""); err != nil {
			return fmt.Errorf("include pattern %q: %w", p, err)
		}
	}
	if err := m.validateBatches(); err != nil {
		return err
	}
	if _, err := m.stages(func(Repo) bool { return true }); err != nil {
		return err
	}
	return nil
}

// Workflows returns the repo of kind workflows, or nil when the manifest has none.
func (m *Manifest) Workflows() *Repo {
	for i := range m.Repos {
		if m.Repos[i].Kind == KindWorkflows {
			return &m.Repos[i]
		}
	}
	return nil
}
