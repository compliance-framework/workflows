package main

import (
	"bytes"
	"cmp"
	"context"
	"errors"
	"fmt"
	"os"
	"os/exec"
	"path/filepath"
	"slices"
	"strings"
	"testing"
	"time"

	"github.com/compliance-framework/workflows/internal/bump"
)

type fakeGH struct {
	failFor  string // LatestFinal fails for this repo
	finals   map[string]string
	files    map[string]string // "repo@ref:path" -> content
	commits  map[string]string // "repo@tag" -> commit SHA
	tagReads []string          // TagCommit's "repo@tag", in order
	// authors: "repo@tag" -> who published the release (default ccf-release-bot[bot]); offMain:
	// commits that are not on the default branch.
	authors  map[string]string
	offMain  map[string]bool
	open     map[string]*bump.PR
	calls    []string
	nextPR   int
	autoErr  error // DisableAutoMerge
	closeErr error
	labelErr error
	anon     bool // CreatePR returns a PR without its author
	// checks: head SHA -> the required check's runs on each read (the last list repeats).
	checks    map[string][][]bump.CheckRun
	conflicts map[int]bool // PR number -> mergeable false
	computing map[int]int  // PR number -> reads that return mergeable null
	mergeErr  error
	mergeErrs []error                // returned by the first merges, before mergeErr
	listErr   error                  // OpenPRs
	changed   map[int]func(*bump.PR) // PR number -> a change seen by PullRequest only (after the listing)
	// prAuthors: PR number -> its commits' authors (default: the bot); activity: branch -> its newest
	// activity on each read (the last repeats; default: the bot's push of its PR's head).
	prAuthors   map[int][]string
	activity    map[string][]*bump.Activity
	activityErr error
}

func (f *fakeGH) LatestFinal(_ context.Context, repo string) (string, error) {
	if repo == f.failFor {
		return "", fmt.Errorf("boom")
	}
	return f.finals[repo], nil
}
func (f *fakeGH) TagTime(context.Context, string, string) (time.Time, error) {
	return time.Time{}, nil
}
func (f *fakeGH) TagCommit(_ context.Context, repo, tag string) (string, error) {
	f.tagReads = append(f.tagReads, repo+"@"+tag)
	c, ok := f.commits[repo+"@"+tag]
	if !ok {
		return "", fmt.Errorf("no tag %s %s", repo, tag)
	}
	return c, nil
}
func (f *fakeGH) ReleaseAuthor(_ context.Context, repo, tag string) (string, error) {
	if a, ok := f.authors[repo+"@"+tag]; ok {
		return a, nil
	}
	return "ccf-release-bot[bot]", nil
}
func (f *fakeGH) OnBranch(_ context.Context, _, sha, branch string) (bool, error) {
	return branch == "main" && !f.offMain[sha], nil
}
func (f *fakeGH) File(_ context.Context, repo, ref, path string) ([]byte, error) {
	c, ok := f.files[repo+"@"+ref+":"+path]
	if !ok {
		return nil, fmt.Errorf("no %s@%s:%s", repo, ref, path)
	}
	return []byte(c), nil
}
func (f *fakeGH) DefaultBranch(context.Context, string) (string, error) { return "main", nil }
func (f *fakeGH) OpenPR(_ context.Context, repo, branch string) (*bump.PR, error) {
	return f.open[repo+" "+branch], nil
}

// newPR is an open PR from branch in owner/repo.
func newPR(n int, owner, repo, branch, login, typ string) *bump.PR {
	pr := &bump.PR{Number: n, NodeID: fmt.Sprintf("PR_%d", n), URL: fmt.Sprintf("https://example/%s/%d", repo, n), State: "open"}
	pr.User.Login, pr.User.Type, pr.Head.Ref = login, typ, branch
	pr.Base.Ref, pr.Base.Repo.DefaultBranch = "main", "main"
	pr.Head.Repo = &struct {
		FullName string `json:"full_name"`
	}{owner + "/" + repo}
	return pr
}

func (f *fakeGH) CreatePR(_ context.Context, repo, base, head, title, _ string) (*bump.PR, error) {
	f.nextPR++
	pr := newPR(f.nextPR, "compliance-framework", repo, head, "ccf-release-bot[bot]", "Bot")
	if f.anon {
		pr.User.Login = ""
	}
	f.open[repo+" "+head] = pr
	f.calls = append(f.calls, fmt.Sprintf("create %s %s<-%s %q", repo, base, head, title))
	return pr, nil
}
func (f *fakeGH) UpdatePR(_ context.Context, repo string, n int, title, _ string) error {
	f.calls = append(f.calls, fmt.Sprintf("update %s#%d %q", repo, n, title))
	return nil
}
func (f *fakeGH) DisableAutoMerge(_ context.Context, id string) error {
	f.calls = append(f.calls, "disable-automerge "+id)
	return f.autoErr
}
func (f *fakeGH) OpenPRs(_ context.Context, repo string) ([]bump.PR, error) {
	if f.listErr != nil {
		return nil, f.listErr
	}
	var out []bump.PR
	for k, pr := range f.open {
		if strings.HasPrefix(k, repo+" ") {
			out = append(out, *pr)
		}
	}
	slices.SortFunc(out, func(a, b bump.PR) int { return a.Number - b.Number })
	return out, nil
}
func (f *fakeGH) ClosePR(_ context.Context, repo string, n int, comment string) error {
	f.calls = append(f.calls, fmt.Sprintf("close %s#%d %q", repo, n, comment))
	if f.closeErr != nil {
		return f.closeErr
	}
	for k, pr := range f.open {
		if strings.HasPrefix(k, repo+" ") && pr.Number == n {
			delete(f.open, k)
		}
	}
	return nil
}
func (f *fakeGH) DeleteBranch(_ context.Context, repo, branch string) error {
	f.calls = append(f.calls, "delete "+repo+" "+branch)
	return nil
}
func (f *fakeGH) AddLabel(_ context.Context, repo string, n int, l bump.Label) error {
	f.calls = append(f.calls, fmt.Sprintf("label %s#%d %s", repo, n, l.Name))
	return f.labelErr
}
func (f *fakeGH) RemoveLabel(_ context.Context, repo string, n int, name string) error {
	f.calls = append(f.calls, fmt.Sprintf("unlabel %s#%d %s", repo, n, name))
	return nil
}
func (f *fakeGH) find(repo string, n int) *bump.PR {
	for k, pr := range f.open {
		if strings.HasPrefix(k, repo+" ") && pr.Number == n {
			return pr
		}
	}
	return nil
}
func (f *fakeGH) PullRequest(_ context.Context, repo string, n int) (*bump.PR, error) {
	pr := f.find(repo, n)
	if pr == nil {
		return nil, fmt.Errorf("no PR %s#%d", repo, n)
	}
	cp, ok := *pr, !f.conflicts[n]
	if f.computing[n] > 0 {
		f.computing[n]--
	} else {
		cp.Mergeable = &ok
	}
	if c := f.changed[n]; c != nil {
		c(&cp)
	}
	return &cp, nil
}
func (f *fakeGH) PRCommitAuthors(_ context.Context, _ string, n int) ([]string, error) {
	if a, ok := f.prAuthors[n]; ok {
		return a, nil
	}
	return []string{bot}, nil
}
func (f *fakeGH) LastActivity(ctx context.Context, repo, branch string) (*bump.Activity, error) {
	if reads := f.activity[branch]; len(reads) > 0 || f.activityErr != nil {
		if f.activityErr != nil {
			return nil, f.activityErr
		}
		if len(reads) > 1 {
			f.activity[branch] = reads[1:]
		}
		return reads[0], nil
	}
	for _, pr := range f.open {
		if pr.Head.Ref == branch {
			now, err := f.PullRequest(ctx, repo, pr.Number)
			return activity("push", bot, now.Head.SHA), err
		}
	}
	return nil, nil
}

