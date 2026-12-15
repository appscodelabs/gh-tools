/*
Copyright AppsCode Inc.

Licensed under the Apache License, Version 2.0 (the "License");
you may not use this file except in compliance with the License.
You may obtain a copy of the License at

    http://www.apache.org/licenses/LICENSE-2.0

Unless required by applicable law or agreed to in writing, software
distributed under the License is distributed on an "AS IS" BASIS,
WITHOUT WARRANTIES OR CONDITIONS OF ANY KIND, either express or implied.
See the License for the specific language governing permissions and
limitations under the License.
*/

package cmds

import (
	"context"
	"encoding/json"
	"errors"
	"fmt"
	"log"
	"math"
	"math/rand/v2"
	"net/http"
	"slices"
	"sort"
	"strings"
	"time"

	"github.com/google/go-github/v93/github"
	"github.com/spf13/cobra"
	"gomodules.xyz/flags"
	"gomodules.xyz/pointer"
	"gomodules.xyz/sets"
)

const (
	teamReviewers   = "reviewers"
	teamFEReviewers = "fe-reviewers" // frontend
	teamBEReviewers = "be-reviewers" // backend
)

var (
	dryrun     = false
	freeOrgs   = map[string]bool{}
	shardIndex = -1
	shards     = -1
	fork       bool
	skipList   []string
)

func NewCmdProtect() *cobra.Command {
	cmd := &cobra.Command{
		Use:               "protect",
		Short:             "Protect master, release-*, kubernetes-*, and ac-* branches using rulesets across accessible repos",
		DisableAutoGenTag: true,
		PersistentPreRun: func(c *cobra.Command, args []string) {
			flags.PrintFlags(c.Flags())
		},
		Run: func(cmd *cobra.Command, args []string) {
			runProtect()
		},
	}
	cmd.Flags().BoolVar(&dryrun, "dryrun", dryrun, "If set to true, will not apply changes.")
	cmd.Flags().IntVar(&shards, "shards", shards, "Total number of shards")
	cmd.Flags().IntVar(&shardIndex, "shard-index", shardIndex, "Shard Index to be processed")
	cmd.Flags().BoolVar(&fork, "fork", fork, "If true, return forked repos")
	cmd.Flags().StringSliceVar(&skipList, "skip", skipList, "Skip owner/repository")
	return cmd
}

