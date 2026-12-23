#!/usr/bin/env bash
# Run a Codex agent from the image customers get, started the way they start it:
# docker/docker-compose.prod.yml with its defaults, no override file, server UID
# 1001, empty volumes. smoke-managed-image.sh covers the UID 1003 pilot launcher.
# Disposable GitHub-hosted Linux runner only. Never reuse installation data.
#
# Real: the image, socket proxy, egress relay, crew sidecar, crew image build,
# mise and Codex. Fixtures: the model, a customer's MCP server and two egress
# targets (customer_image_fixture.py).
set -euo pipefail
image=${1:?usage: smoke-customer-image.sh IMAGE}
[[ ${GITHUB_ACTIONS:-} == true && ${RUNNER_ENVIRONMENT:-} == github-hosted ]]
here=$(cd "$(dirname "$0")" && pwd)
root=$(cd "$here/../.." && pwd)
work=$(mktemp -d)
# 192.88.99.0/24 is retired (RFC 7526) and is not a private range, so the relay
# treats these like internet addresses while they exist only on this runner.
allowed=192.88.99.10
blocked=192.88.99.11
codex=0.177.4

secret() {
  local value
  value=$(openssl rand -hex 32)
  echo "::add-mask::$value" >&2
  printf '%s' "$value"
}
NEXTAUTH_SECRET=$(secret)
ENCRYPTION_KEY=$(secret)
password=$(secret)
model_key=$(secret)
export NEXTAUTH_SECRET ENCRYPTION_KEY
compose=(docker compose -f "$root/docker/docker-compose.prod.yml")
marker="listing-$(openssl rand -hex 8)"
egress_proof="egress-$(openssl rand -hex 8)"
mcp_proof="order-$(openssl rand -hex 8)"

crewship() { docker exec -i crewship crewship "$@"; }
step() { echo "== $* (${SECONDS}s)"; }

cleanup() {
  local status=$? crew
  if [[ $status != 0 ]]; then
    echo "::error::customer image check failed"
    curl -s --max-time 5 "http://$allowed:18080/state" || true
    cat "$work/fixture.log" || true
    crewship crew provision status support || true
    docker logs --tail 150 crewship || true
  fi
  if [[ -n ${fixture_pid:-} ]]; then kill "$fixture_pid" || true; fi
  for crew in $(docker ps -aq --filter label=crewship.crew-id); do docker rm -f "$crew" >/dev/null || true; done
  "${compose[@]}" down --volumes --timeout 5 || true
  return "$status"
}
trap cleanup EXIT

step "Start the fixtures"
sudo ip address add "$allowed/32" dev lo
sudo ip address add "$blocked/32" dev lo
openssl req -x509 -newkey rsa:2048 -nodes -days 1 -subj '/CN=Customer fixture CA' \
  -addext basicConstraints=critical,CA:TRUE -addext keyUsage=critical,keyCertSign \
  -keyout "$work/ca.key" -out "$work/ca.pem" 2>/dev/null
openssl req -newkey rsa:2048 -nodes -subj '/CN=customer-fixture' \
  -keyout "$work/server.key" -out "$work/server.csr" 2>/dev/null
printf 'subjectAltName=IP:%s,IP:%s\nextendedKeyUsage=serverAuth\n' "$allowed" "$blocked" > "$work/server.ext"
openssl x509 -req -in "$work/server.csr" -CA "$work/ca.pem" -CAkey "$work/ca.key" -CAcreateserial \
  -days 1 -extfile "$work/server.ext" -out "$work/server.pem" 2>/dev/null
python3 "$here/customer_image_fixture.py" serve --allowed "$allowed" --blocked "$blocked" \
  --certificate "$work/server.pem" --key "$work/server.key" \
  --marker "$marker" --egress-proof "$egress_proof" --mcp-proof "$mcp_proof" > "$work/fixture.log" 2>&1 &
fixture_pid=$!
# Both addresses answer from here, so a later refusal is the crew's policy.
for address in "$allowed" "$blocked"; do
  curl -fsS --retry 20 --retry-delay 1 --retry-all-errors --max-time 5 --cacert "$work/ca.pem" \
    "https://$address:18443/proof" | grep -Fx "$egress_proof"
done

step "Start the production Compose file"
# Compose looks for this name when it does not build. It is the only
# difference from `docker compose -f docker/docker-compose.prod.yml up -d`.
docker tag "$image" docker-crewship
"${compose[@]}" pull --quiet docker-socket-proxy
"${compose[@]}" up -d --no-build --wait --wait-timeout 120
test "$(docker inspect -f '{{.Image}}' crewship)" = "$(docker image inspect -f '{{.Id}}' "$image")"
test "$(docker exec crewship id -u)" = 1001
test -z "$(docker exec crewship printenv CREWSHIP_MANAGED_LAUNCH_CREWS || true)"

step "Set up the installation"
# init prints an access token on stderr: show its output only without that token.
if ! printf '%s' "$password" | crewship init --email owner@example.com --name Owner --password-stdin > "$work/init" 2>&1; then
  grep -v -i token "$work/init" || true
  exit 1
