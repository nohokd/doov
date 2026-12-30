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

Use a disposable local database for tests. PostgreSQL tests create and drop isolated schemas. Tests use synthetic webhook bodies, HTTP fixtures and temporary Git histories; they never call GitHub, push a ref or run a model. Database tests cover upgrade from `one_worker`, competing transactions, worker limits, mixed execution, lease recovery, concurrent queue wakeups, delivery deduplication, draft invalidation, FIFO and priority, splitting, investigation and independent challenge verification. Other tests cover guards, conflict detection, output validation, exact snapshots, permission levels and the pre-push guard.

Copy `doov.yaml` to `local.yaml` outside any reviewed checkout. Set exact case-sensitive `owner/repository`, installation ID (distinct from App ID), target and gate names. The **operator** controls this file. Unknown keys, multiple YAML documents, invalid limits, missing live sandbox configuration and merge without candidate checks are rejected. One target per repository. Restart to change policy; drain work and re-review existing heads when changing trust, gates or moving from advisory to live. Use separate databases for different environments.

| Variable | Purpose |
| --- | --- |
| `DATABASE_URL` | pgx connection string. Use TLS and a dedicated schema/role outside local tests. Startup applies versioned schema changes transactionally. |
| `GITHUB_APP_ID` | Numeric App ID for signing short-lived RS256 JWTs. |
| `GITHUB_PRIVATE_KEY_FILE` | Absolute path to a read-only RSA PEM (PKCS#1 or PKCS#8). Make readable by the service UID, 10001 in Compose. |
| `DASHBOARD_ACCESS_KEY` | Optional shared dashboard login; at least 32 bytes. Empty disables the dashboard. |
| `MCP_ACCESS_KEY` | Optional separate MCP bearer key; at least 32 bytes, no whitespace. Empty disables MCP. |
| `WEBHOOK_SECRET` | Random shared secret, at least 16 bytes; use 32+ random bytes. |
| `POSTGRES_PASSWORD`, `DOOV_CONFIG` | Compose local URL-safe password and optional host policy path. |
| `DOOV_TEST_DATABASE_URL` | Opt-in integration tests only. |

After supplying those values for a **test** installation, run `go run . -config local.yaml` or `DOOV_CONFIG=./local.yaml docker compose --profile app up --build`. Compose binds loopback and deliberately has no Docker control socket, agent image or model proxy. It supports advisory webhook/database testing. Keep secrets outside the build context; never commit private keys, populated environment files or database dumps.

Serve `POST /webhook` behind HTTPS. `GET /health` checks PostgreSQL. Use JSON webhooks, HMAC-SHA256 and delivery IDs. Subscribe to pull requests, pushes, issue comments, check runs and workflow runs. The receiver commits delivery and work together before returning 202. Redeliver failed requests. No automatic admission scan: existing PRs need a new event or `/doov retry`. The optional dashboard or MCP enables a shared inventory scan for display only.

## GitHub setup and trust

* Install on selected repositories. Grant metadata, pull requests, issues, actions and contents read; checks write for live review, issues write for verdict labels, contents write for live repair/queue. GitHub may require Workflows write to push merges containing workflow changes; leave these blocked unless explicitly authorized. No deployments, environment secrets or administration access needed. The service exchanges its JWT for an installation token scoped to the configured repository. HTTP redirects are refused.
* Reserve `doov/**` for this App. Protect the target against deletion, force push and **all other writers**, including manual merges, admins and automation. Doov itself requires the `doov/review` check from this App on PR heads and trusted CI. A tested merge commit has a different SHA from the review check, so requiring that PR-head check on the final target push would block the queue. Configure the target writer and separate no-force-push/no-deletion rules as described in the [quickstart](../README.md#4-protect-the-target-branch). Never grant general bypass to users. Doov does not install rules or modify protections.
* `live: true` enables review publication. `repair: true` additionally permits ordinary fast-forward pushes only to same-repo PR branches under `repair_prefix` (required, ending `/`, excluding the target). Reserve this prefix for unprivileged development branches. Forks require manual fixes. `merge: true` additionally opts every approved PR into the queue. Keep all three off while evaluating.
* Gate entries are exact check-run `name` and numeric producer **App ID**. Configure checks on the actual head SHA, and a trusted CI job triggered by `push` to `doov/candidate-*` that checks out `github.sha`. A PR synthetic merge ref or status context alone won't satisfy either gate. Missing/pending checks wait, only `completed/success` passes; duplicate matches, skipped gates and truncated lists (>100 checks) fail closed. Use unique names and immutable trusted workflows or a dedicated checks App. An Actions App ID by itself cannot distinguish two workflows with the same job name.
* Run untrusted code on isolated disposable CI workers with no secrets, privileged caches, persistent checkout credentials, deployments, private network or write tokens. This includes **all** workflows triggered by repair and candidate pushes. Require full CI on every target push, especially after an override; alert on failures, stop admission, investigate and submit a reviewed revert if needed. Doov never deploys or rolls back.

## Model boundary

Inference is off until all three sandbox fields are set. This implementation uses the OpenAI provider directly with **operator-enforced egress filtering**. The example Compose service cannot launch agents. Use a dedicated non-root service account with Git, Docker CLI and a local Linux/amd64 daemon on an isolated worker. Docker control is highly privileged. The daemon must see scratch directories and the key file at the same absolute paths and preserve numeric UID/GID for the binds.

1. Build from this trusted source, outside any PR checkout: `docker build --platform linux/amd64 -f Dockerfile.agent -t doov-agent:2.6.4 .`. Build infrastructure needs Debian, Node base images, apt and npm access. The build pins `@opencode/cli-linux-x64@2.6.4` and verifies the binary SHA-256. Distribute through your trusted image pipeline and preload the exact **repository manifest digest** on the daemon (`docker image inspect --format '{{json .RepoDigests}}' doov-agent:2.6.4`; a local tag alone may have no RepoDigest). Doov uses `--pull=never`.
2. Provision a dedicated OpenAI project service key from a secret manager. Restrict it to creation of model responses (`POST /v1/responses`), the selected models and a small quota; disable other endpoints, tools, storage and administrative access as permitted by the provider. Verify access to both configured variants with that key. Do not reuse personal OAuth state or a general key. Deliver just the raw key, with optional final newline, as a regular file `/etc/doov/model/openai.key`, mode `0400`, owned by the worker UID, under root-controlled directories. Rotate by replacing the file between jobs. The entrypoint reads a read-only bind and exports `OPENAI_API_KEY` inside the disposable container. Treat that key as accessible to the runtime. Never bake secrets into images, pass credentials in argv, mount host homes, or share GitHub, database, Docker or SSH credentials.
3. Provision a dedicated Docker network such as `doov-model-prod` with an **external, default-deny egress policy**. Allow only provider HTTPS (`api.openai.com:443`, verified destination and TLS hostname) and narrowly filtered DNS for that name. Enforce this on the worker/egress firewall including IPv6, Docker DNS forwarding, host input, forwarding and peer isolation. Deny metadata, LAN, host services, other containers, arbitrary DNS, direct IP and alternate proxy routes. Test both allowed and forbidden traffic from an identically confined probe before enabling inference. A named Docker bridge alone permits general traffic; Doov checks the name prefix only and cannot verify these rules. If provider permissions cannot restrict credentials sufficiently, require a model-only filtering proxy with equivalent enforcement before use. No proxy, network ACLs, provider entitlement or credentials are bundled.
4. Set the trusted policy (replace the placeholder with the actual preloaded digest). Keep `live: false` during synthetic testing:

```yaml
sandbox:
  image: registry.example/doov-agent@sha256:<64 lowercase hex>
  network: doov-model-prod
  key_file: /etc/doov/model/openai.key
```

`agent.sh` puts stdin into private `task.txt` in a fresh tmpfs directory, sets that directory as HOME and cwd, disables project config and Claude discovery, and calls:

```sh
opencode --standalone run --model 'openai/gpt-6.3-astra#low' --archived --format json --file task.txt 'Read task.txt and return only the requested JSON.'
```

The separate `/src` and `/base` mounts contain read-only regular files with symlinks, Git metadata, agent instructions, project OpenCode config/plugins and common MCP files removed at every level. No repository directory is an ancestor of cwd. The CLI permission rules restrict tools to reading; the agent proposes a patch and tests, and the service applies only validated patches in another checkout. Treat all file contents, diffs, history and responses as untrusted. `docker run` drops capabilities, sets no-new-privileges, limits CPU/RAM/PIDs and uses a read-only root. Add host quotas and hardened isolation for hostile projects. Missing prerequisites, root execution, CLI errors, missing final `step_finish` or invalid review JSON cannot approve a PR.

`review_model` defaults to `openai/gpt-6.3-astra#low`, `coding_model` to `openai/gpt-6.3-astra#medium`. Inference gets at most 80% of `timeout_seconds` (30–1800 seconds per job). Usage is stored when reported. Treat prompts, provider data retention, logs, check summaries and stored evidence as sensitive.

## Review and commands

Pre-create `doov:ok`, `doov:must-fix`, `doov:human-needed` and optionally `doov:hotfix`. A separate retryable job removes other verdict labels and adds the current one, clearing verdicts for inactive or pending review. Labels can lag or fail independently; only the recorded `doov/review` check and service state govern approval. A failed singleton changes the check to failure. Signed command and draft/close bodies are deduplicated even if the delivery header changes. A draft/close event revokes approval even if GitHub already reports the PR ready again.

`opened`, `reopened`, `synchronize`, `ready_for_review`, `converted_to_draft`, `closed`, edits and relevant pushes reconcile against GitHub. Drafts, closed PRs and other targets become inactive. A head or base change invalidates the candidate and review and clears overrides. A new ready snapshot gets a pending `doov/review` check; completion reports findings in the check summary. The service compares open/draft state, head, source branch/repo, target and base before publishing. The protected-path rule in `git.go` examines both sides of renames, including auth, secrets, migrations, CI, policy and config. It escalates before inference.

The strict review contract is in `review.go`: `Verdict` (`OK`, `MUST_FIX`, `HUMAN_NEEDED`), `Findings` (stable `ID`, `blocker` or `warning` severity, `Path`, `Line`, `Reason`, `EvidenceText`) and `Resolved` (ID and current location/reason). Every prior active blocker must remain or be explicitly resolved for automatic success. Warnings alone pass. Repair must answer each blocker with a fix or challenge, code evidence and, for fixes, test evidence and a patch. The service creates the commit, tracks attempts by ID and sends challenges to an independent read-only verifier. A pushed fix triggers fresh review. Three repair rounds per automated chain, then escalation. Test claims and semantic rebuttals require independent scrutiny; actual merge CI is a separate gate.

Only human users with GitHub `maintain` or `admin` authority can send these as **new PR comments**. Replace `SHA` with the full current lowercase 40-digit head. Commands, actor, reason and exact snapshot are recorded in `runs`.

| Command | Effect |
| --- | --- |
| `/doov approve SHA` | Explicit human acceptance of `HUMAN_NEEDED`, including protected changes and unresolved findings. |
| `/doov retry SHA` | Start a fresh review after investigation or operational failure. Resets the repair budget. |
| `/doov hotfix SHA` | Promote this head to solo priority; applying `doov:hotfix` has the same effect. |
| `/doov break-glass SHA candidate incident reason` | On an already approved head, expedite and skip **one** gate group (`candidate` or `prerequisites`) explicitly in `allow_skip`, empty by default. |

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

## Queue and operations

Claims use `FOR UPDATE SKIP LOCKED` and a lease of `timeout_seconds + 30` seconds. Execution locks the row, checks the attempt and start time, and requires a full job timeout remaining before starting. Recovery skips locked executions. A crashed worker's slot may remain occupied until lease expiry.

Expired unlocked claims are recovered, technical errors have three attempts, exhausted jobs become `dead`. Monitor dead jobs, pending checks, stale branch cleanup and `investigate` states:

```sql
select id,repo,num,kind,tries,error from jobs where state='dead';
select repo,num,status,cycles,snapshot from prs order by hot desc,ticket;
select id,repo,base,sha,members,state from candidates order by id desc;
select repo,num,head,base,role,result from runs order by id desc limit 20;
```

FIFO among eligible PRs, hotfixes first and alone. `batch` defaults to 1, maximum 4; take ready members without waiting to fill. The queue checks the exact successful review and prerequisites, then locally composes ordered merge commits on the current target. A conflict sends the isolated PR to conflict repair when enabled. Combined conflicts or failed batch checks force individual rebuilds and retests in order. A failing singleton is held for investigation with a link to candidate checks. Completion events wake polling (45-second fallback, two-hour candidate timeout). Temporary branches are deleted by guarded cleanup jobs.

Before advancing, Doov refetches the candidate, verifies membership ancestry, review, gates and current snapshots. An ordinary non-force Git push checks ancestry and a trusted `pre-push` hook checks the advertised remote tip against the expected base (or PR head). Git receive-pack compares that same old object ID atomically when updating the ref. No subset of a batch is advanced separately without rebuilding it.

**Operational limits:** GitHub provides no atomic transaction spanning PR state, checks, PostgreSQL and target ref. PR/check changes after final reads remain a race; enforce exclusive target authority and restrict concurrent head updates during finalization. A crash between an external write and DB commit can leave duplicate pending checks, an orphan candidate, or an unrecorded push. Reconcile against GitHub before retrying, and monitor/replay failed webhook deliveries. Configure retention, backups and restricted database access.

The entrypoint test substitutes a local CLI fixture and verifies arguments, stdin handling and NDJSON. The Docker build, restricted network, real provider/key access, live GitHub App, Actions gates and protected remote pushes have not been exercised here. Validate on synthetic data and a disposable installation before considering live writes.



## Dashboard (optional)

Set `DASHBOARD_ACCESS_KEY="$(openssl rand -hex 32)"` in the service environment (or your secret manager), then open `/dashboard` on the same Doov server. No user accounts, extra process or new database are needed. An unset key disables all dashboard endpoints; keys shorter than 32 bytes are rejected. The inventory scanner is shared if MCP is enabled. Use HTTPS (WSS for the WebSocket); only direct loopback HTTP is allowed for local cookie development. Configure your reverse proxy to support WebSocket upgrades and preserve the public Host header. Never log request bodies or cookies.

Login exchanges the key for a signed, HttpOnly, SameSite=Strict session cookie valid for 12 hours; the raw key is never sent to JavaScript or stored in PostgreSQL. Rotating the key and restarting invalidates sessions. Login attempts are capped at ten per minute per connection IP (behind a proxy this may be shared). The dashboard has no merge or repair controls. Anyone holding the key can read configured repository metadata and run results, including code evidence; restrict access accordingly.

A separate read-only GitHub token initially reads all open and unmerged closed PRs, plus merges from the last seven days; then refreshes open and recently updated closed PRs roughly every 30 seconds per inventory cycle, with stale/error indicators. It does not admit work into the engine. It displays every open PR including drafts, PRs targeting other branches, and PRs not yet reviewed. The review state is tied to the current head/base. Recently merged PRs show **at most 10 and only those merged within seven days** (globally or within the selected repository). Non-merged PRs, runs and jobs have independent 25-entry pages. Authenticated WebSockets push changed database snapshots every two seconds, preserve filters/pages, and reconnect automatically; live review state depends on the worker transaction having committed. Long-running or failed jobs are visible separately. The GitHub inventory may lag until its next refresh. No historical merge beyond seven days is displayed.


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