func runProtect() {
	ctx := context.Background()
	client := newGitHubClient(ctx)

	// Get the current user
	user, _, err := client.Users.Get(ctx, "")
	if err != nil {
		log.Fatal(err)
	}
	log.Println("user: ", user.GetLogin())

	//{
	//	p, _, err := client.Repositories.GetBranchProtection(ctx, "stashed", "apimachinery", "master")
	//	if err != nil {
	//		log.Fatal(err)
	//	}
	//	data, err := json.MarshalIndent(p, "", "  ")
	//	if err != nil {
	//		log.Fatal(err)
	//	}
	//	fmt.Println(string(data))
	//	os.Exit(1)
	//}

	// orgs handled by this shard; repos are filtered by owner so that shards
	// don't repeat each other's work.
	myOrgs := sets.NewString()
	sharded := shardIndex >= 0 && shards >= 1

	{
		opt := &github.ListOptions{PerPage: 100}
		orgs, err := ListOrgs(ctx, client, opt)
		if err != nil {
			log.Fatal(err)
		}

		// shard first (deterministic partition), then randomize the processing order
		orgs = ShardOrgs(orgs, shardIndex, shards)
		rand.Shuffle(len(orgs), func(i, j int) { orgs[i], orgs[j] = orgs[j], orgs[i] })
		log.Printf("Found %d orgs", len(orgs))

		for _, org := range orgs {
			fmt.Println(">>> " + org.GetLogin())
			myOrgs.Insert(org.GetLogin())
			// the org plan is fetched lazily (and cached) only for orgs with private repos
			r := org

			if r.GetLogin() == "appscode" {
				_, err = CreateTeamIfMissing(ctx, client, r.GetLogin(), teamBEReviewers)
				if err != nil {
					log.Fatal(err)
				}
				_, err = CreateTeamIfMissing(ctx, client, r.GetLogin(), teamFEReviewers)
				if err != nil {
					log.Fatal(err)
				}
			} else {
				_, err = CreateTeamIfMissing(ctx, client, r.GetLogin(), teamReviewers)
				if err != nil {
					log.Fatal(err)
				}
			}
		}
	}

	{
		opt := &github.RepositoryListByAuthenticatedUserOptions{
			Affiliation: "owner,organization_member",
			ListOptions: github.ListOptions{PerPage: 100},
		}
		repos, err := ListRepos(ctx, client, opt, fork)
		if err != nil {
			log.Fatal(err)
		}
		// Process repos in random order, so that when the run is cut short by rate
		// limits, different repos get handled first each time.
		rand.Shuffle(len(repos), func(i, j int) { repos[i], repos[j] = repos[j], repos[i] })
		skipRepos := sets.NewString(skipList...)
		log.Printf("Found %d repositories", len(repos))
		var failed []string
		defer func() {
			// a failure in one repo must not stop the others; report at the end
			if len(failed) > 0 {
				log.Fatalf("failed to protect %d repo(s):\n  %s", len(failed), strings.Join(failed, "\n  "))
			}
		}()
		for _, repo := range repos {
			if repo.GetOwner().GetType() == OwnerTypeUser {
				continue // don't protect personal repos
			}
			if sharded && !myOrgs.Has(repo.GetOwner().GetLogin()) {
				continue // handled by another shard
			}
			if repo.GetPermissions().GetAdmin() {
				supported, reason, err := repoSupportsProtection(ctx, client, repo)
				if err != nil {
					log.Fatalln(err)
				}
				if !supported {
					log.Printf("Skipping %s (%s)", repo.GetFullName(), reason)
					continue
				}

				// for appscode org, add repos by hand to team
				if repo.GetOwner().GetLogin() != "appscode" {
					if !teamHasRepo(ctx, client, repo.GetOwner().GetLogin(), teamReviewers, repo.GetName()) {
						err = TeamMaintainsRepo(ctx, client, repo.GetOwner().GetLogin(), teamReviewers, repo.GetName())
						if err != nil {
							log.Printf("ERROR %s: %v", repo.GetFullName(), err)
							failed = append(failed, repo.GetFullName()+": "+err.Error())
							continue
						}
					}
				}
				if skipRepos.Has(repo.GetFullName()) {
					continue
				}

				err = ProtectRepo(ctx, client, repo)
				if err != nil {
					log.Printf("ERROR %s: %v", repo.GetFullName(), err)
					failed = append(failed, repo.GetFullName()+": "+err.Error())
					continue
				}
				time.Sleep(10 * time.Millisecond)
			}
		}
	}
	/*
		{
			err := ProtectBranch(ctx, client, "yaxc", "test", "master")
			if err != nil {
				log.Fatal(err)
			}
		}
	*/
}

func ListOrgs(ctx context.Context, client *github.Client, opt *github.ListOptions) ([]*github.Organization, error) {
	var result []*github.Organization
	for {
		orgs, resp, err := client.Organizations.List(ctx, "", opt)
		if err != nil {
			if e, ok := err.(*github.ErrorResponse); ok && e.Response.StatusCode == http.StatusNotFound {
				log.Println(err)
				break
			}
			return nil, err
		}
		result = append(result, orgs...)
		if resp.NextPage == 0 {
			break
		}
		opt.Page = resp.NextPage
	}
	sort.Slice(result, func(i, j int) bool { return result[i].GetLogin() < result[j].GetLogin() })
	return result, nil
}

func ShardOrgs(in []*github.Organization, shardIndex, shards int) []*github.Organization {
	if shardIndex < 0 || shards < 1 {
		return in
	}
	sort.Slice(in, func(i, j int) bool {
		return in[i].GetLogin() < in[j].GetLogin()
	})
	itemsPerShard := int(math.Ceil(float64(len(in)) / float64(shards)))
	start := shardIndex * itemsPerShard
	end := min(start+itemsPerShard, len(in))
	return in[start:end]
}