// activity is an entry of the activity log: login's change of a branch to head after.
func activity(typ, login, after string) *bump.Activity {
	a := &bump.Activity{Type: typ, After: after}
	a.Actor.Login = login
	return a
}
func (f *fakeGH) CheckRuns(_ context.Context, _, sha, name string) ([]bump.CheckRun, error) {
	if name != "ci / required" {
		return nil, fmt.Errorf("check %q", name)
	}
	reads := f.checks[sha]
	if len(reads) == 0 {
		return nil, nil
	}
	if len(reads) > 1 {
		f.checks[sha] = reads[1:]
	}
	return slices.Clone(reads[0]), nil
}
func (f *fakeGH) Merge(_ context.Context, repo string, n int, sha, title string) error {
	f.calls = append(f.calls, fmt.Sprintf("merge %s#%d %s %q", repo, n, sha, title))
	if len(f.mergeErrs) > 0 {
		err := f.mergeErrs[0]
		f.mergeErrs = f.mergeErrs[1:]
		return err
	}
	return f.mergeErr
}

const testManifest = `repos:
  - {name: mock-api, kind: go-service, release: true}
  - {name: mock-agent, kind: go-service, depends_on: [mock-api], release: true}
  - {name: mock-ui, kind: ui, depends_on: [mock-api], release: true}
  - {name: mock-agent-action, kind: action, depends_on: [mock-agent], release: true}
  - {name: mock-plugin-1, kind: go-plugin, depends_on: [mock-agent], release: true}
  - {name: mock-plugin-policies-1, kind: policies, depends_on: [mock-agent], release: true}
  - {name: old, kind: go-lib, release: false}
  - {name: workflows, kind: workflows, release: false}
`

func git(t *testing.T, dir string, args ...string) string {
	t.Helper()
	cmd := exec.Command("git", args...)
	cmd.Dir = dir
	out, err := cmd.CombinedOutput()
	if err != nil {
		t.Fatalf("git %v: %v: %s", args, err, out)
	}
	return string(out)
}

// actionDockerfile is mock-agent-action's Dockerfile. It is written here, not kept in
// internal/bump/testdata: Renovate reads this repo's testdata Dockerfiles and would pin and move
// their alpine image.
const actionDockerfile = `# replaced by ghcr.io/compliance-framework/mock-agent:<version> via ccf-bump
FROM alpine:3.20 AS source

FROM alpine:3.20
COPY --from=source /ap[p]/mock-agen[t] /usr/local/bin/
`

// setup makes a local clone and a bare "GitHub" remote per mock repo, from internal/bump fixtures.
func setup(t *testing.T) (root string, e env, gh *fakeGH, out *bytes.Buffer) {
	for _, k := range []string{"GIT_AUTHOR_NAME", "GIT_COMMITTER_NAME"} {
		t.Setenv(k, "ccf-release-bot[bot]")
	}
	for _, k := range []string{"GIT_AUTHOR_EMAIL", "GIT_COMMITTER_EMAIL"} {
		t.Setenv(k, "bot@example.com")
	}
	root = t.TempDir()
	fixtures := map[string]string{"mock-api": "", "mock-agent": "", "mock-ui": "ui", "mock-agent-action": "",
		"mock-plugin-1": "plugin", "mock-plugin-policies-1": "policies", "mock-helm-charts": "helm"}
	for repo, fx := range fixtures {
		dir := filepath.Join(root, "clones", repo)
		if fx != "" {
			if err := os.CopyFS(dir, os.DirFS(filepath.Join("..", "..", "internal", "bump", "testdata", fx))); err != nil {
				t.Fatal(err)
			}
		}
		if err := os.MkdirAll(dir, 0o755); err != nil {
			t.Fatal(err)
		}
		if err := os.WriteFile(filepath.Join(dir, "README.md"), []byte(repo+"\n"), 0o644); err != nil {
			t.Fatal(err)
		}
		if repo == "mock-agent-action" {
			if err := os.WriteFile(filepath.Join(dir, "Dockerfile"), []byte(actionDockerfile), 0o644); err != nil {
				t.Fatal(err)
			}
		}
		git(t, dir, "init", "--quiet", "-b", "main")
		git(t, dir, "add", "-A")
		git(t, dir, "commit", "--quiet", "-m", "seed")
		git(t, root, "clone", "--quiet", "--bare", dir, filepath.Join(root, "remotes", repo+".git"))
	}
	if err := os.WriteFile(filepath.Join(root, "repos.yaml"), []byte(testManifest), 0o644); err != nil {
		t.Fatal(err)
	}
	gh = &fakeGH{
		finals: map[string]string{"mock-api": "v0.1.0", "mock-agent": "v0.2.0", "mock-gooci": "v0.3.0", "gooci": "v0.0.7"},
		files:  map[string]string{"mock-agent@v0.2.0:go.mod": "module m\n\nrequire github.com/open-policy-agent/opa v1.15.0\n"},
		open:   map[string]*bump.PR{},
	}
	out = &bytes.Buffer{}
	e = env{gh: gh, getenv: func(string) string { return "" }, stdout: out,
		now: func() time.Time { return time.Date(2026, 10, 8, 4, 0, 0, 0, time.UTC) }, sleep: func(time.Duration) {},
		remote: func(_, repo string) string { return "file://" + filepath.Join(root, "remotes", repo+".git") }}
	return root, e, gh, out
}

