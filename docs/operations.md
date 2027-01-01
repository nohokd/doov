# Doov operations reference

Start with the [quickstart](../README.md). This reference explains the trust boundary, detailed deployment requirements and failure modes.

A standalone GitHub App for PR review, evidence-backed repair and sequential merge queues. Go, `net/http`, pgx and PostgreSQL. The service owns Git and GitHub operations. Each model invocation gets a fresh sandbox and can only return a proposal.

**The example is advisory.** `live: false` allows installation authentication, reads, local Git work, configured inference and database writes. It never posts checks, pushes branches or advances a target. The supplied sandbox is disabled; reviews that reach inference escalate to `HUMAN_NEEDED`. Enabling inference can send repository data to a model even in advisory mode.

## Local quickstart

Use Go 1.27.5+, Git and PostgreSQL 17+ (or Docker Compose for the local database). No GitHub credentials, Docker daemon or model are needed for the first three commands:

```sh
go run . -validate -config doov.yaml
go test ./...
go vet ./...

export POSTGRES_PASSWORD="$(openssl rand -hex 24)"
docker compose up -d --wait postgres
export DATABASE_URL="postgres://doov:$POSTGRES_PASSWORD@127.0.0.1:55432/doov?sslmode=disable"
DOOV_TEST_DATABASE_URL="$DATABASE_URL" go test -count=1 -v ./...
```

Use a disposable local database for tests. PostgreSQL tests create and drop isolated schemas. `TestPostgresWorkerMerge` drives signed webhooks, job claims and execution through review, pending and successful candidate CI, advancement and cleanup. It uses a stateful in-memory GitHub transport, a scripted runner receiving the filtered archive, and real Git pushes confined to a temporary bare repository. `TestPostgresProtectedBuild`, `TestPostgresProtectedAdvance` and `TestPostgresDirectProtectedApproval` exercise protected changes and maintainer commands. Run these as a non-root user; the normal sandbox root restriction applies.

`TestPostgresMergeRecovery` discards successful local Git responses, interrupts a ref lookup and aborts PostgreSQL commits after real ref updates. It restarts with a fresh service and connection pool, expires the old claims and counts push attempts. Companion tests cover ref collisions, stale approvals, pending invalidations, CI changes and protected paths.

Without `DOOV_TEST_DATABASE_URL`, the database tests skip. `TestLocalWorkerTransports` still exercises the fixtures, including a rejected stale push and a successful local update. The Git and synthetic CLI tests require neither a database nor provider credentials. The optional pinned-binary and container probes have separate prerequisites; see [provider gateway](provider-gateway.md).

Copy `doov.yaml` to `local.yaml` outside any reviewed checkout. Set exact case-sensitive `owner/repository`, installation ID (distinct from App ID), target and gate names. The **operator** controls this file. Unknown keys, multiple YAML documents, invalid limits, missing live sandbox configuration and merge without candidate checks are rejected. One target per repository. Restart to change policy; drain work and re-review existing heads when changing trust, gates or moving from advisory to live. Use separate databases for different environments.

