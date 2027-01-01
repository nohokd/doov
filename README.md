<p align="center">
  <img src="docs/mascot.png" alt="Doov, the knight crocodile" width="240" />
</p>

# DOOV

AI-powered GitHub PR reviews, repairs and merge queues. Self-hosted, multi-repository, Go + PostgreSQL.

- `OK` → eligible for merge queue; `MUST_FIX` → AI repair/challenge; `HUMAN_NEEDED` → maintainer decision.
- Drafts are ignored; new commits invalidate old reviews. Three automated repair rounds max.
- Parallel reviews and repairs on different PRs in one repository, with separate limits and a shared worker cap.
- FIFO queue, configurable batches (1–4 PRs), conflict repair, hotfix priority and optional limited emergency bypass.
- Optional read-only live dashboard at `/dashboard` and MCP API at `/mcp`.

## Setup

Start with a disposable repository. **Live writes and inference are disabled by default.** Production Docker/model isolation and real GitHub integration must be tested before enabling auto-merge. See the [operations reference](docs/operations.md) for the full details.

### 1. Create a GitHub App

In [GitHub Apps settings](https://github.com/settings/apps), create an app (e.g. Doov) for your account.

- Set the webhook URL to `https://your-doov-host.example/webhook`; enable webhooks and set a strong random secret (e.g. `openssl rand -hex 32`). Keep that secret.
- Repository permissions:
  - **Read:** Metadata, Pull requests, Actions.
  - **Read & write:** Checks, Issues and Contents for live review, labels and repairs/merges respectively. For advisory-only operation use read access where available.
- Subscribe to Pull requests, Push, Issue comments, Check run and Workflow run events.
- Generate a private key (.pem) on the app settings page. Save it securely.
- Install the App on selected repositories only. Record its numeric **App ID** and **installation ID** (the latter is in the installation settings URL or webhook payload). These are different.

[GitHub App setup docs](https://docs.github.com/en/apps/creating-github-apps/registering-a-github-app/registering-a-github-app).

### 2. Configure Doov

Clone Doov and copy the example configuration:

```sh
git clone https://github.com/nohokd/doov-ai.git
cd doov
cp doov.yaml local.yaml
```

In [doov.yaml](doov.yaml), replace the example repository, installation ID and branch. The target is mandatory; it need not be `main`.

```yaml
workers: 3
review_workers: 2
repair_workers: 2
repos:
  your-account/your-repository:
    installation: 12345 # GitHub App installation ID
    target: master      # your actual protected target
    live: false
    repair: false
    repair_prefix: feature/
    merge: false
    batch: 1
    prerequisites:
      - {name: unit, app: 15368} # replace with actual check name and producer App ID
    candidate:
      - {name: integration, app: 15368}
    allow_skip: []
```

Use the actual names/producer App IDs from GitHub check runs, not arbitrary status names. Keep the rest of the example configuration. Add more repositories under `repos` as needed.

`workers` caps all running jobs across repositories (1–32, default **2**, example **3**). `review_workers` covers reviews and verification; `repair_workers` covers fixes and conflict resolution. Each defaults to `workers` and can be set from 1 to `workers`. With the example, two reviews and one repair can run together, or one review and two repairs. Queue and other control jobs run exclusively within their repository. **Upgrading?** Stop all old instances before starting the new version. See [worker limits and upgrades](docs/operations.md#worker-limits-and-upgrades).

For the 100–200 PR merges/day goal, see the [local workload benchmark and capacity calculation](docs/operations.md#workload-and-capacity).

### 3. Set up CI

- Run prerequisite checks on each PR's **actual head SHA**.
- Trigger trusted candidate CI on pushes to `doov/candidate-*`, testing that exact commit (`github.sha`).
- Run full CI after each target push. Check names must be unique; only trust designated CI producers.
- Run untrusted PR/candidate code without secrets, write tokens, privileged caches or production access.

See [GitHub/CI trust requirements](docs/operations.md#github-setup-and-trust).

### 4. Protect the target branch

In each repository, go to **Settings → Rules → Rulesets → New branch ruleset**. Private repositories require a plan supporting branch rulesets (GitHub Pro, Team or Enterprise Cloud).

1. Create an **Active** ruleset targeting the exact configured branch.
2. Enable **Restrict updates**. In its bypass list add only your installed Doov GitHub App, with **Always allow** (Doov pushes its tested merge commit directly). Do not add people, admin roles or other bots.
3. Create a second Active ruleset for that branch with **Restrict deletions** and **Block force pushes**, and no bypass actors. Allow normal merge commits (no linear-history requirement).
4. Reserve `doov/**` for the Doov App, with a separate branch ruleset restricting creation, updates and deletion to that App.
5. Test the policy: ordinary developers cannot push or manually merge to the target; Doov can advance it with a normal fast-forward push after reviews and CI pass.

Doov enforces the required `doov/review` and prerequisite checks at the PR head and candidate checks at the combined commit. Do **not** add an incompatible branch rule requiring a GitHub PR-only merge or a PR-head review check on the different candidate SHA. Doov's narrowly scoped writer exception must not bypass force-push/deletion protection. [GitHub rulesets guide](https://docs.github.com/en/repositories/configuring-branches-and-merges-in-your-repository/managing-rulesets/creating-rulesets-for-a-repository).

### 5. Start the service

On a trusted host with Go 1.27.5+, Git and Docker, start a local PostgreSQL database (or use your own PostgreSQL 17+ instance):

```sh
export POSTGRES_PASSWORD="$(openssl rand -hex 24)"
docker compose up -d --wait postgres
export DATABASE_URL="postgres://doov:$POSTGRES_PASSWORD@127.0.0.1:55432/doov?sslmode=disable"
export GITHUB_APP_ID=12345 # replace with App ID
export GITHUB_PRIVATE_KEY_FILE=/secure/path/app.pem
export WEBHOOK_SECRET='<same secret configured in GitHub>'
export DASHBOARD_ACCESS_KEY="$(openssl rand -hex 32)" # optional
export MCP_ACCESS_KEY="$(openssl rand -hex 32)"       # optional
go run . -validate -config local.yaml
go run . -config local.yaml
```

For an external database use TLS. Store credentials in your deployment's secret manager, never in Git. Expose port 8080 through an HTTPS reverse proxy with WebSocket upgrades. Check `GET /health`, inspect webhook deliveries and open `/dashboard` with the access key. The example Compose app profile is for advisory testing only; it does **not** include agent execution.

### 6. Enable AI and live operation

For **one Coolify application with external PostgreSQL**, use the [UI setup and Dockerfile migration guide](docs/coolify.md) and `compose.prod.yaml`. Only the trusted broker receives model keys and Docker control (effectively host root). The app connects over a private Unix socket; agents run without external networking.

For [direct mode](docs/operations.md#model-boundary), drain old workers, rebuild and pin the agent by digest, supply the selected model keys to the isolated worker, and configure a separate default-deny network under `sandbox.providers` per provider. Both modes support independent `review_model` and `coding_model` choices. Keep keys out of YAML and test on synthetic code first.

Test a disposable draft PR, mark it ready, and check the review and dashboard. Enable `live: true` to publish checks/labels; create labels `doov:ok`, `doov:must-fix`, `doov:human-needed`, `doov:hotfix`. Enable `repair: true` only after reviewing repair permissions. Enable `merge: true` last, once branch restrictions and candidate CI have been verified. Restart to apply configuration changes.

## MCP (optional)

Connect an MCP client supporting Streamable HTTP to `https://your-doov-host.example/mcp`. Configure the header `Authorization: Bearer <MCP_ACCESS_KEY>` using your client's secret configuration. Five read-only tools expose overview, PR list/detail, merge queue and activity; see the [MCP reference](docs/operations.md#mcp-optional). Leaving the key unset disables the endpoint.

## Daily use

Open PRs as drafts, then mark them ready. Doov reviews every new head. Maintainers can comment:

- `/doov approve` – authorize a human-needed review.
- `/doov retry` – request a fresh review, including for a PR Doov hasn't tracked yet.
- `/doov hotfix` – request priority and a single-PR candidate.
- `/doov break-glass candidate incident reason` – on an approved revision, skip one explicitly allowed gate group (`candidate` or `prerequisites`). A reason is required; skips are disabled by default.

Doov binds the PR revision when it receives the signed comment webhook. If the head, base, or tracked review changes before execution, post a new comment. You can still put the full lowercase 40-character head SHA after the command name, for example `/doov approve SHA` or `/doov break-glass SHA prerequisites incident reason`. Only humans with repository `maintain` or `admin` permission can act. See [commands and safety rules](docs/operations.md#review-and-commands) for the audit record.

Doov uses the current target branch tip for reviews and command freshness. If the target or PR head changes during review, Doov discards the old result and resyncs. If model work exhausts its retries on the current revision, Doov records `HUMAN_NEEDED` and fails its pending review check in live mode. After resolving the technical issue, request a fresh `/doov retry`.

### Repository review guidance (optional)

Add `REVIEW.md` at the repository root on the protected target branch to describe project conventions, expected tests and risks. Use a regular UTF-8 text file up to 16 KiB. For example: “Payment retries must reuse the original idempotency key. Check the timeout and duplicate-delivery tests.”

Reviewers and independent verifiers consult the version at the exact target commit for each review. Changes to the file require human review and take effect only once on the target. Guidance is advisory; Doov's safety and evidence requirements always apply. See [repository review guidance](docs/operations.md#repository-review-guidance) for limits and failure handling.

## Known limitations

- GitHub, Docker and live deployment must be validated on a disposable installation. [Operations reference](docs/operations.md) explains remaining operational limits and security requirements.