func TestSyncAllPR(t *testing.T) {
	root, e, gh, out := setup(t)
	var slept []time.Duration
	e.sleep = func(d time.Duration) { slept = append(slept, d) }
	output := filepath.Join(root, "github-output")
	e.getenv = func(k string) string { return map[string]string{"GITHUB_OUTPUT": output}[k] }
	args := []string{"sync", "--all", "--manifest", filepath.Join(root, "repos.yaml"), "--pr", "--batch", "2"}
	if err := run(context.Background(), args, e); err != nil {
		t.Fatalf("%v\n%s", err, out)
	}
	want := []string{
		`create mock-ui main<-ccf-bump/sync-2026-10-08 "fix(deps): bump mock-api to v0.1.0"`,
		"label mock-ui#1 needs-human", // the ui sync script records no version: a human checks it
		`create mock-agent-action main<-ccf-bump/sync-2026-10-08 "fix(deps): bump mock-agent to v0.2.0"`,
		"label mock-agent-action#2 needs-human",
		`create mock-plugin-1 main<-ccf-bump/sync-2026-10-08 "fix(deps): bump mock-gooci to v0.3.0"`,
		"label mock-plugin-1#3 ccf-bump:automerge",
		`create mock-plugin-policies-1 main<-ccf-bump/sync-2026-10-08 "fix(deps): bump opa to v1.15.0"`,
		"label mock-plugin-policies-1#4 ccf-bump:automerge",
	}
	if !slices.Equal(gh.calls, want) {
		t.Errorf("calls:\n%s\nwant:\n%s\noutput:\n%s", strings.Join(gh.calls, "\n"), strings.Join(want, "\n"), out)
	}
	if len(slept) != 1 || slept[0] != time.Hour {
		t.Errorf("slept %v, want one hour after the first batch of 2", slept)
	}
	// ccf-bump-sync.yml pauses before the next chunk only when this chunk pushed PRs.
	if got, err := os.ReadFile(output); err != nil || string(got) != "prs=4\n" {
		t.Errorf("GITHUB_OUTPUT = %q, %v; want prs=4", got, err)
	}
	for repo, line := range map[string]string{
		"mock-agent-action:Dockerfile":                         "FROM ghcr.io/compliance-framework/mock-agent:0.2.0 AS source",
		"mock-ui:" + conformanceFixture:                        `"api": "v0.1.0"`,
		"mock-plugin-1:.github/workflows/release.yml":          "mock-gooci/cmd/mock-gooci@v0.3.0",
		"mock-plugin-policies-1:.github/workflows/release.yml": `opa-version: "1.15.0"`,
		"mock-plugin-policies-1:.github/workflows/preview.yml": "opa-version: ${{ vars.OPA_VERSION }}",
		"mock-plugin-1:.github/workflows/ci.yaml":              "@0123456789abcdef0123456789abcdef01234567",
	} {
		name, file, _ := strings.Cut(repo, ":")
		got := git(t, root, "--git-dir", filepath.Join("remotes", name+".git"), "show", "ccf-bump/sync-2026-10-08:"+file)
		if !strings.Contains(got, line) {
			t.Errorf("%s: want %q in:\n%s", repo, line, got)
		}
	}
	log := git(t, root, "--git-dir", filepath.Join("remotes", "mock-ui.git"), "log", "-1", "--format=%an %s", "ccf-bump/sync-2026-10-08")
	if log != "ccf-release-bot[bot] fix(deps): bump mock-api to v0.1.0\n" {
		t.Errorf("commit: %q", log)
	}

	// A second run the same day updates the open PRs instead of opening new ones.
	gh.calls = nil
	if err := run(context.Background(), []string{"sync", "--repos", "mock-ui", "--manifest", filepath.Join(root, "repos.yaml"), "--pr"}, e); err != nil {
		t.Fatal(err)
	}
	if want := []string{`update mock-ui#1 "fix(deps): bump mock-api to v0.1.0"`, "label mock-ui#1 needs-human"}; !slices.Equal(gh.calls, want) {
		t.Errorf("rerun calls %q, want %q", gh.calls, want)
	}
	if got, err := os.ReadFile(output); err != nil || string(got) != "prs=4\nprs=1\n" {
		t.Errorf("GITHUB_OUTPUT = %q, %v; want prs=1 appended", got, err)
	}
}

func TestTrainDryRun(t *testing.T) {
	root, e, gh, out := setup(t)
	args := []string{"--repo", "mock-agent-action", "--manifest", filepath.Join(root, "repos.yaml"), "--mode", "train",
		"--set", "mock-agent=0.3.0", "--workflows-ref", "v1", "--pr", "--dry-run", "--clones", filepath.Join(root, "clones")}
	if err := run(context.Background(), args, e); err != nil {
		t.Fatalf("%v\n%s", err, out)
	}
	for _, s := range []string{
		"bump      mock-agent   alpine:3.20 -> v0.3.0",
		"+FROM ghcr.io/compliance-framework/mock-agent:0.3.0 AS source",
		`dry run: would push ccf-bump/train-2026-10-08 and open "fix(deps): bump mock-agent to v0.3.0"`,
		"| [mock-agent](https://github.com/compliance-framework/mock-agent/releases/tag/v0.3.0) | `alpine:3.20` | `v0.3.0` |",
	} {
		if !strings.Contains(out.String(), s) {
			t.Errorf("output lacks %q:\n%s", s, out)
		}
	}
	if len(gh.calls) != 0 {
		t.Errorf("dry run called the API: %q", gh.calls)
	}
	if b := git(t, root, "--git-dir", filepath.Join("remotes", "mock-agent-action.git"), "branch", "--list", "ccf-bump/*"); b != "" {
		t.Errorf("dry run pushed %s", b)
	}
}

func TestWorkflowsPins(t *testing.T) {
	const sha = "89abcdef0123456789abcdef0123456789abcdef"
	root, e, gh, out := setup(t)
	m := filepath.Join(root, "repos.yaml")
	gh.finals["workflows"], gh.commits = "v1.1.0", map[string]string{"workflows@v1.1.0": sha}
	if err := run(context.Background(), []string{"sync", "--repos", "mock-plugin-1", "--manifest", m, "--pr"}, e); err != nil {
		t.Fatalf("%v\n%s", err, out)
	}
	for _, s := range []string{
		"bump      workflows    0123456789abcdef0123456789abcdef01234567 -> " + sha + " # v1.1.0",
		"conflict  workflows    pinned v1.2.0 is newer than v1.1.0; ccf-bump never downgrades",
		"conflict  workflows    pinned to ra/some-branch, not main, a commit SHA or a release: a human decides",
		"auto-merge: off",
	} {
		if !strings.Contains(out.String(), s) {
			t.Errorf("output lacks %q:\n%s", s, out)
		}
	}
	if want := []string{`create mock-plugin-1 main<-ccf-bump/sync-2026-10-08 "fix(deps): bump mock-gooci to v0.3.0, workflows to v1.1.0"`,
		"label mock-plugin-1#1 needs-human"}; !slices.Equal(gh.calls, want) {
		t.Errorf("calls %q, want %q", gh.calls, want)
	}
	got := git(t, root, "--git-dir", filepath.Join("remotes", "mock-plugin-1.git"), "show", "ccf-bump/sync-2026-10-08:.github/workflows/ci.yaml")
	if !strings.Contains(got, "ci-go-plugin.yml@"+sha+" # v1.1.0 pinned\n") {
		t.Errorf("ci.yaml:\n%s", got)
	}

	// Train mode with a given release (with or without the v) resolves its commit too.
	out.Reset()
	args := []string{"--repo", "mock-plugin-1", "--mode", "train", "--set", "workflows=1.1.0", "--manifest", m, "--clones", filepath.Join(root, "clones")}
	if err := run(context.Background(), args, e); err != nil || !strings.Contains(out.String(), "-> "+sha+" # v1.1.0") {
		t.Errorf("train --set workflows=1.1.0: %v\n%s", err, out)
	}

	// A release someone published by hand, or cut from a commit that isn't on main, doesn't move
	// the pins: sync warns and leaves them, a given release fails.
	for _, untrusted := range []struct {
		name string
		set  func()
		why  string
	}{
		{"published by hand", func() { gh.authors = map[string]string{"workflows@v1.1.0": "mallory"} },
			"release v1.1.0 of workflows was published by mallory, not ccf-release-bot[bot]"},
		{"off main", func() { gh.authors, gh.offMain = nil, map[string]bool{sha: true} },
			"release v1.1.0 of workflows is at " + sha + ", which is not on main"},
	} {
		untrusted.set()
		out.Reset()
		gh.finals["workflows"] = "v1.1.0"
		args := []string{"sync", "--repos", "mock-plugin-1", "--manifest", m, "--clones", filepath.Join(root, "clones")}
		if err := run(context.Background(), args, e); err != nil {
			t.Fatalf("%s: sync: %v\n%s", untrusted.name, err, out)
		}
		if !strings.Contains(out.String(), "::warning::ccf-bump: workflows pins left as they are: "+untrusted.why) ||
			!strings.Contains(out.String(), "no target workflows    3 pin(s) left as they are") {
			t.Errorf("%s: sync output:\n%s", untrusted.name, out)
		}
		out.Reset()
		args = []string{"--repo", "mock-plugin-1", "--mode", "train", "--set", "workflows=v1.1.0", "--manifest", m, "--clones", filepath.Join(root, "clones")}
		if err := run(context.Background(), args, e); err == nil || !strings.Contains(err.Error(), untrusted.why) {
			t.Errorf("%s: train --set workflows=v1.1.0: %v\n%s", untrusted.name, err, out)
		}
	}
	gh.authors, gh.offMain = nil, nil

	// Train mode moves the pins only when asked; sync mode without a workflows release leaves them.
	for _, args := range [][]string{
		{"--repo", "mock-plugin-1", "--mode", "train", "--set", "mock-gooci=0.3.0"},
		{"sync", "--repos", "mock-plugin-1"},
	} {
		out.Reset()
		gh.finals["workflows"] = ""
		if err := run(context.Background(), append(args, "--manifest", m, "--clones", filepath.Join(root, "clones")), e); err != nil {
			t.Fatal(err)
		}
		if !strings.Contains(out.String(), "no target workflows    3 pin(s) left as they are") {
			t.Errorf("%q: output:\n%s", args, out)
		}
	}
}

