// workflow_invariants_test.go guards cross-cutting runtime invariants of the
// reusable workflow files in .github/workflows/ that the route-command /
// ai-sync test suites cannot reach.
//
// These tests lock in the fixes for issue #17:
//
//   - pr-review.yml must tolerate opencode's end-of-run push failure (which
//     always happens: the job token is contents: read, so the push gets
//     HTTP 403) and gate the job's conclusion on whether a verdict was
//     actually posted — not on opencode's exit status. Without this, every
//     legitimately-approved consumer PR shows a permanently red
//     `review / review` required check.
//
//   - Every reusable workflow that does a nested `path: .ai-workflows`
//     checkout must keep that checkout out of the consumer repo's git
//     index. The nested checkout carries its own .git; without an exclude,
//     opencode's end-of-run `git add -A` sweeps it into the consumer index
//     as a gitlink, and actions/checkout's post-job cleanup then emits
//     `fatal: No url found for submodule path '.ai-workflows' in
//     .gitmodules`.
//
// Run: go test ./tests/workflows/...
package workflows

import (
	"fmt"
	"os"
	"os/exec"
	"path/filepath"
	"regexp"
	"runtime"
	"strings"
	"testing"
)

// invRoot resolves the repository root relative to this test file. Named
// distinctly from repoRoot (pins_test.go) and workflowRoot
// (pin_consistency_test.go, prompt_*.go) so all four helpers can co-exist
// in package workflows without a duplicate-symbol collision (see the note
// in prompt_coverage_test.go that introduced the disambiguation pattern).
func invRoot(t *testing.T) string {
	t.Helper()
	_, file, _, ok := runtime.Caller(0)
	if !ok {
		t.Fatal("runtime.Caller failed")
	}
	root := filepath.Join(filepath.Dir(file), "..", "..")
	if _, err := os.Stat(filepath.Join(root, ".github", "workflows")); err != nil {
		t.Fatalf(".github/workflows not found at %s: %v", root, err)
	}
	return root
}

// readWorkflowFile returns the content of a workflow file under
// .github/workflows/, failing the test if it is missing.
func readWorkflowFile(t *testing.T, root, name string) string {
	t.Helper()
	b, err := os.ReadFile(filepath.Join(root, ".github", "workflows", name))
	if err != nil {
		t.Fatalf("read %s: %v", name, err)
	}
	return string(b)
}

// stepBlock returns the YAML body of the step whose `- name:` header at
// indent 6 matches the given name, up to (but excluding) the next such
// header. Returns "" if no such step exists. This is a deliberately small
// scanner: the workflow files in this repo all use two-space indentation
// and a single `- name:` per step at column 6.
func stepBlock(body, name string) string {
	header := "\n      - name: " + name
	start := strings.Index(body, header)
	if start < 0 {
		return ""
	}
	rest := body[start+len(header):]
	nextIdx := strings.Index(rest, "\n      - name:")
	if nextIdx < 0 {
		// Last step in the file: the block runs to end-of-file.
		return rest
	}
	return rest[:nextIdx]
}

// TestPrReviewToleratesOpenCodePushFailure asserts pr-review.yml has both
// halves of the issue #17 Bug A fix:
//
//  1. The Run OpenCode step has `continue-on-error: true` so its
//     unconditional end-of-run `git push` (which always fails: the job
//     token is contents: read and gets HTTP 403) does not mark the job
//     FAILED.
//  2. A subsequent verify step, gated on `if: always()`, queries the PR
//     reviews API and fails the job iff no APPROVED/CHANGES_REQUESTED
//     verdict by github-actions[bot] was posted against the PR HEAD.
//
// Without (1), every approved consumer PR shows a permanently red required
// check. Without (2), a real opencode crash (no review posted) would be
// masked as a success. Both halves must remain together; this test fails
// if either is removed in isolation.
func TestPrReviewToleratesOpenCodePushFailure(t *testing.T) {
	body := readWorkflowFile(t, invRoot(t), "pr-review.yml")

	runStep := stepBlock(body, "Run OpenCode")
	if runStep == "" {
		t.Fatal("pr-review.yml: no 'Run OpenCode' step found — workflow structure changed; update this test")
	}
	if !strings.Contains(runStep, "continue-on-error: true") {
		t.Errorf("pr-review.yml: 'Run OpenCode' step is missing `continue-on-error: true`.\n" +
			"opencode unconditionally runs `git push` at end-of-run; under the " +
			"read-only job token (contents: read) that push dies with HTTP 403 " +
			"and opencode exits 1, marking the job FAILED even when " +
			"the review was posted successfully. See issue #17 Bug A.")
	}

	verifyStep := stepBlock(body, "Verify review submitted")
	if verifyStep == "" {
		t.Fatalf("pr-review.yml: no 'Verify review submitted' step found.\n" +
			"Without it, continue-on-error on the Run OpenCode step would mask " +
			"real opencode crashes as successes. Both halves of the fix must " +
			"remain together. See issue #17 Bug A.")
	}

	// Each `want` locks one essential property of the verify step. Since the
	// two-channel rework (PR #49 / issue #46) the verdict-query properties
	// (bot scope, APPROVED/CHANGES_REQUESTED, .commit_id pinning) live in
	// scripts/check-verdict.sh — unit-pinned in tests/gharouter
	// (checkverdict_test.go) — so this test locks the workflow-side
	// properties plus a script-content cross-check below.
	for _, want := range []string{
		`if: always()`,                       // run even when Run OpenCode was tolerated as failure
		`check-verdict.sh`,                   // decide via the shared two-channel gate script
		`exit 1`,                             // fail the job when neither channel delivered
		`github.event.pull_request.head.sha`, // ...and that HEAD comes from the event, not a stale cache
	} {
		if !strings.Contains(verifyStep, want) {
			t.Errorf("pr-review.yml: 'Verify review submitted' step is missing %q.\n"+
				"This substring locks one of the properties that make the verify step "+
				"the source of truth for the job conclusion. See issue #17 Bug A and #49.\n"+
				"Step body was:\n%s", want, verifyStep)
		}
	}

	// Cross-check: the gate script itself must keep the verdict-query
	// properties (they no longer appear inline in the workflow).
	script, err := os.ReadFile(filepath.Join(invRoot(t), "scripts", "check-verdict.sh"))
	if err != nil {
		t.Fatalf("scripts/check-verdict.sh unreadable: %v", err)
	}
	for _, want := range []string{
		`gh api`,
		`github-actions[bot]`,
		`APPROVED`,
		`CHANGES_REQUESTED`,
		`.commit_id ==`,
		`ai-workflows-verdict:`,
	} {
		if !strings.Contains(string(script), want) {
			t.Errorf("scripts/check-verdict.sh is missing %q — the verify step delegates its verdict query to this script", want)
		}
	}
}

// prReviewCredentialDirectives extracts the two directive lines the
// credential-safety argument depends on, ignoring comment text:
//
//   - the checkout step's `persist-credentials:` value (10-space indent,
//     inside the step's `with:` block)
//   - the review job's `contents: read` permission (6-space indent, a
//     standalone line)
//
// Both are matched as whole directive lines, NOT substrings: the v0.2.2–
// v0.2.10 pre-fix body carried a comment mentioning
// "persist-credentials: true" (pointing at ai-comment.yml) directly above a
// `persist-credentials: false` directive, and this PR's own checkout comment
// mentions "contents: read" mid-prose — either satisfies a naive
// strings.Contains. See the first review round on PR #40.
//
// Note: the contents assertion deliberately does NOT scope to
// extractJobBlock(body, "review") — pr-review.yml's caller-contract comment
// embeds a `#     review:` sketch whose trailing spaces satisfy the
// `  review:` job-key header, so extractJobBlock would slice the wrong
// region on the live file (it terminates at the real job key, before the
// permissions block). A whole-body, line-anchored match is immune: comment
// mentions carry a `#` or trailing prose and cannot match
// `^ {6}contents: read[ \t]*$`.
func prReviewCredentialDirectives(body string) (persistTrue, contentsRead bool) {
	persistRe := regexp.MustCompile(`(?m)^ {10}persist-credentials: true[ \t]*$`)
	contentsRe := regexp.MustCompile(`(?m)^ {6}contents: read[ \t]*$`)
	coStep := stepBlock(body, "Checkout consumer repository")
	return persistRe.MatchString(coStep), contentsRe.MatchString(body)
}

// TestPrReviewCheckoutPersistsCredentials asserts pr-review.yml's consumer
// checkout keeps `persist-credentials: true`. v0.2.2 (a6b582b) flipped it to
// false to express "this workflow only reviews, never pushes" — but the
// opencode action runs `git fetch origin --depth=20 <PR branch>` at STARTUP,
// before any review work, and on a PRIVATE consumer (gokore is the only one)
// an anonymous fetch fails with `could not read Username` (exit 128). Every
// gokore `review / review` run failed identically from Aug 10 through Aug 17
// (goKore PR #363 being the visible case): the run died ~3s in, before the
// LLM executed, and the Verify step correctly reported "no verdict
// delivered". Public consumers were immune (anonymous reads are allowed),
// which is why the regression shipped unnoticed across v0.2.2–v0.2.10.
//
// The reviews-only invariant is enforced by the job token's contents: read
// scope (pushes get 403), NOT by removing the checkout credential. That also
// means the failure this test guards can only reproduce on private
// consumers — hence the structural lock rather than an integration test.
// Both assertions are anchored to directive lines via
// prReviewCredentialDirectives; TestPrReviewCheckoutCredentialNegativeCase
// pins that the matcher rejects the pre-fix body, whose comments contained
// the same literals.
func TestPrReviewCheckoutPersistsCredentials(t *testing.T) {
	body := readWorkflowFile(t, invRoot(t), "pr-review.yml")
	if stepBlock(body, "Checkout consumer repository") == "" {
		t.Fatal("pr-review.yml: no 'Checkout consumer repository' step found — workflow structure changed; update this test")
	}
	persistTrue, contentsRead := prReviewCredentialDirectives(body)
	if !persistTrue {
		t.Errorf("pr-review.yml: 'Checkout consumer repository' has no `persist-credentials: true` directive line.\n" +
			"opencode's startup `git fetch origin --depth=20 <PR branch>` needs the " +
			"credential on private consumers (gokore): anonymous fetch fails with " +
			"`could not read Username` exit 128 and the run dies before the LLM executes — " +
			"the v0.2.2–v0.2.10 regression that red-lit every gokore review. " +
			"Reviews-only is enforced by the contents: read job token (pushes 403), " +
			"not by dropping the credential. See README Lessons Learned #7.")
	}
	// And it must remain a read-only token: persisting credentials would
	// otherwise grant push rights if contents were ever widened. Lock the
	// permissions-block shape the safety argument depends on.
	if !contentsRead {
		t.Errorf("pr-review.yml: review job's `permissions:` block has no `contents: read` directive line.\n" +
			"The safety argument for persist-credentials: true (startup fetch works, " +
			"end-of-run push 403s) depends on the read-only token scope. If push " +
			"capability is ever needed here, re-evaluate this whole pattern.")
	}
}

// TestPrReviewCheckoutCredentialNegativeCase is the hermetic counterpart to
// TestPrReviewCheckoutPersistsCredentials (mirroring
// TestPrReviewVerifyStepNegativeCase). The pre-fix fixture reproduces the
// v0.2.2–v0.2.10 trap verbatim: a comment that MENTIONS
// "persist-credentials: true" (pointing at ai-comment.yml) directly above a
// `persist-credentials: false` directive, plus a `contents: write`
// permission. The first review round on PR #40 proved a substring matcher
// passes on that body; this test pins that the directive-anchored matcher
// rejects it.
func TestPrReviewCheckoutCredentialNegativeCase(t *testing.T) {
	// Sanity-check the fixture really carries the trap: the misleading
	// comment literal must be present, otherwise this test no longer
	// exercises the false-pass it exists to pin.
	const misleading = "which has persist-credentials: true +"

	tests := []struct {
		name     string
		body     string
		wantPass bool
	}{
		{
			name: "pre-fix body: misleading comment + false directive + contents: write",
			body: `
  review:
    permissions:
      id-token: write
      contents: write
      issues: write
      pull-requests: write
    steps:
      - name: Checkout consumer repository
        uses: actions/checkout@de0fac2e4500dabe0009e67214ff5f5447ce83dd # v6
        with:
          fetch-depth: 0
          # persist-credentials: false — this workflow only REVIEWS code, it
          # never pushes, matching issue-opened.yml. Consumers that need to
          # push code use ai-comment.yml (/fix, /implement),
          # which has persist-credentials: true + contents: write.
          persist-credentials: false
`,
			wantPass: false,
		},
		{
			name: "fixed body: true directive + contents: read (comment may mention either)",
			body: `
  review:
    permissions:
      id-token: write
      contents: read
      issues: write
      pull-requests: write
    steps:
      - name: Checkout consumer repository
        uses: actions/checkout@de0fac2e4500dabe0009e67214ff5f5447ce83dd # v6
        with:
          fetch-depth: 0
          # the job token is scoped contents: read, so pushes still fail
          persist-credentials: true
`,
			wantPass: true,
		},
		{
			name: "directive missing entirely (only comment mention)",
			body: `
  review:
    permissions:
      id-token: write
      contents: read
    steps:
      - name: Checkout consumer repository
        uses: actions/checkout@de0fac2e4500dabe0009e67214ff5f5447ce83dd # v6
        with:
          fetch-depth: 0
          # consumers that push use ai-comment.yml (persist-credentials: true)
`,
			wantPass: false,
		},
	}

	for _, tc := range tests {
		t.Run(tc.name, func(t *testing.T) {
			if tc.name == tests[0].name && !strings.Contains(tc.body, misleading) {
				t.Fatalf("fixture self-check failed: pre-fix body must contain the misleading literal %q", misleading)
			}
			persistTrue, contentsRead := prReviewCredentialDirectives(tc.body)
			pass := persistTrue && contentsRead
			if pass != tc.wantPass {
				t.Errorf("expected wantPass=%v but got pass=%v (persistTrue=%v, contentsRead=%v)",
					tc.wantPass, pass, persistTrue, contentsRead)
			}
		})
	}
}