func ListRepos(ctx context.Context, client *github.Client, opt *github.RepositoryListByAuthenticatedUserOptions, fork bool) ([]*github.Repository, error) {
	var result []*github.Repository
	for {
		repos, resp, err := client.Repositories.ListByAuthenticatedUser(ctx, opt)
		if err != nil {
			if e, ok := err.(*github.ErrorResponse); ok && e.Response.StatusCode == http.StatusNotFound {
				log.Println(err)
				break
			}
			return nil, err
		}

		for idx := range repos {
			if repos[idx].GetArchived() {
				continue
			}
			if repos[idx].GetFork() && !fork {
				continue
			}
			result = append(result, repos[idx])
		}
		if resp.NextPage == 0 {
			break
		}
		opt.Page = resp.NextPage
	}
	return result, nil
}

func ListOrgRepos(ctx context.Context, client *github.Client, org string, opt *github.RepositoryListByOrgOptions, fork bool) ([]*github.Repository, error) {
	var result []*github.Repository
	for {
		repos, resp, err := client.Repositories.ListByOrg(ctx, org, opt)
		if err != nil {
			if e, ok := err.(*github.ErrorResponse); ok && e.Response.StatusCode == http.StatusNotFound {
				log.Println(err)
				break
			}
			return nil, err
		}

		for idx := range repos {
			if repos[idx].GetArchived() {
				continue
			}
			if repos[idx].GetFork() && !fork {
				continue
			}
			result = append(result, repos[idx])
		}
		if resp.NextPage == 0 {
			break
		}
		opt.Page = resp.NextPage
	}
	return result, nil
}

func ListBranches(ctx context.Context, client *github.Client, repo *github.Repository) ([]*github.Branch, error) {
	opt := &github.BranchListOptions{
		ListOptions: github.ListOptions{
			PerPage: 100,
		},
	}

	var result []*github.Branch
	for {
		branch, resp, err := client.Repositories.ListBranches(ctx, repo.Owner.GetLogin(), repo.GetName(), opt)
		if err != nil {
			if e, ok := err.(*github.ErrorResponse); ok && e.Response.StatusCode == http.StatusNotFound {
				log.Println(err)
				break
			}
			return nil, err
		}

		result = append(result, branch...)
		if resp.NextPage == 0 {
			break
		}
		opt.Page = resp.NextPage
	}
	return result, nil
}

const (
	defaultRulesetName = "default"
	releaseRulesetName = "protected-branches" // release-*, kubernetes-*, ac-*

	// repositoryRoleAdminID is the id of the built-in "admin" repository role.
	repositoryRoleAdminID int64 = 5
)

var requiredStatusChecks = map[string][]string{
	"kubeform/gen-repo-refresher": {"DCO", "license/cla"},
	"kubeguard/guard":             {"DCO", "Build"},
}

// ProtectRepo ensures one ruleset for the default branch and one for release-*, kubernetes-*
// and ac-* branches, then removes the legacy branch protection rules for those branches.
func ProtectRepo(ctx context.Context, client *github.Client, repo *github.Repository) error {
	owner, name := repo.GetOwner().GetLogin(), repo.GetName()

	existing, err := listRepoRulesets(ctx, client, owner, name)
	if err != nil {
		if isFeatureUnavailable(err) {
			log.Printf("Skipping %s/%s (%v)", owner, name, err)
			return nil
		}
		return err
	}
	byName := make(map[string]*github.RepositoryRuleset, len(existing))
	for _, rs := range existing {
		byName[rs.Name] = rs
	}

	// remove rulesets created under previous names
	for _, old := range []string{"master", "release-branches"} {
		rs, ok := byName[old]
		if !ok {
			continue
		}
		fmt.Printf("[DELETE] %s/%s ruleset %q\n", owner, name, old)
		if dryrun {
			continue
		}
		if _, err := client.Repositories.DeleteRuleset(ctx, owner, name, rs.GetID()); err != nil {
			return err
		}
	}

	kodiakID, err := kodiakAppID(ctx, client, owner)
	if err != nil {
		return err
	}

	teamIDs, err := reviewerTeamIDs(ctx, client, owner, name)
	if err != nil {
		return err
	}

	for _, rs := range []struct {
		name         string
		refs         []string
		enforceAdmin bool
	}{
		{defaultRulesetName, []string{"~DEFAULT_BRANCH"}, enforceAdminsOnDefault(owner, name)},
		{releaseRulesetName, []string{"refs/heads/release-*", "refs/heads/kubernetes-*", "refs/heads/ac-*"}, false},
	} {
		if err := upsertRuleset(ctx, client, owner, name, byName[rs.name], buildRuleset(owner, name, rs.name, rs.refs, rs.enforceAdmin, kodiakID, teamIDs)); err != nil {
			return err
		}
	}

	return deleteLegacyBranchProtections(ctx, client, repo)
}