func TestListAndErrors(t *testing.T) {
	root, e, _, out := setup(t)
	m := filepath.Join(root, "repos.yaml")
	if err := run(context.Background(), []string{"list", "--manifest", m}, e); err != nil {
		t.Fatal(err)
	}
	if got := out.String(); got != "mock-api,mock-agent,mock-ui,mock-agent-action,mock-plugin-1,mock-plugin-policies-1\n" {
		t.Errorf("list = %q", got)
	}
	// One ccf-bump-sync.yml job per chunk, in stage order.
	for size, want := range map[string]string{
		"4":  `[{"index":1,"of":2,"repos":"mock-api,mock-agent,mock-ui,mock-agent-action"},{"index":2,"of":2,"repos":"mock-plugin-1,mock-plugin-policies-1"}]`,
		"6":  `[{"index":1,"of":1,"repos":"mock-api,mock-agent,mock-ui,mock-agent-action,mock-plugin-1,mock-plugin-policies-1"}]`,
		"10": `[{"index":1,"of":1,"repos":"mock-api,mock-agent,mock-ui,mock-agent-action,mock-plugin-1,mock-plugin-policies-1"}]`,
	} {
		out.Reset()
		if err := run(context.Background(), []string{"list", "--manifest", m, "--chunk", size}, e); err != nil {
			t.Fatal(err)
		}
		if got := strings.TrimSpace(out.String()); got != want {
			t.Errorf("list --chunk %s = %s, want %s", size, got, want)
		}
	}
	for args, want := range map[string]string{
		"sync":                               "one of --all or --repos",
		"sync --all --repos mock-ui":         "one of --all or --repos",
		"--mode nope --repo mock-ui":         "want sync or train",
		"":                                   "--repo is required",
		"--repo old":                         `"old" is not in the manifest with release: true`,
		"--set nope --repo mock-ui":          "want dep=version",
		"--set mock-api=main --repo mock-ui": "want a version",
		"--batch 5 --repo mock-ui":           "go with sync",
		"sync --all --mode train":            "sync runs in sync mode",
		"sync --all --chunk 2":               "goes with list",
		"list --chunk -1":                    "goes with list",
	} {
		err := run(context.Background(), append(strings.Fields(args), "--manifest", m), e)
		if err == nil || !strings.Contains(err.Error(), want) {
			t.Errorf("%q: error %v, want %q", args, err, want)
		}
	}
}

func TestOneRepoFailing(t *testing.T) {
	root, e, gh, out := setup(t)
	gh.failFor = "mock-gooci" // only mock-plugin-1 pins it
	err := run(context.Background(), []string{"sync", "--all", "--manifest", filepath.Join(root, "repos.yaml"), "--pr"}, e)
	if err == nil || !strings.Contains(err.Error(), "mock-plugin-1: latest release of mock-gooci: boom") {
		t.Errorf("error = %v", err)
	}
	if !strings.Contains(out.String(), "::error::ccf-bump: mock-plugin-1:") {
		t.Errorf("no ::error:: line:\n%s", out)
	}
	var created int
	for _, c := range gh.calls {
		if strings.HasPrefix(c, "create ") {
			created++
		}
	}
	if created != 3 {
		t.Errorf("created %d PRs, want 3 (every repo but mock-plugin-1): %q", created, gh.calls)
	}
}

func TestLabelFailureWarns(t *testing.T) {
	root, e, gh, out := setup(t)
	gh.labelErr = fmt.Errorf("403 Forbidden")
	summary := filepath.Join(root, "summary.md")
	e.getenv = func(k string) string { return map[string]string{"GITHUB_STEP_SUMMARY": summary}[k] }
	if err := run(context.Background(), []string{"sync", "--all", "--manifest", filepath.Join(root, "repos.yaml"), "--pr"}, e); err != nil {
		t.Fatalf("run failed on a label error: %v\n%s", err, out)
	}
	if n := strings.Count(strings.Join(gh.calls, "\n"), "create "); n != 4 {
		t.Errorf("created %d PRs, want 4: %q", n, gh.calls)
	}
	want := "mock-plugin-1#3: label ccf-bump:automerge: 403 Forbidden"
	if !strings.Contains(out.String(), "::warning::ccf-bump: "+want) {
		t.Errorf("no ::warning:: line:\n%s", out)
	}
	got, err := os.ReadFile(summary)
	if err != nil || !strings.Contains(string(got), "### ccf-bump warnings") || !strings.Contains(string(got), "- "+want) {
		t.Errorf("step summary %q, %v", got, err)
	}
}

// stalePRs seeds open PRs (keyed "base-repo head") that ccf-bump on mock-ui must leave alone, but
// for #50, its own earlier sync PR.
func stalePRs(gh *fakeGH) {
	const o, bot = "compliance-framework", "ccf-release-bot[bot]"
	gh.open = map[string]*bump.PR{
		"mock-ui ccf-bump/sync-2026-09-22":           newPR(50, o, "mock-ui", "ccf-bump/sync-2026-09-22", bot, "Bot"),
		"mock-ui ccf-bump/sync-2026-09-08":           newPR(51, o, "mock-ui", "ccf-bump/sync-2026-09-08", "someone", "User"),
		"mock-ui renovate/go":                        newPR(52, o, "mock-ui", "renovate/go", "renovate[bot]", "Bot"),
		"mock-ui fork:ccf-bump/sync-2026-09-01":      newPR(53, "fork", "mock-ui", "ccf-bump/sync-2026-09-01", bot, "Bot"),
		"mock-ui ccf-bump/train-2026-09-30":          newPR(54, o, "mock-ui", "ccf-bump/train-2026-09-30", bot, "Bot"),
		"mock-agent-action ccf-bump/sync-2026-09-22": newPR(55, o, "mock-agent-action", "ccf-bump/sync-2026-09-22", bot, "Bot"),
	}
	gh.nextPR = 99
}

func TestSupersededPRsClosed(t *testing.T) {
	root, e, gh, out := setup(t)
	stalePRs(gh)
	if err := run(context.Background(), []string{"sync", "--repos", "mock-ui", "--manifest", filepath.Join(root, "repos.yaml"), "--pr"}, e); err != nil {
		t.Fatalf("%v\n%s", err, out)
	}
	want := []string{
		`create mock-ui main<-ccf-bump/sync-2026-10-08 "fix(deps): bump mock-api to v0.1.0"`,
		`close mock-ui#50 "Superseded by #100."`,
		"delete mock-ui ccf-bump/sync-2026-09-22",
		"label mock-ui#100 needs-human",
	}
	if !slices.Equal(gh.calls, want) {
		t.Errorf("calls:\n%s\nwant:\n%s\noutput:\n%s", strings.Join(gh.calls, "\n"), strings.Join(want, "\n"), out)
	}
	if !strings.Contains(out.String(), "closed #50 (ccf-bump/sync-2026-09-22): superseded by #100") {
		t.Errorf("output:\n%s", out)
	}
}