// TestPrReviewVerifyStepIsAlwaysReachable asserts the verify step uses
// `if: always()` so it still runs when the Run OpenCode step was tolerated
// as a failure. A `continue-on-error: true` opencode step whose follower
// step uses the default `if: success()` would skip the follower on every
// real-failure mode — defeating the point of having a verify step at all.
//
// This is a structural assertion the substring test above can't catch: a
// step can contain the literal "if: always()" in a comment while its real
// gating uses `success()`. The test fails if the verify step's actual
// gating line is missing or weakened.
func TestPrReviewVerifyStepIsAlwaysReachable(t *testing.T) {
	body := readWorkflowFile(t, invRoot(t), "pr-review.yml")
	verifyStep := stepBlock(body, "Verify review submitted")
	if verifyStep == "" {
		t.Skip("no verify step — TestPrReviewToleratesOpenCodePushFailure already reported this")
	}

	// The `if:` line is the first non-comment, non-blank line after the
	// step's `name:` header. We don't try to parse YAML — we just assert
	// that an `if: always()` directive appears at the start of a line
	// (column-aligned with `env:` / `run:` etc.).
	for _, line := range strings.Split(strings.TrimPrefix(verifyStep, "\n"), "\n") {
		trimmed := strings.TrimSpace(line)
		switch {
		case trimmed == "", strings.HasPrefix(trimmed, "#"):
			continue
		case strings.HasPrefix(trimmed, "if:"):
			if !strings.Contains(trimmed, "always()") {
				t.Errorf("pr-review.yml: 'Verify review submitted' has `%s` instead of `if: always()` — "+
					"the step would be skipped when Run OpenCode is tolerated as failure, defeating "+
					"the verify-the-verdict safety net. See issue #17 Bug A.", trimmed)
			}
			return
		}
	}
	t.Errorf("pr-review.yml: 'Verify review submitted' has no `if:` directive at all — " +
		"it would default to `if: success()` and skip on every tolerated opencode failure. " +
		"See issue #17 Bug A.")
}

// TestReusableWorkflowsExcludeAiWorkflowsFromIndex asserts every reusable
// workflow that does a nested `path: .ai-workflows` checkout also records
// that path in `.git/info/exclude` so opencode's end-of-run `git add -A`
// cannot sweep the nested checkout (which carries its own .git) into the
// consumer index as a gitlink. Without the exclude, actions/checkout's
// post-job cleanup emits `fatal: No url found for submodule path
// '.ai-workflows' in .gitmodules` on every run. See issue #17 Bug B.
//
// Note: we cannot sidestep this by placing the nested checkout under
// ${{ runner.temp }} instead — actions/checkout@v6 enforces that `path`
// resolves under $GITHUB_WORKSPACE (src/input-helper.ts throws
// `Repository path '...' is not under the GITHUB_WORKSPACE`), so the
// exclude is the structural fix, not a workaround.
func TestReusableWorkflowsExcludeAiWorkflowsFromIndex(t *testing.T) {
	root := invRoot(t)
	for _, wf := range []string{"pr-review.yml", "ai-comment.yml", "issue-opened.yml", "renovate-analysis.yml"} {
		body := readWorkflowFile(t, root, wf)

		// Identify the nested checkout by its step name (more stable than
		// the `path:` literal, which could be renamed in a future refactor
		// — at which point this test should be revisited in lockstep).
		if !strings.Contains(body, "name: Checkout ai-workflows (pinned)") {
			t.Fatalf("%s: missing 'Checkout ai-workflows (pinned)' step — workflow structure changed; update this test", wf)
		}

		// Both halves of the exclude command must be present: the
		// `.ai-workflows/` argument (so the right path is excluded) and
		// the `>> .git/info/exclude` redirection (so it lands in the
		// consumer repo's local exclude, not stdout).
		if !strings.Contains(body, "'.ai-workflows/") ||
			!strings.Contains(body, ">> .git/info/exclude") {
			t.Errorf("%s: 'Checkout ai-workflows (pinned)' step is not accompanied by a "+
				"`.git/info/exclude` write for `.ai-workflows/`.\n"+
				"The nested checkout carries its own .git; without the exclude, opencode's "+
				"end-of-run `git add -A` will sweep it into the consumer index as a gitlink "+
				"and actions/checkout's post-job cleanup will emit `fatal: No url found for "+
				"submodule path '.ai-workflows' in .gitmodules`. See issue #17 Bug B.", wf)
		}
	}
}

// TestRenovateAnalysisHasConcurrencyGroup asserts the reusable
// renovate-analysis.yml keys its job on a concurrency group with
// cancel-in-progress, so overlapping runs (an explicit PR dispatch racing a
// scheduled sweep) cannot both pass the prompt's updatedAt dedup check and
// post duplicate `## Renovate PR Analysis` comments on the same PR. This is
// the regression lock for the TOCTOU fix in the renovate-analysis design.
func TestRenovateAnalysisHasConcurrencyGroup(t *testing.T) {
	body := readWorkflowFile(t, invRoot(t), "renovate-analysis.yml")
	if !strings.Contains(body, "concurrency:") {
		t.Fatalf("renovate-analysis.yml: no job-level `concurrency:` block found.\n" +
			"Without a concurrency group, a targeted dispatch running concurrently with a " +
			"scheduled sweep can both analyze the same PR (both pass the updatedAt dedup " +
			"check) and post duplicate analysis comments — or both attempt the same merge. " +
			"See the concurrency comment in the workflow.")
	}
	if !strings.Contains(body, "cancel-in-progress: true") {
		t.Errorf("renovate-analysis.yml: `concurrency:` block is missing `cancel-in-progress: true`.\n" +
			"A stale run must be cancelled rather than allowed to finish alongside the new one.")
	}
	if !strings.Contains(body, "inputs.pr_number || github.ref") {
		t.Errorf("renovate-analysis.yml: concurrency group is not keyed on `inputs.pr_number || github.ref`.\n" +
			"A targeted PR dispatch must not be cancelled by an unrelated scheduled sweep and vice versa.")
	}
}

// TestSelfRenovateAnalysisTriggerShape asserts the dogfood caller
// self-renovate-analysis.yml triggers on exactly {schedule, workflow_dispatch}.
// Both are repo events — no actor — so the opencode action's
// assertPermissions() check (which requires the event actor to be a repo
// collaborator and therefore always fails for renovate[bot]-authored
// pull_request events) is skipped entirely. Re-adding any actor-bearing
// trigger (pull_request, issue_comment, push) makes every renovate[bot]
// event fail before the AI can analyze — the exact production failure mode
// this workflow was designed around. This is the regression lock for the
// schedule/dispatch-only design.
func TestSelfRenovateAnalysisTriggerShape(t *testing.T) {
	body := readWorkflowFile(t, invRoot(t), "self-renovate-analysis.yml")

	// Extract the `on:` block: the lines after the top-level `on:` key up to
	// the first top-level key that is not a trigger (here: `permissions:`).
	onBlock := ""
	lines := strings.Split(body, "\n")
	inOn := false
	for _, line := range lines {
		trimmed := strings.TrimSpace(line)
		switch {
		case trimmed == "on:":
			inOn = true
		case inOn && trimmed == "permissions:":
			inOn = false
		case inOn && strings.HasPrefix(line, "  ") && strings.TrimSpace(line) != "":
			onBlock += line + "\n"
		}
	}
	if onBlock == "" {
		t.Fatalf("self-renovate-analysis.yml: could not extract the `on:` block — workflow structure changed; update this test")
	}

	allowlist := map[string]bool{"schedule:": true, "workflow_dispatch:": true}
	for _, line := range strings.Split(onBlock, "\n") {
		key := strings.TrimSpace(line)
		if key == "" || strings.HasPrefix(key, "#") || key == "on:" {
			continue
		}
		// Only trigger keys at two-space indentation count; nested keys
		// (cron:, inputs:, description:, type:) are indented deeper.
		if strings.HasPrefix(line, "  ") && !strings.HasPrefix(line, "    ") {
			if !allowlist[key] {
				t.Errorf("self-renovate-analysis.yml: unexpected trigger %q in `on:` block.\n"+
					"Only schedule + workflow_dispatch are allowed: both are repo events (no actor), so "+
					"the opencode assertPermissions() check is skipped. An actor-bearing trigger "+
					"(pull_request/issue_comment/push) fails for every renovate[bot] event before the "+
					"AI can analyze — the failure mode this workflow was designed to avoid.\n"+
					"on: block was:\n%s", key, onBlock)
			}
		}
	}
	for _, want := range []string{"schedule:", "workflow_dispatch:"} {
		if !strings.Contains(onBlock, want) {
			t.Errorf("self-renovate-analysis.yml: `on:` block is missing %q.\n"+
				"Both repo-event triggers are required for the scheduled sweep and the manual "+
				"pr_number dispatch.", want)
		}
	}
}

// TestPrReviewVerifyStepNegativeCase is the hermetic counterpart to
// TestPrReviewToleratesOpenCodePushFailure: a hand-built workflow body that
// is missing either half of the fix must be flagged by stepBlock /
// substring scanning. This locks the regression guard independently of the
// live workflow file (mirroring the pattern in
// pins_test.go::TestActionPinsNegativeCase).
func TestPrReviewVerifyStepNegativeCase(t *testing.T) {
	tests := []struct {
		name      string
		body      string
		wantPass  bool
		missingIn string
	}{
		{
			name: "Run OpenCode step lacks continue-on-error",
			body: `
      - name: Run OpenCode
        uses: anomalyco/opencode/github@0cf0294787322664c6d668fa5ab0a9ce26796f78
        with:
          prompt: foo
      - name: Verify review submitted
        if: always()
        run: gh api ...
`,
			wantPass:  false,
			missingIn: "continue-on-error",
		},
		{
			name: "Verify step missing entirely",
			body: `
      - name: Run OpenCode
        uses: anomalyco/opencode/github@0cf0294787322664c6d668fa5ab0a9ce26796f78
        with:
          prompt: foo
        continue-on-error: true
`,
			wantPass:  false,
			missingIn: "Verify review submitted",
		},
		{
			name: "Verify step exists but missing commit_id pin",
			body: `
      - name: Run OpenCode
        uses: anomalyco/opencode/github@0cf0294787322664c6d668fa5ab0a9ce26796f78
        with:
          prompt: foo
        continue-on-error: true
      - name: Verify review submitted
        if: always()
        run: |
          gh api repos/foo/bar/pulls/1/reviews
`,
			wantPass:  false,
			missingIn: ".commit_id ==",
		},
		{
			name: "complete fix in place",
			body: `
      - name: Run OpenCode
        uses: anomalyco/opencode/github@0cf0294787322664c6d668fa5ab0a9ce26796f78
        with:
          prompt: foo
        continue-on-error: true
      - name: Verify review submitted
        if: always()
        env:
          PR_HEAD_SHA: ${{ github.event.pull_request.head.sha }}
        run: |
          gh api "repos/x/y/pulls/1/reviews" \
            --jq "[.[] | select(.user.login == \"github-actions[bot]\" and (.state == \"APPROVED\" or .state == \"CHANGES_REQUESTED\") and .commit_id == \"${PR_HEAD_SHA}\")] | length"
`,
			wantPass: true,
		},
	}

	for _, tc := range tests {
		t.Run(tc.name, func(t *testing.T) {
			runStep := stepBlock(tc.body, "Run OpenCode")
			verifyStep := stepBlock(tc.body, "Verify review submitted")

			hasContinueOnError := strings.Contains(runStep, "continue-on-error: true")
			hasVerify := verifyStep != ""
			hasAllSubstrings := true
			for _, want := range []string{
				`if: always()`, `gh api`, `github-actions[bot]`,
				`APPROVED`, `CHANGES_REQUESTED`,
				`.commit_id ==`, `github.event.pull_request.head.sha`,
			} {
				if !strings.Contains(verifyStep, want) {
					hasAllSubstrings = false
					break
				}
			}
			pass := hasContinueOnError && hasVerify && hasAllSubstrings

			if pass != tc.wantPass {
				t.Errorf("expected wantPass=%v but got pass=%v (continue-on-error=%v, verify=%v, allSubstrings=%v); missingIn=%q",
					tc.wantPass, pass, hasContinueOnError, hasVerify, hasAllSubstrings, tc.missingIn)
			}
		})
	}
}

// ---- propagate.yml invariants ----
//
// propagate.yml is internal release infra (not a reusable workflow consumed
// by other repos), so the route-command / ai-sync test suites don't touch
// it. The tests below lock the invariants of the post-issue-#17-and-beyond
// rewrite:
//
//   - Auth is a three-tier chain resolved per run: GitHub App installation
//     token (AI_WORKFLOWS_APP_ID/AI_WORKFLOWS_APP_PRIVATE_KEY, minted via
//     actions/create-github-app-token, 1h expiry - rotation-free) →
//     AI_WORKFLOWS_PAT (classic PAT, repo + workflow scope) → GITHUB_TOKEN
//     (public-consumer read-only fallback). The app tier exists so no
//     long-lived user PAT is required; only the app's private key is
//     long-lived and it never expires.
//
//   - The consumer checkout must NOT pass secrets.AI_WORKFLOWS_PAT directly
//     to actions/checkout's `token:` field. When that secret is unset (the
//     default state for this repo), the empty string propagates to the
//     action and checkout fails with a generic "Input required and not
//     supplied: token", which is exactly what broke propagate.yml across
//     v0.2.2/v0.2.3/v0.2.4. The fix routes through a `Resolve auth token`
//     step whose output is the app-token/PAT/GITHUB_TOKEN fallback; the
//     checkout reads steps.auth.outputs.token instead.
//
//   - A `dogfood-bump` job must exist: it bumps THIS repo's own dogfood pin
//     sites (self-pr-review.yml, self-ai-comment.yml, consumers/ai-workflows.yaml)
//     on every tag push. Without it, those pins silently drift (they were
//     stuck at v0.2.1 across v0.2.2/v0.2.3 until PR #20 caught them up).
//
//   - The cross-repo PR steps must be gated on a tier-1/2 credential being
//     present (mode 'app' or 'pat'): GITHUB_TOKEN can read public consumer
//     repos but cannot open PRs in other repos, so attempting it would
//     fail. A companion skip step emits a visible ::warning:: instead.

// hasJob is a small helper that reports whether the YAML body declares a
// top-level job with the given name. It matches `  <name>:` at exactly two
// spaces of indentation (the indentation of a job key under `jobs:`).
func hasJob(body, name string) bool {
	for _, line := range strings.Split(body, "\n") {
		if line == "  "+name+":" {
			return true
		}
	}
	return false
}

// TestPropagateCheckoutDoesNotUseRawPAT asserts the consumer-matrix checkout
// step reads the token from the resolved auth step output, not directly from
// secrets.AI_WORKFLOWS_PAT. Passing the secret directly makes actions/checkout
// fail with "Input required and not supplied: token" the moment the secret is
// unset - which is the failure mode that broke every propagate run from
// v0.2.2 through v0.2.4.
func TestPropagateCheckoutDoesNotUseRawPAT(t *testing.T) {
	body := readWorkflowFile(t, invRoot(t), "propagate.yml")
	coStep := stepBlock(body, "Checkout consumer")
	if coStep == "" {
		t.Fatal("propagate.yml: no 'Checkout consumer' step found - workflow structure changed; update this test")
	}
	if strings.Contains(coStep, "token: ${{ secrets.AI_WORKFLOWS_PAT }}") {
		t.Errorf("propagate.yml: 'Checkout consumer' step passes secrets.AI_WORKFLOWS_PAT directly to actions/checkout's token field.\n" +
			"When that secret is unset (the default for this repo), the empty string propagates and checkout fails with " +
			"a generic 'Input required and not supplied: token' - the exact failure that broke propagate from v0.2.2 through v0.2.4. " +
			"The token must be resolved via a preceding 'Resolve auth token' step whose output is the PAT-or-GITHUB_TOKEN fallback, " +
			"and the checkout reads steps.auth.outputs.token.")
	}
	if !strings.Contains(coStep, "steps.auth.outputs.token") {
		t.Errorf("propagate.yml: 'Checkout consumer' step does not reference steps.auth.outputs.token.\n" +
			"The token must come from a 'Resolve auth token' step so an empty AI_WORKFLOWS_PAT degrades to the " +
			"GITHUB_TOKEN fallback instead of crashing the checkout.")
	}
}

