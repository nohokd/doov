# One Coolify application, external PostgreSQL

Use `compose.coolify.yaml` from a reviewed, protected Git revision. This is a
Git-based Docker Compose **Application** on one dedicated Linux/amd64 server.
The existing PostgreSQL 17+ database stays outside the application. No SSH,
host file uploads, registry push, separate agent deployment or provider
networks are required.

**Trust boundary:** the root broker controls `/var/run/docker.sock`. This is
effectively host-root access, including the ability to read other containers'
data. Trust the host, Coolify administrators, daemon, builds and broker code.
Use a dedicated host, restrict deployment rights, disable previews and never
build this resource from PR code. Containers share the host kernel. A compromised
app can submit jobs; inputs can contain sensitive source and prompt injections.
The gateway allows inference and associated spending. Use model-only keys,
quotas, host resource limits, egress controls and synthetic test data first.

## Before deploying

* Use Coolify with [Raw Compose deployment](https://coolify.io/docs/applications/builds/docker-compose),
  its standard Traefik proxy (`https` entrypoint, `letsencrypt` resolver),
  and the per-application Docker network named for the resource UUID. DNS for
  the app hostname must point at the proxy and certificate issuance must work.
  This recipe assumes Coolify creates that network and connects the proxy.
  If using a CDN or tunnel, ensure its origin reaches the proxy's HTTPS
  listener with the correct TLS hostname and preserves the public Host header;
  the raw preset does not route plaintext HTTP. Verify the origin before
  switching the existing public hostname.
* Use a local rootful Docker Engine supporting **API 1.45** and read-only
  `volume-subpath` mounts, standard UID mapping and local named volumes.
  The broker uses Docker CLI 28.5.2 and explicitly requests API 1.45.
  Target Compose **2.40.3** with BuildKit, Compose build labels, environment
  configs/secrets and dependency conditions. Build on the deployment daemon;
  disable remote builders, image overrides, Swarm and rolling replacements.
  The builder needs access to base images, Go modules, apt and npm.
* Use a database hostname reachable from the application network, with TLS
  and a trusted certificate, and a role able to create/update Doov's schema.
  A hostname scoped to another resource's private network will not resolve
  here. Keep backups. See [operations](operations.md) for GitHub App permissions,
  repository policy and connection sizing.

## UI setup

1. In the destination project/environment choose **New Resource → Application**
   and the Git source, trusted branch and server. Choose **Docker Compose** as
   build pack, **Base Directory** `/`, **Docker Compose Location**
   `/compose.coolify.yaml`. Save and load the file. Leave auto-deploy and
   previews off. For migration, do not start this application yet.
2. Under **Advanced → Docker compose → Compose deployment** select **Raw
   (deploy file as-is)**. Under **Advanced → Build** choose **Build arguments →
   Managed manually in Dockerfile**. Use the default build/start commands.
   Leave domain generation, custom hostnames, port mappings, extra mounts,
   shared network attachment and health overrides off. Raw mode preserves
   `network_mode: none` and the file supplies the app's HTTPS labels.
3. Copy the new application's UUID (the resource identifier in its UI URL,
   not the project UUID). In **Environment Variables → Production**, use
   **Normal** view. Add missing entries manually, including both multiline
   values. Save each. Delete preview copies. Use **Build and runtime** for
   the two public settings only:

   | Name | Value |
   | --- | --- |
   | `DOOV_INSTANCE` | Exactly that application's UUID, unique on this daemon; lowercase letters/digits and hyphens, 2–63 characters, starting with a letter or digit. Also selects the proxy network. |
   | `DOOV_HOST` | Bare DNS hostname, e.g. `reviews.example.org`, without scheme, port or path. |

4. Set **Runtime only** (build off), **Literal** for single-line secrets, and
   **Value type → Multiline** for YAML and PEM. Paste actual lines without
   surrounding quotes, escaped `\n`, base64 wrapping or a `NAME=` prefix.
   Lock sensitive values. Never use a global `env_file`, build arguments,
   image layers or preview values for credentials.

   | Name | Value and recipient |
   | --- | --- |
   | `DOOV_CONFIG_YAML` | Complete trusted policy below; Compose writes `/run/doov.yaml` in app and broker. |
   | `GITHUB_PRIVATE_KEY_PEM` | Complete unencrypted RSA App PEM including BEGIN/END lines; app only, `/run/app.pem`, UID/GID 10001, mode 0400. |
   | `DATABASE_URL` | App only. `postgres://USER:URL_ENCODED_PASSWORD@DB_HOST:5432/DB_NAME?sslmode=verify-full` with actual values. |
   | `GITHUB_APP_ID` | App only. Positive numeric App ID, distinct from the installation ID. |
   | `WEBHOOK_SECRET` | App only. Same high-entropy value as the GitHub App, minimum 16 bytes. |
   | `DASHBOARD_ACCESS_KEY`, `MCP_ACCESS_KEY` | Optional app-only, independent random values of at least 32 bytes without whitespace. Leave unset to disable these endpoints and inventory polling. |
   | `OPENAI_API_KEY`, `OPENCODE_API_KEY` | Broker only. Supply only the selected providers' keys, printable ASCII without whitespace. OpenCode Go uses `OPENCODE_API_KEY`, including for DeepSeek. |

   Compose reads these values from Coolify's runtime environment. Its local
   config/secret implementation copies files into the container filesystem;
   protect the deployment `.env`, stopped containers, logs and backups.
   Environment secrets can be visible through Docker inspection. Compose may
   interpolate service variables when parsing the file for a build; no
   Dockerfile consumes them. Never share rendered Compose output with secrets.

