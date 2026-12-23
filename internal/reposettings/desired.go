// Package reposettings compares a repo's merge settings, security settings, Actions settings and
// rulesets with the state every CCF repo should have (a private one, the part of it that applies:
// Desired.ForPrivate), prints the difference and, when asked, writes the desired state.
// cmd/repo-settings and the repo-settings workflow drive it.
package reposettings

import (
	"errors"
	"slices"
	"strings"
)

// Ruleset names this tool owns. Rulesets with other names are left alone.
const (
	RequiredRuleset    = "ccf-required"
	ReviewRuleset      = "ccf-review"
	ReleaseTagsRuleset = "ccf-release-tags"
)

// ReleaseTagPatterns match the release tags release-please creates as ccf-release-bot: vX.Y.Z and
// <component>-vX.Y.Z, with or without a prerelease suffix (fnmatch: * also matches "1-rc1"). A
// floating major tag (v1), which release-action.yml moves with GITHUB_TOKEN, doesn't match.
var ReleaseTagPatterns = []string{"v*.*.*", "*-v*.*.*"}

// ForkPRApprovalAll requires a maintainer's approval before the workflows of any outside
// contributor's fork PR run, not only a first-time contributor's.
const ForkPRApprovalAll = "all_external_contributors"

// ReleaseEnvironment holds the secrets that mint ccf-release-bot tokens. The jobs that mint one
// (release-please, cut-prerelease, release-finished and this repo's scheduled tools) name it, so
// only code on the default branch or a release tag (ccf-release-tags: created by the bot only)
// can read them; a workflow on any other branch or PR is refused before it starts.
const ReleaseEnvironment = "release"

// ReleaseBotSecrets are the release environment's secrets. Their values are the repo-settings
// job's (the workflows repo's repo-admin environment), passed to Run in Options.Secrets.
var ReleaseBotSecrets = []string{"RELEASE_BOT_APP_ID", "RELEASE_BOT_PRIVATE_KEY"}

// DefaultBranchPattern in Environment.Branches stands for the repo's default branch.
const DefaultBranchPattern = "~DEFAULT_BRANCH"

// DefaultRequiredCheck is the check context the `required` job of a caller's `ci` job reports.
const DefaultRequiredCheck = "ci / required"

// GitHubActionsAppID is the app that reports Actions check runs; pinning the required check to it
// stops a commit status from another source satisfying the check.
const GitHubActionsAppID = 15368

// MergeSettings are the repository fields this tool manages (PATCH /repos/{owner}/{repo}).
type MergeSettings struct {
	AllowSquashMerge         bool   `json:"allow_squash_merge"`
	AllowMergeCommit         bool   `json:"allow_merge_commit"`
	AllowRebaseMerge         bool   `json:"allow_rebase_merge"`
	SquashMergeCommitTitle   string `json:"squash_merge_commit_title"`
	SquashMergeCommitMessage string `json:"squash_merge_commit_message"`
	AllowAutoMerge           *bool  `json:"allow_auto_merge,omitempty"` // nil: not managed (ForPrivate)
	DeleteBranchOnMerge      bool   `json:"delete_branch_on_merge"`
}

// CurrentMergeSettings are MergeSettings as GET /repos/{owner}/{repo} returns them. A nil field is
// one the response left out (or sent as null): GitHub omits the merge settings for a token with
// Administration read only, so nil means unknown, not false or "". The omitempty tags keep unknown
// fields out of toMap.
type CurrentMergeSettings struct {
	AllowSquashMerge         *bool   `json:"allow_squash_merge,omitempty"`
	AllowMergeCommit         *bool   `json:"allow_merge_commit,omitempty"`
	AllowRebaseMerge         *bool   `json:"allow_rebase_merge,omitempty"`
	SquashMergeCommitTitle   *string `json:"squash_merge_commit_title,omitempty"`
	SquashMergeCommitMessage *string `json:"squash_merge_commit_message,omitempty"`
	AllowAutoMerge           *bool   `json:"allow_auto_merge,omitempty"`
	DeleteBranchOnMerge      *bool   `json:"delete_branch_on_merge,omitempty"`
}

// Ruleset is the part of a repository ruleset this tool manages. Decoding drops the read-only
// fields GitHub adds (id, source, links, ...).
type Ruleset struct {
	Name         string        `json:"name"`
	Target       string        `json:"target"`
	Enforcement  string        `json:"enforcement"`
	Conditions   Conditions    `json:"conditions"`
	BypassActors []BypassActor `json:"bypass_actors"`
	Rules        []Rule        `json:"rules"`
}

// CurrentRuleset is a Ruleset as GET /repos/{owner}/{repo}/rulesets/{id} returns it. GitHub leaves
// bypass_actors out for a token that can't edit the ruleset (Administration read), so a nil
// BypassActors (absent or null) means unknown, while a pointer to an empty slice means none. This
// field shadows the embedded Ruleset.BypassActors, which stays nil.
type CurrentRuleset struct {
	Ruleset
	BypassActors *[]BypassActor `json:"bypass_actors"`
}