// TestPropagateHasAuthTokenResolutionStep asserts the 'Resolve auth token'
// step exists and implements the full three-tier chain: it consumes the
// minted app token (tier 1), the PAT (tier 2), and the GITHUB_TOKEN
// fallback (tier 3), emitting a distinct mode for each so the downstream
// gates can distinguish cross-repo capability from read-only fallback.
func TestPropagateHasAuthTokenResolutionStep(t *testing.T) {
	body := readWorkflowFile(t, invRoot(t), "propagate.yml")
	authStep := stepBlock(body, "Resolve auth token")
	if authStep == "" {
		t.Fatal("propagate.yml: no 'Resolve auth token' step found.\n" +
			"This step resolves app-token/PAT/GITHUB_TOKEN so an empty credential set degrades gracefully " +
			"instead of crashing actions/checkout with 'Input required and not supplied: token'.")
	}
	for _, want := range []string{
		`APP_TOKEN: ${{ steps.app_token.outputs.token }}`,
		`PAT: ${{ secrets.AI_WORKFLOWS_PAT }}`,
		`GT: ${{ secrets.GITHUB_TOKEN }}`,
		`mode=app`,
		`mode=pat`,
		`mode=github-token-fallback`,
	} {
		if !strings.Contains(authStep, want) {
			t.Errorf("propagate.yml: 'Resolve auth token' step is missing %q.\n"+
				"This substring locks one of the properties that make the three-tier auth fallback work. "+
				"Step body was:\n%s", want, authStep)
		}
	}
}

// TestPropagateHasAppTokenMintingSteps asserts both jobs (dogfood-bump and
// the consumer matrix) carry the full app-token minting pair: a bash probe
// that reads the app secrets from env (the secrets context is not reliably
// usable in a step `if:`) and the pinned create-github-app-token action
// gated on it. Removing either breaks tier 1 silently - the workflow falls
// back to PAT/GITHUB_TOKEN and, with no PAT set, sync PRs stop appearing
// with only a warning (the exact v0.2.2-v0.2.4 failure shape).
func TestPropagateHasAppTokenMintingSteps(t *testing.T) {
	body := readWorkflowFile(t, invRoot(t), "propagate.yml")

	detectStep := stepBlock(body, "Detect app credentials")
	if detectStep == "" {
		t.Fatal("propagate.yml: no 'Detect app credentials' step found.\n" +
			"The secrets context is not reliably usable in a step `if:`; this bash probe gates " +
			"the token-mint step so absent app secrets degrade to the PAT/GITHUB_TOKEN tiers.")
	}
	for _, want := range []string{
		`APP_ID: ${{ secrets.AI_WORKFLOWS_APP_ID }}`,
		`APP_KEY: ${{ secrets.AI_WORKFLOWS_APP_PRIVATE_KEY }}`,
		`has_app=true`,
		`has_app=false`,
	} {
		if !strings.Contains(detectStep, want) {
			t.Errorf("propagate.yml: 'Detect app credentials' step is missing %q.\nStep body was:\n%s", want, detectStep)
		}
	}

	mintStep := stepBlock(body, "Generate app token")
	if mintStep == "" {
		t.Fatal("propagate.yml: no 'Generate app token' step found.\n" +
			"This step mints the 1h installation token (tier 1) via the pinned " +
			"actions/create-github-app-token action.")
	}
	for _, want := range []string{
		`actions/create-github-app-token@bcd2ba49218906704ab6c1aa796996da409d3eb1`,
		`client-id: ${{ secrets.AI_WORKFLOWS_APP_ID }}`,
		`private-key: ${{ secrets.AI_WORKFLOWS_APP_PRIVATE_KEY }}`,
		`steps.appdetect.outputs.has_app == 'true'`,
	} {
		if !strings.Contains(mintStep, want) {
			t.Errorf("propagate.yml: 'Generate app token' step is missing %q.\n"+
				"This substring locks one of the app-token minting properties (pin, client-id/private-key inputs, probe gate). "+
				"Step body was:\n%s", want, mintStep)
		}
	}

	// The consumer-matrix mint MUST scope the token to the account's
	// installation via `owner` — without it the action mints a token for the
	// workflow's own repository ONLY, and every consumer push 403s (the
	// validation run 32009801496 failure).
	matrixJob := extractJobBlock(body, "propagate")
	if !strings.Contains(matrixJob, "owner: ${{ github.repository_owner }}") {
		t.Errorf("propagate.yml: consumer-matrix 'Generate app token' step is missing `owner: ${{ github.repository_owner }}`.\n" +
			"Without owner, create-github-app-token scopes the token to ai-workflows only " +
			"(its log: 'Creating token for this repository (lenaxia/ai-workflows)') and every " +
			"consumer push fails with 403 Permission denied to the app bot — the exact " +
			"validation-run failure this test locks.")
	}

	// Both jobs need the pair: count occurrences across the whole file.
	if got := strings.Count(body, "name: Detect app credentials"); got != 2 {
		t.Errorf("propagate.yml: expected 'Detect app credentials' in BOTH jobs (dogfood-bump + consumer matrix), found %d", got)
	}
	if got := strings.Count(body, "name: Generate app token"); got != 2 {
		t.Errorf("propagate.yml: expected 'Generate app token' in BOTH jobs (dogfood-bump + consumer matrix), found %d", got)
	}
}

// TestPropagatePRStepGatedOnCrossRepoAuth asserts the cross-repo 'Open sync
// PR' step is gated on a tier-1/2 credential (mode 'app' or 'pat').
// GITHUB_TOKEN cannot open PRs in other repos (even public ones), so
// attempting it without one would fail; the gate ensures the skip step
// (which emits a ::warning::) runs instead. The step must also draw its
// GH_TOKEN from the resolved auth output, not a raw secret - an empty
// AI_WORKFLOWS_PAT would otherwise silently downgrade to anonymous gh calls.
func TestPropagatePRStepGatedOnCrossRepoAuth(t *testing.T) {
	body := readWorkflowFile(t, invRoot(t), "propagate.yml")
	prStep := stepBlock(body, "Open sync PR")
	if prStep == "" {
		t.Fatal("propagate.yml: no 'Open sync PR' step found - workflow structure changed; update this test")
	}
	// Pull the `if:` line out of the step block (first non-comment/
	// non-blank line starting with `if:`).
	prIf := ""
	for _, line := range strings.Split(strings.TrimPrefix(prStep, "\n"), "\n") {
		trimmed := strings.TrimSpace(line)
		if strings.HasPrefix(trimmed, "#") || trimmed == "" {
			continue
		}
		if strings.HasPrefix(trimmed, "if:") {
			prIf = trimmed
			break
		}
	}
	if prIf == "" {
		t.Errorf("propagate.yml: 'Open sync PR' step has no if: directive at all - it would run unconditionally.")
	} else {
		for _, want := range []string{
			`steps.auth.outputs.mode == 'app'`,
			`steps.auth.outputs.mode == 'pat'`,
		} {
			if !strings.Contains(prIf, want) {
				t.Errorf("propagate.yml: 'Open sync PR' if: line is `%s` but does not gate on %s.\n"+
					"Without that gate, the PR step would run with GITHUB_TOKEN (the fallback) and fail, since "+
					"GITHUB_TOKEN cannot open PRs in other repos. if: line was:\n%s", prIf, want, prIf)
			}
		}
	}
	if !strings.Contains(prStep, `GH_TOKEN: ${{ steps.auth.outputs.token }}`) {
		t.Errorf("propagate.yml: 'Open sync PR' step does not read GH_TOKEN from steps.auth.outputs.token.\n" +
			"A raw secret reference (secrets.AI_WORKFLOWS_PAT) resolves to an empty string when unset, " +
			"silently downgrading the gh calls to anonymous. The resolved token output is the only safe source.")
	}
}

// TestPropagateHasSkipStepForMissingCredentials asserts the
// graceful-degradation branch exists: when no tier-1/2 credential is
// resolved, a dedicated step emits a ::warning:: so the operator is told
// WHY no PR was opened and how to fix it. Pre-fix, the missing-credential
// path just crashed at checkout with a generic error.
func TestPropagateHasSkipStepForMissingCredentials(t *testing.T) {
	body := readWorkflowFile(t, invRoot(t), "propagate.yml")
	skipStep := stepBlock(body, "Skip sync PR (no cross-repo token)")
	if skipStep == "" {
		t.Fatal("propagate.yml: no 'Skip sync PR (no cross-repo token)' step found.\n" +
			"This is the graceful-degradation branch: when neither the app secrets nor the PAT is set, " +
			"the cross-repo PR step is skipped and this step emits a ::warning:: telling the operator " +
			"how to enable full propagation (set the credentials and re-run).")
	}
	for _, want := range []string{
		`steps.auth.outputs.mode != 'app'`,
		`steps.auth.outputs.mode != 'pat'`,
		`::warning::`,
		`AI_WORKFLOWS_APP_ID`,
		`AI_WORKFLOWS_PAT`,
	} {
		if !strings.Contains(skipStep, want) {
			t.Errorf("propagate.yml: 'Skip sync PR (no cross-repo token)' step is missing %q.\n"+
				"Step body was:\n%s", want, skipStep)
		}
	}
}

// TestPropagateHasDogfoodBumpJob asserts the dogfood-bump job exists. It
// bumps THIS repo's own dogfood pin sites on every tag push so they don't
// drift (they were stuck at v0.2.1 across v0.2.2/v0.2.3 because propagate's
// consumer matrix only handles OTHER repos).
func TestPropagateHasDogfoodBumpJob(t *testing.T) {
	body := readWorkflowFile(t, invRoot(t), "propagate.yml")
	if !hasJob(body, "dogfood-bump") {
		t.Fatal("propagate.yml: no 'dogfood-bump' job found.\n" +
			"This job bumps this repo's own dogfood pin sites (self-pr-review.yml, " +
			"self-ai-comment.yml, self-renovate-analysis.yml, self-issue-opened.yml, " +
			"consumers/ai-workflows.yaml) on every tag push. Without it, " +
			"those pins silently drift - they were stuck at v0.2.1 across v0.2.2/v0.2.3 until PR #20 " +
			"caught them up manually.")
	}
	// The job must touch every dogfood pin site guarded by
	// TestDogfoodPinsAreConsistent, plus regenerate rendered prompts guarded
	// by TestRenderedPromptsMatchTemplates.
	jobBlock := extractJobBlock(body, "dogfood-bump")
	if jobBlock == "" {
		t.Fatalf("propagate.yml: found 'dogfood-bump:' job key but could not extract its body")
	}
	for _, want := range []string{
		`consumers/ai-workflows.yaml`,
		`self-pr-review.yml`,
		`self-ai-comment.yml`,
		`self-renovate-analysis.yml`,
		`self-issue-opened.yml`,
		`ai-sync render`,
	} {
		if !strings.Contains(jobBlock, want) {
			t.Errorf("propagate.yml: 'dogfood-bump' job is missing %q.\n"+
				"This substring locks one of the dogfood-bump invariants. Job body was:\n%s",
				want, jobBlock)
		}
	}
}

// extractJobBlock returns the body of a top-level job (from `  <name>:` at
// exactly two spaces of indentation up to the next sibling job key at the
// same indentation, or end-of-file). It's a deliberately small scanner
// paired with hasJob above.
//
// IMPORTANT boundary: the loop must terminate at the next line that is a
// YAML key at exactly two spaces of indent (e.g. `  propagate:` when
// extracting `dogfood-bump`), NOT at "any non-indented line" — because all
// job content (including the next sibling job's key) is indented relative
// to column 0, a column-0 terminator never fires and the helper would
// silently return the whole rest of the file. That made
// TestPropagateHasDogfoodBumpJob pass by accident (its substrings happened
// to also appear in the `propagate` body); isSiblingJobKey restores the
// precise scoping the doc comment always promised.
func extractJobBlock(body, name string) string {
	header := "  " + name + ":"
	start := strings.Index(body, header+"\n")
	if start < 0 {
		// also accept the key being the last thing in the file with no trailing newline
		if strings.HasSuffix(body, header) {
			start = len(body) - len(header)
		} else {
			return ""
		}
	}
	rest := body[start+len(header):]
	var out strings.Builder
	for _, line := range strings.Split(rest, "\n") {
		if isSiblingJobKey(line) {
			break
		}
		out.WriteString(line + "\n")
	}
	return out.String()
}

// isSiblingJobKey reports whether line is a YAML key at exactly two spaces
// of indentation matching the shape of a job name under `jobs:` (e.g.
// `  propagate:`, `  dogfood-bump:`). Used by extractJobBlock to find where
// one job body ends and the next sibling begins. It rejects:
//   - inline-valued keys like `  if: foo` (a job key has NO inline value;
//     its value is the indented block below)
//   - keys at any other indentation (0, 4, 6, ... spaces)
//   - job names containing characters outside [A-Za-z0-9_-] (this repo's
//     convention; narrows the match so a stray `  - name:` step header at
//     2 spaces — which never happens in well-formed YAML anyway — can't
//     terminate a block early)
func isSiblingJobKey(line string) bool {
	// Need at least "  x:" (4 chars) and exactly two leading spaces.
	if len(line) < 4 || line[0] != ' ' || line[1] != ' ' || line[2] == ' ' || line[2] == '\t' {
		return false
	}
	rest := line[2:]
	if !strings.HasSuffix(rest, ":") {
		return false
	}
	ident := strings.TrimSuffix(rest, ":")
	if ident == "" || strings.ContainsAny(ident, " \t") {
		// inline value present (e.g. "  if: foo") or empty key — not a job key
		return false
	}
	for _, r := range ident {
		switch {
		case r >= 'A' && r <= 'Z':
		case r >= 'a' && r <= 'z':
		case r >= '0' && r <= '9':
		case r == '-' || r == '_':
		default:
			return false
		}
	}
	return true
}

// TestExtractJobBlockBoundary is the hermetic regression test for the
// extractJobBlock helper itself. Before the isSiblingJobKey fix, the helper
// over-extracted (it never hit a column-0 line, so it returned the entire
// rest of the file), which made TestPropagateHasDogfoodBumpJob assert
// "substring appears in dogfood-bump-OR-propagate" instead of "in
// dogfood-bump" — a silent false-negative in a repo whose value
// proposition is catching workflow drift. This test pins the precise
// boundary with a hand-built fixture.
func TestExtractJobBlockBoundary(t *testing.T) {
	const fixture = `name: Test
on:
  push:
jobs:
  dogfood-bump:
    runs-on: ubuntu-latest
    steps:
      - name: Only-in-dogfood
        run: echo dogfood-marker
  propagate:
    runs-on: ubuntu-latest
    steps:
      - name: Only-in-propagate
        run: echo propagate-marker
`

	got := extractJobBlock(fixture, "dogfood-bump")
	if !strings.Contains(got, "dogfood-marker") {
		t.Errorf("extractJobBlock lost the dogfood-bump body: got %q", got)
	}
	if strings.Contains(got, "propagate-marker") {
		t.Errorf("extractJobBlock over-extracted: the propagate body leaked in. "+
			"got %q\nThis is the exact boundary bug the reviewer on PR #21 caught: "+
			"the helper must stop at the next sibling job key (`  propagate:`), "+
			"not at a column-0 line that never fires.", got)
	}
	if strings.Contains(got, "  propagate:") {
		t.Errorf("extractJobBlock did not terminate at the `  propagate:` sibling key. "+
			"got %q", got)
	}
}