func enforceAdminsOnDefault(owner, repo string) bool {
	return !slices.Contains([]string{"docs", "website", "govanityurls"}, repo) &&
		!slices.Contains([]string{
			"appscode/blog",
			"appscode/hugo-product-theme",
			"appscode/static-assets",
			"appscodelabs/gh-tools",
			"opnpulse/alerts",
			"opnpulse/grafana-dashboards",
		}, fmt.Sprintf("%s/%s", owner, repo))
}

func requiredChecksFor(owner, repo string) []string {
	if predefined, ok := requiredStatusChecks[fmt.Sprintf("%s/%s", owner, repo)]; ok {
		return predefined
	}
	if strings.EqualFold(repo, "CHANGELOG") {
		return []string{"DCO"}
	}

	checks := []string{"Build", "DCO"}
	if repo == "installer" ||
		(owner == "stashed" && repo == "catalog") ||
		repo == "ui-wizards" ||
		owner == "voyagermesh" {
		checks = append(
			checks,
			"Kubernetes (v1.29.14)",
			"Kubernetes (v1.31.14)",
			"Kubernetes (v1.33.7)",
			"Kubernetes (v1.35.0)",
		)
	}
	return checks
}

func buildRuleset(owner, repo, name string, refs []string, enforceAdmin bool, kodiakID int64, teamIDs []int64) github.RepositoryRuleset {
	checks := make([]*github.RuleStatusCheck, 0)
	for _, c := range requiredChecksFor(owner, repo) {
		checks = append(checks, &github.RuleStatusCheck{Context: c})
	}

	rs := github.RepositoryRuleset{
		Name:        name,
		Target:      ptrTo(github.RulesetTargetBranch),
		Enforcement: github.RulesetEnforcementActive,
		Conditions: &github.RepositoryRulesetConditions{
			RefName: &github.RepositoryRulesetRefConditionParameters{
				Include: refs,
				Exclude: []string{},
			},
		},
		Rules: &github.RepositoryRulesetRules{
			Deletion:       &github.EmptyRuleParameters{},
			NonFastForward: &github.EmptyRuleParameters{},
			PullRequest: &github.PullRequestRuleParameters{
				// Avoid dismissing stale reviews, since delay in kodiak auto approval can fail release process.
				DismissStaleReviewsOnPush:    !strings.EqualFold(repo, "CHANGELOG"),
				RequiredApprovingReviewCount: 1,
			},
			RequiredStatusChecks: &github.RequiredStatusChecksRuleParameters{
				StrictRequiredStatusChecksPolicy: true,
				RequiredStatusChecks:             checks,
			},
		},
	}
	if !enforceAdmin {
		rs.BypassActors = append(rs.BypassActors, &github.BypassActor{
			ActorID:    pointer.Int64P(repositoryRoleAdminID),
			ActorType:  ptrTo(github.BypassActorTypeRepositoryRole),
			BypassMode: ptrTo(github.BypassModeAlways),
		})
	}
	// Equivalent of the old push allowance for the Kodiak app: it may merge pull
	// requests without satisfying the pull request / status check rules itself.
	rs.BypassActors = append(rs.BypassActors, &github.BypassActor{
		ActorID:    pointer.Int64P(kodiakID),
		ActorType:  ptrTo(github.BypassActorTypeIntegration),
		BypassMode: ptrTo(github.BypassModePullRequest),
	})
	// Reviewer teams may merge pull requests without the required approval.
	for _, id := range teamIDs {
		rs.BypassActors = append(rs.BypassActors, &github.BypassActor{
			ActorID:    pointer.Int64P(id),
			ActorType:  ptrTo(github.BypassActorTypeTeam),
			BypassMode: ptrTo(github.BypassModePullRequest),
		})
	}
	return rs
}