fi
printf '%s' "$password" | crewship login --email owner@example.com --password-stdin >/dev/null
crewship workspace use "$(crewship workspace list --format json | jq -er '.[0].slug')"
crewship crew create --name Support --slug support --network-mode restricted --allowed-domains "$allowed"

# The model key is only sent over https, so the crew image must trust the
# fixture's CA. Everything else in it is the default image of a new crew.
base=$(crewship crew provision status support --format json | jq -er '.devcontainer_config | fromjson | .image')
mkdir "$work/base"
cp "$work/ca.pem" "$work/base/ca.crt"
docker build --quiet -t ghcr.io/crewship-ai/customer-image-smoke:local -f - "$work/base" <<DOCKERFILE
FROM $base
COPY ca.crt /usr/local/share/ca-certificates/customer-fixture.crt
RUN update-ca-certificates && mkdir -p /opt/customer && touch /opt/customer/$marker
DOCKERFILE
crewship crew config support --runtime-image ghcr.io/crewship-ai/customer-image-smoke:local

crewship agent create --name Clerk --slug clerk --crew support --cli-adapter CODEX_CLI --llm-model openai_compat/gpt-5.5
printf '%s' "$model_key" | crewship credential create --name model --type API_KEY --provider OPENAI_COMPAT \
  --base-url "https://$allowed:18443/v1" --value-stdin
crewship credential assign model clerk --env-var-name OPENAI_COMPAT_API_KEY
# Added the way a customer adds one: no approval setting anywhere.
crewship integration crew create support --name orders --transport streamable-http --endpoint "http://$allowed:18080/mcp"

# Saving a configuration can start a build by itself; then the request is
# refused and the running build is watched. The next request confirms that the
# image matches the current configuration. A failed download gets a retry.
provision() {
  local try
  for try in 1 2 3; do
    if crewship crew provision support; then return 0; fi
    echo "Provisioning request $try did not complete; watching the current build"
    crewship crew provision status support --watch || true
  done
  crewship crew provision support
}
built_codex() {
  crewship crew provision status support --format json |
    jq -e --arg version "$codex" '.status == "completed" and
      any(.toolchain.built.tools[]; .binary == "codex" and .version == $version)' >/dev/null
}

step "Build the crew image"
provision

step "Resolve and apply a version 5 lock"
printf '{"tools":{"codex":"%s"}}\n' "$codex" | docker exec -i crewship sh -c 'cat > /tmp/mise.json'
docker exec crewship sh -ec '
  crewship crew provision lock-resolve /tmp/mise.json --crew support > /tmp/resolution.json
  crewship crew provision lock-apply /tmp/mise.json /tmp/resolution.json > /tmp/mise-locked.json'
docker exec crewship cat /tmp/resolution.json |
  jq -e 'any(.lock.files[]; split("\n") | any(. == "lockfile_version = 5"))' >/dev/null
crewship crew config support --mise /tmp/mise-locked.json
provision
built_codex
crewship crew config support --export | grep -F 'lockfile_version = 5' >/dev/null

step "Start the crew on the locked image"
crewship crew start support
crew_id=$(crewship crew get support --format json | jq -er '.id')
container=$(docker ps -q --no-trunc --filter "label=crewship.crew-id=$crew_id" --filter label=crewship.kind=crew)
[[ $container =~ ^[0-9a-f]{64}$ ]]
test "$(docker inspect -f '{{.Image}}' "$container")" = \
  "$(crewship crew provision status support --format json | jq -er '.cached_image')"

step "Run the agent"
before=$(curl -fsS "http://$allowed:18080/state" | jq -e --arg a "$blocked" '.connections[$a]')
crewship run clerk 'List the customer files, check the network and look up order 7.' --no-stream | tee "$work/answer"
grep -F CUSTOMER-SMOKE-DONE "$work/answer"
curl -fsS "http://$allowed:18080/state" | tee "$work/state" |
  jq -e --arg a "$blocked" --argjson before "$before" \
    '.mcp_calls == 1 and .failures == [] and .connections[$a] == $before'

step "Check the saved chat and inspect"
chat=$(crewship chat list clerk --format json | jq -er 'if length == 1 then .[0].id else error("expected one chat") end')
run=$(crewship run list --format json | jq -er 'if length == 1 then .[0].id else error("expected one run") end')
# The transcript and the journal are written just after the answer is sent.
for try in $(seq 1 15); do
  if crewship chat "$chat" --format json > "$work/chat.json" &&
    crewship inspect "$run" --format json > "$work/inspect.json" &&
    python3 "$here/customer_image_fixture.py" verify-chat --marker "$marker" --egress-proof "$egress_proof" \
      --mcp-proof "$mcp_proof" < "$work/chat.json" 2> "$work/errors" &&
    python3 "$here/customer_image_fixture.py" verify-inspect < "$work/inspect.json" 2> "$work/errors"; then
    crewship inspect "$run"
    step "Codex agent verified in the customer image on $(uname -m)"
    exit 0
  fi
  sleep 1
done
echo "Gave up after $try attempts"
cat "$work/errors"
crewship chat "$chat" --parts || true
crewship inspect "$run" || true
exit 1