// TestPropagatePRUsesResolvedBaseBranch asserts the 'Open sync PR' step
// does NOT hardcode `--base main`. Consumers may use a different default
// branch; the pre-fix code assumed `main` everywhere. The fix added a
// 'Resolve default branch' step that asks the API, and the PR step now
// passes `--base "${{ steps.base.outputs.branch }}"`.
//
// This test locks the fix the PR body claims but (per the PR #21 review)
// was originally not regression-guarded.
func TestPropagatePRUsesResolvedBaseBranch(t *testing.T) {
	body := readWorkflowFile(t, invRoot(t), "propagate.yml")
	prStep := stepBlock(body, "Open sync PR")
	if prStep == "" {
		t.Fatal("propagate.yml: no 'Open sync PR' step found - workflow structure changed; update this test")
	}

	// The literal "--base main" anywhere in the step is the regression
	// signature: it means the dynamic resolution was reverted in favor of
	// the hardcoded branch.
	if strings.Contains(prStep, "--base main") {
		t.Errorf("propagate.yml: 'Open sync PR' step contains a hardcoded `--base main`.\n" +
			"This assumes every consumer's default branch is `main`; the first consumer " +
			"whose default branch differs would get its sync PR opened against a nonexistent base. " +
			"Use `--base \"${{ steps.base.outputs.branch }}\"` driven by the 'Resolve default branch' step.")
	}

	if !strings.Contains(prStep, "steps.base.outputs.branch") {
		t.Errorf("propagate.yml: 'Open sync PR' step does not reference steps.base.outputs.branch.\n" +
			"The base branch must come from the 'Resolve default branch' step so consumers " +
			"whose default branch is not `main` are handled correctly.")
	}

	// And the resolver step itself must exist and consult the API.
	baseStep := stepBlock(body, "Resolve default branch")
	if baseStep == "" {
		t.Fatal("propagate.yml: no 'Resolve default branch' step found.\n" +
			"This step resolves the consumer's actual default branch via the API; without it, " +
			"steps.base.outputs.branch would be empty and the PR step would fail.")
	}
	if !strings.Contains(baseStep, "default_branch") || !strings.Contains(baseStep, "gh api") {
		t.Errorf("propagate.yml: 'Resolve default branch' step does not consult the GitHub API for the default branch.\n"+
			"Step body was:\n%s", baseStep)
	}
}

// TestPropagateBumpStepUsesMultiFileDiscovery asserts the 'Bump tag in
// consumer workflow files' step discovers the existing pin (OLD_TAG) by
// scanning multiple workflow files in order, not just ai-comment.yml. The
// pre-fix code grepped only ai-comment.yml; if a consumer lacked that file
// the variable came back empty and the whole bump silently no-op'd (the
// sed ran on no files).
//
// This test locks the fix the PR body claims but (per the PR #21 review)
// was originally not regression-guarded.
//
// Precision note (updated for the v0.2.28 per-file bump fix): the step now
// has ONE `for wf in ...` loop that discovers each file's OWN pin (grep)
// and seds it in place — the previous two-loop shape (one global OLD_TAG
// discovered from the first file scanned, then sed-replaced everywhere)
// silently skipped files pinned at a different tag: LLMSafeSpaces ran
// ai-comment.yml@v0.2.26 next to pr-review.yml@v0.2.25, so the v0.2.27
// sync bumped only ai-comment.yml (PR LLMSafeSpaces#2029 shipped with
// pr-review.yml still at v0.2.25). The loop-shape contract (per-file
// discovery, no short-circuit, all four caller files covered) is pinned by
// TestPropagateBumpsEachCallerFileFromItsOwnPin; this test pins the
// discovery REGEX behavior against real `grep -P` execution.
func TestPropagateBumpStepUsesMultiFileDiscovery(t *testing.T) {
	body := readWorkflowFile(t, invRoot(t), "propagate.yml")
	bumpStep := stepBlock(body, "Bump tag in consumer workflow files")
	if bumpStep == "" {
		t.Fatal("propagate.yml: no 'Bump tag in consumer workflow files' step found - workflow structure changed; update this test")
	}

	// The discovery loop must cover ALL FOUR caller files in one loop
	// (order-agnostic): a caller file absent from the loop drifts forever,
	// and separate discovery/bump loops reintroduce the global-OLD_TAG
	// partial bump.
	const loopHeader = "for wf in"
	idx := strings.Index(bumpStep, loopHeader)
	if idx < 0 {
		t.Fatal("propagate.yml: 'Bump tag' step has no per-file loop")
	}
	loopBody := bumpStep[idx:]
	for _, wf := range []string{
		".github/workflows/ai-comment.yml",
		".github/workflows/pr-review.yml",
		".github/workflows/issue-opened.yml",
		".github/workflows/renovate-analysis.yml",
	} {
		if !strings.Contains(loopBody, wf) {
			t.Errorf("propagate.yml: the bump loop does not cover %s — that caller's pin would never be bumped", wf)
		}
	}

	// The discovery regex must accept BOTH pin shapes this repo's consumers
	// use: a 40-char SHA pin and a vX.Y.Z tag pin. Pre-fix the regex only
	// matched a narrower set.
	if !strings.Contains(bumpStep, "[0-9a-f]{40}") {
		t.Errorf("propagate.yml: 'Bump tag' step's OLD_TAG regex does not accept a 40-char SHA pin.\n" +
			"Consumers pinned by SHA (the repo convention) would not be discovered and the bump would no-op.")
	}
	if !strings.Contains(bumpStep, "v[0-9]+") {
		t.Errorf("propagate.yml: 'Bump tag' step's OLD_TAG regex does not accept a vX.Y.Z tag pin.\n" +
			"Consumers pinned by tag would not be discovered and the bump would no-op.")
	}

	// The discovery regex must also match HYPHENATED workflow filenames.
	// \w excludes '-'; every consumer workflow file (pr-review, ai-comment,
	// renovate-analysis, issue-opened) is hyphenated, so `\w+\.yml@` matched
	// nothing, OLD_TAG came back empty, and the sed bump silently no-op'd —
	// every propagate sync added only the config file and never bumped the
	// consumer's uses: ref (the v0.2.12/13/14 syncs all shipped pins still
	// at v0.2.11). Extract the regex and run it through real `grep -P` (the
	// step's own engine) against the real shapes.
	re := regexp.MustCompile(`grep -oP '([^']+)'`)
	m := re.FindStringSubmatch(bumpStep)
	if m == nil {
		t.Fatalf("propagate.yml: 'Bump tag' step has no `grep -oP '...'` regex to test")
	}
	for _, fixture := range []string{
		"uses: lenaxia/ai-workflows/.github/workflows/pr-review.yml@v0.2.11",
		"uses: lenaxia/ai-workflows/.github/workflows/ai-comment.yml@v0.2.11",
		"uses: lenaxia/ai-workflows/.github/workflows/renovate-analysis.yml@abcdef0123456789abcdef0123456789abcdef01",
	} {
		cmd := exec.Command("grep", "-oP", m[1])
		cmd.Stdin = strings.NewReader(fixture)
		out, err := cmd.Output()
		if err != nil || len(strings.TrimSpace(string(out))) == 0 {
			t.Errorf("propagate.yml: OLD_TAG regex %q does not match %q — the consumer pin bump would silently no-op (the v0.2.12/13/14 bug)", m[1], fixture)
		}
	}
}

// TestPropagateWarningsHaveNoDoubleV asserts no ::warning:: or ::error::
// string in propagate.yml contains the pattern `v${{ steps.ver.outputs.v }}`
// or `v${NEW_TAG}` — both produce a literal `vvX.Y.Z` in the rendered
// warning because the version source already carries the `v` prefix
// (`steps.ver.outputs.v` = `${GITHUB_REF##*/}` = `v0.2.7`; `NEW_TAG` is
// sourced from the same output).
//
// This is a regression guard for the twin defects caught on PR #24's
// review: the dogfood-bump skip warning (line ~216) and the consumer-sync
// skip warning (line ~427) both had `v${...}`, producing `vv0.2.7` in
// real run logs. A single grep-level check catches both present and any
// future twins.
func TestPropagateWarningsHaveNoDoubleV(t *testing.T) {
	body := readWorkflowFile(t, invRoot(t), "propagate.yml")

	// `v\$\{\{ *steps\.ver\.outputs\.v` — matches `v${{ steps.ver.outputs.v }}`
	// with optional spaces after `{{` (GitHub Actions expression whitespace
	// is lenient). The literal `v` before `${{` is the defect: the
	// expression itself evaluates to `v0.2.7`, so the prefix produces
	// `vv0.2.7`.
	reVerExp := regexp.MustCompile("v\\$\\{\\{ *steps\\.ver\\.outputs\\.v")

	// `v\$\{NEW_TAG\}` — same defect in the dogfood-bump job's bash context
	// (NEW_TAG is a shell variable sourced from steps.ver.outputs.v).
	reNewTag := regexp.MustCompile("v\\$\\{NEW_TAG\\}")

	for _, line := range strings.Split(body, "\n") {
		if loc := reVerExp.FindStringIndex(line); loc != nil {
			t.Errorf("propagate.yml: line contains a double-v defect `v${{ steps.ver.outputs.v }}`:\n  %s\n"+
				"`steps.ver.outputs.v` already evaluates to `vX.Y.Z` (the tag ref includes the `v`); "+
				"the literal `v` prefix produces `vvX.Y.Z` in the rendered warning. Drop the leading `v`.",
				strings.TrimSpace(line))
		}
		if loc := reNewTag.FindStringIndex(line); loc != nil {
			t.Errorf("propagate.yml: line contains a double-v defect `v${NEW_TAG}`:\n  %s\n"+
				"NEW_TAG is sourced from steps.ver.outputs.v (which is `vX.Y.Z`); the literal `v` "+
				"prefix produces `vvX.Y.Z`. Drop the leading `v`.",
				strings.TrimSpace(line))
		}
	}
}

// TestPropagateMatrixConsumersHaveConfigFiles asserts every consumer named
// in the propagate matrix has a matching consumers/<name>.yaml config file.
// ai-sync render looks up the config by the exact consumer name passed on
// the CLI; a case mismatch (the matrix had "LLMSafeSpaces" but the file was
// "llmsafespaces.yaml") makes render fail with "no such file or directory"
// and turns that consumer's matrix job red. This test catches the mismatch
// at test time instead of at release time.
//
// GitHub repo cloning is case-insensitive (lenaxia/llmsafespaces resolves
// to LLMSafeSpaces), so the matrix entry should match the config-file
// convention (lowercase), not the repo's display-case.
func TestPropagateMatrixConsumersHaveConfigFiles(t *testing.T) {
	root := invRoot(t)
	body := readWorkflowFile(t, root, "propagate.yml")

	// Extract the matrix consumer list from the `consumer: [...]` line.
	// This is a deliberately narrow regex: the matrix in propagate.yml is a
	// single-line list, and the consumer key appears exactly once.
	re := regexp.MustCompile(`consumer:\s*\[([^\]]+)\]`)
	m := re.FindStringSubmatch(body)
	if m == nil {
		t.Fatal("propagate.yml: could not find `consumer: [...]` matrix line - workflow structure changed; update this test")
	}
	consumers := strings.Split(m[1], ",")
	if len(consumers) == 0 {
		t.Fatal("propagate.yml: matrix consumer list is empty")
	}

	for _, c := range consumers {
		name := strings.TrimSpace(c)
		if name == "" {
			continue
		}
		cfgPath := filepath.Join(root, "consumers", name+".yaml")
		if _, err := os.Stat(cfgPath); err != nil {
			// Check if a case-shifted version exists (the original bug).
			dir := filepath.Join(root, "consumers")
			entries, _ := os.ReadDir(dir)
			var lowercaseMatch string
			for _, e := range entries {
				if strings.EqualFold(e.Name(), name+".yaml") {
					lowercaseMatch = e.Name()
					break
				}
			}
			hint := ""
			if lowercaseMatch != "" {
				hint = fmt.Sprintf(" A case-shifted file exists at consumers/%s — change the matrix entry to %q to match (GitHub repo cloning is case-insensitive, so the clone still works).",
					lowercaseMatch, strings.ToLower(lowercaseMatch[:len(lowercaseMatch)-len(".yaml")]))
			}
			t.Errorf("propagate.yml: matrix consumer %q has no matching config file at consumers/%s.yaml.%s"+
				" ai-sync render looks up the config by the exact consumer name; a case mismatch makes render fail.",
				name, name, hint)
		}
	}
}

// TestPropagateMatrixCoversAllConsumerConfigs asserts the reverse direction
// of TestPropagateMatrixConsumersHaveConfigFiles: every consumers/<name>.yaml
// config appears in the propagate matrix. The matrix is the only propagation
// path (the renderer's listConsumers is CLI-only), so a config without a
// matrix entry never receives render/bump/sync PRs — its pin silently drifts
// (the silent-drift class documented in Lessons Learned #9). Excludes the
// self-consumer ai-workflows.yaml, which propagate handles via dogfood-bump.
func TestPropagateMatrixCoversAllConsumerConfigs(t *testing.T) {
	root := invRoot(t)
	body := readWorkflowFile(t, root, "propagate.yml")

	re := regexp.MustCompile(`consumer:\s*\[([^\]]+)\]`)
	m := re.FindStringSubmatch(body)
	if m == nil {
		t.Fatal("propagate.yml: could not find `consumer: [...]` matrix line - workflow structure changed; update this test")
	}
	matrix := map[string]bool{}
	for _, c := range strings.Split(m[1], ",") {
		if name := strings.TrimSpace(c); name != "" {
			matrix[name] = true
		}
	}

	entries, err := os.ReadDir(filepath.Join(root, "consumers"))
	if err != nil {
		t.Fatalf("read consumers dir: %v", err)
	}
	for _, e := range entries {
		if e.IsDir() || !strings.HasSuffix(e.Name(), ".yaml") {
			continue
		}
		name := strings.TrimSuffix(e.Name(), ".yaml")
		if name == "ai-workflows" { // self-consumer: handled by dogfood-bump
			continue
		}
		if !matrix[name] {
			t.Errorf("consumers/%s.yaml has no entry in the propagate.yml matrix — "+
				"it will never receive render/bump/sync PRs and its pin silently drifts. "+
				"Add %q to the consumer matrix in .github/workflows/propagate.yml.", e.Name(), name)
		}
	}
}