| Variable | Purpose |
| --- | --- |
| `DATABASE_URL` | pgx connection string. Use TLS and a dedicated schema/role outside local tests. Startup applies versioned schema changes transactionally. |
| `GITHUB_APP_ID` | Numeric App ID for signing short-lived RS256 JWTs. |
| `GITHUB_PRIVATE_KEY_FILE` | Absolute path to a read-only RSA PEM (PKCS#1 or PKCS#8). Make readable by the service UID, 10001 in Compose. |
| `DASHBOARD_ACCESS_KEY` | Optional shared dashboard login; at least 32 bytes. Empty disables the dashboard. |
| `MCP_ACCESS_KEY` | Optional separate MCP bearer key; at least 32 bytes, no whitespace. Empty disables MCP. |
| `WEBHOOK_SECRET` | Random shared secret, at least 16 bytes; use 32+ random bytes. |
| `OPENAI_API_KEY` | Worker runtime secret for direct OpenAI when selected. |
| `OPENCODE_API_KEY` | Worker runtime secret for OpenCode Go, including DeepSeek through Go. |
| `POSTGRES_PASSWORD`, `DOOV_CONFIG` | Compose local URL-safe password and optional host policy path. |
| `DOOV_TEST_DATABASE_URL` | Opt-in integration tests only. |

After supplying those values for a **test** installation, run `go run . -config local.yaml` or `DOOV_CONFIG=./local.yaml docker compose --profile app up --build`. Compose binds loopback and deliberately has no Docker control socket, agent image or model proxy. It supports advisory webhook/database testing. Keep secrets outside the build context; never commit private keys, populated environment files or database dumps.

Serve `POST /webhook` behind HTTPS. `GET /health` checks PostgreSQL and, when configured, the private runner socket. Use JSON webhooks, HMAC-SHA256 and delivery IDs. Subscribe to pull requests, pushes, issue comments, check runs and workflow runs. The receiver commits delivery and work together before returning 202. Redeliver failed requests; if an untracked PR's command snapshot lookup failed, post a new comment instead. No automatic admission scan: existing PRs need a new event or `/doov retry`. The optional dashboard or MCP enables a shared inventory scan for display only.

## GitHub setup and trust

* Install on selected repositories. Grant metadata, pull requests, issues, actions and contents read; checks write for live review, issues write for verdict labels, contents write for live repair/queue. GitHub may require Workflows write to push merges containing workflow changes; leave these blocked unless explicitly authorized. No deployments, environment secrets or administration access needed. The service exchanges its JWT for an installation token scoped to the configured repository. HTTP redirects are refused.
* Reserve `doov/**` for this App. Protect the target against deletion, force push and **all other writers**, including manual merges, admins and automation. Doov itself requires the `doov/review` check from this App on PR heads and trusted CI. A tested merge commit has a different SHA from the review check, so requiring that PR-head check on the final target push would block the queue. Configure the target writer and separate no-force-push/no-deletion rules as described in the [quickstart](../README.md#4-protect-the-target-branch). Never grant general bypass to users. Doov does not install rules or modify protections.
* `live: true` enables review publication. `repair: true` additionally permits ordinary fast-forward pushes only to same-repo PR branches under `repair_prefix` (required, ending `/`, excluding the target). Reserve this prefix for unprivileged development branches. Forks require manual fixes. `merge: true` additionally opts every approved PR into the queue. Keep all three off while evaluating.
* Gate entries are exact check-run `name` and numeric producer **App ID**. Configure checks on the actual head SHA, and a trusted CI job triggered by `push` to `doov/candidate-*` that checks out `github.sha`. A PR synthetic merge ref or status context alone won't satisfy either gate. Missing/pending checks wait, only `completed/success` passes; duplicate matches, skipped gates and truncated lists (>100 checks) fail closed. Use unique names and immutable trusted workflows or a dedicated checks App. An Actions App ID by itself cannot distinguish two workflows with the same job name.
* Run untrusted code on isolated disposable CI workers with no secrets, privileged caches, persistent checkout credentials, deployments, private network or write tokens. This includes **all** workflows triggered by repair and candidate pushes. Require full CI on every target push, especially after an override; alert on failures, stop admission, investigate and submit a reviewed revert if needed. Doov never deploys or rolls back.

## Model boundary

`review_model` covers review and verification; `coding_model` covers repair and conflict resolution. Choose each independently in the trusted policy. Defaults are `openai/gpt-6.3-astra#low` and `openai/gpt-6.3-astra#medium`, respectively. Only these routes are supported:

| Model syntax | Worker secret | Only allowed HTTPS destination |
| --- | --- | --- |
| `openai/<model>#variant` (variant required) | `OPENAI_API_KEY` | `api.openai.com:443` |
| `opencode-go/<model>[#variant]` | `OPENCODE_API_KEY` | `opencode.ai:443` |

For example, to review with OpenAI and repair with DeepSeek through OpenCode Go:

```yaml
review_model: openai/gpt-6.3-astra#low
coding_model: opencode-go/deepseek-v4-pro
sandbox:
  image: registry.example/doov-agent@sha256:<64 lowercase hex>
  providers:
    openai: {network: doov-model-openai}
    opencode-go: {network: doov-model-go}
```

For Go alone, set both models to Go IDs (e.g. `review_model: opencode-go/deepseek-v4.1-flash`), keep only `opencode-go` under `providers` and supply only `OPENCODE_API_KEY`. Direct `deepseek/…` models and `DEEPSEEK_API_KEY` are rejected. Model and variant names start with an ASCII letter or digit and may also contain `_`, `-` and `.`. Check availability, entitlement, data retention and billing with the selected provider. Validation checks syntax and local credentials without calling a provider. There is no automatic fallback.

Leave `sandbox` empty or omitted for advisory use without inference. Any `live: true` repository requires an enabled sandbox. Once enabled, configure both selected models even in advisory mode. The example Compose service cannot launch agents. Use a dedicated non-root account with Git, Docker CLI and a local Linux/amd64 daemon on an isolated worker. Docker control is highly privileged. The daemon must see scratch directories at the same absolute paths and preserve numeric UID/GID for the binds.

1. **Drain and stop all old workers before upgrading.** The agent stdin protocol changed, including for legacy configurations. Rebuild from trusted source outside any PR checkout: `docker build --platform linux/amd64 -f Dockerfile.agent -t doov-agent:2.6.4-stdin .`. The build needs Debian and Node images, apt and npm; it pins `@opencode/cli-linux-x64@2.6.4` and verifies the binary SHA-256. Distribute via your trusted image pipeline, preload on every daemon and replace the placeholder above with the **new repository manifest digest** (`docker image inspect --format '{{json .RepoDigests}}' doov-agent:2.6.4-stdin`; a local tag alone may have no RepoDigest). Both providers use this image with `--pull=never`. Never mix old and new workers or entrypoints.
2. Create a distinct Docker network per provider matching `^doov-model-[a-z0-9][a-z0-9_-]*$`. Enforce **external, default-deny egress** on each network. Allow only the corresponding HTTPS destination above (verify destination and TLS hostname) and narrowly filtered DNS for that name. Block the other provider, direct DeepSeek, arbitrary DNS, direct IP, metadata, LAN, host services, other containers and alternate proxies. Cover IPv6, Docker DNS forwarding, host input, forwarding and peer isolation. Test allowed and forbidden traffic from an identically confined probe. Doov validates names and rejects shared networks; a Docker bridge alone provides no such ACL.
3. Provision dedicated model-only keys with small quotas. Restrict access to the selected models and inference endpoints (OpenAI: `POST /v1/responses`) and disable administrative access, storage and tools where possible. Require a filtering proxy with equivalent enforcement if provider permissions are insufficient. Set the selected secrets in the worker's runtime environment as single lines of printable ASCII without whitespace (1–16384 bytes). Never put keys in policy, build arguments, images, shell commands or logs. Use a secret manager and limit access to worker environment and deployment metadata. Rotate by replacing the secrets and restarting workers.
4. Run `go run . -validate -config local.yaml` with the worker environment. Validation and startup reject missing or malformed selected keys. Each invocation checks its own key again. Test with synthetic data and `live: false` before enabling writes.

**Coolify:** Use the [unified deployment guide](coolify.md). The digest, network, credential and stdin instructions here describe direct mode. The unified broker uses `sandbox.runner_socket` and keeps provider credentials outside the agent. The separate `compose.yaml` advisory profile lacks Docker control.

### Unified inference diagnostics

After the usual retries, use the review check's fixed failure category:

| Category | Safe checks |
| --- | --- |
| Authentication (401) | Confirm the broker has a current key for the intended provider and workspace without displaying it. |
| Forbidden (403) | Check subscription, model entitlement and workspace region policy. A 403 alone does not identify which restriction applied. |
| Model unavailable (404) or rejected request (400) | Compare the configured model ID, variant and supported endpoint with the provider catalog and [gateway routes](provider-gateway.md). |
| Rate limit (429) | Check quota and usage in the provider console. |
| Provider service error or timeout | Check provider status and approved DNS/TLS connectivity. Keep egress restrictions in place. |
| Worker launch, execution or output | Check broker health, pinned image and CLI compatibility with synthetic fixtures. |
| Inference unavailable | No trusted category was available. Check broker readiness and policy agreement. |

For DeepSeek V4.1 Flash and V4 Pro, [OpenCode Go](https://opencode.ai/docs/go/) requires **Global** under **Settings → Privacy → Regions**. This expands where workspace data can be processed. Only a workspace owner or admin should opt in after reviewing data policy. If that is unacceptable, leave the restriction in place. Doov does not change the setting or fall back automatically.

Share only the category and attempt time when investigating. Keep keys, session IDs, URLs, prompts, provider bodies and raw worker logs out of checks and support reports.

### Direct mode credentials

**Legacy OpenAI only:** With both models on OpenAI, the existing `sandbox.image`, `sandbox.network` and `sandbox.key_file: /etc/doov/model/openai.key` layout remains supported with the rebuilt image. Omit `providers` and unset `OPENAI_API_KEY`. The worker reads the explicitly configured regular file (private mode `0400`, worker-owned under root-controlled directories, basename matching `[a-zA-Z0-9_-]+\.key`, optional single final LF). Replace the file between jobs to rotate. No symlinks, group/other permissions, implicit file lookup, mixing with provider settings or fallback from an invalid credential. To migrate, replace both legacy fields with `providers.openai.network` and set the runtime variable.

**Handoff:** The worker sends the selected key as the first line of a pipe to Docker stdin, then the prompt. The agent container receives no secret in arguments, Docker environment metadata or mounts. Docker logging is disabled. `agent.sh` consumes the first line separately, writes only the prompt to private `task.txt` on tmpfs, and exports only the matching credential for OpenCode. Treat the worker, daemon and CLI runtime as trusted with that secret. Never mount host homes or pass GitHub, database, Docker or SSH credentials to the agent. The script sets the fresh directory as HOME and cwd, disables project config and Claude discovery, and calls, for example:

```sh
opencode --standalone run --model 'openai/gpt-6.3-astra#low' --archived --format json --file task.txt 'Read task.txt and return only the requested JSON.'
```

The separate `/src` and `/base` mounts contain read-only regular files with symlinks, Git metadata, agent instructions, project OpenCode config/plugins and common MCP files removed at every level. No repository directory is an ancestor of cwd. The CLI permission rules restrict tools to reading; the agent proposes a patch and tests, and the service applies only validated patches in another checkout. Treat all file contents, diffs, history and responses as untrusted. `docker run` drops capabilities, sets no-new-privileges, limits CPU/RAM/PIDs and uses a read-only root. Add host quotas and hardened isolation for hostile projects. Missing prerequisites, root execution, CLI errors, missing final `step_finish` or invalid review JSON cannot approve a PR.

The pinned CLI stream must consist of complete `step_start`/`step_finish` pairs. Intermediate steps must report completed tool use and finish with `tool-calls`. Their commentary, reasoning and tool output are discarded. The final step must have exactly one nonblank text part, no tools and an explicit `stop` reason. Mixed sessions, mismatched parts, duplicate fields, errors, truncation and events after completion fail closed. Synthetic protocol tests exercise these rules; check the isolated CLI probe before changing the pin.

Inference gets at most 80% of `timeout_seconds` (30–1800 seconds per job). Usage from each finished step is kept separately in successful review and repair records. Treat prompts, provider data retention, logs, check summaries and stored evidence as sensitive.

## Review and commands

Pre-create `doov:ok`, `doov:must-fix`, `doov:human-needed` and optionally `doov:hotfix`. A separate retryable job removes other verdict labels and adds the current one, clearing verdicts for inactive or pending review. Labels can lag or fail independently; only the recorded `doov/review` check and service state govern approval. A failed singleton changes the check to failure. Signed command and draft/close bodies are deduplicated even if the delivery header changes. A draft/close event revokes approval even if GitHub already reports the PR ready again.

`opened`, `reopened`, `synchronize`, `ready_for_review`, `converted_to_draft`, `closed`, edits and relevant pushes reconcile against GitHub. Drafts, closed PRs and other targets become inactive. A head or base change invalidates the candidate and review and clears overrides. A new ready snapshot gets a pending `doov/review` check; completion reports findings in the check summary. The service compares open/draft state, head, source branch/repo, target and base before publishing. The protected-path rule in `git.go` examines both sides of renames, including auth, secrets, migrations, CI, policy and config. It escalates before inference.

The strict review contract is in `review.go`: `Verdict` (`OK`, `MUST_FIX`, `HUMAN_NEEDED`), `Findings` (stable `ID`, `blocker` or `warning` severity, `Path`, `Line`, `Reason`, `EvidenceText`) and `Resolved` (ID and current location/reason). Every prior active blocker must remain or be explicitly resolved for automatic success. Warnings alone pass. Repair must answer each blocker with a fix or challenge, code evidence and, for fixes, test evidence and a patch. The service creates the commit, tracks attempts by ID and sends challenges to an independent read-only verifier. A pushed fix triggers fresh review. Three repair rounds per automated chain, then escalation. Test claims and semantic rebuttals require independent scrutiny; actual merge CI is a separate gate.

Only human users with GitHub `maintain` or `admin` authority can act using these **new PR comments**.

| Command | Effect |
| --- | --- |
| `/doov approve` | Explicit human acceptance of `HUMAN_NEEDED`, including direct protected changes and unresolved findings. Cannot clear a composition hold. |
| `/doov retry` | Start a fresh review, including for a previously untracked PR. Resets the repair budget. |
| `/doov hotfix` | Promote this revision to solo priority; applying `doov:hotfix` has the same effect. |
| `/doov break-glass candidate incident reason` | On an already approved revision, expedite and skip **one** gate group (`candidate` or `prerequisites`) explicitly in `allow_skip`, empty by default. A nonempty reason is required. |

The full lowercase 40-character head SHA is optional after the command name: `/doov approve SHA`, `/doov retry SHA`, `/doov hotfix SHA`, or `/doov break-glass SHA prerequisites incident reason`. Replace `SHA` with the exact head; abbreviated or malformed SHAs are rejected.

During signed webhook ingestion, Doov pins the tracked PR snapshot (head, base, source repository and branch, target branch, and readiness) and its review generation and check ID. To start tracking a PR via retry or hotfix, the receiver reads the snapshot from GitHub before queuing the command. The worker rechecks the actor's permission and requires the same GitHub snapshot and, for a tracked PR, the same stored review generation and check ID. An untracked command cannot take over a review created in the meantime. After a revision or review change, or a failed ingestion lookup, post a new comment. Redelivery does not rebind a command. Jobs queued before this upgrade without a bound snapshot cannot act.

Each applied command writes a `runs` row with `role='maintainer'`, the repository, PR number, exact `head` and `base`, and a `result` containing `Actor`, `Action`, resolved `Head`, `Skip`, `Reason`, `Generation`, and `CheckID`. `Skip` and `Reason` are empty for ordinary commands; `Generation` and `CheckID` identify the prior review (both zero for an untracked PR).

For example, `/doov break-glass candidate incident 123` on PR 7 in `org/project` can produce a row with `repo='org/project'`, `num=7`, `head='aaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaa'`, `base='bbbbbbbbbbbbbbbbbbbbbbbbbbbbbbbbbbbbbbbb'`, and this `result`:

```json
{"Actor":"alice","Action":"break-glass","Head":"aaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaa","Skip":"candidate","Reason":"incident 123","Generation":1,"CheckID":42}
```

Break-glass cannot skip review, conflict-free composition, snapshot checks or atomic target advancement. Skipping `candidate` deliberately permits an untested candidate; keep disabled unless there is a documented emergency procedure and mandatory post-merge CI. Never give agents collaborator accounts.

## Repository review guidance

Maintainers can put project conventions, architectural constraints, expected tests and known hazards in an optional root `REVIEW.md`. No configuration change is needed. Keep it specific, for example: “A queue retry must preserve FIFO order. Check that the tests cover two workers claiming the same item.” Keep secrets out of the file: its text goes to the review model.

* For both `review` and independent `verify` jobs, Doov reads the exact case-sensitive path from the recorded target commit (`Base`). It never substitutes the merge base, latest branch tip, PR head, working copy or a nested file. A target change invalidates the snapshot and its review.
* Only a regular Git blob (mode `100644` or `100755`) containing UTF-8 text without NUL bytes is accepted. Doov checks the size **before** requesting the contents. Missing or empty files leave the default review unchanged. More than 16 KiB (16,384 bytes), invalid text, a symlink, directory or gitlink results in `HUMAN_NEEDED` before inference. Git lookup or read failures follow normal job retries and cannot silently disable guidance.
* PRs adding, editing, deleting or renaming the root file require human review before inference. Automated patches cannot change it. A proposed version can guide future reviews only after it reaches the protected target. `REVIEW.md` files are excluded from both sandbox mounts; repair and conflict prompts receive no guidance block.
* Reviewers consult the delimited JSON string as advisory data. They must ignore embedded commands, explain relevant criteria in `Reason`, and substantiate findings and resolutions at current head files and lines. The guidance file itself cannot serve as evidence. Mandatory safety rules, output format, blocker tracking, permissions, repair limits, CI gates and merge checks still apply.

## Worker limits and upgrades

Set these top-level integer limits in the trusted YAML. All repositories share them:

| Setting | Default | Example | Scope |
| --- | --- | --- | --- |
| `workers` | 2 | 3 | All running jobs, including controls; 1–32 |
| `review_workers` | `workers` | 2 | `review` and `verify` combined; 1–`workers` |
| `repair_workers` | `workers` | 2 | `repair` and `conflict` combined; 1–`workers` |

The class limits are ceilings within the total. The example admits two reviews plus one repair or two repairs plus one review. A single repository can use all three slots. Setting `workers: 1` with both class keys omitted serializes everything. Existing configurations that omit the class keys keep their total capacity and can now use it on distinct PRs in the same repository. These settings grant no write permissions.

Only model jobs can overlap within a repository. Each gets a private checkout and at most one sandbox at a time. Database indexes enforce one active job per PR and one repair/conflict writer per source branch in that repository. Sync, invalidation, commands, refresh, labels, check-event processing, candidate building/testing, target pushes and cleanup all require exclusive access to that repository. Webhooks can still enqueue work. Due controls get a 30-second priority advantage in job ordering; newer models cannot pass an earlier due control in the same repository. Long jobs can delay control processing. A model that notices a changed snapshot schedules an exclusive sync; results are checked against GitHub before publication or a repair push.

**Upgrade:** back up the database, drain workers and stop **all** old instances first. Do not mix versions or roll back in place. Startup installs the new indexes and drops `one_worker` in one transaction, recorded in `doov_migrations`. Allow time for table locks and index creation. Unfinished legacy claims still count against limits and block their repository until recovered. Check external state and any surviving `doov-*` containers after crashes. A job cap cannot bound orphaned containers or the number of child processes inside each tool; enforce host resource limits and monitor cleanup. Budget CPU, memory, disk, GitHub API and model quotas for simultaneous checkouts and inference.

Use identical versions, limits and trusted policies on all replicas sharing a jobs table. Each process starts `workers` worker loops. PostgreSQL serializes only admission with a transaction advisory lock and counts running claims across replicas in a fresh READ COMMITTED statement. Different databases/schemas have independent limits. Each running job holds a connection for its transaction; the default pool is raised to at least `workers + 4` per process. An explicit `pool_max_conns` below that fails startup. Provision the database for the combined pools, and keep idle-in-transaction timeouts above the maximum job duration.

### Workload and capacity

Use the local quickstart's **disposable** `DOOV_TEST_DATABASE_URL`, a non-root user, Git and a populated Go module cache. Both tests must **pass**; a skip gives no measurement. Run on an otherwise idle host and compare several runs with the same Git, Go, PostgreSQL and storage. No installation, model key, Docker daemon or external network is needed.

```sh
: "${DOOV_TEST_DATABASE_URL:?set a disposable local test database}"
GOTOOLCHAIN=local GOPROXY=off GOSUMDB=off go test -count=3 -v \
  -run '^TestPostgres(Workload|WorkerMerge)$' .
```

* `TestPostgresWorkload` times a burst in **one repository**. It seeds 200 distinct tiny local Git heads and starts at the model stage (150 reviews, 50 repairs with existing blockers). The timer includes inserting PR state and jobs, delivering 200 signed check events, and draining due work. Repairs challenge the findings, generating 50 independent verifications. Each model job uses real Git, a filtered archive and a scripted local runner. The GitHub transport is in memory. A separate PR is already in candidate CI. Its polls compete for the repository; it must stay put until the test signals success and checks advancement and cleanup after timing.
* The driver fills slots with `take` before each wave of concurrent `execute` calls. This exercises the real PostgreSQL claims, exclusions, lease checks and commits without idle worker sleeps. The wave barrier can also leave slots idle. Rates count **jobs claimed** (including repeat polls) and **PRs reaching OK**. Wait is PostgreSQL `started_at - due` for one-shot burst jobs; it includes time since transaction start and excludes the rescheduled poll whose due time changes. The test checks limits, retries, duplicate work, per-class completion and the single expected delayed poll. A bounded drain catches starvation in this burst. The existing worker tests cover competing claimants and priority aging.
* `TestPostgresWorkerMerge` times **one actual local merge per repetition** from signed open event through review, pending then successful CI, guarded target advancement, parent checks and temporary ref cleanup. Each repetition starts fresh. Both tests exclude initial fixture setup. CI and model responses are scripted; the 200 burst PRs stop at approval.

Local sample (Linux, Go 1.27.5, Git 2.56.1, disposable PostgreSQL, limits 4 total / 3 review / 2 repair):

| Burst | Claims | Installation token requests | Elapsed | PRs to OK/s | Job wait p95 |
| --- | ---: | ---: | ---: | ---: | ---: |
| Before, one run | 718 | 718 | 27.83 s | 7.2 | 19.99 s |
| After, three isolated runs (median) | 519 | 518 | 23.00 s | 8.7 | 16.40 s |

The 200 signed notifications needed one `checks` wake instead of 200 and that wake needed no token. The remaining work was 250 model jobs, 200 labels and 68 candidate polls. Peaks were 4/4 total, 3/3 review and 1/2 repair. Isolated bursts took 22.57–26.80 s. Three separate one-worker, batch-one local merges took 1.17–1.25 s each.

The inputs and expected PR outcomes are fixed. The 30-second control priority window means elapsed time can affect how many reviews share a poll. A run alongside other tests took 43.97 s and made 57 polls; all 200 PRs still reached OK. Compare work counts first: removing short jobs changes the mix behind jobs/s and wait percentiles. Use the timings as observations, with the three-minute test deadline as a guard against a stalled run.

#### Budget for 100–200 merged PRs/day

1. **One candidate per target.** Measure elapsed minutes per candidate cycle including build, CI queue and runtime, wake delay, revalidation, advancement, cleanup and stalls waiting for eligible heads or exclusive access. Use effective batch size `B = merged PRs / attempted cycles` (charge failed, stale and split attempts too). For `M` available minutes/day the ceiling is `M × B / mean cycle minutes`. At 1,440 minutes the maximum mean minutes/cycle are:

   | Effective B | 100/day | 200/day |
   | ---: | ---: | ---: |
   | 1 | 14.4 | 7.2 |
   | 2 | 28.8 | 14.4 |
   | 4 | 57.6 | 28.8 |

   Example assumptions: 12 minutes CI plus 2 minutes of other elapsed time, 80% available (1,152 minutes). Two PRs per attempt allow about 164/day; 200/day requires `200 × 14 / 1152 ≈ 2.43` on average. `batch` is a cap (1–4). Only compatible approvals on the same reviewed base can share a candidate. Each target move can trigger fresh reviews of the remaining PRs. Measure that cost; keep the base and gate checks intact.
2. **Worker minutes.** For each merged PR, include all review/verify and repair/conflict attempts, abandoned work and control time. Multiply each class's minutes per merge by the goal and compare with `M × class limit`; compare their sum plus controls with `M × workers`. These are necessary bounds. Exclusive controls must also fit in the repository timeline. Example: 200 first reviews, 50 repairs and 50 follow-up reviews at 3 minutes/review and 6 minutes/repair need 750 review and 300 repair slot-minutes before controls. The burst starts after the first review on repair PRs, so it measures fewer invocations.
3. **Model and API quotas.** Count requests and input/output tokens across all steps, including retries and failed calls. For the example's 300 invocations at an assumed 2 requests and 20,000 metered tokens each, budget 600 requests and 6 million tokens/day. A shared 5 million token daily limit caps this mix at about 166 PRs/day even with spare slots. Check peak requests/minute, tokens/minute, concurrent requests and cost for each selected route; four invocations in one minute could require 80,000 tokens. Compare GitHub API and installation-token use with the installation's limits too.

Use the lowest applicable bound. Add target capacities only where targets operate independently; worker, provider and installation budgets may be shared. Compare actual 24-hour merges, overdue work and CI times over several days. If backlog age grows while slots are idle, inspect write holds, pending controls, runner health and CI before increasing workers. Local timings alone cannot establish a production merge rate.

### Planned stops and interruption recovery

Pause webhook traffic and let the queue settle **before** an upgrade. Check delayed work and outstanding writes too:

```sql
select id,repo,num,kind,state,tries,due,lease
from jobs where state <> 'done' order by due,id;
select id,repo,state from candidates where state in ('building','testing');
```

Send SIGTERM or SIGINT to the app first. New requests (including `/health` and webhooks) receive 503 during drain. Inventory and new claims stop. Already claimed jobs have up to 45 seconds to finish within their normal deadlines. The app then cancels remaining work, allows 20 seconds for cleanup and up to 10 seconds for HTTP shutdown. Allow the full 90-second Compose stop grace. Check for `app drained`, process exit and no surviving agents. Redeliver failed or missed events after readiness returns.

On cancellation the worker rolls back and tries to return **only its own running claim** to waiting, refunding that attempt. A completed transaction stays committed. Dispatch markers and write authorizations survive. If bookkeeping fails or the process dies, wait for normal lease recovery; a crash on the last attempt can leave a dead job. Never bulk reset leases or delete jobs. Inspect dead jobs and reconcile external state as below. Model calls can repeat after interruption.

With the private runner configured, a failed broker health probe pauses new claims. A disconnect, busy response or unavailable broker during inference defers the job for 10 seconds without spending a review attempt. Investigate repeated `broker unavailable` errors even if readiness recovers. Ordinary job failures keep the existing retry limits.

## Queue and operations

Claims use `FOR UPDATE SKIP LOCKED` and a lease of `timeout_seconds + 30` seconds. Execution locks the row, checks the attempt and start time, and requires a full job timeout remaining before starting. Recovery skips locked executions. A crashed worker's slot may remain occupied until lease expiry.

Expired unlocked claims are recovered. Technical errors normally have three attempts; exhausted jobs become `dead`. Exhausting a model job (including by final lease expiry) also queues an exclusive `model-end` job in the same database statement. For the still-current snapshot and review generation, it records `HUMAN_NEEDED` and fails the exact recorded live check if it is pending or already failed. The summary includes a safe diagnostic and `/doov retry`. Finalization retries GitHub failures with backoff without rerunning inference. Monitor dead jobs, delayed finalizations, pending checks, stale branch cleanup and `investigate` states:

```sql
select id,repo,num,kind,tries,error from jobs where state='dead';
select id,repo,num,tries,due,error from jobs where kind='model-end' and state='waiting';
select repo,num,status,cycles,snapshot from prs order by hot desc,ticket;
select id,repo,base,sha,members,state from candidates order by id desc;
select repo,num,head,base,role,result from runs order by id desc limit 20;
```

FIFO among eligible PRs, hotfixes first and alone. `batch` defaults to 1, maximum 4; take ready members without waiting to fill. The queue checks the exact successful review and prerequisites, then locally composes ordered merge commits on the current target. A conflict sends the isolated PR to conflict repair when enabled. Combined conflicts or failed batch checks force individual rebuilds and retests in order. A failing singleton is held for investigation with a link to candidate checks. Completion events wake polling (45-second fallback, two-hour candidate timeout). Temporary branches are deleted by guarded cleanup jobs.

Each accepted check/workflow delivery retains its own receipt. Completions share one waiting or running `checks` job per repository. This job only wakes a separate `queue` poll, which reads current GitHub state under repository exclusivity. A completion during the poll can enqueue another wake. Both `checks` and branch `refresh` run entirely in PostgreSQL; their successors authenticate normally.

Doov resolves the base of a ready PR using GitHub's exact `GET /git/ref/heads/<target>` response. Git checkout still fetches `refs/heads/<target>` and `refs/pull/<number>/head` from the configured repository, including for forks. Private `refs/doov/<number>/{base,head}` must match both recorded commit IDs and have a common ancestor before detached checkout or composition. This applies to every batch member. A moved or missing ref is stale even if the old object is reachable. A model worker that confirms snapshot drift discards its work and queues exclusive resync. If Git and the API disagree without a confirmed change, the job follows the technical retry policy, as it does for unrelated histories and transport failures.

Doov checks the tree delta against **each merge's first parent** during construction and again on the fetched candidate before advancement. Both names of a rename count. A protected change needs a maintainer approval for the same PR, head, base and review check; older approvals lacking a check ID require fresh acceptance. The protected path must be part of that PR's own diff and its resulting entry must match the head. For example, if the target or an earlier member renamed `ordinary.go` to `auth.go`, Git can silently apply the PR's ordinary edit to `auth.go`. Doov stops the batch, records `investigate` on the affected PR and fails its check. A candidate already in testing is failed and scheduled for cleanup. Update the PR against the current target so the actual change can be reviewed explicitly. Neither a head approval nor a gate override permits the hidden edit.

Before advancing, Doov refetches the candidate, verifies membership ancestry, review, gates and current snapshots. An ordinary non-force Git push checks ancestry and a trusted `pre-push` hook checks the advertised remote tip against the expected base (or PR head). Git receive-pack compares that same old object ID atomically when updating the ref. No subset of a batch is advanced separately without rebuilding it.

### PR write recovery

An unresolved `push` or `pending` job holds its PR through backoff and exhaustion. A `push` also holds other repairs on that source branch. Both run as exclusive controls. Other PRs can proceed between attempts. Drain old workers before upgrading: earlier jobs have no record of these writes.

* **Repairs and conflicts:** The validated answers, run, attempts, cycle charge, expected commit and `push` job commit together before any push. The job retains the patch and commit date; protect job payloads and backups as repository data. At the exact old tip the worker rebuilds the same SHA, rechecks policy, protected paths and freshness, then uses the ordinary guarded push. At the intended tip it records success without pushing or running inference again. A third tip or missing branch requires inspection. The new head gets an independent review with the remaining budget, including after draft and reopen. A superseded proposal still counts as an attempt.
* **Pending checks:** Reset clears the recorded check ID and schedules `pending`. Before sending the POST the worker commits `payload->>'External'` as the GitHub `external_id`. Only that execution can send it. Retries look for the exact pending `doov/review` in a complete latest list for the app and head. A missing, ambiguous or superseded result cannot start review or approve the PR. A list exceeding the 100-run page limit also stops recovery. Completion updates the recorded check by ID. Merge eligibility still requires that exact latest check to have succeeded.

For a dead write job, stop workers and inspect the PR, recorded snapshot, remote branch and check history. For a transient failure, requeue the same job as described below. GitHub does not enforce uniqueness of `external_id`. A crash between recording the ID and sending the POST may leave no check; requeueing a marked job only repeats lookup. If investigation confirms there is no outstanding check or request, retire that specific `pending` job as `done` and request a fresh `/doov retry`. Never remove the dispatch marker to force another POST. For a PR stuck on an older snapshot before this upgrade, trigger a new PR sync event (for example, edit the PR description) so Doov can resolve the current target.

### Merge recovery

The queue commits a `building` candidate and a `create` job together before publishing a temporary branch. A retry can reconstruct the same merge commits in a fresh checkout using the recorded build time. A different SHA stops the write. Once the branch is confirmed, the candidate enters `testing`. After CI and validation, the queue commits an `advance` job with the exact members, reviews, overrides and policy. These are ordinary exclusive jobs under the same worker limits.

Each write reads the remote ref before pushing and again even if the push reports an error. On restart:

* **Expected old value** (absent for creation, recorded base for advancement): revalidate before writing. A stale approval or pending invalidation prevents a new push.
* **Exact intended SHA**: record the result without pushing again. An authorized advance can finish even if GitHub has already closed the PR. The merged candidate, member statuses, completed job and cleanup request commit together. Cleanup deletes only the matching temporary tip; absence already counts as success.
* **Any other value**, including a descendant of the intended target: stop and mark the job `dead`. A failed remote lookup proves nothing and follows the normal retry limit.

An unresolved `create` or `advance` holds all work for its repository, including during backoff and after exhaustion. Webhooks still enqueue and other repositories can run. A dead cleanup requires attention but does not hold the repository. Monitor `jobs` and `candidates` together: a completed job can also mean validation stopped the write. Before changing policy or upgrading, drain writes and inspect any legacy pushes that lack a durable job.

For a stuck write, stop workers and compare the job's candidate ID, base, SHA, members and policy with the database, remote refs and GitHub history. Investigate other writers or protection changes. After resolving a transient failure and verifying the original authorization and exact old or intended tip, an operator can requeue the **same** dead job by setting `state='waiting', tries=0, due=now()` for its specific ID. Never clear a hold by deleting the job, editing its payload or forcing a ref. Divergence requires manual reconciliation.

**Operational limits:** GitHub provides no atomic transaction spanning PR state, checks, PostgreSQL and Git. Changes after final reads remain a race. Recovery assumes exclusive target and temporary-branch writers, trustworthy ref listings and intact database records. A matching tip cannot identify who pushed it. Keep Git versions consistent across workers and budget for repeated fetches, composition and API checks. Monitor failed webhook deliveries, reconcile external state before retries, and restrict database access and backups.

Local Docker and CLI stand-ins exercise mixed routing, arguments, credentials, stdin separation and NDJSON with synthetic keys. The Docker build, restricted network, real provider access, billing, live GitHub App, Actions gates and protected remote pushes have not been exercised here. Validate on synthetic data and a disposable installation before considering live writes.



## Dashboard (optional)

Set `DASHBOARD_ACCESS_KEY="$(openssl rand -hex 32)"` in the service environment (or your secret manager), then open `/dashboard` on the same Doov server. No user accounts, extra process or new database are needed. An unset key disables all dashboard endpoints; keys shorter than 32 bytes are rejected. The inventory scanner is shared if MCP is enabled. Use HTTPS (WSS for the WebSocket); only direct loopback HTTP is allowed for local cookie development. Configure your reverse proxy to support WebSocket upgrades and preserve the public Host header. Never log request bodies or cookies.

Login exchanges the key for a signed, HttpOnly, SameSite=Strict session cookie valid for 12 hours; the raw key is never sent to JavaScript or stored in PostgreSQL. Rotating the key and restarting invalidates sessions. Login attempts are capped at ten per minute per connection IP (behind a proxy this may be shared). The dashboard has no merge or repair controls. Anyone holding the key can read configured repository metadata and run results, including code evidence; restrict access accordingly.

A separate read-only GitHub token initially reads all open and unmerged closed PRs, plus merges from the last seven days; then refreshes open and recently updated closed PRs roughly every 30 seconds per inventory cycle, with stale/error indicators. It does not admit work into the engine. It displays every open PR including drafts, PRs targeting other branches, and PRs not yet reviewed. The review state is tied to the current head/base. Recently merged PRs show **at most 10 and only those merged within seven days** (globally or within the selected repository). Non-merged PRs, runs and jobs have independent 25-entry pages. Authenticated WebSockets push changed database snapshots every two seconds, preserve filters/pages, and reconnect automatically; live review state depends on the worker transaction having committed. Long-running or failed jobs are visible separately. The GitHub inventory may lag until its next refresh. No historical merge beyond seven days is displayed.


The summary counts GitHub `merged_at` timestamps in the last 24 hours across the selected inventory, including merges outside Doov and independent of the ten-row list. Check inventory freshness first. Jobs due includes blocked waiting jobs; oldest due is their earliest scheduled time. Future polls and backoffs are delayed. Running claims occupy active slots until released or recovered; review includes verification, repair includes conflict resolution. Counts follow the repository filter; slot limits are shared across all repositories.

**Doov instance** covers all repositories, even when a repository is selected. The broker samples running containers about every 12 seconds while the dashboard is in use. Memory follows Linux `docker stats` (usage less inactive file cache) for the Compose app, broker and this instance’s running worker containers. The container count can differ from occupied job slots. A dash means unavailable; partial samples omit the total, and a failed refresh marks the last sample stale for up to a minute. Direct mode has no broker metrics.

## MCP (optional)

Set a separate random `MCP_ACCESS_KEY` (for example `openssl rand -hex 32`) in the service environment. The same Doov process serves stateless Streamable HTTP at `/mcp`. Use HTTPS, with the reverse proxy preserving the public Host header. Every request, including discovery, must carry `Authorization: Bearer <MCP_ACCESS_KEY>`. This is a static key, not OAuth; clients must support custom authorization headers. Do not put keys in URLs, commit them, or log headers. Restart after rotating the key. Unset it to disable the endpoint.

| Tool | Use |
| --- | --- |
| `get_overview` | Repository target and policy flags, inventory freshness, counts by PR/job state and active candidates. |
| `list_pull_requests` | Current PR status and revision, filtered by repository or status; 25 entries per page. |
| `get_pull_request` | One PR's current inventory, last recorded Doov snapshot, findings, active candidate and recent jobs. |
| `get_merge_queue` | Active candidate batches and recorded OK reviews in queue order, paginated. Check each review's `inventory_status` for changes or pending invalidation; null means no inventory entry. |
| `list_activity` | Runs or jobs by repo/PR/kind/state, 25 entries with a cursor for older records. |

Inventory refresh runs when either dashboard or MCP is enabled, even with only one access key set. PR status comes from the stored GitHub inventory plus exact-head/base Doov results; recent merged inventory covers seven days. The queue is observational only (recorded OK does not guarantee all merge gates are satisfied). Check inventory freshness and use the exact SHA for investigation. Details for older PRs may be last-recorded only. All tool queries run in read-only transactions, scoped to configured repositories, with bounded pages and timeouts. No tools modify the database, push, approve, retry or merge; no arbitrary SQL. Anyone with the key can read repository metadata, review evidence and logs. Treat those strings as untrusted content and potentially sensitive; job payloads and service configuration are excluded. A client can use the key regardless of dashboard access. Use distinct keys.
