# AI PR reviews

MicroCeph calls the [shared PR review workflow](https://github.com/canonical/openstack-agentic-skills/blob/dfcdcfa891477da6909341bf9078e80e6e3291e1/.github/workflows/review.md) from [pr-review.yaml](workflows/pr-review.yaml). It posts advisory findings as comments, not approvals or requests for changes.

## Request a review

Both `/review` and `/approve review` request the same advisory review. “Approve” authorizes the bot to review a revision; it does not approve the PR for merge. Only people with **write**, **maintain**, or **admin** access to MicroCeph can request a review.

- **PR by someone with write access or higher:** A non-draft PR is reviewed automatically when the triggering actor also has write access or higher. To request another review or review a draft, post `/review` as a PR conversation comment.
- **External contributor’s PR:** Post `/approve review FULL_HEAD_SHA`, replacing `FULL_HEAD_SHA` with the current 40-character head commit from the PR’s **Commits** tab. `/review FULL_HEAD_SHA` works too. Neither command works without the SHA on an external PR, and a new push requires fresh approval.
- **From the Actions tab:** Select **PR Review → Run workflow** and enter the PR number and full current head SHA. As with a comment, a stale SHA is rejected.

Put the command in its own comment, without quotes, code fences, or explanatory text. Leading and trailing whitespace is ignored.

## Repository setup

Configure `OPENROUTER_API_KEY` as an Actions secret available to this repository. The caller uses the shared `public-default` profile; no local model configuration or workflow compilation is required.

Under **Settings → Actions → Policies**, configure an active [workflow execution policy](https://docs.github.com/en/actions/how-tos/administer/control-workflow-execution) scoped to `.github/workflows/pr-review.yaml`. Allow `pull_request_target`, `issue_comment`, and `workflow_dispatch` under **Restrict events**. GitHub’s default public-repository policy blocks `pull_request_target`.