// TestReadmeConsumersMatchMatrix locks README↔matrix parity: every non-self
// consumer in the propagate matrix must appear BOTH as a `| <name> |` row in
// the README "## Consumers" table AND in the intro paragraph's consumer list.
// The README has drifted from the matrix twice in the same defect class
// (#26/#27 omitted ai-or-not/ha-custom-components; the mamahuhu onboarding
// initially omitted its table row). This is the docs-side counterpart of
// TestPropagateMatrixCoversAllConsumerConfigs.
func TestReadmeConsumersMatchMatrix(t *testing.T) {
	root := invRoot(t)
	body := readWorkflowFile(t, root, "propagate.yml")
	re := regexp.MustCompile(`consumer:\s*\[([^\]]+)\]`)
	m := re.FindStringSubmatch(body)
	if m == nil {
		t.Fatal("propagate.yml: could not find `consumer: [...]` matrix line - workflow structure changed; update this test")
	}
	matrix := map[string]bool{}
	for _, c := range strings.Split(m[1], ",") {
		if name := strings.TrimSpace(c); name != "" {
			matrix[name] = true
		}
	}
	readmeBytes, err := os.ReadFile(filepath.Join(root, "README.md"))
	if err != nil {
		t.Fatalf("read README.md: %v", err)
	}
	readme := string(readmeBytes)

	// README may use display case (LLMSafeSpaces vs config llmsafespaces), so
	// parity is case-insensitive — the same case convention the matrix uses
	// config-case for (see TestPropagateMatrixConsumersHaveConfigFiles).
	rowRe := regexp.MustCompile(`(?m)^\| ([A-Za-z0-9_-]+) \|`)
	rowNames := map[string]bool{}
	for _, m := range rowRe.FindAllStringSubmatch(readme, -1) {
		rowNames[strings.ToLower(m[1])] = true
	}
	tokenRe := regexp.MustCompile(`[A-Za-z0-9_-]+`)
	// The intro consumer list is the parenthesized enumeration starting at
	// "Consumer repos (" — scope the check to that region, NOT the whole
	// file. Whole-file tokenization made this assertion vacuous: every
	// `| <name> |` table row also yields a whole-file token, so the intro
	// check could never fire independently of the row check above and
	// deleting a consumer from the intro paragraph alone still passed.
	introRe := regexp.MustCompile(`(?s)Consumer repos \(.*?\)`)
	intro := introRe.FindString(readme)
	if intro == "" {
		t.Fatal("README.md: could not find the `Consumer repos (...)` intro paragraph - README structure changed; update this test")
	}
	introNames := map[string]bool{}
	for _, tok := range tokenRe.FindAllString(intro, -1) {
		introNames[strings.ToLower(tok)] = true
	}

	for name := range matrix {
		if name == "ai-workflows" { // self-consumer: handled by dogfood-bump
			continue
		}
		if !rowNames[name] {
			t.Errorf("README: consumer %q has no row (case-insensitive) in the ## Consumers table.", name)
		}
		if !introNames[name] {
			t.Errorf("README: consumer %q missing (case-insensitive) from the intro consumer list.", name)
		}
	}
}

// TestContextPromptConsumerListMatchesMatrix locks .github/prompts/context.md's
// "Consumer repos (...)" enumeration to the propagate matrix. context.md is
// the project context fed to AI agents on this repo (issue-responder,
// pr-review, /review command prompts all `cat` it), so a stale consumer list
// actively misleads agents about which repos consume these workflows — the
// same drift class TestReadmeConsumersMatchMatrix locks for the README.
func TestContextPromptConsumerListMatchesMatrix(t *testing.T) {
	root := invRoot(t)
	body := readWorkflowFile(t, root, "propagate.yml")
	re := regexp.MustCompile(`consumer:\s*\[([^\]]+)\]`)
	m := re.FindStringSubmatch(body)
	if m == nil {
		t.Fatal("propagate.yml: could not find `consumer: [...]` matrix line - workflow structure changed; update this test")
	}

	ctxBytes, err := os.ReadFile(filepath.Join(root, ".github", "prompts", "context.md"))
	if err != nil {
		t.Fatalf("read .github/prompts/context.md: %v", err)
	}
	ctx := string(ctxBytes)
	listRe := regexp.MustCompile(`(?s)Consumer repos \(.*?\)`)
	list := listRe.FindString(ctx)
	if list == "" {
		t.Fatal(".github/prompts/context.md: could not find the `Consumer repos (...)` enumeration - prompt structure changed; update this test")
	}
	listed := map[string]bool{}
	for _, tok := range regexp.MustCompile(`[A-Za-z0-9_-]+`).FindAllString(list, -1) {
		listed[strings.ToLower(tok)] = true
	}

	for _, c := range strings.Split(m[1], ",") {
		name := strings.TrimSpace(c)
		if name == "" || name == "ai-workflows" { // self-consumer: handled by dogfood-bump
			continue
		}
		if !listed[name] {
			t.Errorf(".github/prompts/context.md: consumer %q missing (case-insensitive) from the `Consumer repos (...)` enumeration — "+
				"the AI-facing project context under-reports the consumer fleet. Mirror the README intro list.", name)
		}
	}
}

// TestPropagateDogfoodBumpPRGatedOnAuth asserts the dogfood-bump job gates
// its push/PR step on a Workflows-granted credential being available. The
// job's commit modifies .github/workflows/self-*.yml (the dogfood pin
// sites); the GITHUB_TOKEN is POLICY-restricted from pushing workflow-file
// changes (no `permissions:` key overrides this — it's a restriction on any
// token lacking the Workflows grant, always including GITHUB_TOKEN, not a
// scope issue), so only the GitHub App token (Workflows RW) or a PAT with
// `workflow` scope can push it.
//
// An earlier iteration of this fix tried to declare `workflows: write` in
// the job's permissions block. That key does not exist in the GITHUB_TOKEN
// permission set (the valid keys are actions, checks, contents,
// deployments, id-token, issues, packages, pages, pull-requests,
// repository-projects, security-events, statuses) and the unknown key made
// GitHub Actions reject the whole workflow with a "workflow file issue"
// startup failure — blocking EVERY propagate run (v0.2.6 included). This
// test now locks the correct shape: app-token/PAT resolution + a PR step
// gated on mode app/pat + a Skip step for the no-credential case.
func TestPropagateDogfoodBumpPRGatedOnAuth(t *testing.T) {
	body := readWorkflowFile(t, invRoot(t), "propagate.yml")
	jobBlock := extractJobBlock(body, "dogfood-bump")
	if jobBlock == "" {
		t.Fatal("propagate.yml: no 'dogfood-bump' job found - workflow structure changed; update this test")
	}

	// `workflows:` is NOT a valid GITHUB_TOKEN permission key. Its presence
	// causes a "workflow file issue" startup failure (GitHub rejects unknown
	// permission keys). This is the exact bug that blocked v0.2.6's
	// propagate run.
	if strings.Contains(jobBlock, "workflows: write") || strings.Contains(jobBlock, "workflows: read") {
		t.Errorf("propagate.yml: 'dogfood-bump' job declares a `workflows:` permission.\n" +
			"`workflows` is NOT a valid GITHUB_TOKEN permission key (valid keys: actions, " +
			"checks, contents, deployments, id-token, issues, packages, pages, " +
			"pull-requests, repository-projects, security-events, statuses). Its presence " +
			"makes GitHub Actions reject the whole workflow with a 'workflow file issue' " +
			"startup failure. The dogfood-bump commit touches .github/workflows/self-*.yml, " +
			"which the GITHUB_TOKEN is POLICY-restricted from pushing — no permissions key " +
			"overrides this. The push must use a Workflows-granted credential: the GitHub " +
			"App token (set AI_WORKFLOWS_APP_ID/AI_WORKFLOWS_APP_PRIVATE_KEY, preferred) " +
			"or AI_WORKFLOWS_PAT (see the Resolve auth (dogfood-bump) step + the " +
			"mode == 'app' || mode == 'pat' gate on the Open dogfood-bump PR step).")
	}

	// The dogfood-bump job must have its own auth resolution emitting the
	// three modes (the consumer-matrix job has a separate Resolve auth
	// token step). 'no-credentials' is the skip branch.
	for _, want := range []string{`mode=app`, `mode=pat`, `mode=no-credentials`} {
		if !strings.Contains(jobBlock, want) {
			t.Errorf("propagate.yml: 'dogfood-bump' job is missing a `%s` auth-resolution branch.\n"+
				"The push step must be gated on mode app/pat so the no-credential case skips with a "+
				"::warning:: instead of failing the job.", want)
		}
	}

	// The Open dogfood-bump PR step must be gated on mode app/pat.
	prStep := stepBlock(body, "Open dogfood-bump PR")
	if prStep == "" {
		t.Fatal("propagate.yml: no 'Open dogfood-bump PR' step found - workflow structure changed; update this test")
	}
	prIf := ""
	for _, line := range strings.Split(strings.TrimPrefix(prStep, "\n"), "\n") {
		trimmed := strings.TrimSpace(line)
		if strings.HasPrefix(trimmed, "#") || trimmed == "" {
			continue
		}
		if strings.HasPrefix(trimmed, "if:") {
			prIf = trimmed
			break
		}
	}
	if prIf == "" {
		t.Errorf("propagate.yml: 'Open dogfood-bump PR' step has no if: directive.\n" +
			"It must gate on mode app/pat so the workflow-file push is only attempted with a " +
			"Workflows-granted credential (app token or PAT with workflow scope).")
	} else {
		for _, want := range []string{
			`steps.auth.outputs.mode == 'app'`,
			`steps.auth.outputs.mode == 'pat'`,
		} {
			if !strings.Contains(prIf, want) {
				t.Errorf("propagate.yml: 'Open dogfood-bump PR' if: line is `%s` but does not gate on %s.\n"+
					"Without that gate, the push runs with GITHUB_TOKEN (which is policy-restricted "+
					"from pushing .github/workflows/* changes) and fails. if: line was:\n%s", prIf, want, prIf)
			}
		}
	}
	if !strings.Contains(prStep, `GH_TOKEN: ${{ steps.auth.outputs.token }}`) {
		t.Errorf("propagate.yml: 'Open dogfood-bump PR' step does not read GH_TOKEN from steps.auth.outputs.token.\n" +
			"A raw AI_WORKFLOWS_PAT reference resolves to an empty string when unset; the resolved " +
			"token output is the only safe source.")
	}

	// The Skip dogfood-bump PR (no push token) step must exist as the
	// complement, and its warning must name BOTH remediation paths (app
	// secrets preferred, PAT legacy) — the step fires only when both tiers
	// are unset, so a PAT-only warning misstates the condition and hides
	// the preferred fix. This body lock mirrors
	// TestPropagateHasSkipStepForMissingCredentials for the consumer
	// matrix; round 1 of this PR's review caught the stale warning that
	// had shipped with the renamed step.
	skipStep := stepBlock(body, "Skip dogfood-bump PR (no push token)")
	if skipStep == "" {
		t.Fatal("propagate.yml: no 'Skip dogfood-bump PR (no push token)' step found.\n" +
			"This is the graceful-degradation branch: when no Workflows-granted credential is set, " +
			"the push is skipped and this step emits a ::warning:: with the remediation.")
	}
	for _, want := range []string{
		`::warning::`,
		`AI_WORKFLOWS_APP_ID`,
		`AI_WORKFLOWS_APP_PRIVATE_KEY`,
		`AI_WORKFLOWS_PAT`,
	} {
		if !strings.Contains(skipStep, want) {
			t.Errorf("propagate.yml: 'Skip dogfood-bump PR (no push token)' step is missing %q.\n"+
				"The step fires only when BOTH the app secrets and the PAT are unset, so its "+
				"warning must name both remediation paths (app secrets preferred, PAT legacy). "+
				"Step body was:\n%s", want, skipStep)
		}
	}
}

// TestPrReviewSkipsAutomationBots locks the caller-side skip filter for
// automation-bot PR authors in pr-review.yml's review job.
//
// The opencode CLI's assertPermissions() runs a collaborator-permission
// check that returns 'none' for bot accounts (they are not collaborators),
// causing every bot-authored PR to fail the workflow before the AI can
// run. Filtering bot authors at the reusable-workflow level means every
// consumer gets the fix automatically without per-caller config.
//
// PR #28 attempted a TOKEN env workaround based on the legacy
// github/index.ts wrapper, but that code path does not run when invoked
// via `opencode github run` (the CLI handler at
// packages/opencode/src/cli/cmd/github.handler.ts has its own
// assertPermissions with no skip path). PR #28 was reverted as dead code;
// this filter was the interim fix.
//
// The real fix shipped with the self-hosted patched CLI
// (scripts/opencode-cli/ — the TOKEN-mode assert bypass, #56): a bot on the
// caller's trusted_app_bots input now ESCAPES this skip (#59) and is
// admitted end to end by the authmode step + patched CLI. The default skip
// remains for every bot nobody explicitly trusted.
func TestPrReviewSkipsAutomationBots(t *testing.T) {
	root := invRoot(t)
	body := readWorkflowFile(t, root, "pr-review.yml")

	// Locate the `if:` filter block on the review job. Anchor to the
	// contains(fromJson( line specifically — a bot name appearing only in
	// a comment would satisfy a naive strings.Contains on the whole file.
	ifLine := ""
	for _, line := range strings.Split(body, "\n") {
		if strings.Contains(line, "contains(fromJson(") {
			ifLine = line
			break
		}
	}
	if ifLine == "" {
		t.Fatalf("pr-review.yml: no `contains(fromJson(...))` filter found on the review job — the bot-skip filter was removed. Restore it or update this test if the filter has been intentionally replaced.")
	}

	// Every bot in the canonical list must appear on the filter line itself.
	requiredBots := []string{
		`"renovate[bot]"`,
		`"github-actions[bot]"`,
		`"release-please[bot]"`,
		`"dependabot[bot]"`,
		`"mergify[bot]"`,
		`"github-merge-queue[bot]"`,
	}
	for _, bot := range requiredBots {
		if !strings.Contains(ifLine, bot) {
			t.Errorf("pr-review.yml: bot filter is missing %s on the `if:` line.\n"+
				"The opencode CLI rejects bot-authored PRs with `permission: none` (bots are not collaborators). "+
				"Add %s to the contains(fromJson([...])) filter on the `review` job so the workflow skips it cleanly instead of failing.", bot, bot)
		}
	}

	// The #59 contract: bots are skipped by DEFAULT, but the caller's
	// trusted_app_bots list must override the skip — otherwise the input is
	// unreachable from job level and every trusted-bot PR silently no-ops.
	if !strings.Contains(ifLine, "contains(fromJson(inputs.trusted_app_bots), github.event.pull_request.user.login)") {
		t.Errorf("pr-review.yml: the bot-skip `if:` lacks the trusted_app_bots escape.\n" +
			"A caller listing a bot in trusted_app_bots has made a deliberate trust decision; " +
			"skipping it here makes the input unreachable (#59).")
	}
	// The default-trusted propagation bot must be admitted at job level too
	// (scripts/default-trusted-bots.sh) — otherwise the pre-flight/authmode
	// layers admit it but the job never runs (#59's exact defect class,
	// one layer up).
	if !strings.Contains(ifLine, `github.event.pull_request.user.login == 'ai-workflows-propagation[bot]'`) {
		t.Errorf("pr-review.yml: the bot-skip `if:` lacks the default-admit arm for ai-workflows-propagation[bot].\n" +
			"The propagation bot authors every sync PR; without the default admit, each consumer must hand-wire it (the chicken-and-egg trusted_app_bots exists to end).")
	}
	// ai-workflows-propagation[bot] is default-TRUSTED (scripts/
	// default-trusted-bots.sh + the job-level default-admit arm above): it
	// is this pipeline's own propagation bot, and per-caller wiring for it
	// was the chicken-and-egg trusted_app_bots exists to end. It must never
	// appear in the skip array, and callers must never need to list it.
	if strings.Contains(ifLine, `"ai-workflows-propagation[bot]"`) {
		t.Errorf("pr-review.yml: ai-workflows-propagation[bot] appears in the `if:` line's skip array — it is default-trusted via scripts/default-trusted-bots.sh and the default-admit arm; listing it in the skip array would dead-lock those layers.")
	}
}