func upsertRuleset(ctx context.Context, client *github.Client, owner, repo string, existing *github.RepositoryRuleset, desired github.RepositoryRuleset) error {
	if existing == nil {
		fmt.Printf("[CREATE] %s/%s ruleset %q\n", owner, repo, desired.Name)
		if dryrun {
			return nil
		}
		_, _, err := client.Repositories.CreateRuleset(ctx, owner, repo, desired)
		return err
	}
	// The list endpoint omits rules, so fetch the ruleset to avoid a needless write.
	current, _, err := client.Repositories.GetRuleset(ctx, owner, repo, existing.GetID(), false)
	if err != nil {
		return err
	}
	if rulesetMatches(current, &desired) {
		return nil
	}
	fmt.Printf("[UPDATE] %s/%s ruleset %q\n", owner, repo, desired.Name)
	if dryrun {
		return nil
	}
	_, _, err = client.Repositories.UpdateRuleset(ctx, owner, repo, existing.GetID(), desired)
	return err
}

// deleteLegacyBranchProtections removes classic branch protection rules whose
// pattern is master, the default branch, release-*, kubernetes-* or ac-*
// (replaced by rulesets). Rules are read and deleted via GraphQL: that is one
// call per 100 rules (no slow per-branch scan, which times out on repos with
// many branches), it finds wildcard/orphaned rules that match no branch, and
// deletions can be batched in a single request.
func deleteLegacyBranchProtections(ctx context.Context, client *github.Client, repo *github.Repository) error {
	owner, name := repo.GetOwner().GetLogin(), repo.GetName()

	type rule struct{ ID, Pattern string }
	var rules []rule
	var cursor *string
	for {
		var out struct {
			Repository struct {
				BranchProtectionRules struct {
					PageInfo struct {
						HasNextPage bool
						EndCursor   string
					}
					Nodes []rule
				}
			}
		}
		const q = `query($owner:String!,$name:String!,$cursor:String){
  repository(owner:$owner,name:$name){
    branchProtectionRules(first:100,after:$cursor){
      pageInfo{hasNextPage endCursor}
      nodes{id pattern}
    }
  }
}`
		gqlErrs, err := graphQL(ctx, client, q, map[string]any{"owner": owner, "name": name, "cursor": cursor}, &out)
		if err != nil {
			return err
		}
		if len(gqlErrs) > 0 {
			log.Printf("Skipping branch protection cleanup for %s/%s (%s)", owner, name, gqlErrs[0].Message)
			return nil
		}
		p := out.Repository.BranchProtectionRules
		for _, r := range p.Nodes {
			if r.Pattern == "master" || r.Pattern == repo.GetDefaultBranch() ||
				strings.HasPrefix(r.Pattern, "release-") ||
				strings.HasPrefix(r.Pattern, "kubernetes-") ||
				strings.HasPrefix(r.Pattern, "ac-") {
				rules = append(rules, r)
			}
		}
		if !p.PageInfo.HasNextPage {
			break
		}
		cursor = &p.PageInfo.EndCursor
	}

	// delete in batches: one aliased mutation per 20 rules
	const batchSize = 20
	for start := 0; start < len(rules); start += batchSize {
		batch := rules[start:min(start+batchSize, len(rules))]
		var sb strings.Builder
		sb.WriteString("mutation{")
		for i, r := range batch {
			fmt.Printf("[DELETE] %s/%s branch protection %q\n", owner, name, r.Pattern)
			fmt.Fprintf(&sb, "d%d: deleteBranchProtectionRule(input:{branchProtectionRuleId:%q}){clientMutationId} ", i, r.ID)
		}
		sb.WriteString("}")
		if dryrun {
			continue
		}
		gqlErrs, err := graphQL(ctx, client, sb.String(), nil, nil)
		if err != nil {
			return err
		}
		for _, e := range gqlErrs {
			if e.Type == "NOT_FOUND" {
				continue // already deleted
			}
			// e.g. FORBIDDEN "Branch protection is disabled on this repository"
			log.Printf("Unable to delete branch protection in %s/%s (%s: %s)", owner, name, e.Type, e.Message)
			return nil
		}
	}
	return nil
}