// known returns the ruleset with its bypass actors, and whether they were readable.
func (c CurrentRuleset) known() (Ruleset, bool) {
	r := c.Ruleset
	if c.BypassActors == nil {
		return r, false
	}
	r.BypassActors = *c.BypassActors
	return r, true
}

// Conditions select the refs a ruleset applies to.
type Conditions struct {
	RefName RefName `json:"ref_name"`
}

// RefName lists ref patterns to include and exclude.
type RefName struct {
	Include []string `json:"include"`
	Exclude []string `json:"exclude"`
}

// BypassActor may bypass a ruleset.
type BypassActor struct {
	ActorID    int64  `json:"actor_id"`
	ActorType  string `json:"actor_type"`
	BypassMode string `json:"bypass_mode"`
}

// Rule is one ruleset rule; Parameters is nil for rules that take none.
type Rule struct {
	Type       string         `json:"type"`
	Parameters map[string]any `json:"parameters,omitempty"`
}

// Config holds the inputs of the desired state.
type Config struct {
	// RequiredCheck is the status check context ccf-required requires.
	RequiredCheck string
	// RequiredCheckAppID pins the check to the app that reports it; 0 accepts any source.
	RequiredCheckAppID int64
	// BypassAppID is the ccf-release-bot app's ID, the only actor that bypasses ccf-review.
	BypassAppID int64
	// RotateSecrets rewrites every environment secret (Environment.RotateSecrets).
	RotateSecrets bool
}

// WorkflowPermissions are a repo's GITHUB_TOKEN defaults (GET/PUT
// /repos/{owner}/{repo}/actions/permissions/workflow).
type WorkflowPermissions struct {
	// DefaultWorkflowPermissions ("read" or "write") is not managed: workflows that don't declare
	// their permissions rely on it. A write sends the current value back.
	DefaultWorkflowPermissions string `json:"default_workflow_permissions,omitempty"`
	// CanApprovePullRequestReviews lets GITHUB_TOKEN approve PRs, which would let one person get a
	// PR of theirs approved by a workflow of theirs and satisfy ccf-review.
	CanApprovePullRequestReviews bool `json:"can_approve_pull_request_reviews"`
}

// ActionsSettings are the Actions settings this tool manages.
type ActionsSettings struct {
	CanApprovePullRequestReviews bool
	// ForkPRApproval is the fork PR contributor approval policy (ForkPRApprovalAll).
	ForkPRApproval string
}

// Environment is a deployment environment this tool manages: which refs may use it and which
// secrets it holds. Its other protection rules (reviewers, wait timer) are not managed.
type Environment struct {
	Name string
	// Branches and Tags are the only refs whose jobs may use it (fnmatch patterns, as GitHub's
	// deployment branch and tag policies); DefaultBranchPattern is the repo's default branch.
	Branches, Tags []string
	// Secrets must exist in it; missing ones are written from Options.Secrets.
	Secrets []string
	// RotateSecrets writes every secret, not only the missing ones (after a key rotation).
	RotateSecrets bool
}

// DeploymentPolicy is a deployment branch or tag policy of an environment.
type DeploymentPolicy struct {
	ID   int64  `json:"id,omitempty"`
	Name string `json:"name"`
	Type string `json:"type"` // "branch" or "tag"
}

func (p DeploymentPolicy) String() string { return p.Type + ":" + p.Name }

// Desired is the state every repo should have.
type Desired struct {
	Merge               MergeSettings
	VulnerabilityAlerts bool
	SecurityUpdates     *bool // nil: not managed (ForPrivate)
	Actions             ActionsSettings
	Rulesets            []Ruleset
	Environments        []Environment
	// Private is the visibility of the repos this state is for; PlanRepo fails for a repo whose
	// visibility on GitHub is the other one.
	Private bool
	// Skipped says, one line per group, which settings this state leaves alone and why.
	Skipped []string
}

// ForPrivate is d for a private repo: without the settings GitHub Free (the organisation's plan)
// doesn't offer one, the release environment (without rulesets, nothing would stop a person with
// write access running code with its secrets) and the Dependabot security updates, which Renovate
// doesn't replace there. Neither the rulesets nor the environments are read or written.
func (d Desired) ForPrivate() Desired {
	d.Private = true
	d.Merge.AllowAutoMerge = nil
	d.SecurityUpdates = nil
	d.Actions.ForkPRApproval = ""
	d.Rulesets, d.Environments = nil, nil
	d.Skipped = []string{
		"repo.allow_auto_merge: not available to a private repo on GitHub Free; skipped",
		"security.dependabot_security_updates: Renovate doesn't cover a private repo; left as it is",
		"actions.fork_pr_approval: the repo has no such setting (private); skipped",
		"environments: a private repo never gets the release bot's secrets; skipped",
		"rulesets: not available to a private repo on GitHub Free; skipped",
	}
	return d
}