// TestTestRouterPathsCoverGuardedTrees asserts test-router.yml's `paths:`
// filters (both push and pull_request) include every tree the test suites
// guard. Pre-fix, the filters listed only scripts/route-command.sh,
// tests/**, and go.mod — so a PR touching ONLY a workflow file (e.g.
// reverting the continue-on-error fix in pr-review.yml) skipped the `test`
// job entirely and any tests/workflows invariant it violated merged
// silently. The invariant suite is only as real as the CI trigger that
// executes it. Round 3 of PR #41's review.
func TestTestRouterPathsCoverGuardedTrees(t *testing.T) {
	body := readWorkflowFile(t, invRoot(t), "test-router.yml")

	// Extract the paths list under each trigger key. The workflow uses
	// quoted single-path entries ('...') at six-space indentation under a
	// four-space `paths:` key; collect entries per trigger block.
	blocks := map[string][]string{}
	current := ""
	for _, line := range strings.Split(body, "\n") {
		trimmed := strings.TrimSpace(line)
		switch {
		case trimmed == "push:" || trimmed == "pull_request:":
			current = trimmed
		case current != "" && strings.HasPrefix(line, "      - '"):
			entry := strings.TrimSuffix(strings.TrimPrefix(strings.TrimSpace(line), "- '"), "'")
			blocks[current] = append(blocks[current], entry)
		case current != "" && !strings.HasPrefix(line, "    "):
			current = "" // left the trigger block
		}
	}
	if len(blocks["push:"]) == 0 || len(blocks["pull_request:"]) == 0 {
		t.Fatalf("test-router.yml: could not extract paths lists (push=%d, pull_request=%d entries) — workflow structure changed; update this test",
			len(blocks["push:"]), len(blocks["pull_request:"]))
	}

	// Every guarded tree must appear in BOTH filters.
	for _, want := range []string{
		"scripts/route-command.sh", // router suite
		"scripts/salvage-verdict.sh",
		"scripts/opencode-cli/**", // runsh suite (tests/gharouter/runsh_test.go)
		"tests/**",                // all suites incl. tests/workflows
		"go.mod",                  // toolchain/dependency changes
		".github/workflows/**",    // invariant suite's subject
		"templates/**",            // aisync suite's subject
		"consumers/**",            // aisync suite's subject
	} {
		for _, trigger := range []string{"push:", "pull_request:"} {
			found := false
			for _, p := range blocks[trigger] {
				if p == want {
					found = true
					break
				}
			}
			if !found {
				t.Errorf("test-router.yml: `%s` trigger's paths filter is missing %q.\n"+
					"A PR touching only that tree would skip the `test` job, so any "+
					"tests/workflows invariant it violates merges silently — the exact "+
					"gap that let workflow-file changes ship without CI execution. "+
					"%s filter entries: %v", trigger, want, trigger, blocks[trigger])
			}
		}
	}
}

// TestPrReviewSalvageRetryFlowLocked asserts the salvage/retry design stays
// coherent:
//
//   - The retry step ("Run OpenCode (bounded retry)") runs ONLY when the
//     first check found no verdict (delivered == 'false') AND salvage did not
//     succeed. The `!= 'true'` (not `== 'false'`) comparison is deliberate:
//     a salvage step that crashed on a transient API failure leaves
//     salvaged UNSET, and the retry must still proceed. This test fails if
//     someone "simplifies" the condition to `== 'false'` (which would skip
//     the retry on the exact transient-failure class it exists for) or drops
//     the delivered guard (which would re-run the LLM on every successful
//     review, doubling cost).
//   - The salvage step must tolerate its own failure (continue-on-error) so
//     a gh/API blip cannot fail the job outright — the retry owns the
//     recovery.
//   - The script emits salvaged=false up-front (before the POST), so an
//     unset output from a crashed step still means "did not salvage".
func TestPrReviewSalvageRetryFlowLocked(t *testing.T) {
	body := readWorkflowFile(t, invRoot(t), "pr-review.yml")

	checkStep := stepBlock(body, "Check verdict delivered")
	if checkStep == "" {
		t.Fatal("pr-review.yml: no 'Check verdict delivered' step found — the salvage/retry flow requires it")
	}
	if !strings.Contains(checkStep, "check-verdict.sh") {
		t.Errorf("pr-review.yml: 'Check verdict delivered' must delegate to scripts/check-verdict.sh, " +
			"which sets delivered=review|comment|false (the two-channel contract of #49/#46)")
	}

	salvageStep := stepBlock(body, "Salvage dumped verdict")
	if salvageStep == "" {
		t.Fatal("pr-review.yml: no 'Salvage dumped verdict' step found")
	}
	if !strings.Contains(salvageStep, "continue-on-error: true") {
		t.Errorf("pr-review.yml: 'Salvage dumped verdict' must tolerate its own failure (continue-on-error) so " +
			"a transient gh/API blip cannot fail the job — the retry step owns the recovery")
	}
	if !strings.Contains(salvageStep, `delivered != 'review'`) {
		t.Errorf("pr-review.yml: 'Salvage dumped verdict' must gate on delivered != 'review' " +
			"(a comment-channel verdict still deserves an upgrade attempt to an official review)")
	}
	if !strings.Contains(salvageStep, "salvage-verdict.sh") {
		t.Errorf("pr-review.yml: 'Salvage dumped verdict' must invoke scripts/salvage-verdict.sh")
	}

	retryStep := stepBlock(body, "Run OpenCode (bounded retry)")
	if retryStep == "" {
		t.Fatal("pr-review.yml: no 'Run OpenCode (bounded retry)' step found")
	}
	// The retry condition is the security-critical guard. `!= 'true'`
	// (rather than `== 'false'`) tolerates an unset output from a crashed
	// salvage step; the delivered guard prevents a wasted LLM re-run when the
	// verdict already landed.
	if !strings.Contains(retryStep, `delivered == 'false'`) {
		t.Errorf("pr-review.yml: retry step must gate on delivered == 'false' (skip when the verdict landed)")
	}
	if !strings.Contains(retryStep, `salvaged != 'true'`) {
		t.Errorf("pr-review.yml: retry step must gate on salvaged != 'true' (NOT == 'false') so a salvage step " +
			"that crashed on a transient API failure (leaving salvaged unset) still proceeds to the retry")
	}

	// C4: the post-retry salvage pass must ALSO gate on salvaged != 'true'.
	// When the first salvage succeeds, posting an official review does not
	// remove the dumped comment, so an ungated post-retry run would POST A
	// DUPLICATE review on the salvage happy path. The check targets the step's
	// `if:` directive line specifically (not the whole block — a comment
	// mentioning the gate must not satisfy it).
	postRetry := stepBlock(body, "Salvage dumped verdict (after retry)")
	if postRetry == "" {
		t.Fatal("pr-review.yml: no 'Salvage dumped verdict (after retry)' step found")
	}
	if got := stepIfDirective(postRetry); got == "" {
		t.Errorf("pr-review.yml: 'Salvage dumped verdict (after retry)' has no `if:` directive")
	} else {
		if !strings.Contains(got, `delivered == 'false'`) {
			t.Errorf("pr-review.yml: post-retry salvage if: must gate on delivered == 'false', got %q", got)
		}
		if !strings.Contains(got, `salvaged != 'true'`) {
			t.Errorf("pr-review.yml: post-retry salvage if: must gate on salvaged != 'true' — otherwise a successful "+
				"first salvage (which does not remove the dumped comment) triggers a DUPLICATE official review on "+
				"every PR; got %q", got)
		}
	}

	// PR #69 (LLMSafeSpaces #1763 comment 6309172907): the retry family must
	// ALSO carry the cancellation guard and the structural-failure gate.
	// `!cancelled()`: with cancel-in-progress superseding a run mid-flight,
	// the old `always()` fired the retry DURING teardown — observed as a
	// 264s zombie re-running the review on an already-dead run. The
	// run_minutes disjunct: 42% of first-pass failures die <60s (startup
	// asserts, quota 429 storms) with an observed retry rescue rate of 0%;
	// the gate requires a first pass that lived >= 3 minutes, failing open
	// when check-verdict could not measure (run_minutes unset).
	for _, stepName := range []string{"Run OpenCode (bounded retry)", "Salvage dumped verdict (after retry)"} {
		block := stepBlock(body, stepName)
		if block == "" {
			t.Fatalf("pr-review.yml: no %q step found", stepName)
		}
		got := stepIfDirective(block)
		if got == "" {
			t.Errorf("pr-review.yml: %q has no `if:` directive", stepName)
			continue
		}
		if !strings.Contains(got, "!cancelled()") {
			t.Errorf("pr-review.yml: %q if: must carry !cancelled() — always() fires the LLM retry during "+
				"supersession teardown (the 264s zombie, run 39529721655); got %q", stepName, got)
		}
		if !strings.Contains(got, `steps.check-verdict.outputs.run_minutes == ''`) {
			t.Errorf("pr-review.yml: %q if: must carry the run_minutes == '' fail-open disjunct — without it an "+
				"unmeasurable run (jobs API failure) silently disables the retry entirely; got %q", stepName, got)
		}
		if !strings.Contains(got, "fromJSON(steps.check-verdict.outputs.run_minutes) >= 3") {
			t.Errorf("pr-review.yml: %q if: must carry the >= 3 structural-failure gate — instant/short first-pass "+
				"deaths (startup asserts, quota 429s) have a 0%% observed retry rescue rate; got %q", stepName, got)
		}
	}

	// PR #69: the warm-cache step must stay best-effort and preflight-gated.
	// A cache miss that fails the step fails the review for zero reason, and
	// a structurally refused author must not provision caches either.
	cacheStep := stepBlock(body, "Warm Go caches")
	if cacheStep == "" {
		t.Fatal("pr-review.yml: no 'Warm Go caches' step found — the cold-compile premium (134s/113s hard-measured, " +
			"#1763 comment 6309172907) returns on every suite-running round without it")
	}
	if !strings.Contains(cacheStep, "continue-on-error: true") {
		t.Errorf("pr-review.yml: 'Warm Go caches' must be continue-on-error — a cache miss must never fail the review")
	}
	if !strings.Contains(cacheStep, `steps.preflight.outputs.author_allowed != 'false'`) {
		t.Errorf("pr-review.yml: 'Warm Go caches' must gate on the preflight author check — refused authors get no side effects")
	}
	if !strings.Contains(cacheStep, "actions/cache@") {
		t.Errorf("pr-review.yml: 'Warm Go caches' must use actions/cache (SHA-pinned per TestActionRefsAreSHAPinnedOrDeclaredReusable)")
	}
}

// stepIfDirective returns the step's `if:` directive line, or "" if none.
// Skips comments, blank lines, and other leading directives (the step name,
// id:, continue-on-error:, env:, uses:, run:) that may precede the if:.
func stepIfDirective(block string) string {
	for _, line := range strings.Split(strings.TrimPrefix(block, "\n"), "\n") {
		trimmed := strings.TrimSpace(line)
		switch {
		case trimmed == "", strings.HasPrefix(trimmed, "#"),
			strings.HasPrefix(trimmed, "- name:"),
			strings.HasPrefix(trimmed, "id:"),
			strings.HasPrefix(trimmed, "continue-on-error:"),
			strings.HasPrefix(trimmed, "env:"),
			strings.HasPrefix(trimmed, "uses:"),
			strings.HasPrefix(trimmed, "run:"),
			strings.HasPrefix(trimmed, "with:"):
			continue
		case strings.HasPrefix(trimmed, "if:"):
			return trimmed
		default:
			return ""
		}
	}
	return ""
}

// TestStepIfDirectiveNegativeCase locks stepIfDirective itself: a gate
// expressed only in a comment (not the if: directive) must FAIL the matcher,
// and a gate dropped from the if: line must FAIL. This mirrors the negative-
// case fixtures of the other verify-step tests so a regression that re-
// broadens the matcher to block-substring matching is caught.
func TestStepIfDirectiveNegativeCase(t *testing.T) {
	tests := []struct {
		name        string
		block       string
		wantIf      bool
		wantAny     string
		wantMissing bool
	}{
		{
			name: "gate only in comment, no if directive",
			block: `
      - name: Salvage dumped verdict (after retry)
        # must gate on salvaged != 'true'
        env:
          PR_HEAD_SHA: x
        run: salvage-verdict.sh
`,
			wantIf:  false,
			wantAny: "",
		},
		{
			name: "if present but missing salvaged guard",
			block: `
      - name: Salvage dumped verdict (after retry)
        id: salvage-retry
        continue-on-error: true
        if: always() && steps.check-verdict.outputs.delivered == 'false'
        env:
          PR_HEAD_SHA: x
        run: salvage-verdict.sh
`,
			// The matcher must REJECT this: the guard is absent. wantIf true
			// asserts the directive is found; wantMissing asserts it lacks
			// the salvaged guard.
			wantIf:      true,
			wantAny:     `salvaged != 'true'`,
			wantMissing: true,
		},
		{
			name: "correct gate present",
			block: `
      - name: Salvage dumped verdict (after retry)
        id: salvage-retry
        continue-on-error: true
        if: always() && steps.check-verdict.outputs.delivered == 'false' && steps.salvage.outputs.salvaged != 'true'
        env:
          PR_HEAD_SHA: x
        run: salvage-verdict.sh
`,
			wantIf:  true,
			wantAny: `salvaged != 'true'`,
		},
	}
	for _, tc := range tests {
		t.Run(tc.name, func(t *testing.T) {
			directive := stepIfDirective(tc.block)
			if tc.wantIf {
				if directive == "" {
					t.Fatalf("expected an if: directive, got none")
				}
				if tc.wantMissing {
					if strings.Contains(directive, tc.wantAny) {
						t.Errorf("if: directive %q must NOT contain %q (this is the negative fixture)", directive, tc.wantAny)
					}
				} else if !strings.Contains(directive, tc.wantAny) {
					t.Errorf("if: directive %q must contain %q", directive, tc.wantAny)
				}
			} else if directive != "" {
				t.Errorf("expected no if: directive, got %q", directive)
			}
		})
	}
}