func TestSupersededPRsWarnings(t *testing.T) {
	for name, tc := range map[string]struct {
		fake  func(*fakeGH)
		warn  string
		calls []string
	}{
		"close fails": {
			fake: func(f *fakeGH) { f.closeErr = fmt.Errorf("403 Forbidden") },
			warn: "mock-ui#50: close superseded PR: 403 Forbidden",
			calls: []string{`create mock-ui main<-ccf-bump/sync-2026-10-08 "fix(deps): bump mock-api to v0.1.0"`,
				`close mock-ui#50 "Superseded by #100."`, "label mock-ui#100 needs-human"},
		},
		"author unknown": {
			fake:  func(f *fakeGH) { f.anon = true },
			warn:  "mock-ui#100: author unknown; earlier ccf-bump PRs left open",
			calls: []string{`create mock-ui main<-ccf-bump/sync-2026-10-08 "fix(deps): bump mock-api to v0.1.0"`, "label mock-ui#100 needs-human"},
		},
	} {
		t.Run(name, func(t *testing.T) {
			root, e, gh, out := setup(t)
			stalePRs(gh)
			tc.fake(gh)
			if err := run(context.Background(), []string{"sync", "--repos", "mock-ui", "--manifest", filepath.Join(root, "repos.yaml"), "--pr"}, e); err != nil {
				t.Fatalf("%v\n%s", err, out)
			}
			if !slices.Equal(gh.calls, tc.calls) {
				t.Errorf("calls %q, want %q", gh.calls, tc.calls)
			}
			if !strings.Contains(out.String(), "::warning::ccf-bump: "+tc.warn) {
				t.Errorf("no warning %q:\n%s", tc.warn, out)
			}
		})
	}
}

func TestSupersededPRsDryRun(t *testing.T) {
	root, e, gh, out := setup(t)
	stalePRs(gh)
	if err := run(context.Background(), []string{"sync", "--repos", "mock-ui", "--manifest", filepath.Join(root, "repos.yaml"), "--pr", "--dry-run"}, e); err != nil {
		t.Fatalf("%v\n%s", err, out)
	}
	if len(gh.calls) != 0 {
		t.Errorf("dry run wrote: %q", gh.calls)
	}
	if !strings.Contains(out.String(), "dry run: would close #50 (ccf-bump/sync-2026-09-22, by ccf-release-bot[bot]) as superseded") {
		t.Errorf("output:\n%s", out)
	}
	if n := strings.Count(out.String(), "would close"); n != 1 {
		t.Errorf("would close %d PRs, want only #50:\n%s", n, out)
	}
}

func TestWithoutTokens(t *testing.T) {
	got := withoutTokens([]string{"PATH=/bin", "GH_TOKEN=x", "GITHUB_TOKEN=y", "GH_TOKENS=z"})
	if !slices.Equal(got, []string{"PATH=/bin", "GH_TOKENS=z"}) {
		t.Errorf("withoutTokens = %q", got)
	}
}

func TestCommandEnv(t *testing.T) {
	const org = "github.com/compliance-framework/*"
	for name, tc := range map[string]struct{ env, want []string }{
		"unset": {
			env:  []string{"PATH=/bin", "GH_TOKEN=x", "GITHUB_TOKEN=y"},
			want: []string{"PATH=/bin", "GOPRIVATE=" + org, "GOTOOLCHAIN=auto"},
		},
		"empty": {env: []string{"GOPRIVATE="}, want: []string{"GOPRIVATE=" + org, "GOTOOLCHAIN=auto"}},
		"appended": {
			env:  []string{"GOPRIVATE=example.com/*", "PATH=/bin"},
			want: []string{"PATH=/bin", "GOPRIVATE=example.com/*," + org, "GOTOOLCHAIN=auto"},
		},
		"already there": {
			env:  []string{"GOPRIVATE=example.com/*," + org},
			want: []string{"GOPRIVATE=example.com/*," + org, "GOTOOLCHAIN=auto"},
		},
		"last value wins": {
			env:  []string{"GOPRIVATE=a.com/*", "GOPRIVATE=b.com/*"},
			want: []string{"GOPRIVATE=b.com/*," + org, "GOTOOLCHAIN=auto"},
		},
		// Set explicitly, they override GOPRIVATE, so they get the pattern too; unset, they follow it.
		"GONOPROXY and GONOSUMDB": {
			env:  []string{"GONOPROXY=example.com/*", "GONOSUMDB=other.com/*", "GOFLAGS=-mod=mod"},
			want: []string{"GOFLAGS=-mod=mod", "GOPRIVATE=" + org, "GONOPROXY=example.com/*," + org, "GONOSUMDB=other.com/*," + org, "GOTOOLCHAIN=auto"},
		},
		// actions/setup-go's local becomes auto, once, whatever its place.
		"setup-go's GOTOOLCHAIN": {
			env:  []string{"GOTOOLCHAIN=local", "PATH=/bin", "GOTOOLCHAIN=local"},
			want: []string{"PATH=/bin", "GOPRIVATE=" + org, "GOTOOLCHAIN=auto"},
		},
	} {
		if got := commandEnv(tc.env, "compliance-framework"); !slices.Equal(got, tc.want) {
			t.Errorf("%s: commandEnv = %q, want %q", name, got, tc.want)
		}
	}
}

// TestGoToolchain: go may always switch to a newer toolchain, at least the one asked for.
func TestGoToolchain(t *testing.T) {
	for in, want := range map[string]string{
		"": "auto", "local": "auto", "auto": "auto", "local+auto": "local+auto", "path": "path",
		"local+path": "local+path", "go1.26.1": "go1.26.1+auto", "go1.26.1+auto": "go1.26.1+auto", "go1.26.1+path": "go1.26.1+path",
	} {
		if got := goToolchain(in); got != want {
			t.Errorf("goToolchain(%q) = %q, want %q", in, got, want)
		}
	}
}

// fakeGo puts a go on PATH that logs its arguments and the environment it got to the returned
// file, and changes nothing.
func fakeGo(t *testing.T) (log string) { return fakeGoRunning(t, "") }

// fakeGoRunning is fakeGo that also runs the shell command then in the repo after logging.
func fakeGoRunning(t *testing.T, then string) (log string) {
	bin := t.TempDir()
	log = filepath.Join(t.TempDir(), "go.log")
	script := "#!/bin/sh\nprintf '%s|GOPRIVATE=%s|GONOSUMDB=%s|GOTOOLCHAIN=%s|GH_TOKEN=%s\\n' \"$*\" \"$GOPRIVATE\" \"$GONOSUMDB\" \"$GOTOOLCHAIN\" \"$GH_TOKEN\" >> " + log + "\n" + then + "\n"
	if err := os.WriteFile(filepath.Join(bin, "go"), []byte(script), 0o755); err != nil {
		t.Fatal(err)
	}
	t.Setenv("PATH", bin+string(os.PathListSeparator)+os.Getenv("PATH"))
	return log
}

// goModRepo commits a go.mod requiring the org module mock-api to mock-agent's clone and returns
// the args of a train dry run of mock-agent with mock-api v0.1.0.
func goModRepo(t *testing.T, root string) []string {
	addGoMod(t, root, "mock-agent")
	return []string{"--repo", "mock-agent", "--manifest", filepath.Join(root, "repos.yaml"), "--mode", "train",
		"--set", "mock-api=0.1.0", "--pr", "--dry-run", "--clones", filepath.Join(root, "clones")}
}