type gqlError struct {
	Type    string `json:"type"`
	Message string `json:"message"`
}

// graphQL runs a GraphQL query via the REST client (so it shares auth and the
// retrying transport). GraphQL-level errors are returned, not raised as err.
func graphQL(ctx context.Context, client *github.Client, query string, vars map[string]any, data any) ([]gqlError, error) {
	req, err := client.NewRequest(ctx, http.MethodPost, "graphql", map[string]any{"query": query, "variables": vars})
	if err != nil {
		return nil, err
	}
	var resp struct {
		Data   json.RawMessage `json:"data"`
		Errors []gqlError      `json:"errors"`
	}
	if _, err := client.Do(req, &resp); err != nil {
		return nil, err
	}
	if len(resp.Errors) == 0 && data != nil && len(resp.Data) > 0 {
		if err := json.Unmarshal(resp.Data, data); err != nil {
			return nil, err
		}
	}
	return resp.Errors, nil
}

// isFeatureUnavailable reports whether GitHub refused because the repo's plan
// doesn't include rulesets (e.g. "Upgrade to GitHub Pro or make this repository public").
func isFeatureUnavailable(err error) bool {
	var e *github.ErrorResponse
	if !errors.As(err, &e) || e.Response == nil || e.Response.StatusCode != http.StatusForbidden {
		return false
	}
	return strings.Contains(e.Message, "Upgrade to GitHub")
}

var reviewerTeamCache = map[string]int64{} // org/slug -> id (0 = missing)

// reviewerTeamIDs returns the ids of the reviewer teams that have access to the
// repo. Bypass actors that are teams must have access, or GitHub rejects the ruleset.
func reviewerTeamIDs(ctx context.Context, client *github.Client, owner, repo string) ([]int64, error) {
	slugs := []string{teamReviewers}
	if owner == "appscode" {
		slugs = []string{teamBEReviewers, teamFEReviewers}
	}

	var ids []int64
	for _, slug := range slugs {
		key := owner + "/" + slug
		id, ok := reviewerTeamCache[key]
		if !ok {
			t, _, err := client.Teams.GetTeamBySlug(ctx, owner, slug)
			if err != nil {
				var e *github.ErrorResponse
				if !errors.As(err, &e) || e.Response == nil || e.Response.StatusCode != http.StatusNotFound {
					return nil, err
				}
			} else {
				id = t.GetID()
			}
			reviewerTeamCache[key] = id
		}
		if id == 0 {
			continue
		}
		// protect adds repos to the team (except in the appscode org, where it is
		// done by hand), so only check membership there.
		if owner == "appscode" && !teamHasRepo(ctx, client, owner, slug, repo) {
			continue
		}
		ids = append(ids, id)
	}
	return ids, nil
}

var kodiakAppIDs = map[string]int64{}

// kodiakAppID returns the id of the Kodiak app used by the owner's org (the app
// that was previously allowed to push to protected branches).
func kodiakAppID(ctx context.Context, client *github.Client, owner string) (int64, error) {
	slug := "kodiakhq"
	if owner == "appscode-cloud" || owner == "kubedb" || owner == "kubestash" {
		slug = "kodiak-appscode"
	}
	if id, ok := kodiakAppIDs[slug]; ok {
		return id, nil
	}
	app, _, err := client.Apps.Get(ctx, slug)
	if err != nil {
		return 0, fmt.Errorf("failed to look up app %q: %w", slug, err)
	}
	kodiakAppIDs[slug] = app.GetID()
	return app.GetID(), nil
}

func ptrTo[T any](v T) *T { return &v }