// TestLLMSafeSpacesForksMergeAndPrReview asserts the llmsafespaces consumer
// config keeps its consumer-specific prompts in the `forked:` list. The
// propagate render overwrites any prompt NOT listed as forked with the
// generic template — LLMSafeSpaces' merge.md carries the head-SHA-pinned
// /merge approval gate (PR #914) that the template does not, and its
// pr-review.md carries the #790-gated verdict rules. Dropping either from the
// forked list silently undoes that hardening on the next propagate render
// (the v0.2.12 incident: merge.md was rendered-over and lost the head-SHA
// bullet).
func TestLLMSafeSpacesForksMergeAndPrReview(t *testing.T) {
	root := invRoot(t)
	b, err := os.ReadFile(filepath.Join(root, "consumers", "llmsafespaces.yaml"))
	if err != nil {
		t.Fatalf("read consumers/llmsafespaces.yaml: %v", err)
	}
	cfg := string(b)
	for _, f := range []string{"merge.md", "pr-review.md", "renovate-analysis.md"} {
		if !strings.Contains(cfg, "  - "+f) {
			t.Errorf("consumers/llmsafespaces.yaml: %s is NOT in the `forked:` list — propagate will render "+
				"the generic template over LLMSafeSpaces' consumer-specific content on the next sync", f)
		}
	}
}

// TestConsumerConfigFilesAreInPropagateMatrix is the REVERSE direction of
// TestPropagateMatrixConsumersHaveConfigFiles: every consumers/*.yaml
// except the self-dogfood ai-workflows.yaml must appear in the hardcoded
// propagate matrix. The matrix is a literal list — consumer discovery does
// NOT read consumers/ — so a config without a matrix entry silently never
// receives sync PRs (pin/prompt drift), the exact incident class the
// ragnaalbum onboarding almost shipped.
func TestConsumerConfigFilesAreInPropagateMatrix(t *testing.T) {
	root := invRoot(t)
	wf := readWorkflowFile(t, root, "propagate.yml")
	m := regexp.MustCompile(`consumer:\s*\[([^\]]+)\]`).FindSubmatch([]byte(wf))
	if m == nil {
		t.Fatal("propagate matrix not found")
	}
	matrix := string(m[1])
	matrixTokens := map[string]bool{}
	for _, tok := range strings.Split(matrix, ",") {
		matrixTokens[strings.TrimSpace(tok)] = true
	}
	entries, err := os.ReadDir(filepath.Join(root, "consumers"))
	if err != nil {
		t.Fatalf("read consumers/: %v", err)
	}
	allowlist := map[string]bool{"ai-workflows": true} // self-dogfood: the dogfood-bump job, not the matrix
	for _, e := range entries {
		name := strings.TrimSuffix(e.Name(), ".yaml")
		if e.IsDir() || !strings.HasSuffix(e.Name(), ".yaml") || allowlist[name] {
			continue
		}
		if !matrixTokens[name] {
			t.Errorf("consumers/%s.yaml has no propagate matrix entry in .github/workflows/propagate.yml — the consumer will silently never receive sync PRs", name)
		}
	}
}

// TestTrustedAppBotsTokenBypassWiring locks the trusted-app-bot auth bypass
// into both actor-bearing reusable workflows (pr-review.yml: PR author;
// ai-comment.yml: commenter). App-bot accounts can never be collaborators
// (getCollaboratorPermissionLevel returns 'none' for them), so the opencode
// CLI's startup assertPermissions() refuses their events pre-LLM. The ONLY
// assert bypass is the TOKEN env var (useEnvGithubToken() reads
// process.env["TOKEN"]); the bypass must stay routed through the authmode
// step so TOKEN is EMPTY — falsy in JS, assert still enforcing — for every
// actor not on the caller's trusted_app_bots list. A direct
// `TOKEN: ${{ secrets.GITHUB_TOKEN }}` here would disable the assert for
// ALL actors, including outside contributors.
func TestTrustedAppBotsTokenBypassWiring(t *testing.T) {
	for _, wf := range []string{"pr-review.yml", "ai-comment.yml"} {
		body := readWorkflowFile(t, invRoot(t), wf)

		if !strings.Contains(body, "trusted_app_bots:") {
			t.Errorf("%s: no `trusted_app_bots:` input declared.\n"+
				"Without the input, callers cannot admit app-bot actors and the "+
				"assert structurally refuses every bot event.", wf)
		}
		if !strings.Contains(body, `default: "[]"`) {
			t.Errorf("%s: `trusted_app_bots:` input must default to \"[]\".\n"+
				"A non-empty default would silently bypass the assert for bots no "+
				"caller ever listed.", wf)
		}
		if !strings.Contains(body, "id: authmode") || !strings.Contains(body, "trusted-bot-auth.sh") {
			t.Fatalf("%s: the authmode step routing trusted-bot-auth.sh is missing.\n"+
				"The TOKEN bypass must be computed per-actor by the script "+
				"(fail-closed, exported via GITHUB_ENV), never inlined in the workflow.", wf)
		}
		// The bypass rides GITHUB_ENV (composite inner steps drop caller
		// step env — run 39373330689); a step-level TOKEN: would be dead
		// code that misleads. Neither workflow may carry one.
		for _, line := range strings.Split(body, "\n") {
			if strings.HasPrefix(strings.TrimSpace(line), "TOKEN:") {
				t.Errorf("%s: step-level `TOKEN:` env found — the composite action's inner Run opencode step drops caller step env; the bypass must ride GITHUB_ENV from trusted-bot-auth.sh (run 39373330689).", wf)
			}
		}
	}

	// The pr-review pre-flight must pass TRUSTED_APP_BOTS through — otherwise
	// it classifies a trusted bot as a doomed author and blocks before the
	// action ever runs.
	pr := readWorkflowFile(t, invRoot(t), "pr-review.yml")
	if !strings.Contains(pr, "TRUSTED_APP_BOTS: ${{ inputs.trusted_app_bots }}") {
		t.Errorf("pr-review.yml: pre-flight step does not pass TRUSTED_APP_BOTS through.\n" +
			"author-permission.sh needs the list to admit trusted bots that the " +
			"TOKEN bypass lets through.")
	}
}

// TestTrustedBotAuthScriptShape asserts the static fail-closed contract of
// scripts/trusted-bot-auth.sh: malformed list JSON must resolve to
// not-trusted (empty TOKEN), membership must be exact-login (jq index, no
// globbing), and a trusted actor must receive the GITHUB_TOKEN passthrough.
func TestTrustedBotAuthScriptShape(t *testing.T) {
	path := filepath.Join(invRoot(t), "scripts", "trusted-bot-auth.sh")
	info, err := os.Stat(path)
	if err != nil {
		t.Fatalf("scripts/trusted-bot-auth.sh missing: %v", err)
	}
	if info.Mode()&0o111 == 0 {
		t.Errorf("scripts/trusted-bot-auth.sh is not executable — the workflow step `run:` requires the exec bit.")
	}
	src, err := os.ReadFile(path)
	if err != nil {
		t.Fatalf("reading trusted-bot-auth.sh: %v", err)
	}
	body := string(src)

	if !strings.Contains(body, `jq -e 'type == "array"'`) {
		t.Errorf("trusted-bot-auth.sh: missing the JSON-array validation arm.\n" +
			"Without it a malformed list could be coerced into a bogus match " +
			"instead of failing closed.")
	}
	if !strings.Contains(body, `jq -e --arg actor "${ACTOR}" --argjson defaults "${DEFAULT_TRUSTED_APP_BOTS}" 'index($actor) != null or ($defaults | index($actor) != null)'`) {
		t.Errorf("trusted-bot-auth.sh: membership test must be exact-login jq index over the caller list UNION the sourced default set — no globs, no substring matches.")
	}
	if !strings.Contains(body, `. "$(dirname "$0")/default-trusted-bots.sh"`) {
		t.Errorf("trusted-bot-auth.sh: must source scripts/default-trusted-bots.sh — the default-trusted set (this pipeline's propagation bot) lives there as the single source of truth.")
	}
	if !strings.Contains(body, `emit "${GITHUB_TOKEN:-}"`) {
		t.Errorf("trusted-bot-auth.sh: trusted arm must pass through GITHUB_TOKEN verbatim — never any other token source.")
	}
	// The runtime mechanism: TOKEN must ride GITHUB_ENV — composite action
	// inner steps that declare their own env: block DROP the calling step's
	// env (live-verified run 39373330689: step TOKEN never reached the CLI;
	// GITHUB_ENV exports do). A bypass that only emits GITHUB_OUTPUT is
	// wired-but-dead.
	if !strings.Contains(body, `printf 'TOKEN=%s\n' "${GITHUB_TOKEN}" >> "${GITHUB_ENV}"`) {
		t.Errorf("trusted-bot-auth.sh: trusted arm must export TOKEN via GITHUB_ENV — step-level env on the uses: call is dropped by the composite action's inner Run opencode step (run 39373330689).")
	}
}

// TestAuthorPermissionTrustedBotArm asserts author-permission.sh carries the
// trusted-bot admit arm: without it the same-source collaborator check
// classifies trusted bots as doomed authors and the pre-flight blocks the
// run before the TOKEN bypass can do its job.
func TestAuthorPermissionTrustedBotArm(t *testing.T) {
	src, err := os.ReadFile(filepath.Join(invRoot(t), "scripts", "author-permission.sh"))
	if err != nil {
		t.Fatalf("reading author-permission.sh: %v", err)
	}
	body := string(src)
	if !strings.Contains(body, `jq -e --arg author "${PR_AUTHOR}" --argjson defaults "${DEFAULT_TRUSTED_APP_BOTS}" 'index($author) != null or ($defaults | index($author) != null)'`) {
		t.Errorf("scripts/author-permission.sh: missing the TRUSTED_APP_BOTS-union-defaults admit arm.\n" +
			"Trusted-bot PR authors would be pre-flight-blocked as 'none'-permission " +
			"despite the TOKEN bypass admitting them at the action step.")
	}
	if !strings.Contains(body, `. "$(dirname "$0")/default-trusted-bots.sh"`) {
		t.Errorf("scripts/author-permission.sh: must source scripts/default-trusted-bots.sh — the default-trusted set lives there as the single source of truth.")
	}
	// Wrong-type caller JSON (a string, not an array) must fail closed: jq
	// index() degrades to SUBSTRING matching on string input, so without
	// the guard "x-my-app[bot]-x" admits author my-app[bot]. Same guard as
	// trusted-bot-auth.sh; behavioral lock:
	// TestAuthorPermission_NonArrayCallerListFailsClosed.
	if !strings.Contains(body, `jq -e 'type == "array"'`) {
		t.Errorf("scripts/author-permission.sh: missing the JSON-array type guard on TRUSTED_APP_BOTS — wrong-type input substring-coerces the admit arm (admits unintended authors).")
	}
}

// TestDogfoodBumpHasPatFallback locks the #50 workaround: the dogfood-bump
// push must retry with AI_WORKFLOWS_PAT when the app-token push is refused
// with the workflows-permission 403 (the installation pushes workflow files
// to all consumer repos fine but is refused on THIS repo until its
// repository-access selection includes it). Without the fallback, every tag
// push dies at "Open dogfood-bump PR" and the pins must be bumped by hand.
func TestDogfoodBumpHasPatFallback(t *testing.T) {
	body := readWorkflowFile(t, invRoot(t), "propagate.yml")
	block := extractJobBlock(body, "dogfood-bump")
	if block == "" {
		t.Fatal("propagate.yml: no 'dogfood-bump' job found")
	}
	for _, want := range []string{
		`PAT: ${{ secrets.AI_WORKFLOWS_PAT }}`,
		"push_as",
		// The retry must only fire on the #50 refusal signature — anything
		// else (network error, a PAT-scope refusal, ...) must fall through
		// to the loud-failure branch below, never burn a pointless retry.
		`grep -q 'without .workflows. permission' /tmp/dogfood-push.err`,
		`push_as "$PAT"`,
		`export GH_TOKEN="$PUSH_TOKEN"`,
		// The corrected credential hand-off: set-url REPLACES origin's URL,
		// and the checkout-persisted GITHUB_TOKEN extraheader MUST be
		// cleared on every push — a persisted Authorization header
		// supersedes URL-embedded credentials, making any URL hand-off a
		// no-op until it is neutralized (review round 2; executable half:
		// TestDogfoodPushAuthorizationFollowsSetUrlUnderPersistedExtraheader).
		"git remote set-url origin",
		`git -c http.https://github.com/.extraheader= `,
		// The loud-failure branch must survive any fallback evolution.
		"cat /tmp/dogfood-push.err >&2",
		"exit 1",
	} {
		if !strings.Contains(block, want) {
			t.Errorf("propagate.yml dogfood-bump: missing %q — the #50 PAT-fallback is gone or degraded; tag pushes die at 'Open dogfood-bump PR' again.", want)
		}
	}
	// The ORIGINAL broken hand-off is forbidden: a global url.<base>.insteadOf
	// rewrite accumulates section keys across attempts (the second
	// --replace-all APPENDS — the bases differ by embedded token), and git's
	// equal-length insteadOf tie-breaking resolves to the FIRST rewrite, so
	// the PAT retry re-authenticates as the app token and fails identically
	// (review round 1). TestDogfoodPushFallbackAuthenticatesWithPat is the
	// executable half of this lock.
	if strings.Contains(block, ".insteadOf") {
		t.Errorf("propagate.yml dogfood-bump: uses an insteadOf rewrite for the push credential — the append-only accumulation sent the PAT retry through the app token. Use `git remote set-url` per attempt (see push_as).")
	}
}

// TestDefaultTrustedBotsShape pins scripts/default-trusted-bots.sh as the
// constrained single source of trust: assignments-only (no set/echo/output
// — it is sourced under the callers' set -euo pipefail), and a valid JSON
// array of exact app-bot logins containing the propagation bot.
func TestDefaultTrustedBotsShape(t *testing.T) {
	root := invRoot(t)
	path := filepath.Join(root, "scripts", "default-trusted-bots.sh")
	b, err := os.ReadFile(path)
	if err != nil {
		t.Fatalf("scripts/default-trusted-bots.sh missing: %v", err)
	}
	body := string(b)
	for _, forbidden := range []string{"set -", "echo ", "printf "} {
		if strings.Contains(body, forbidden) {
			t.Errorf("scripts/default-trusted-bots.sh must be assignments-only (it is sourced under set -euo pipefail); found %q.", forbidden)
		}
	}
	re := regexp.MustCompile(`(?m)^DEFAULT_TRUSTED_APP_BOTS='([^']*)'$`)
	m := re.FindStringSubmatch(body)
	if m == nil {
		t.Fatal("scripts/default-trusted-bots.sh: no DEFAULT_TRUSTED_APP_BOTS='[...]' assignment found.")
	}
	cmd := exec.Command("bash", "-c", `printf '%s' "$1" | jq -e 'type == "array"'`, "_", m[1])
	if err := cmd.Run(); err != nil {
		t.Errorf("DEFAULT_TRUSTED_APP_BOTS is not a valid JSON array: %q", m[1])
	}
	if !strings.Contains(m[1], `"ai-workflows-propagation[bot]"`) {
		t.Errorf("DEFAULT_TRUSTED_APP_BOTS must contain the exact login \"ai-workflows-propagation[bot]\" (this pipeline's propagation bot): %q", m[1])
	}
}