// addGoMod commits a go.mod requiring mock-api v0.0.9 to repo's clone.
func addGoMod(t *testing.T, root, repo string) {
	dir := filepath.Join(root, "clones", repo)
	mod := "module github.com/compliance-framework/mock-agent\n\ngo 1.26.1\n\nrequire github.com/compliance-framework/mock-api v0.0.9\n"
	if err := os.WriteFile(filepath.Join(dir, "go.mod"), []byte(mod), 0o644); err != nil {
		t.Fatal(err)
	}
	git(t, dir, "add", "-A")
	git(t, dir, "commit", "--quiet", "-m", "go.mod")
}

// TestGoFetchesOrgModulesDirectly: go runs with the org's modules in GOPRIVATE (kept: one already
// set), may switch toolchains, and runs without the token.
func TestGoFetchesOrgModulesDirectly(t *testing.T) {
	root, e, gh, out := setup(t)
	log := fakeGo(t)
	t.Setenv("GOPRIVATE", "example.com/*")
	t.Setenv("GONOSUMDB", "")
	t.Setenv("GOTOOLCHAIN", "local") // as actions/setup-go sets it
	t.Setenv("GH_TOKEN", "secret")
	gh.commits = map[string]string{"mock-api@v0.1.0": "0123456789abcdef0123456789abcdef01234567"}
	if err := run(context.Background(), goModRepo(t, root), e); err != nil {
		t.Fatalf("%v\n%s", err, out)
	}
	got, err := os.ReadFile(log)
	if err != nil {
		t.Fatal(err)
	}
	const env = "|GOPRIVATE=example.com/*,github.com/compliance-framework/*|GONOSUMDB=|GOTOOLCHAIN=auto|GH_TOKEN=\n"
	if want := "get github.com/compliance-framework/mock-api@v0.1.0" + env + "mod tidy" + env; string(got) != want {
		t.Errorf("go ran:\n%s\nwant:\n%s", got, want)
	}
}

// fakeRegistry serves the golang images' digests (name:tag -> digest) and GOLANG_VERSIONs
// (name:tag or name@digest -> version); err fails every read.
type fakeRegistry struct {
	digests, versions map[string]string
	err               error
}

func (f fakeRegistry) Digest(_ context.Context, ref string) (string, error) {
	if d, ok := f.digests[ref]; ok && f.err == nil {
		return d, nil
	}
	return "", cmp.Or(f.err, fmt.Errorf("%s: manifest unknown", ref))
}

func (f fakeRegistry) GoVersion(_ context.Context, ref string) (string, error) {
	if v, ok := f.versions[ref]; ok && f.err == nil {
		return v, nil
	}
	return "", cmp.Or(f.err, fmt.Errorf("%s: manifest unknown", ref))
}

// golangImageRepo gives mock-agent a go.mod requiring mock-api v0.0.9 at go 1.26.1 with toolchain
// go1.26.2, whose go get of v0.1.0 raises the go line to 1.26.3 and drops the toolchain line (as
// go does), and Dockerfiles with a pinned golang:1.26.1 builder and a golang:1.26 one pinned to a
// 1.26.1 build. It returns the args of a sync of mock-agent.
func golangImageRepo(t *testing.T, root string, gh *fakeGH, flags ...string) []string {
	fakeGoRunning(t, `[ "$1" = get ] && sed -i -e 's/^go 1.26.1$/go 1.26.3/' -e '/^toolchain /d' -e 's/mock-api v0.0.9/mock-api v0.1.0/' go.mod || true`)
	gh.commits = map[string]string{"mock-api@v0.1.0": "0123456789abcdef0123456789abcdef01234567"}
	gh.failFor = bump.DepGo // the golang images are no repo: sync mode must never look up a release
	dir := filepath.Join(root, "clones", "mock-agent")
	files := map[string]string{
		"Dockerfile":    "FROM golang:1.26.1@" + oldGolang + " AS builder\nFROM gcr.io/distroless/base-debian12\n",
		"Dockerfile-ci": "FROM golang:1.26@" + oldGolang + " AS builder\n",
	}
	for f, content := range files {
		if err := os.WriteFile(filepath.Join(dir, f), []byte(content), 0o644); err != nil {
			t.Fatal(err)
		}
	}
	mod := "module github.com/compliance-framework/mock-agent\n\ngo 1.26.1\n\ntoolchain go1.26.2\n\nrequire github.com/compliance-framework/mock-api v0.0.9\n"
	if err := os.WriteFile(filepath.Join(dir, "go.mod"), []byte(mod), 0o644); err != nil {
		t.Fatal(err)
	}
	git(t, dir, "add", "-A")
	git(t, dir, "commit", "--quiet", "-m", "go.mod")
	return append([]string{"sync", "--repos", "mock-agent", "--manifest", filepath.Join(root, "repos.yaml"),
		"--clones", filepath.Join(root, "clones")}, flags...)
}

const (
	oldGolang = "sha256:" + "aaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaa" // a 1.26.1 build
	newGolang = "sha256:" + "bbbbbbbbbbbbbbbbbbbbbbbbbbbbbbbbbbbbbbbbbbbbbbbbbbbbbbbbbbbbbbbb" // golang:1.26.3
	curGolang = "sha256:" + "cccccccccccccccccccccccccccccccccccccccccccccccccccccccccccccccc" // golang:1.26 today
)

var golangRegistry = fakeRegistry{
	digests:  map[string]string{"golang:1.26.10": newGolang, "golang:1.26.3": newGolang, "golang:1.26": curGolang},
	versions: map[string]string{"golang@" + oldGolang: "1.26.1", "golang@" + curGolang: "1.26.10"},
}

// goReleases is a bump.GoReleases of the stable releases given.
func goReleases(vs ...string) bump.GoReleases {
	return func(context.Context) ([]string, error) { return vs, nil }
}

// TestGolangImagesFollowGoLine: when go get raises the go line (mock-api needs go 1.26.3) and drops
// the toolchain line, ccf-bump puts it back at the newest Go release (go1.26.10 here), and the
// Dockerfiles' golang builders follow it: the release to 1.26.10 with its digest, the floating
// tag pinned to an old build to the tag's current digest. The PR lists them, and is auto-merged.
func TestGolangImagesFollowGoLine(t *testing.T) {
	root, e, gh, out := setup(t)
	e.registry, e.goReleases = golangRegistry, goReleases("go1.26.10", "go1.26.3", "go1.26.2", "go1.25.12")
	if err := run(context.Background(), golangImageRepo(t, root, gh, "--pr", "--dry-run"), e); err != nil {
		t.Fatalf("%v\n%s", err, out)
	}
	for _, s := range []string{
		"bump      go toolchain go1.26.2 -> go1.26.10 (go.mod toolchain)",
		"bump      golang       1.26.1@" + oldGolang + " -> 1.26.10@" + newGolang + " (Dockerfile golang)",
		"bump      golang       1.26@" + oldGolang + " -> 1.26@" + curGolang + " (Dockerfile-ci golang)",
		"+toolchain go1.26.10",
		"-FROM golang:1.26.1@" + oldGolang + " AS builder",
		"+FROM golang:1.26.10@" + newGolang + " AS builder",
		"+FROM golang:1.26@" + curGolang + " AS builder",
		`open "fix(deps): bump go toolchain to go1.26.10, golang to 1.26, golang to 1.26.10, mock-api to v0.1.0"`,
		"| [go toolchain](https://go.dev/doc/devel/release) | `go1.26.2` | `go1.26.10` | `go.mod` toolchain |",
		"| [golang](https://go.dev/doc/devel/release) | `1.26.1@" + oldGolang + "` | `1.26.10@" + newGolang + "` | `Dockerfile` golang |",
		"would add label ccf-bump:automerge",
	} {
		if !strings.Contains(out.String(), s) {
			t.Errorf("output lacks %q:\n%s", s, out)
		}
	}
	if strings.Contains(out.String(), "::warning::") {
		t.Errorf("unexpected warning:\n%s", out)
	}
}

