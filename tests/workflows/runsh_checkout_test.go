package workflows

import (
	"strings"
	"testing"
)

// TestRunOpenCodeSitesCheckOutTheirScripts asserts every reusable workflow
// whose Run OpenCode step executes .ai-workflows/scripts/opencode-cli/run.sh
// first checks this repo out at .ai-workflows. renovate-analysis.yml gained
// the run.sh call (the self-hosted CLI delivery) without the checkout, so
// every scheduled run exited 127 with
// `.ai-workflows/scripts/opencode-cli/run.sh: No such file or directory`
// (LLMSafeSpaces and this repo's own self-renovate-analysis, every run).
func TestRunOpenCodeSitesCheckOutTheirScripts(t *testing.T) {
	root := invRoot(t)
	for _, wf := range reusableWorkflowsWithOpenCode {
		body := readWorkflowFile(t, root, wf)
		runAt := strings.Index(body, "run: .ai-workflows/scripts/opencode-cli/run.sh")
		if runAt < 0 {
			continue
		}
		checkout := stepBlock(body, "Checkout ai-workflows (pinned)")
		if checkout == "" {
			t.Errorf("%s runs .ai-workflows/scripts/opencode-cli/run.sh but has no 'Checkout ai-workflows (pinned)' step — the script does not exist on the runner", wf)
			continue
		}
		if !strings.Contains(checkout, "repository: lenaxia/ai-workflows") || !strings.Contains(checkout, "path: .ai-workflows") {
			t.Errorf("%s: 'Checkout ai-workflows (pinned)' must check out lenaxia/ai-workflows at path .ai-workflows", wf)
		}
		if strings.Index(body, "\n      - name: Checkout ai-workflows (pinned)") > runAt {
			t.Errorf("%s: the ai-workflows checkout must run before Run OpenCode", wf)
		}
		if !strings.Contains(body, "'.ai-workflows/") || !strings.Contains(body, ">> .git/info/exclude") {
			t.Errorf("%s: the nested .ai-workflows checkout must be excluded from the consumer index (issue #17 Bug B)", wf)
		}
	}
}

// TestRenovateAnalysisChecksOutItsOwnRef asserts renovate-analysis.yml (which
// takes no `version` input — the caller's `uses:` tag is the version) checks
// out the exact commit that defines the running job, so run.sh always
// matches the workflow that calls it.
func TestRenovateAnalysisChecksOutItsOwnRef(t *testing.T) {
	body := readWorkflowFile(t, invRoot(t), "renovate-analysis.yml")
	checkout := stepBlock(body, "Checkout ai-workflows (pinned)")
	if !strings.Contains(checkout, "ref: ${{ job.workflow_sha }}") {
		t.Errorf("renovate-analysis.yml: the ai-workflows checkout must pin `ref: ${{ job.workflow_sha }}` (the commit defining this job); got:\n%s", checkout)
	}
}