// TestPrReviewCallerContractHeader pins the caller-contract header (the
// block consumers copy): the job-level-skip sentence must NOT name
// ai-workflows-propagation[bot] — it is default-TRUSTED
// (scripts/default-trusted-bots.sh), and the header asserting the
// superseded skip model would send consumers to add pointless (or
// harmful) caller filters for it.
func TestPrReviewCallerContractHeader(t *testing.T) {
	body := readWorkflowFile(t, invRoot(t), "pr-review.yml")
	header := body
	if idx := strings.Index(header, "\nname:"); idx >= 0 {
		header = header[:idx]
	}
	// The header is a comment block: unwrap comment prefixes and line
	// breaks so a sentence wrapped across commented lines still matches.
	normalized := strings.ReplaceAll(header, "\n# ", " ")
	normalized = strings.Join(strings.Fields(normalized), " ")
	skipSentence := regexp.MustCompile(`skips automation bots \(([^)]*)\)`).FindStringSubmatch(normalized)
	if skipSentence == nil {
		t.Fatal("pr-review.yml: caller-contract header's 'skips automation bots (...)' sentence not found — header structure changed; update this test.")
	}
	if strings.Contains(skipSentence[1], "ai-workflows-propagation") {
		t.Errorf("pr-review.yml: the header's job-level-skip list names ai-workflows-propagation — the bot is default-TRUSTED (scripts/default-trusted-bots.sh), never skipped; consumers reading the contract would filter for it.")
	}
	if !strings.Contains(normalized, "scripts/default-trusted-bots.sh") {
		t.Errorf("pr-review.yml: the header should point default trust at scripts/default-trusted-bots.sh so callers can find the rationale.")
	}
}

// TestAuthDocsAssertDefaultTrust pins the trust-model documentation in the
// workflows: no comment may assert the superseded caller-only model (a bot
// ONLY via trusted_app_bots), and the authmode/preflight comments must point
// readers at scripts/default-trusted-bots.sh — the single source of trust
// truth, so a future reader of any one file learns the actual model.
func TestAuthDocsAssertDefaultTrust(t *testing.T) {
	root := invRoot(t)
	superseded := []string{
		"ONLY way a bot gets in",
		"Trust stays caller-owned",
		"Trust decision stays caller-owned",
		"only for actors on the caller's trusted_app_bots allowlist",
	}
	files := []string{"pr-review.yml", "ai-comment.yml", "build-opencode-cli.yml"}
	contents := map[string]string{}
	for _, f := range files {
		b, err := os.ReadFile(filepath.Join(root, ".github", "workflows", f))
		if err != nil {
			t.Fatalf("read %s: %v", f, err)
		}
		// Unwrap comment blocks like TestPrReviewCallerContractHeader so
		// wrapped sentences are checked as sentences.
		normalized := strings.Join(strings.Fields(strings.ReplaceAll(string(b), "\n# ", " ")), " ")
		contents[f] = normalized
		for _, phrase := range superseded {
			if strings.Contains(normalized, phrase) {
				t.Errorf("%s: comment asserts the superseded caller-only trust model (%q) — the default-trusted set (scripts/default-trusted-bots.sh) also admits bots; update the text.", f, phrase)
			}
		}
	}
	for _, f := range []string{"pr-review.yml", "ai-comment.yml"} {
		if !strings.Contains(contents[f], "scripts/default-trusted-bots.sh") {
			t.Errorf("%s: the authmode/preflight comments must reference scripts/default-trusted-bots.sh (the single source of trust truth), like the caller-contract header does.", f)
		}
	}
}

// TestWorkflowIfDirectivesNeverUseBareIndicator is the regression lock for
// the 4f1f1a1 incident (PR #69 r1 review): "restoring" an `if:` directive
// to the bare-expression form `if: !cancelled() && ...` made GitHub's
// parser reject the ENTIRE workflow file — a leading `!` lexes as a YAML
// TAG (as do the other c-indicator first characters: & * [ ] { } , # | >
// ' " % @), and push run 39683073735 was a zero-job startup failure whose
// display name was the raw file path. Every workflow test in this repo is
// text-based, so the suite stayed green while the file was unloadable.
// Rule: a bare (unquoted, non-${{ }}) `if:` value must not begin with a
// YAML indicator character; wrap it in ${{ }} (or quote it) instead.
func TestWorkflowIfDirectivesNeverUseBareIndicator(t *testing.T) {
	ifRE := regexp.MustCompile(`(?m)^(\s*(?:-\s+)?if:)(\s*)(.*)$`)
	// c-indicators per YAML 1.2 spec that break plain-scalar parsing when
	// they appear as the FIRST character of the value.
	indicators := "!&*[]{},#|>'\"%@`"
	// Block-scalar intros (|, >, |-, |+, >2, …) are VALID as the whole
	// value — the scalar body follows on the next lines (self-ai-comment.yml).
	blockScalar := regexp.MustCompile(`^[|>][+-]?[0-9]*$`)
	bad := 0
	for _, f := range workflowFiles(t, invRoot(t)) {
		b, err := os.ReadFile(f)
		if err != nil {
			t.Fatalf("read %s: %v", f, err)
		}
		for i, line := range strings.Split(string(b), "\n") {
			m := ifRE.FindStringSubmatch(line)
			if m == nil {
				continue
			}
			value := strings.TrimSpace(m[3])
			if value == "" || blockScalar.MatchString(value) {
				continue
			}
			wrapped := strings.HasPrefix(value, "${{")
			quoted := strings.HasPrefix(value, "'") || strings.HasPrefix(value, `"`)
			if wrapped || quoted {
				continue
			}
			if strings.ContainsRune(indicators, rune(value[0])) {
				t.Errorf("%s:%d: bare `if:` value starts with YAML indicator %q — GitHub rejects the whole file (startup-failure class, run 39683073735); wrap in ${{ }} or quote:\n  %s",
					f, i+1, string(value[0]), strings.TrimSpace(line))
				bad++
			}
		}
	}
	if bad == 0 {
		// Sanity: the repo has dozens of if: directives; a scanning blind
		// spot would make this lock vacuous.
		total := 0
		for _, f := range workflowFiles(t, invRoot(t)) {
			b, _ := os.ReadFile(f)
			total += len(ifRE.FindAllStringIndex(string(b), -1))
		}
		if total < 20 {
			t.Fatalf("scanner sanity: only %d if: directives found across workflows — the scan has gone blind", total)
		}
	}
}

// TestPropagateClosesSupersededSyncPRs locks the stack-hygiene contract:
// opening a new sync PR (consumer legs) or dogfood-bump PR must auto-close
// every older sync PR it supersedes (and delete the dead branch). Before
// this, each release stacked a stale PR per repo — the 13-repo fleet
// accumulated ~100 of them before a manual sweep.
func TestPropagateClosesSupersededSyncPRs(t *testing.T) {
	body := readWorkflowFile(t, invRoot(t), "propagate.yml")

	syncStep := stepBlock(body, "Open sync PR")
	if syncStep == "" {
		t.Fatal("propagate.yml: no 'Open sync PR' step — structure changed; update this test.")
	}
	dogfoodStep := stepBlock(body, "Open dogfood-bump PR")
	if dogfoodStep == "" {
		t.Fatal("propagate.yml: no 'Open dogfood-bump PR' step — structure changed; update this test.")
	}

	for name, sc := range map[string]struct {
		step  string
		patch string
	}{
		"consumer sync": {syncStep, `sync/ai-workflows-v`},
		"dogfood-bump":  {dogfoodStep, `sync/dogfood-pins-`},
	} {
		pattern := `test(\"^` + sc.patch + `\")`
		for _, want := range []string{
			"gh pr list --state open",
			pattern,
			`select(.headRefName != \"${BRANCH}\")`,
			"gh pr close \"$pr\" --delete-branch",
			"|| true",
		} {
			if !strings.Contains(sc.step, want) {
				t.Errorf("propagate.yml '%s': missing %q — the auto-close of superseded %s PRs is gone; releases will stack stale PRs again.", name, want, name)
			}
		}
	}
}

// topLevelEnvValue extracts `KEY: value` from a workflow's top-level `env:`
// block (the `env:` line starting at column 0, not a step-level one).
// Returns "" when the block or key is absent. Deliberately not a YAML
// parser — same trade-off as stepBlock.
func topLevelEnvValue(body, key string) string {
	inEnv := false
	for _, line := range strings.Split(body, "\n") {
		trimmed := strings.TrimSpace(line)
		if trimmed == "" || strings.HasPrefix(trimmed, "#") {
			continue
		}
		if inEnv && !strings.HasPrefix(line, "  ") {
			return "" // left the top-level env: block without finding key
		}
		if strings.HasPrefix(line, "env:") {
			inEnv = true
			continue
		}
		if inEnv {
			if k, v, ok := strings.Cut(trimmed, ": "); ok && k == key {
				return strings.Trim(v, `"'`)
			}
		}
	}
	return ""
}

// TestAIDefaultsAreCentralAndOverridable locks the central provider-default
// contract: every reusable workflow that runs OpenCode (1) declares the
// same workflow-level AI_DEFAULT_MODEL / AI_DEFAULT_API_BASE values, and
// (2) resolves the Run OpenCode step's env through `repo value || central
// default` fallback expressions.
//
// Why this exists: consumers happy with the fleet default model/endpoint
// configure nothing; a consumer that needs something different sets its own
// OPENAI_MODEL variable / OPENAI_API_BASE secret in its repo, which wins
// over the default. Model churn (frequent) is then a one-line edit in this
// repo instead of a variable/secret sweep across every consumer. The API
// key itself is deliberately NOT defaulted — it stays a per-repo secret
// (OPENAI_API_KEY), so the key's env line must never acquire an `||`
// fallback to a central value.
//
// The values live in four workflow files (not one shared file) because
// renovate-analysis.yml does no nested ai-workflows checkout to read a
// defaults file from — so this test is the drift guard across the copies.
func TestAIDefaultsAreCentralAndOverridable(t *testing.T) {
	const (
		wantModel    = "glm-5.3-flash"
		wantEndpoint = "https://ai.thekao.cloud/v1"
	)

	workflows := []string{"ai-comment.yml", "issue-opened.yml", "pr-review.yml", "renovate-analysis.yml"}
	root := invRoot(t)

	// wantExpr maps each env key of the Run OpenCode step to the required
	// expression. OPENAI_API_KEY must be the bare secret — no `||` default.
	wantExpr := map[string]struct {
		value      string
		forbidOrOr bool // the key line must NOT contain an `||` fallback
	}{
		"OPENAI_API_KEY:":  {value: "${{ secrets.OPENAI_API_KEY }}", forbidOrOr: true},
		"OPENAI_API_BASE:": {value: "${{ secrets.OPENAI_API_BASE || env.AI_DEFAULT_API_BASE }}"},
		"OPENAI_MODEL:":    {value: "${{ vars.OPENAI_MODEL || env.AI_DEFAULT_MODEL }}"},
	}

	for _, wf := range workflows {
		t.Run(wf, func(t *testing.T) {
			body := readWorkflowFile(t, root, wf)

			if got := topLevelEnvValue(body, "AI_DEFAULT_MODEL"); got != wantModel {
				t.Errorf("%s: top-level env AI_DEFAULT_MODEL = %q, want %q — "+
					"the central default drifted from the fleet value; update this test's "+
					"wantModel constant together with the workflow files", wf, got, wantModel)
			}
			if got := topLevelEnvValue(body, "AI_DEFAULT_API_BASE"); got != wantEndpoint {
				t.Errorf("%s: top-level env AI_DEFAULT_API_BASE = %q, want %q — "+
					"the central default drifted from the fleet value; update this test's "+
					"wantEndpoint constant together with the workflow files", wf, got, wantEndpoint)
			}

			// Every step that invokes OpenCode — "Run OpenCode" and any
			// follow-ups like pr-review.yml's "Run OpenCode (bounded retry)"
			// — must carry the fallbacks. An OpenCode step with bare
			// `secrets.OPENAI_API_BASE` / `vars.OPENAI_MODEL` would run
			// empty when the consumer sets no override.
			var steps []string
			for _, line := range strings.Split(body, "\n") {
				if strings.HasPrefix(line, "      - name: Run OpenCode") {
					steps = append(steps, strings.TrimPrefix(strings.TrimSpace(line), "- name: "))
				}
			}
			if len(steps) == 0 {
				t.Fatalf("%s: no 'Run OpenCode*' step found — workflow structure changed; update this test", wf)
			}

			for _, stepName := range steps {
				step := stepBlock(body, stepName)
				if step == "" {
					t.Fatalf("%s: stepBlock found nothing for %q", wf, stepName)
				}

				found := map[string]bool{}
				for _, line := range strings.Split(step, "\n") {
					trimmed := strings.TrimSpace(line)
					for key, req := range wantExpr {
						if !strings.HasPrefix(trimmed, key) {
							continue
						}
						found[key] = true
						if !strings.Contains(trimmed, req.value) {
							t.Errorf("%s: %q env %s = `%s`, want it to contain `%s` — "+
								"the central-default fallback was removed or rewritten; consumers that "+
								"unset the value would get an empty env instead of the fleet default",
								wf, stepName, key, trimmed, req.value)
						}
						if req.forbidOrOr && strings.Contains(trimmed, "||") {
							t.Errorf("%s: %q env %s contains an `||` fallback — "+
								"the API key must stay tied to each consumer repo (per-repo secret), "+
								"never defaulted to a central value", wf, stepName, key)
						}
					}
				}
				for key := range wantExpr {
					if !found[key] {
						t.Errorf("%s: %q step is missing env key %s entirely", wf, stepName, key)
					}
				}
			}
		})
	}
}

// TestPropagatePatchesForkedReviewerPrompt pins the forked-prompt contract
// patch (the PR LLMSafeSpaces#2033 lesson): the workflow upgrade can change
// what check-verdict.sh requires of verdict bodies, while forked consumers
// own their .github/prompts/ and the render step skips them — without this
// step the gate enforces a format the forked prompt never taught, and every
// review in the consumer goes red. The step must (a) run ai-sync patch-fork
// on the consumer's pr-review.md and (b) hard-gate the release on the ledger
// contract being present after the patch.
func TestPropagatePatchesForkedReviewerPrompt(t *testing.T) {
	body := readWorkflowFile(t, invRoot(t), "propagate.yml")

	if !strings.Contains(body, "Patch forked reviewer prompt (contract block)") {
		t.Fatal("propagate.yml: no 'Patch forked reviewer prompt (contract block)' step found — " +
			"forked consumers will ship with verdict formats the gate rejects (the v0.2.28/#2033 incident)")
	}
	for _, want := range []string{
		`patch-fork`,
		`grep -q 'REVIEW-LEDGER v1'`,
		`::error::`,
	} {
		if !strings.Contains(body, want) {
			t.Errorf("propagate.yml: fork-patch step is missing %q — the hard gate must refuse to ship a sync whose patched prompt lacks the ledger contract", want)
		}
	}
}