// TestToolchainLineLost: when the new go line is the newest Go release, no toolchain line above it
// can be put back: the PR goes without it and needs a human, saying why.
func TestToolchainLineLost(t *testing.T) {
	root, e, gh, out := setup(t)
	e.registry, e.goReleases = golangRegistry, goReleases("go1.26.3", "go1.26.2")
	if err := run(context.Background(), golangImageRepo(t, root, gh, "--pr", "--dry-run"), e); err != nil {
		t.Fatalf("%v\n%s", err, out)
	}
	for _, s := range []string{
		"-toolchain go1.26.2",
		"hold      " + bump.ToolchainDropped,
		"- " + bump.ToolchainDropped + ".",
		"CI's toolchain line check fails this PR until a newer Go is released", // it can't merge as it is
		"would add label needs-human",
		"+FROM golang:1.26.3@" + newGolang + " AS builder", // the images follow the go line
	} {
		if !strings.Contains(out.String(), s) {
			t.Errorf("output lacks %q:\n%s", s, out)
		}
	}
}

// TestGoDevDown: go.dev's release list failing fails the live bump of a repo whose toolchain line
// go get dropped; a dry run only warns, and the images then follow the go line alone.
func TestGoDevDown(t *testing.T) {
	down := func(context.Context) ([]string, error) { return nil, errors.New("503 Service Unavailable") }
	t.Run("live", func(t *testing.T) {
		root, e, gh, out := setup(t)
		e.registry, e.goReleases = golangRegistry, down
		if err := run(context.Background(), golangImageRepo(t, root, gh), e); err == nil || !strings.Contains(out.String(), "503 Service Unavailable") {
			t.Errorf("err = %v, want the repo failed on go.dev:\n%s", err, out)
		}
	})
	t.Run("dry run", func(t *testing.T) {
		root, e, gh, out := setup(t)
		e.registry, e.goReleases = golangRegistry, down
		if err := run(context.Background(), golangImageRepo(t, root, gh, "--pr", "--dry-run"), e); err != nil {
			t.Fatalf("%v\n%s", err, out)
		}
		for _, s := range []string{
			"::warning::ccf-bump: mock-agent: dry run: toolchain line not kept: registry: the list of Go releases: 503 Service Unavailable",
			"+FROM golang:1.26.3@" + newGolang + " AS builder",
		} {
			if !strings.Contains(out.String(), s) {
				t.Errorf("output lacks %q:\n%s", s, out)
			}
		}
	})
}

// TestGolangImagesRegistryDown: a registry failure fails the repo's live bump, but a dry run (the
// train plans every hour) only warns and plans the rest; the Dockerfiles are left as they were.
func TestGolangImagesRegistryDown(t *testing.T) {
	down := fakeRegistry{err: errors.New("429 Too Many Requests")}
	t.Run("live", func(t *testing.T) {
		root, e, gh, out := setup(t)
		e.registry, e.goReleases = down, goReleases("go1.26.10")
		err := run(context.Background(), golangImageRepo(t, root, gh), e)
		if err == nil || !strings.Contains(out.String(), "429 Too Many Requests") {
			t.Errorf("err = %v, want the repo failed on the registry:\n%s", err, out)
		}
	})
	t.Run("dry run", func(t *testing.T) {
		root, e, gh, out := setup(t)
		e.registry, e.goReleases = down, goReleases("go1.26.10")
		if err := run(context.Background(), golangImageRepo(t, root, gh, "--pr", "--dry-run"), e); err != nil {
			t.Fatalf("%v\n%s", err, out)
		}
		for _, s := range []string{
			"::warning::ccf-bump: mock-agent: dry run: golang images not planned: Dockerfile golang:1.26.1@" + oldGolang + ": registry: digest of golang:1.26.10: 429 Too Many Requests",
			`open "fix(deps): bump go toolchain to go1.26.10, mock-api to v0.1.0"`,
		} {
			if !strings.Contains(out.String(), s) {
				t.Errorf("output lacks %q:\n%s", s, out)
			}
		}
		if strings.Contains(out.String(), "FROM golang") {
			t.Errorf("a Dockerfile changed:\n%s", out)
		}
	})
}

// TestDryRunUntaggedVersion: a dry run doesn't run go get for a version that isn't tagged yet (the
// train plans versions before they are released); it prints the plan and fails the repo.
func TestDryRunUntaggedVersion(t *testing.T) {
	root, e, _, out := setup(t)
	log := fakeGo(t)
	err := run(context.Background(), goModRepo(t, root), e)
	if err == nil || !strings.Contains(err.Error(), "dry run: tag v0.1.0 of mock-api not found (not tagged yet?), so go get was not run") {
		t.Errorf("err = %v", err)
	}
	if !strings.Contains(out.String(), "bump      mock-api     v0.0.9 -> v0.1.0") {
		t.Errorf("output lacks the plan:\n%s", out)
	}
	if got, err := os.ReadFile(log); err == nil {
		t.Errorf("go ran:\n%s", got)
	}
}

// TestDryRunTagReadOnce: a dry run over several repos reads each Go module target's tag once.
func TestDryRunTagReadOnce(t *testing.T) {
	root, e, gh, out := setup(t)
	log := fakeGo(t)
	addGoMod(t, root, "mock-agent")
	addGoMod(t, root, "mock-plugin-1")
	gh.commits = map[string]string{"mock-api@v0.1.0": "0123456789abcdef0123456789abcdef01234567"}
	args := []string{"sync", "--repos", "mock-agent,mock-plugin-1", "--manifest", filepath.Join(root, "repos.yaml"),
		"--dry-run", "--clones", filepath.Join(root, "clones")}
	if err := run(context.Background(), args, e); err != nil {
		t.Fatalf("%v\n%s", err, out)
	}
	if !slices.Equal(gh.tagReads, []string{"mock-api@v0.1.0"}) {
		t.Errorf("tags read: %q, want mock-api@v0.1.0 once", gh.tagReads)
	}
	if got, err := os.ReadFile(log); err != nil || strings.Count(string(got), "get github.com/compliance-framework/mock-api@v0.1.0") != 2 {
		t.Errorf("go get should run once per repo; go ran (%v):\n%s", err, got)
	}
}

