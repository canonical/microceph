# AI PR reviews

MicroCeph calls the [shared PR review workflow](https://github.com/canonical/openstack-agentic-skills/blob/dfcdcfa891477da6909341bf9078e80e6e3291e1/.github/workflows/review.md) from [pr-review.yaml](workflows/pr-review.yaml). It posts advisory findings as comments, not approvals or requests for changes.

Configure `OPENROUTER_API_KEY` as an Actions secret available to this repository. The caller uses the shared `public-default` profile; no local model configuration or workflow compilation is required.

Under **Settings → Actions → Policies**, configure an active [workflow execution policy](https://docs.github.com/en/actions/how-tos/administer/control-workflow-execution) scoped to `.github/workflows/pr-review.yaml`. Allow `pull_request_target`, `issue_comment`, and `workflow_dispatch` under **Restrict events**. GitHub’s default public-repository policy blocks `pull_request_target`.

Non-draft public PRs are reviewed automatically when both the author and the triggering actor have write, maintain, or admin access. For an external contributor's PR, a maintainer can comment `/approve review FULL_HEAD_SHA`, replacing `FULL_HEAD_SHA` with the current 40-character PR head SHA. A new push requires fresh approval.

To request a review manually, run **Actions → PR Review → Run workflow** with the PR number and full current head SHA. A stale SHA is rejected.