5. Example `DOOV_CONFIG_YAML` for OpenAI only. Replace the repository,
   installation ID and branch. Preserve existing gates and worker limits
   when migrating. Replace the **entire** old `sandbox` mapping; no `image`,
   `providers`, `network` or `key_file` here.

   ```yaml
   workers: 2
   timeout_seconds: 600
   review_model: openai/gpt-6.3-astra#low
   coding_model: openai/gpt-6.3-astra#medium
   sandbox:
     runner_socket: /control/runner.sock
   repos:
     example/project:
       installation: 12345
       target: main
       live: false
       repair: false
       merge: false
   ```

   For mixed providers change `coding_model` to `opencode-go/deepseek-v4-pro`
   and supply both keys. For Go alone use Go IDs for both models. `live: false`
   disables live writes; it can still run inference and incur charges.
6. **Deploy** after the cutover checks below. Expect `agent` to exit **0**
   after `/bin/true`, then `broker` and `app` to become healthy. Only the app
   exposes 8080 to the proxy; no service publishes a host port. Visit
   `https://YOUR_HOST/health` (200, empty body). Point the GitHub App webhook
   at `https://YOUR_HOST/webhook` with JSON and the matching secret. Check
   delivery status and a disposable review before enabling writes.

## Manual drained upgrade, cutover and rollback

**Use a manual stop-before-start upgrade.** Rolling replacement on Coolify
has not been verified. Keep automatic deployments disabled until a disposable
Coolify test confirms signal delivery, stop order, grace periods and recovery
with active and queued work.

1. Back up the external DB and record the prior trusted revision, policy,
   secret references, webhook and domain. Disable automatic deployments and
   pause webhook delivery/admission. Drain queued work and running jobs; check
   for pending repairs, merges and retries using the
   [drain queries](operations.md#planned-stops-and-interruption-recovery).
   A new app can immediately claim
   existing work, even before DNS changes.
2. **Stop the old resource**, verify all old workers and agents have stopped,
   and detach its proxy route before reusing the hostname. Never run old and
   new resources against the same database concurrently. Keep the old resource
   stopped for rollback. **Never delete the database, its resource or storage.**
3. Deploy the new application using the retained DB URL. After health and
   synthetic checks, resume delivery and redeliver missed events. For updates
   or key rotation drain, stop and redeploy the full resource so both services
   get fresh files and the broker resolves the newly built image. For rollback
   pause and drain again, stop the new resource first, verify schema and agent
   compatibility, then restore the old configuration and route and start only
   the old resource.

Compose's `app` dependency on `broker` puts app shutdown first. Keep the
database and broker available while the app drains (90s stop grace). Then
stop the broker (105s stop grace). On SIGTERM the broker stops accepting
requests, gives active requests up to 45s, then cancels and removes agents
before releasing the volume locks. Avoid shorter platform stop timeouts.
After a forced stop, retain both volumes: the broker reconciles its own
labelled containers and staging directories before opening the socket.
Verify broker health, then app health, and check for expired or dead jobs
and unexpected surviving containers before restoring traffic.

## What to check if readiness fails

Coolify's Compose build builds all three targets. `pull_policy: never` keeps
the agent local. Leave the completed one-shot container in place. The broker
uses its default 12-hex Docker hostname to find its own mounts and project.
It checks the instance tag, Compose project/service and protocol labels, image
configuration and ID against the successful one-shot before accepting jobs.
It launches by immutable ID with pulls disabled. Labels cannot authenticate
an image against someone controlling the builder or daemon. If tags were
changed or the completed container was pruned, rebuild and recreate the whole
resource from the trusted revision.

The broker locks separate `control` and `jobs` volumes. The app sees only
read-only `control`; each networkless agent gets three read-only job subpaths
and a dummy provider credential. See [gateway restrictions](provider-gateway.md).
Broker health probes the policy-checked Unix socket after reconciliation.
App `/health` checks PostgreSQL and the same socket. Neither probes GitHub,
provider entitlements or a full inference. A failed probe does not itself
restart a container. Check API compatibility, local volume options, selected
keys, config equality and PEM formatting; never bypass the checks.

## Disposable-host verification

On a clean Linux/amd64 Docker host with Compose 2.40.3, Go 1.27.5+, Git,
Bash and OpenSSL, run `DOOV_REQUIRE_UNIX=1 go test -race -count=1 ./...`
and `bash scripts/smoke-coolify.sh` from the repository root. Set `COMPOSE_BIN`
to use a standalone Compose binary. Use no credentials or production data.
The script builds the images, adds a temporary PostgreSQL fixture and internal
networks, generates a disposable RSA key, probes health and runs the real agent
through the broker launch code against a local TLS fixture. It tests a wrong
tag, broker loss, stale agent removal, ordered stop and restart, and a
second isolated inference. It removes its own test project and volumes. This does
not exercise Coolify, public TLS, GitHub or live providers. The
[CI workflow](../.github/workflows/coolify-smoke.yml) runs these checks on
a disposable GitHub-hosted runner.
