#!/usr/bin/env bash
# Disposable GitHub-hosted Linux runner only. Never reuse installation data.
set -euo pipefail
[[ ${GITHUB_ACTIONS:-} == true && ${RUNNER_ENVIRONMENT:-} == github-hosted && $PLATFORM == linux/amd64 ]]
export CREWSHIP_MANAGED_LAUNCH_CREWS=crew-1
export CREWSHIP_SERVER_IMAGE=crewship:pr-build
NEXTAUTH_SECRET=$(openssl rand -hex 32)
ENCRYPTION_KEY=$(openssl rand -hex 32)
CREWSHIP_INTERNAL_TOKEN="managed-fixture-$(openssl rand -hex 32)"
export NEXTAUTH_SECRET ENCRYPTION_KEY CREWSHIP_INTERNAL_TOKEN
echo "::add-mask::$CREWSHIP_INTERNAL_TOKEN"
echo "::add-mask::$NEXTAUTH_SECRET"
echo "::add-mask::$ENCRYPTION_KEY"
base=/srv/crewship-managed
sudo mkdir -m 0755 "$base"
sudo install -d -o 1003 -g 1003 -m 0700 "$base"/{data,logs,storage}
work=$(mktemp -d)
# The override contains only the environment variable name.
printf 'services:\n  crewship:\n    environment:\n      - CREWSHIP_INTERNAL_TOKEN\n' > "$work/authority.yml"
compose=(docker compose -p managed-smoke -f docker/docker-compose.prod.yml -f docker/docker-compose.managed.yml -f "$work/authority.yml")
crew_id=
cleanup() {
  if [[ $? != 0 ]]; then
    docker logs crewship 2>&1 | grep -Ei 'managed IPC|managed Docker preflight|bind managed' || true
  fi
  if [[ "$crew_id" =~ ^[0-9a-f]{64}$ ]]; then docker rm -f "$crew_id" >/dev/null; fi
  "${compose[@]}" down --timeout 5
}
trap cleanup EXIT
check_port() {
  "${compose[@]}" config --format json | jq -e --arg host "$1" --arg port "$2" '
    .services.crewship.ports as $ports |
    ($ports | length) == 1 and $ports[0].host_ip == $host and
    $ports[0].published == $port and $ports[0].target == 8080 and
    $ports[0].protocol == "tcp"'
}
check_port 127.0.0.1 8080
CREWSHIP_PUBLISH_ADDRESS=192.0.2.10 CREWSHIP_PORT=18080 check_port 192.0.2.10 18080
export CREWSHIP_PORT=18080
"${compose[@]}" pull docker-socket-proxy
"${compose[@]}" up -d --no-build --pull never docker-socket-proxy
# Refuse both an identity collision and a writable but mismatched host bind.
refuse_start() {
  local expected=$1 status=0
  shift
  timeout 30 "${compose[@]}" run --rm --no-deps "$@" crewship start > "$work/refusal" 2>&1 || status=$?
  test "$status" = 78
  grep -F "$expected" "$work/refusal"
}
refuse_start "expected server 1003:1003" --user 1001:1001
sudo install -d -o 1003 -g 1003 -m 0700 "$base/other"
refuse_start "expected same-path storage bind" -v "$base/other:$base/storage"
"${compose[@]}" up -d --no-build --pull never --wait --wait-timeout 120
test "$(docker port crewship 8080/tcp)" = 127.0.0.1:18080
curl -fsS --max-time 5 http://127.0.0.1:18080/healthz >/dev/null
test "$(docker network inspect managed-smoke_server-egress --format '{{len .Containers}}')" = 1
test "$(docker exec crewship printenv CREWSHIP_MANAGED_LAUNCH_CREWS)" = crew-1
docker exec crewship docker version --format '{{.Server.Version}}'
# Verify one denied endpoint without making any change to the daemon.
docker exec crewship sh -ec '
  test ! -e /var/run/docker.sock
  if result=$(wget -T 5 -S -O /dev/null http://docker-socket-proxy:2375/secrets 2>&1); then exit 1; fi
  echo "$result" | grep "403"
'
mkdir "$work/crew"
printf '{"private":true}\n' > "$work/package.json"
pnpm --dir "$work" add --ignore-scripts --save-exact @openai/codex@0.177.4
native=$(find "$work/node_modules" -type f -path '*/vendor/x86_64-unknown-linux-musl/bin/codex' -print -quit)
test -x "$native"
install -m 0555 "$native" "$work/crew/codex"
CGO_ENABLED=0 go test -tags managed_image -c -o "$work/crew/ipc-test" ./internal/sidecar
cat > "$work/crew/Dockerfile" <<'DOCKERFILE'
FROM node:24-bookworm-slim@sha256:ba849c60be29959425b8734d57b8b4b7d56f98edd9504c9af091d5281095a71e
RUN groupadd -g 1001 agent && useradd -m -u 1001 -g agent -s /bin/bash agent
COPY --chmod=0555 ipc-test /usr/local/bin/ipc-test
COPY --chmod=0555 codex /opt/native/codex
DOCKERFILE
docker build --network none -t crewship:managed-fixture "$work/crew"
image=$(docker image inspect -f '{{.Id}}' crewship:managed-fixture)
address=$(docker inspect -f '{{(index .NetworkSettings.Networks "crewship-agents").IPAddress}}' crewship)
test -n "$address"
CGO_ENABLED=0 go test -tags managed_image -c -o "$work/probe" ./internal/server
docker cp "$work/probe" crewship:/tmp/probe
docker cp internal/devcontainer/testdata/codex-v5.lock crewship:/tmp/codex-v5.lock
docker cp "$work/crew/codex" crewship:/tmp/fixture-codex
docker exec -e FIXTURE_RESTART=1 -e FIXTURE_IMAGE="$image" -e FIXTURE_COMMIT="$GITHUB_SHA" -e FIXTURE_ADDRESS="$address" \
  crewship /tmp/probe -test.v -test.timeout=4m -test.run '^Test(ManagedServerImage|ImageShellProof)$' | tee "$work/proof"
grep -F -- "--- PASS: TestImageShellProof " "$work/proof"
for name in listing lookup ipc; do
  grep -F -- "--- PASS: TestManagedServerImage/$name " "$work/proof"
done
pair=$(sed -n 's/^.*restart_fixture=//p' "$work/proof")
[[ "$pair" =~ ^[0-9a-f]{64},[0-9a-f]{64}$ ]]
crew_id=${pair%,*}
expected=${pair#*,}
sidecar_pid() {
  docker top "$crew_id" -eo pid,uid,comm | awk '$2 == 1002 && $3 ~ /^crewship-sideca/ {print $1}'
}
original_pid=$(sidecar_pid)
[[ "$original_pid" =~ ^[0-9]+$ ]]
verify_identity() {
  test "$(sidecar_pid)" = "$original_pid"
  echo "Checking live IPC from crew $crew_id and sidecar PID $original_pid"
  test "$(docker inspect -f '{{len .NetworkSettings.Networks}}' "$crew_id")" = 1
  docker exec --user 1002:1002 "$crew_id" /usr/local/bin/crewship-sidecar --health-json --addr 127.0.0.1:9119 |
    jq -e --arg id "$expected" '.ipc_fingerprint == $id'
}
verify_identity
"${compose[@]}" restart crewship
"${compose[@]}" up -d --no-build --pull never --wait --wait-timeout 90
verify_identity
old=$(docker inspect -f '{{.Id}}' crewship)
"${compose[@]}" stop crewship
docker run --rm --network crewship-agents --entrypoint /usr/local/bin/node crewship:managed-fixture \
  -e 'if (Object.values(require("node:os").networkInterfaces()).flat().some(i => i.address === "172.30.245.2")) process.exit(1)'
"${compose[@]}" up -d --no-build --pull never --force-recreate --no-deps --wait --wait-timeout 90 crewship
test "$(docker inspect -f '{{.Id}}' crewship)" != "$old"
verify_identity