// DesiredState builds the desired state from c.
func DesiredState(c Config) (Desired, error) {
	check := strings.TrimSpace(c.RequiredCheck)
	switch {
	case check == "":
		return Desired{}, errors.New("the required check context is empty")
	case c.BypassAppID <= 0:
		return Desired{}, errors.New("the ccf-release-bot app ID (the ccf-review bypass actor) is not set")
	case c.RequiredCheckAppID < 0:
		return Desired{}, errors.New("the required check app ID is negative")
	}
	statusCheck := map[string]any{"context": check}
	if c.RequiredCheckAppID > 0 {
		statusCheck["integration_id"] = c.RequiredCheckAppID
	}
	bot := []BypassActor{{ActorID: c.BypassAppID, ActorType: "Integration", BypassMode: "always"}}
	on, off := true, false
	tags := make([]string, len(ReleaseTagPatterns))
	for i, p := range ReleaseTagPatterns {
		tags[i] = "refs/tags/" + p
	}
	return Desired{
		Merge: MergeSettings{
			AllowSquashMerge:         true,
			SquashMergeCommitTitle:   "PR_TITLE",
			SquashMergeCommitMessage: "PR_BODY",
			AllowAutoMerge:           &on,
			DeleteBranchOnMerge:      true,
		},
		VulnerabilityAlerts: true,
		SecurityUpdates:     &off,
		Actions:             ActionsSettings{CanApprovePullRequestReviews: false, ForkPRApproval: ForkPRApprovalAll},
		Rulesets: []Ruleset{
			defaultBranchRuleset(RequiredRuleset, []BypassActor{},
				Rule{Type: "deletion"},
				Rule{Type: "non_fast_forward"},
				Rule{Type: "pull_request", Parameters: pullRequestParams(0, false)},
				Rule{Type: "required_status_checks", Parameters: map[string]any{
					"strict_required_status_checks_policy": false,
					"do_not_enforce_on_create":             false,
					"required_status_checks":               []any{statusCheck},
				}},
			),
			// "always" and "pull_request" bypass modes act the same here: ccf-required (no bypass)
			// already forbids pushing to the default branch without a PR. The approval must come
			// after the last push, from someone other than its pusher, so a reviewed PR can't be
			// changed before it merges.
			defaultBranchRuleset(ReviewRuleset, bot, Rule{Type: "pull_request", Parameters: pullRequestParams(1, true)}),
			// Only the release bot (release-please, cut-prerelease) creates, moves or deletes release
			// tags: the release workflows run from the tag with the release environment's secrets.
			{
				Name:         ReleaseTagsRuleset,
				Target:       "tag",
				Enforcement:  "active",
				Conditions:   Conditions{RefName: RefName{Include: tags, Exclude: []string{}}},
				BypassActors: bot,
				Rules:        []Rule{{Type: "creation"}, {Type: "update"}, {Type: "deletion"}},
			},
		},
		Environments: []Environment{{
			Name:          ReleaseEnvironment,
			Branches:      []string{DefaultBranchPattern},
			Tags:          slices.Clone(ReleaseTagPatterns),
			Secrets:       slices.Clone(ReleaseBotSecrets),
			RotateSecrets: c.RotateSecrets,
		}},
	}, nil
}

func defaultBranchRuleset(name string, bypass []BypassActor, rules ...Rule) Ruleset {
	return Ruleset{
		Name:         name,
		Target:       "branch",
		Enforcement:  "active",
		Conditions:   Conditions{RefName: RefName{Include: []string{"~DEFAULT_BRANCH"}, Exclude: []string{}}},
		BypassActors: bypass,
		Rules:        rules,
	}
}

// pullRequestParams are a pull_request rule's parameters. strict dismisses approvals on a new push
// and requires the last push to be approved by someone else. ccf-required, which nothing bypasses,
// isn't strict: the release bot merges its own PRs (it pushed last) under it.
func pullRequestParams(approvals int, strict bool) map[string]any {
	return map[string]any{
		"required_approving_review_count":   approvals,
		"dismiss_stale_reviews_on_push":     strict,
		"require_code_owner_review":         false,
		"require_last_push_approval":        strict,
		"required_review_thread_resolution": false,
		"allowed_merge_methods":             []any{"squash"},
	}
}

// managedParams lists, per rule type, the parameters compared with the desired state. Others that
// GitHub returns (newer or preview settings) are ignored; a write replaces the rule's parameters.
var managedParams = map[string][]string{
	"pull_request": {
		"required_approving_review_count", "dismiss_stale_reviews_on_push", "require_code_owner_review",
		"require_last_push_approval", "required_review_thread_resolution", "allowed_merge_methods",
	},
	"required_status_checks": {
		"strict_required_status_checks_policy", "do_not_enforce_on_create", "required_status_checks",
	},
	// GitHub may return update_allows_fetch_and_merge on an update rule; this tool sets none.
	"update": {},
}

func isManaged(ruleType, param string) bool {
	keys, ok := managedParams[ruleType]
	return !ok || slices.Contains(keys, param)
}
