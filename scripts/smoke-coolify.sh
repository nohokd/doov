#!/usr/bin/env bash
# Disposable local Linux/amd64 Docker host ONLY. No production .env or data.
set -euo pipefail
cd "$(dirname "$0")/.."
if [[ ! -S /var/run/docker.sock ]]; then
  echo "Requires a disposable host with /var/run/docker.sock" >&2
  exit 1
fi
unset DOCKER_CONTEXT DOCKER_TLS_VERIFY DOCKER_CERT_PATH
export DOCKER_HOST=unix:///var/run/docker.sock
tmp=$(mktemp -d)
trap 'rm -rf "$tmp"' EXIT
project="doovsmoke$(openssl rand -hex 8)"
compose=(docker compose)
if [[ -n ${COMPOSE_BIN:-} ]]; then compose=("$COMPOSE_BIN"); fi
export DOOV_INSTANCE="$project" DOOV_HOST=doov.invalid GITHUB_APP_ID=1 WEBHOOK_SECRET=synthetic-webhook-secret
export DATABASE_URL=postgres://postgres:synthetic-db@fixture/postgres?sslmode=disable
export OPENAI_API_KEY=synthetic-openai OPENCODE_API_KEY=synthetic-go
export DASHBOARD_ACCESS_KEY='' MCP_ACCESS_KEY='' POSTGRES_PASSWORD=synthetic-db
GITHUB_PRIVATE_KEY_PEM=$(openssl genrsa 2048 2>/dev/null)
export GITHUB_PRIVATE_KEY_PEM
export DOOV_CONFIG_YAML='workers: 1
sandbox: {runner_socket: /control/runner.sock}
repos: {example/test: {installation: 1, target: main, live: false}}'
cat > "$tmp/fixture.yaml" <<'YAML'
services:
  fixture:
    image: postgres:17
    networks: [proxy]
    environment:
      POSTGRES_PASSWORD: synthetic-db
    tmpfs: [/var/lib/postgresql/data]
    healthcheck:
      test: ["CMD", "pg_isready", "-U", "postgres"]
      interval: 2s
      retries: 30
  app:
    depends_on:
      fixture:
        condition: service_healthy
networks:
  default:
    internal: true
YAML
dc() {
  "${compose[@]}" --env-file /dev/null -p "$project" -f compose.coolify.yaml -f "$tmp/fixture.yaml" "$@"
}
cleanup() {
  docker ps -aq --filter "label=io.doov.runner=${project}_jobs" | xargs -r docker rm -f
  dc down -v --rmi local
  docker image rm "doov-agent-$project:unified" || true
  docker network rm "$project"
  rm -rf "$tmp"
}
docker version
"${compose[@]}" version
"${compose[@]}" --env-file /dev/null -f compose.yaml --profile app config -q
"${compose[@]}" --env-file /dev/null -f compose.coolify.yaml config -q
CGO_ENABLED=0 go test -tags dockersmoke -c -o "$tmp/smoke.test" .
docker network create --internal "$project"
trap cleanup EXIT
dc build
dc up --no-build -d
broker=$(dc ps -q broker)
agent=$(dc ps -aq agent)
app=$(dc ps -q app)
test "$(docker inspect -f '{{.Config.Hostname}}' "$broker")" = "${broker:0:12}"
test "$(docker inspect -f '{{.State.Status}} {{.State.ExitCode}} {{.HostConfig.NetworkMode}} {{len .Mounts}}' "$agent")" = 'exited 0 none 0'
test "$(docker inspect -f '{{len .Config.ExposedPorts}}' "$broker")" = 0
test "$(docker inspect -f '{{len .Config.ExposedPorts}}' "$agent")" = 0
wait_healthy() {
  for i in {1..45}; do
    if [[ $(docker inspect -f '{{.State.Health.Status}}' "$1") == healthy ]]; then return; fi
    sleep 2
  done
  return 1
}
wait_healthy "$app"
docker exec "$app" sh -ec '
  test "$(id -u)" = 10001
  test ! -e /jobs
  test ! -e /var/run/docker.sock
  test -z "${OPENAI_API_KEY+x}${OPENCODE_API_KEY+x}"
  test -r /run/app.pem
  grep -q " /control ro," /proc/self/mountinfo
  doov -runner-health -config /run/doov.yaml
  doov -http-health'
docker exec "$broker" sh -ec '
  test -S /var/run/docker.sock
  test ! -e /run/app.pem
  test -z "${DATABASE_URL+x}${GITHUB_APP_ID+x}${WEBHOOK_SECRET+x}"
  doov -broker -validate -config /run/doov.yaml'
docker cp "$tmp/smoke.test" "$broker:/tmp/smoke.test"
docker exec "$broker" /tmp/smoke.test -test.v -test.run '^TestDockerAgent$' -test.timeout 120s
test -z "$(docker ps -aq --filter "label=io.doov.runner=${project}_jobs")"
docker tag "$(docker inspect -f '{{.Image}}' "$broker")" "doov-agent-$project:unified"
if docker exec "$broker" doov -broker -validate -config /run/doov.yaml; then
  echo "accepted wrong image" >&2
  exit 1
fi
docker tag "$(docker inspect -f '{{.Image}}' "$agent")" "doov-agent-$project:unified"
docker stop "$broker"
if docker exec "$app" doov -http-health; then
  echo "app still ready without broker" >&2
  exit 1
fi
docker exec "$app" test -r /run/app.pem
test "$(docker inspect -f '{{.State.ExitCode}}' "$broker")" = 0
# Simulate residue from a killed broker, scoped to this disposable project.
orphan=$(docker create --network none --label "io.doov.runner=${project}_jobs" \
  --entrypoint /bin/true "doov-agent-$project:unified")
docker start "$broker"
wait_healthy "$broker"
if docker inspect "$orphan" >/dev/null 2>&1; then
  echo "broker left stale agent" >&2
  exit 1
fi
docker exec "$app" doov -http-health
# Exercise Compose stop ordering with the fixture DB still up.
dc stop app broker
for id in "$app" "$broker"; do
  test "$(docker inspect -f '{{.State.Status}} {{.State.ExitCode}}' "$id")" = 'exited 0'
done
docker start "$broker"
wait_healthy "$broker"
docker start "$app"
wait_healthy "$app"
docker exec "$app" doov -http-health
docker exec "$broker" /tmp/smoke.test -test.v -test.run '^TestDockerAgent$' -test.timeout 120s
test -z "$(docker ps -aq --filter "label=io.doov.runner=${project}_jobs")"
