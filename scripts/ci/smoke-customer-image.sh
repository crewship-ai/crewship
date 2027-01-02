#!/usr/bin/env bash
# Run a Codex agent from the image customers get, started the way they start it:
# docker/docker-compose.prod.yml with its defaults, no override file, server UID
# 1001, empty volumes. smoke-managed-image.sh covers the UID 1003 pilot launcher.
# Disposable GitHub-hosted Linux runner only. Never reuse installation data.
#
# Real: the image, socket proxy, egress relay, crew sidecar, crew image build,
# mise, Codex and, on x86_64, a browser on the App. Fixtures: the model, a
# customer's MCP server and two egress targets (customer_image_fixture.py).
# The model picks no tool by itself, so this does not replace a run on a real one.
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
fixture() { python3 "$here/customer_image_fixture.py" "$@"; }
step() { echo "== $* (${SECONDS}s)"; }

cleanup() {
  local status=$? crew
  if [[ $status != 0 ]]; then
    echo "::error::customer image check failed"
    curl -s --max-time 5 "http://$allowed:18080/state" || true
    cat "$work/fixture.log" || true
    crewship crew provision status support || true
    crewship crew provision status settings || true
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
fixture serve --allowed "$allowed" --blocked "$blocked" \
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
  local crew=$1 try
  for try in 1 2 3; do
    if crewship crew provision "$crew"; then return 0; fi
    echo "Provisioning request $try did not complete; watching the current build"
    crewship crew provision status "$crew" --watch || true
  done
  crewship crew provision "$crew"
}
built_codex() {
  crewship crew provision status support --format json |
    jq -e --arg version "$codex" '.status == "completed" and
      any(.toolchain.built.tools[]; .binary == "codex" and .version == $version)' >/dev/null
}


# Checks the only chat and the only run of an agent, and that the run ended with
# this status. The transcript and the journal are written just after the answer
# is sent, so the check is repeated for a while.
verify_run() {
  local agent=$1 status=$2 agent_id chat run try
  shift 2
  agent_id=$(crewship agent get "$agent" --format json | jq -er '.id')
  chat=$(crewship chat list "$agent" --format json | jq -er 'if length == 1 then .[0].id else error("expected one chat") end')
  run=$(crewship run list --format json | jq -er --arg agent "$agent_id" \
    'map(select(.agent_id == $agent)) | if length == 1 then .[0].id else error("expected one run") end')
  for try in $(seq 1 15); do
    if crewship chat "$chat" --format json > "$work/chat.json" &&
      crewship inspect "$run" --format json > "$work/inspect.json" &&
      crewship run list --format json | jq -e --arg run "$run" --arg status "$status" \
        'any(.[]; .id == $run and .status == $status)' > "$work/errors" &&
      fixture verify --chat "$work/chat.json" --inspect "$work/inspect.json" "$@" 2> "$work/errors"; then
      crewship inspect "$run"
      return 0
    fi
    sleep 1
  done
  echo "Gave up after $try attempts"
  cat "$work/errors"
  crewship run list || true
  crewship chat "$chat" --parts || true
  crewship inspect "$run" || true
  return 1
}

step "Build the crew image"
provision support

step "Resolve and apply a version 5 lock"
printf '{"tools":{"codex":"%s"}}\n' "$codex" | docker exec -i crewship sh -c 'cat > /tmp/mise.json'
docker exec crewship sh -ec '
  crewship crew provision lock-resolve /tmp/mise.json --crew support > /tmp/resolution.json
  crewship crew provision lock-apply /tmp/mise.json /tmp/resolution.json > /tmp/mise-locked.json'
docker exec crewship cat /tmp/resolution.json |
  jq -e 'any(.lock.files[]; split("\n") | any(. == "lockfile_version = 5"))' >/dev/null
crewship crew config support --mise /tmp/mise-locked.json
provision support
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
crewship run clerk "$(fixture prompt customer)" --no-stream | tee "$work/answer"
grep -F CUSTOMER-SMOKE-DONE "$work/answer"
curl -fsS "http://$allowed:18080/state" | tee "$work/state" |
  jq -e --arg a "$blocked" --argjson before "$before" \
    '.mcp_calls == 1 and .failures == [] and .connections[$a] == $before'

step "Check the saved chat and inspect"
verify_run clerk COMPLETED --result "$marker" --result "$egress_proof" --result blocked=403 --result "$mcp_proof" \
  --calls '{"bash":2,"mcp_tool":1}'

step "Refuse a file change"
crewship agent create --name Reader --slug reader --crew support --cli-adapter CODEX_CLI \
  --llm-model openai_compat/gpt-5.5 --tool-profile MINIMAL
crewship credential assign model reader --env-var-name OPENAI_COMPAT_API_KEY
if crewship run reader "$(fixture prompt refused)" --no-stream; then
  echo "A run whose file change was refused ended as a success"
  exit 1
fi
verify_run reader FAILED --refused

step "Apply a crew from a file"
manifest=$here/customer-image/crew.yaml
# A misspelled field stops the whole file before anything is created.
if sed 's/^  mise:/  mice:/' "$manifest" | crewship apply --file - > "$work/apply" 2>&1; then
  cat "$work/apply"
  exit 1
fi
grep -F 'unknown field "spec.mice"' "$work/apply"
crewship crew list --format json | jq -e 'all(.[]; .slug != "settings")' >/dev/null
crewship apply --file - < "$manifest"
crewship crew get settings --format json | jq -e '.name == "Settings from Git" and
  .description == "Applied from a file" and .icon == "wrench" and .color == "#3B82F6"'
crewship apply --file - < "$manifest" | tee "$work/apply"
grep -F 'Applied: 0 created, 0 updated, 2 unchanged, 0 deleted.' "$work/apply"

step "Run its agent with the tool the file asks for"
provision settings
crewship credential assign model keeper --env-var-name OPENAI_COMPAT_API_KEY
crewship run keeper "$(fixture prompt settings)" --no-stream | tee "$work/answer"
grep -F CUSTOMER-SMOKE-DONE "$work/answer"
verify_run keeper COMPLETED --result jq-1.8.1 --calls '{"bash":1}'

step "Keep a value in an App"
jq -n --rawfile app "$here/customer-image/app.json" '{entrypoint: "app.json", message: "First version", files: [
  {path: "app.json", media_type: "application/json", content: $app},
  {path: "dashboard.json", media_type: "application/json", content: "{\"schema_version\":1,\"collections\":[\"visits\"]}"}]}' |
  crewship page artifact create site-visits --name "Site visits" --file - > "$work/app"
page=$(jq -er '.page_id' "$work/app")
workspace=$(crewship workspace list --format json | jq -er '.[0].id')
# The interface is the same on every architecture, and the workflow installs a
# browser only for this one.
if [[ $(uname -m) == x86_64 ]]; then
  CUSTOMER_IMAGE_PASSWORD=$password node "$here/customer-image/app.mjs" http://localhost:8080 owner@example.com "$page" "$workspace"
else
  echo "The App is created here but opened in a browser only on x86_64"
fi

curl -fsS "http://$allowed:18080/state" | jq -e '.failures == []' >/dev/null
step "Customer image verified on $(uname -m)"