func TestLabels(t *testing.T) {
	automerge := []bump.PRLabel{{Name: bump.AutomergeLabel}}
	for name, tc := range map[string]struct {
		repo  string
		open  *bump.PR // the PR an earlier run opened on today's branch
		fake  func(*fakeGH)
		calls []string
		out   string
	}{
		"eligible": {
			repo: "mock-plugin-1", calls: []string{"label mock-plugin-1#1 ccf-bump:automerge"}, out: "  label: ccf-bump:automerge\n",
		},
		"label fails": {
			repo: "mock-plugin-1", fake: func(f *fakeGH) { f.labelErr = fmt.Errorf("403 Forbidden") },
			calls: []string{"label mock-plugin-1#1 ccf-bump:automerge", "label mock-plugin-1#1 needs-human"},
			out:   "::warning::ccf-bump: mock-plugin-1#1: label needs-human: 403 Forbidden",
		},
		"major": {
			repo: "mock-agent-action", calls: []string{"label mock-agent-action#1 needs-human"}, out: "auto-merge: off",
		},
		"major, earlier run eligible": {
			repo: "mock-agent-action", open: &bump.PR{Number: 7, Labels: automerge},
			calls: []string{"unlabel mock-agent-action#7 ccf-bump:automerge", "label mock-agent-action#7 needs-human"},
		},
		"GitHub auto-merge from an older run": {
			repo: "mock-plugin-1", open: &bump.PR{Number: 7, NodeID: "PR_7", AutoMerge: map[string]any{}},
			calls: []string{"disable-automerge PR_7", "label mock-plugin-1#7 ccf-bump:automerge"}, out: "GitHub auto-merge: disabled",
		},
		"disabling GitHub auto-merge fails": {
			repo: "mock-plugin-1", open: &bump.PR{Number: 7, NodeID: "PR_7", AutoMerge: map[string]any{}},
			fake:  func(f *fakeGH) { f.autoErr = fmt.Errorf("disable auto-merge: nope") },
			calls: []string{"disable-automerge PR_7", "label mock-plugin-1#7 ccf-bump:automerge"},
			out:   "::warning::ccf-bump: mock-plugin-1#7: disable auto-merge: nope",
		},
	} {
		t.Run(name, func(t *testing.T) {
			root, e, gh, out := setup(t)
			if tc.open != nil {
				gh.open[tc.repo+" ccf-bump/sync-2026-10-08"] = tc.open
			}
			if tc.fake != nil {
				tc.fake(gh)
			}
			args := []string{"sync", "--repos", tc.repo, "--manifest", filepath.Join(root, "repos.yaml"), "--pr"}
			if err := run(context.Background(), args, e); err != nil {
				t.Fatalf("%v\n%s", err, out)
			}
			if got := gh.calls[1:]; !slices.Equal(got, tc.calls) { // [0] is the create or update
				t.Errorf("calls %q, want %q", got, tc.calls)
			}
			if !strings.Contains(out.String(), tc.out) {
				t.Errorf("output lacks %q:\n%s", tc.out, out)
			}
		})
	}
}

// TestHelmAppMinor: in a helm repo an app version moved by a minor or more needs a human; a patch
// is auto-merged. The helm fixture pins api 0.17.1 (image tag and appVersion) and ui 2.10.1.
func TestHelmAppMinor(t *testing.T) {
	const manifest = testManifest + "  - {name: mock-helm-charts, kind: helm, release: true}\n"
	automerge := []bump.PRLabel{{Name: bump.AutomergeLabel}}
	held := "auto-merge: off (" + bump.HelmAppReason + ")"
	for name, tc := range map[string]struct {
		set   string
		open  *bump.PR // the PR an earlier run opened on today's branch
		calls []string
		out   string
	}{
		"0.x minor":  {set: "api=0.18.0", calls: []string{"label mock-helm-charts#1 needs-human"}, out: held},
		"0.x patch":  {set: "api=0.17.2", calls: []string{"label mock-helm-charts#1 ccf-bump:automerge"}, out: "label: ccf-bump:automerge"},
		"1.x+ minor": {set: "ui=2.11.0", calls: []string{"label mock-helm-charts#1 needs-human"}, out: held},
		"1.x+ patch": {set: "ui=2.10.2", calls: []string{"label mock-helm-charts#1 ccf-bump:automerge"}, out: "label: ccf-bump:automerge"},
		"major":      {set: "ui=3.0.0", calls: []string{"label mock-helm-charts#1 needs-human"}, out: held},
		"minor, earlier run patch": {set: "api=0.18.0", open: &bump.PR{Number: 7, Labels: automerge},
			calls: []string{"unlabel mock-helm-charts#7 ccf-bump:automerge", "label mock-helm-charts#7 needs-human"}, out: held},
	} {
		t.Run(name, func(t *testing.T) {
			root, e, gh, out := setup(t)
			m := filepath.Join(root, "helm.yaml")
			if err := os.WriteFile(m, []byte(manifest), 0o644); err != nil {
				t.Fatal(err)
			}
			if tc.open != nil {
				gh.open["mock-helm-charts ccf-bump/train-2026-10-08"] = tc.open
			}
			args := []string{"--repo", "mock-helm-charts", "--mode", "train", "--set", tc.set, "--manifest", m, "--pr"}
			if err := run(context.Background(), args, e); err != nil {
				t.Fatalf("%v\n%s", err, out)
			}
			if got := gh.calls[1:]; !slices.Equal(got, tc.calls) { // [0] is the create or update
				t.Errorf("calls %q, want %q\n%s", got, tc.calls, out)
			}
			if !strings.Contains(out.String(), tc.out) {
				t.Errorf("output lacks %q:\n%s", tc.out, out)
			}
			if strings.Contains(tc.calls[len(tc.calls)-1], "needs-human") == strings.Contains(out.String(), "label: ccf-bump:automerge") {
				t.Errorf("held PR labelled ccf-bump:automerge, or an eligible one not:\n%s", out)
			}

			// The PR body says why too.
			out.Reset()
			if err := run(context.Background(), append(args, "--dry-run"), e); err != nil {
				t.Fatalf("dry run: %v\n%s", err, out)
			}
			body := "Not auto-merged, a human merges this PR:\n    \n    - " + bump.HelmAppReason + ".\n"
			if got := strings.Contains(out.String(), body); got != (tc.out == held) {
				t.Errorf("dry run body has the reason: %v, want %v:\n%s", got, tc.out == held, out)
			}
			if got := strings.Contains(out.String(), "dry run: "+held); got != (tc.out == held) {
				t.Errorf("dry run says auto-merge is off: %v, want %v:\n%s", got, tc.out == held, out)
			}
		})
	}
}

func TestNeedsHumanDryRun(t *testing.T) {
	root, e, gh, out := setup(t)
	args := []string{"--repo", "mock-agent-action", "--manifest", filepath.Join(root, "repos.yaml"), "--pr", "--dry-run"}
	if err := run(context.Background(), args, e); err != nil {
		t.Fatalf("%v\n%s", err, out)
	}
	if len(gh.calls) != 0 {
		t.Errorf("dry run called the API: %q", gh.calls)
	}
	if s := "dry run: would add label needs-human"; !strings.Contains(out.String(), s) {
		t.Errorf("output lacks %q:\n%s", s, out)
	}
}

func TestPRTitleType(t *testing.T) {
	const sha = "89abcdef0123456789abcdef0123456789abcdef"
	wf := func(file string) bump.Change {
		return bump.Change{Ref: bump.Ref{Dep: bump.DepWorkflows, File: file, Current: "main"}, To: bump.WorkflowsPin(sha, "v1.1.0")}
	}
	gomod := bump.Change{Ref: bump.Ref{Dep: "mock-api", File: "go.mod", Current: "v0.1.0"}, To: "v0.2.0"}
	for name, tc := range map[string]struct {
		changes []bump.Change
		want    string
	}{
		"only workflow pins":    {[]bump.Change{wf(".github/workflows/ci.yml"), wf(".github/workflows/release.yml")}, "ci(deps): bump workflows to v1.1.0"},
		"a runtime dep too":     {[]bump.Change{wf(".github/workflows/ci.yml"), gomod}, "fix(deps): bump mock-api to v0.2.0, workflows to v1.1.0"},
		"only a runtime dep":    {[]bump.Change{gomod}, "fix(deps): bump mock-api to v0.2.0"},
		"OPA counts as runtime": {[]bump.Change{{Ref: bump.Ref{Dep: bump.DepOPA, File: ".github/workflows/release.yml"}, To: "v1.15.0"}, wf("x")}, "fix(deps): bump opa to v1.15.0, workflows to v1.1.0"},
	} {
		if title, _ := prText(options{owner: "compliance-framework", mode: "sync"}, bump.Plan{Changes: tc.changes}, nil); title != tc.want {
			t.Errorf("%s: title %q, want %q", name, title, tc.want)
		}
	}
}