// rulesetMatches compares only the fields this tool manages.
func rulesetMatches(cur, want *github.RepositoryRuleset) bool {
	if cur.Enforcement != want.Enforcement ||
		cur.Conditions == nil || cur.Conditions.RefName == nil ||
		!slices.Equal(cur.Conditions.RefName.Include, want.Conditions.RefName.Include) ||
		len(cur.Conditions.RefName.Exclude) != 0 {
		return false
	}
	actors := func(in []*github.BypassActor) []string {
		out := make([]string, 0, len(in))
		for _, a := range in {
			var typ github.BypassActorType
			if a.ActorType != nil {
				typ = *a.ActorType
			}
			var mode github.BypassMode
			if a.BypassMode != nil {
				mode = *a.BypassMode
			}
			out = append(out, fmt.Sprintf("%s/%d/%s", typ, a.GetActorID(), mode))
		}
		slices.Sort(out)
		return out
	}
	if !slices.Equal(actors(cur.BypassActors), actors(want.BypassActors)) {
		return false
	}
	cr, wr := cur.Rules, want.Rules
	if cr == nil || cr.Deletion == nil || cr.NonFastForward == nil || cr.PullRequest == nil || cr.RequiredStatusChecks == nil {
		return false
	}
	if cr.PullRequest.RequiredApprovingReviewCount != wr.PullRequest.RequiredApprovingReviewCount ||
		cr.PullRequest.DismissStaleReviewsOnPush != wr.PullRequest.DismissStaleReviewsOnPush ||
		cr.RequiredStatusChecks.StrictRequiredStatusChecksPolicy != wr.RequiredStatusChecks.StrictRequiredStatusChecksPolicy {
		return false
	}
	ctxs := func(in []*github.RuleStatusCheck) []string {
		out := make([]string, 0, len(in))
		for _, c := range in {
			out = append(out, c.Context)
		}
		slices.Sort(out)
		return out
	}
	return slices.Equal(ctxs(cr.RequiredStatusChecks.RequiredStatusChecks), ctxs(wr.RequiredStatusChecks.RequiredStatusChecks))
}

var teamRepoCache = map[string]sets.String{}

// teamHasRepo lists a team's repos once (100 per call) instead of a PUT per repo.
func teamHasRepo(ctx context.Context, client *github.Client, org, team, repo string) bool {
	key := org + "/" + team
	set, ok := teamRepoCache[key]
	if !ok {
		set = sets.NewString()
		opt := &github.ListOptions{PerPage: 100}
		for {
			repos, resp, err := client.Teams.ListTeamReposBySlug(ctx, org, team, opt)
			if err != nil {
				// Not fatal: cache an empty set so the caller falls back to an
				// idempotent PUT per repo, rather than retrying the slow listing.
				log.Printf("unable to list repos of team %s/%s: %v", org, team, err)
				set = sets.NewString()
				break
			}
			for _, r := range repos {
				set.Insert(r.GetName())
			}
			if resp.NextPage == 0 {
				break
			}
			opt.Page = resp.NextPage
		}
		teamRepoCache[key] = set
	}
	return set.Has(repo)
}

func TeamMaintainsRepo(ctx context.Context, client *github.Client, org, team, repo string) error {
	_, err := client.Teams.AddTeamRepoBySlug(ctx, org, team, org, repo, github.AddTeamRepoRequest{
		Permission: pointer.StringP("admin"),
	})
	if err != nil {
		if e, ok := err.(*github.ErrorResponse); ok && e.Response.StatusCode == http.StatusNotFound {
			log.Println(err)
			return nil
		}
		return err
	}
	return nil
}

func CreateTeamIfMissing(ctx context.Context, client *github.Client, org, team string) (int64, error) {
	t, _, err := client.Teams.GetTeamBySlug(ctx, org, team)
	if err != nil {
		if e, ok := err.(*github.ErrorResponse); ok && e.Response.StatusCode == http.StatusNotFound {
			log.Println(err)
		} else {
			return 0, err
		}
	} else {
		return t.GetID(), nil // team exists
	}

	privacy := "closed"
	t, _, err = client.Teams.CreateTeam(ctx, org, github.CreateTeamRequest{
		Name: team,
		Maintainers: []string{
			"tamalsaha",
			"1gtm",
		},
		Privacy: &privacy,
	})
	if err != nil {
		return 0, err
	}
	return t.GetID(), nil
}
