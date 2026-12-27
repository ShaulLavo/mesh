#!/usr/bin/env bash
# Runs scripts/release.sh against a local git remote and a fake gh that keeps
# releases on disk: reservation, staging, native probes, signing a fresh draft,
# a rerun after the Cask step failed, and the Cask PR handoff controls.
set -euo pipefail

repo_root=$(cd -- "$(dirname -- "${BASH_SOURCE[0]}")/.." && pwd)
test_root=$(mktemp -d "${TMPDIR:-/tmp}/mesh-release-test.XXXXXX")
trap 'rm -rf -- "$test_root"' EXIT
remote=$test_root/remote.git
checkout=$test_root/checkout
state=$test_root/github
mkdir -p "$test_root/bin" "$checkout" "$state/releases"

fail() {
  echo "test-release: $*" >&2
  exit 1
}

expect_failure() {
  local message=$1
  shift
  if ("$@") >"$test_root/error" 2>&1; then
    fail "accepted: $*"
  fi
  grep -Fq -- "$message" "$test_root/error" || {
    cat "$test_root/error" >&2
    fail "missing '$message' from: $*"
  }
}

# A throwaway Ed25519 key. The script under test pins the hash of the trusted
# mesh-update.pub, so the copy here pins this key's hash instead.
openssl genpkey -algorithm ed25519 -out "$test_root/signing.pem" 2>/dev/null
public_key=$(openssl pkey -in "$test_root/signing.pem" -pubout -outform DER | tail -c 32 | base64)
public_hash=$(printf '%s\n' "$public_key" | sha256sum | awk '{print $1}')
mkdir -p "$test_root/scripts"
sed "s/^trusted_key_file_sha256=.*/trusted_key_file_sha256=$public_hash/" "$repo_root/scripts/release.sh" >"$test_root/scripts/release.sh"
chmod +x "$test_root/scripts/release.sh"
(cd "$repo_root" && go build -trimpath -o "$test_root/mesh-update-assets" ./cmd/mesh-update-assets)

git init -q --bare "$remote"
git init -q -b main "$checkout"
git -C "$checkout" config user.name test
git -C "$checkout" config user.email test@example.invalid
git -C "$checkout" remote add origin "$remote"
mkdir "$checkout/Casks"
echo 'cask v0.1.1' >"$checkout/Casks/mesh.rb"
git -C "$checkout" add .
git -C "$checkout" commit -qm base
base=$(git -C "$checkout" rev-parse HEAD)
git -C "$checkout" tag v0.1.1
echo source >"$checkout/source"
git -C "$checkout" add source
git -C "$checkout" commit -qm source
source_sha=$(git -C "$checkout" rev-parse HEAD)
git -C "$checkout" push -q origin main --tags
git --git-dir="$remote" symbolic-ref HEAD refs/heads/main
git config --file "$test_root/gitconfig" url."file://$remote".insteadOf https://github.com/ShaulLavo/mesh.git
cat >"$remote/hooks/pre-receive" <<'HOOK'
#!/usr/bin/env bash
while read -r old new ref; do
  [[ $ref != refs/heads/main ]] || { echo 'default branch push rejected' >&2; exit 1; }
done
HOOK
chmod +x "$remote/hooks/pre-receive"
mkdir -p "$state/releases/v0.1.1/assets"
echo false >"$state/releases/v0.1.1/draft"
cp "$checkout/Casks/mesh.rb" "$state/releases/v0.1.1/assets/mesh.rb"
echo v0.1.1 >"$state/latest"

cat >"$test_root/bin/gh" <<'GH'
#!/usr/bin/env bash
set -euo pipefail
printf '%s\n' "$*" >>"$GH_LOG"
release=$GH_STATE/releases/${3:-none}
option() {
  local name=$1
  shift
  while (( $# )); do
    if [[ $1 == "$name" ]]; then printf '%s\n' "$2"; return; fi
    shift
  done
  return 1
}
seal_inventory() {
  local root=$1 file name id digest
  for file in "$root"/assets/*; do
    name=${file##*/}
    id=$(cksum <<<"$name" | cut -d' ' -f1)
    if [[ $name == mesh.rb && -f $root/replaced-id ]]; then id=$((id + 1)); fi
    digest=$(sha256sum "$file" | cut -d' ' -f1)
    jq -cn --argjson id "$id" --arg name "$name" --arg digest "sha256:$digest" \
      '{id:$id, name:$name, state:"uploaded", digest:$digest}'
  done | jq -sc '[.]'
}
fake_api_method() {
  case "$3 $4" in
    'GET repos/ShaulLavo/mesh/pulls')
      [[ $(option -f "$@") == head=ShaulLavo:automation/cask-updates ]]
      [[ ${FAIL_LIST:-0} == 0 ]] || { echo 'list API failed' >&2; exit 1; }
      [[ ! -f $GH_STATE/pr ]] || echo 17 ;;
    'PATCH repos/ShaulLavo/mesh/releases/99')
      [[ $* == *'-F draft=false -f make_latest=true'* ]]
      tag=$(cat "$GH_STATE/seal-tag")
      echo false >"$GH_STATE/releases/$tag/draft"
      echo "$tag" >"$GH_STATE/latest" ;;
    'POST repos/ShaulLavo/mesh/statuses/'*)
      head=$(cat "$GH_STATE/pr.validated")
      [[ $* == "api --method POST repos/ShaulLavo/mesh/statuses/$head -f context=Complete CI gate -f state=pending -f description=Waiting for dispatched CI" ]]
      [[ ${FAIL_STATUS:-0} == 0 ]] || { echo 'status API failed' >&2; exit 1; } ;;
    *) echo "unexpected gh API method: $*" >&2; exit 1 ;;
  esac
}
if [[ $1 == api && $2 == --paginate ]]; then
  shift 2
  if [[ $1 == --slurp ]]; then shift; fi
  set -- api "$@"
  paginated=true
fi
case "$1 $2" in
  'api repos/ShaulLavo/mesh/actions/runs/123/attempts/2')
    if [[ ${CANCEL_ATTEMPT:-0} == 1 ]]; then
      echo '{"status":"completed","conclusion":"cancelled"}'
    else
      echo '{"status":"in_progress","conclusion":null}'
    fi ;;
  'api repos/ShaulLavo/mesh/releases/latest') cat "$GH_STATE/latest" ;;
  'api repos/ShaulLavo/mesh/releases/99/assets?per_page=100')
    [[ ${paginated:-false} == true ]]
    seal_inventory "$GH_STATE/releases/$(cat "$GH_STATE/seal-tag")" ;;
  'api repos/ShaulLavo/mesh/actions/workflows/ci.yml/runs?'*)
    commit=$(sed -n 's/.*head_sha=\([0-9a-f]*\).*/\1/p' <<<"$2")
    if grep -Fqx "$commit" <<<"${GREEN_SHAS:-}"; then echo 1; fi ;;
  'api repos/ShaulLavo/mesh/commits/'*'/check-runs?'*)
    [[ ${FAIL_GATE_API:-0} == 0 ]] || { echo 'check-runs API failed' >&2; exit 1; }
    echo "${GATE_SUITE:-1}" ;;
  'api repos/ShaulLavo/mesh/releases?per_page=100')
    [[ ${paginated:-false} == true ]]
    [[ ${FAIL_DRAFTS_API:-0} == 0 ]] || { echo 'drafts API failed' >&2; exit 1; }
    for release in "$GH_STATE"/releases/*; do
      [[ $(cat "$release/draft") == true ]] || continue
      printf '%s\t%s\n' "${release##*/}" "$(cat "$release/target")"
    done ;;
  'api --method') fake_api_method "$@" ;;
  'release view')
    [[ ${FAIL_RELEASE_API:-0} == 0 ]] || { echo 'release API failed' >&2; exit 1; }
    [[ -d $release ]] || { echo 'release not found' >&2; exit 1; }
    case $(option --json "$@") in
      isDraft) cat "$release/draft" ;;
      databaseId,isDraft)
        echo "$3" >"$GH_STATE/seal-tag"
        printf '99\t%s\n' "$(cat "$release/draft")" ;;
      *) exit 1 ;;
    esac ;;
  'release create')
    [[ ! -e $release ]] || { echo 'already_exists' >&2; exit 1; }
    target=$(option --target "$@")
    mkdir -p "$release/assets"
    echo true >"$release/draft"
    echo "$target" >"$release/target"
    echo "https://github.com/ShaulLavo/mesh/releases/tag/untagged-$3" ;;
  'release upload')
    [[ ${FAIL_UPLOAD:-0} == 0 ]] || { echo 'upload API failed' >&2; exit 1; }
    previous=
    for file in "${@:4}"; do
      [[ $file == -* || $previous == --repo ]] || cp "$file" "$release/assets/"
      previous=$file
    done
    [[ $previous == */mesh-update-v2.sig ]] || exit 0
    case ${REPLACE_AFTER_SIGN:-} in
      bytes) echo replaced >"$release/assets/mesh.rb" ;;
      id) touch "$release/replaced-id" ;;
    esac ;;
  'release download')
    directory=$(option --dir "$@")
    previous=
    for argument in "$@"; do
      if [[ $previous == --pattern ]]; then cp "$release/assets/$argument" "$directory/"; fi
      previous=$argument
    done ;;
  'auth setup-git') ;;
  'pr create') touch "$GH_STATE/pr"; echo 17 ;;
  'pr edit') [[ $* == *"--title Update Cask for $(cat "$GH_STATE/latest")"* ]] ;;
  'pr view')
    if [[ $* == *headRefOid* ]]; then
      head=$(git --git-dir="$FIXTURE_REMOTE" rev-parse refs/heads/automation/cask-updates)
      if [[ -s $GH_STATE/pr.lag ]]; then
        sed -i.bak 1d "$GH_STATE/pr.lag"
        head=$(printf '%040d' 0)
      fi
      echo "$head" >"$GH_STATE/pr.validated"
      printf '%s\tmain\tautomation/cask-updates\tfalse\t%s\n' "${PR_REPOSITORY:-ShaulLavo/mesh}" "$head"
    elif [[ $* == *isDraft* ]]; then
      [[ ${FAIL_DRAFT:-0} == 0 ]] || { echo 'draft API failed' >&2; exit 1; }
      echo "${PR_DRAFT:-false}"
    elif [[ $* == *autoMergeRequest* ]]; then
      [[ -f $GH_STATE/pr.auto ]] && echo true || echo false
    fi
    if [[ -n ${RACE_HEAD:-} ]]; then git --git-dir="$FIXTURE_REMOTE" update-ref refs/heads/automation/cask-updates "$RACE_HEAD"; fi ;;
  'pr merge')
    if [[ ${*: -1} != $(git --git-dir="$FIXTURE_REMOTE" rev-parse refs/heads/automation/cask-updates) ]]; then
      echo 'PR head changed after validation' >&2; exit 1
    fi
    [[ ${FAIL_MERGE:-0} == 0 ]] || { echo 'merge API failed' >&2; exit 1; }
    touch "$GH_STATE/pr.auto" ;;
  'run list')
    head=$(git --git-dir="$FIXTURE_REMOTE" rev-parse refs/heads/automation/cask-updates)
    if [[ -f $GH_STATE/pr.ci && $(cat "$GH_STATE/pr.ci") == "$head" ]]; then
      echo '{"status":"completed","conclusion":"success"}'
    fi ;;
  'workflow run')
    [[ ${FAIL_DISPATCH:-0} == 0 ]] || { echo 'dispatch API failed' >&2; exit 1; }
    git --git-dir="$FIXTURE_REMOTE" rev-parse refs/heads/automation/cask-updates >"$GH_STATE/pr.ci" ;;
  *) echo "unexpected gh: $*" >&2; exit 1 ;;
esac
GH
chmod +x "$test_root/bin/gh"

release() {
  (cd "$checkout" && env PATH="$test_root/bin:$PATH" GIT_CONFIG_GLOBAL="$test_root/gitconfig" \
    GITHUB_RUN_ID=123 GITHUB_RUN_ATTEMPT=2 RUNNER_TEMP="$test_root" GH_LOG="$test_root/gh.log" GH_STATE="$state" FIXTURE_REMOTE="$remote" \
    MESH_UPDATE_ASSETS="$test_root/mesh-update-assets" MESH_UPDATE_PUBLIC_KEY="${PUBLIC_KEY-$public_key}" \
    "$test_root/scripts/release.sh" "$@")
}

# Runs release with extra environment; expect_failure keeps it in a subshell.
release_env() {
  while [[ $1 == *=* ]]; do
    export "${1?}"
    shift
  done
  release "$@"
}

output_value() {
  sed -n "s/^$1=//p" <<<"$2"
}

# A goreleaser-shaped dist whose "binaries" report the build identity that
# version --json reports for a real release build.
build_dist() {
  local tag=$1 source=$2 dist=$3 platform os arch stage
  mkdir -p "$dist/homebrew/Casks"
  for platform in darwin_arm64 linux_amd64 linux_arm64; do
    os=${platform%_*}
    arch=${platform#*_}
    stage=$dist/stage-$platform
    mkdir -p "$stage"
    cat >"$stage/mesh" <<MESH
#!/usr/bin/env bash
digest=\$(sha256sum "\$0" | awk '{print \$1}')
key=\${FAKE_UPDATE_KEY:+,\"updateKey\":\"\$FAKE_UPDATE_KEY\"}
printf '{"version":"%s","commit":"%s","digest":"%s","platform":{"os":"$os","arch":"$arch"},"modified":%s%s}\n' \
  "$tag" "$source" "\$digest" "\${FAKE_MODIFIED:-false}" "\$key"
MESH
    chmod +x "$stage/mesh"
    tar -C "$stage" -czf "$dist/mesh_$platform.tar.gz" mesh
  done
  (cd "$dist" && sha256sum mesh_*.tar.gz >checksums.txt)
  echo "cask $tag" >"$dist/homebrew/Casks/mesh.rb"
}

check_reserve() {
  expect_failure 'no successful CI push run' release reserve "$source_sha"
  expect_failure 'full lowercase commit SHA' release reserve main
  expect_failure 'no successful main CI Complete CI gate' release_env GREEN_SHAS="$source_sha" GATE_SUITE=2 reserve "$source_sha"
  expect_failure 'check-runs API failed' release_env GREEN_SHAS="$source_sha" FAIL_GATE_API=1 reserve "$source_sha"
  expect_failure 'drafts API failed' release_env GREEN_SHAS="$source_sha" FAIL_DRAFTS_API=1 reserve "$source_sha"
  # A legacy draft may exist without a git tag. Its number is already taken.
  mkdir -p "$state/releases/v0.1.2/assets"
  echo true >"$state/releases/v0.1.2/draft"
  echo "$base" >"$state/releases/v0.1.2/target"
  # A draft left behind by an interrupted reservation is reused before allocating a new one.
  mkdir -p "$state/releases/v0.1.4/assets"
  echo true >"$state/releases/v0.1.4/draft"
  echo "$source_sha" >"$state/releases/v0.1.4/target"
  reserved=$(GREEN_SHAS=$source_sha release reserve "$source_sha")
  [[ $(output_value tag "$reserved") == v0.1.4 ]]
  [[ $(git --git-dir="$remote" rev-parse 'refs/tags/v0.1.4^{commit}') == "$source_sha" ]]
  rm -r "$state/releases/v0.1.4"
  git -C "$checkout" push -q origin :refs/tags/v0.1.4
  git -C "$checkout" tag -d v0.1.4 >/dev/null
  reserved=$(GREEN_SHAS=$source_sha release reserve "$source_sha")
  [[ $(output_value state "$reserved") == draft ]] || fail "reserve: $reserved"
  tag=$(output_value tag "$reserved")
  [[ $tag == v0.1.3 && $(output_value source "$reserved") == "$source_sha" ]] || fail "reserve: $reserved"
  [[ $(git --git-dir="$remote" rev-parse 'refs/tags/v0.1.3^{commit}') == "$source_sha" ]]
  # A second dispatch for the same source (a dry run, then the real one) reuses the draft.
  [[ $(GREEN_SHAS=$source_sha release reserve "$source_sha") == "$reserved" ]] || fail 'reserve did not reuse its draft'
  [[ $(grep -c '^release create ' "$test_root/gh.log") == 1 ]]
  git -C "$checkout" switch -qc side "$base"
  echo side >"$checkout/side"
  git -C "$checkout" add side
  git -C "$checkout" commit -qm side
  side=$(git -C "$checkout" rev-parse HEAD)
  git -C "$checkout" push -q origin side
  git -C "$checkout" switch -q main
  expect_failure 'not on the first-parent history of main' release_env GREEN_SHAS="$side" reserve "$side"
}

check_stage_and_probe() {
  build_dist "$tag" "$source_sha" "$test_root/dist"
  expect_failure 'upload API failed' release_env FAIL_UPLOAD=1 stage "$tag" "$test_root/dist"
  staged=$(release stage "$tag" "$test_root/dist")
  manifest_sha=$(output_value manifest_sha256 "$staged")
  packages_sha=$(output_value packages_sha256 "$staged")
  [[ $packages_sha =~ ^[0-9a-f]{64}$ ]] || fail "stage: $staged"
  [[ $manifest_sha =~ ^[0-9a-f]{64}$ ]] || fail "stage: $staged"
  [[ $(sha256sum "$state/releases/$tag/assets/mesh-update-v2.json" | awk '{print $1}') == "$manifest_sha" ]]
  export FAKE_UPDATE_KEY
  FAKE_UPDATE_KEY=$(printf '%s' "$public_key" | base64 -d | sha256sum | awk '{print $1}')
  for asset in mesh-linux-amd64 mesh-linux-arm64 mesh-darwin-arm64; do
    release probe "$tag" "$source_sha" "$manifest_sha" "$asset" >/dev/null
  done
  expect_failure 'MESH_UPDATE_PUBLIC_KEY is not valid base64' release_env PUBLIC_KEY='%' probe "$tag" "$source_sha" "$manifest_sha" mesh-linux-amd64
  expect_failure 'embeds a different update key' release_env FAKE_UPDATE_KEY= probe "$tag" "$source_sha" "$manifest_sha" mesh-linux-amd64
  expect_failure 'embeds a different update key' release_env FAKE_UPDATE_KEY=0000 probe "$tag" "$source_sha" "$manifest_sha" mesh-linux-amd64
  expect_failure 'differs from the one this run built' release probe "$tag" "$source_sha" "$(printf '0%.0s' {1..64})" mesh-linux-amd64
  expect_failure 'want v0.1.3' release probe "$tag" "$base" "$manifest_sha" mesh-linux-amd64
  expect_failure 'want v0.1.3' release_env FAKE_MODIFIED=true probe "$tag" "$source_sha" "$manifest_sha" mesh-linux-amd64
}

check_publish_refusals() {
  expect_failure 'gh secret set MESH_UPDATE_SIGNING_KEY --env mesh-release' release publish "$tag" "$source_sha" "$manifest_sha" "$packages_sha"
  export MESH_UPDATE_SIGNING_KEY
  MESH_UPDATE_SIGNING_KEY=$(cat "$test_root/signing.pem")
  expect_failure 'not the key the hosts trust' release_env PUBLIC_KEY="$public_key=" publish "$tag" "$source_sha" "$manifest_sha" "$packages_sha"
  expect_failure 'differs from the one this run built' release publish "$tag" "$source_sha" "$(printf '0%.0s' {1..64})" "$packages_sha"
  expect_failure "does not name $base" release publish "$tag" "$base" "$manifest_sha" "$packages_sha"
  expect_failure 'release API failed' release_env FAIL_RELEASE_API=1 publish "$tag" "$source_sha" "$manifest_sha" "$packages_sha"
  echo junk >"$test_root/junk"
  cp "$test_root/junk" "$state/releases/$tag/assets/mesh.rb"
  expect_failure 'packages differ from the ones this run built' release publish "$tag" "$source_sha" "$manifest_sha" "$packages_sha"
  cp "$test_root/dist/homebrew/Casks/mesh.rb" "$state/releases/$tag/assets/mesh.rb"
  cp "$test_root/junk" "$state/releases/$tag/assets/junk"
  expect_failure 'draft asset seal differs from the verified files' release publish "$tag" "$source_sha" "$manifest_sha" "$packages_sha"
  rm "$state/releases/$tag/assets/junk"
  expect_failure 'upload API failed' release_env FAIL_UPLOAD=1 publish "$tag" "$source_sha" "$manifest_sha" "$packages_sha"
  expect_failure 'draft asset seal differs from the verified files' release_env REPLACE_AFTER_SIGN=bytes publish "$tag" "$source_sha" "$manifest_sha" "$packages_sha"
  cp "$test_root/dist/homebrew/Casks/mesh.rb" "$state/releases/$tag/assets/mesh.rb"
  expect_failure 'draft asset seal differs from the original asset IDs' release_env REPLACE_AFTER_SIGN=id publish "$tag" "$source_sha" "$manifest_sha" "$packages_sha"
  rm "$state/releases/$tag/replaced-id"
  expect_failure 'release attempt is no longer active' release_env CANCEL_ATTEMPT=1 publish "$tag" "$source_sha" "$manifest_sha" "$packages_sha"
  [[ $(cat "$state/releases/$tag/draft") == true && $(cat "$state/latest") == v0.1.1 ]] || fail 'a refused publish changed the release'
}

check_publish_then_cask_rerun() {
  release publish "$tag" "$source_sha" "$manifest_sha" "$packages_sha"
  [[ $(cat "$state/releases/$tag/draft") == false && $(cat "$state/latest") == "$tag" ]] || fail 'publish did not publish'
  mkdir "$test_root/signed"
  cp "$state/releases/$tag/assets"/* "$test_root/signed/"
  MESH_UPDATE_PUBLIC_KEY=$public_key "$test_root/mesh-update-assets" verify "$tag" "$test_root/signed" "$test_root/signed"
  # The Cask step fails after a successful publish; the rerun only finishes the Cask.
  expect_failure 'dispatch API failed' release_env FAIL_DISPATCH=1 cask
  [[ ! -f $state/pr.auto ]] || fail 'auto-merge was enabled before CI was dispatched'
  uploads=$(grep -c '^release upload ' "$test_root/gh.log")
  grep -Fq 'already published' <<<"$(release_env MESH_UPDATE_SIGNING_KEY= PUBLIC_KEY= publish "$tag" "$source_sha" unused unused)"
  [[ $(grep -c '^release upload ' "$test_root/gh.log") == "$uploads" ]] || fail 'a rerun re-signed a published release'
  grep -Fq 'waits for dispatched CI before auto-merge' <<<"$(release cask)"
  branch_head=$(git --git-dir="$remote" rev-parse refs/heads/automation/cask-updates)
  [[ $(git --git-dir="$remote" show "$branch_head:Casks/mesh.rb") == "cask $tag" ]]
  [[ $(git --git-dir="$remote" diff --name-only "$source_sha" "$branch_head") == Casks/mesh.rb ]]
  grep -Fq "pr merge 17 --repo ShaulLavo/mesh --auto --squash --match-head-commit $branch_head" "$test_root/gh.log"
  release cask >/dev/null
  [[ $(git --git-dir="$remote" rev-parse refs/heads/automation/cask-updates) == "$branch_head" ]]
  [[ $(grep -c '^pr create ' "$test_root/gh.log") == 1 && $(grep -c '^pr merge ' "$test_root/gh.log") == 1 ]]
  # One dispatch failed above; the rerun dispatched once and the next run found it.
  [[ $(grep -c '^workflow run ' "$test_root/gh.log") == 2 ]]
}

# Moves main on the remote to the checkout's HEAD, past the hook that refuses main pushes.
advance_main() {
  git -C "$checkout" push -q origin HEAD:refs/heads/fixture-main
  git --git-dir="$remote" update-ref refs/heads/main "$(git -C "$checkout" rev-parse HEAD)"
  git --git-dir="$remote" update-ref -d refs/heads/fixture-main
}

check_after_publish() {
  reserved=$(release reserve "$source_sha")
  [[ $(output_value state "$reserved") == published && $(output_value tag "$reserved") == "$tag" ]] || fail "reserve: $reserved"
  expect_failure "does not strictly descend $tag" release reserve "$base"
  # The merged Cask PR is not a new release.
  git -C "$checkout" switch -q main
  git -C "$checkout" fetch -q origin automation/cask-updates
  git -C "$checkout" merge -q --ff-only FETCH_HEAD
  advance_main
  cask_main=$(git -C "$checkout" rev-parse HEAD)
  reserved=$(release reserve "$cask_main")
  [[ $(output_value state "$reserved") == published && $(output_value source "$reserved") == "$source_sha" ]] || fail "reserve: $reserved"
  # The next code change takes the highest tag plus one, past any tag left by an abandoned draft.
  git -C "$checkout" tag v0.1.4 "$base"
  git -C "$checkout" push -q origin v0.1.4
  echo next >>"$checkout/source"
  git -C "$checkout" commit -qam next
  next=$(git -C "$checkout" rev-parse HEAD)
  advance_main
  reserved=$(GREEN_SHAS=$next release reserve "$next")
  [[ $(output_value tag "$reserved") == v0.1.5 ]] || fail "reserve: $reserved"
  # A draft whose tag does not advance the latest release is refused even from newer source.
  git -C "$checkout" tag v0.1.0 "$next"
  git -C "$checkout" push -q origin v0.1.0
  mkdir -p "$state/releases/v0.1.0/assets"
  echo true >"$state/releases/v0.1.0/draft"
  expect_failure "v0.1.0 does not advance the latest release $tag" release publish v0.1.0 "$next" "$manifest_sha" "$packages_sha"
  # A release published meanwhile from newer source makes the older draft unpublishable.
  echo newer >>"$checkout/source"
  git -C "$checkout" commit -qam newer
  git -C "$checkout" tag v0.1.6
  git -C "$checkout" push -q origin HEAD:refs/heads/newer v0.1.6
  echo v0.1.6 >"$state/latest"
  expect_failure 'does not strictly descend v0.1.6' release publish v0.1.5 "$next" "$manifest_sha" "$packages_sha"
  echo "$tag" >"$state/latest"
}

reset_cask() {
  rm -f "$state/pr" "$state/pr.auto" "$state/pr.ci"
  git --git-dir="$remote" update-ref -d refs/heads/automation/cask-updates
}

latest_cask() {
  echo "$1" >"$state/releases/$(cat "$state/latest")/assets/mesh.rb"
}

check_cask_controls() {
  reset_cask
  latest_cask 'cask controls'
  release cask >/dev/null
  head=$(git --git-dir="$remote" rev-parse refs/heads/automation/cask-updates)
  expect_failure 'mark it ready for review on GitHub' release_env PR_DRAFT=true cask
  expect_failure 'unexpected draft state' release_env PR_DRAFT=unknown cask
  expect_failure 'draft API failed' release_env FAIL_DRAFT=1 cask
  before=$(grep -c '^pr edit ' "$test_root/gh.log" || true)
  expect_failure 'does not match automation/cask-updates' release_env PR_REPOSITORY=foreign/mesh cask
  [[ $(grep -c '^pr edit ' "$test_root/gh.log" || true) == "$before" ]] || fail 'edited a PR with the wrong identity'
  # GitHub may show the old head shortly after the push, but not forever.
  printf 'old\nold\n' >"$state/pr.lag"
  (release_env MESH_CASK_HEAD_DELAY=0 cask) >/dev/null
  [[ ! -s $state/pr.lag ]] || fail 'did not ask again for the pushed Cask head'
  printf "old\n%.0s" {1..20} >"$state/pr.lag"
  expect_failure 'does not match automation/cask-updates' release_env MESH_CASK_HEAD_DELAY=0 cask
  rm "$state/pr.lag"
  expect_failure 'list API failed' release_env FAIL_LIST=1 cask
  rm -f "$state/pr.ci"
  expect_failure 'status API failed' release_env FAIL_STATUS=1 cask
  # A head that moves after validation is never merged.
  git -C "$checkout" switch -qc racer main
  echo unrelated >"$checkout/unrelated"
  git -C "$checkout" add unrelated
  git -C "$checkout" commit -qm 'concurrent unrelated change'
  git -C "$checkout" push -q origin HEAD:refs/heads/racer
  race_head=$(git -C "$checkout" rev-parse HEAD)
  git -C "$checkout" switch -q main
  rm -f "$state/pr.auto"
  expect_failure 'PR head changed after validation' release_env RACE_HEAD="$race_head" cask
  git --git-dir="$remote" update-ref refs/heads/automation/cask-updates "$head"
  expect_failure 'merge API failed' release_env FAIL_MERGE=1 cask
  # A branch carrying other changes is refused.
  git --git-dir="$remote" update-ref refs/heads/automation/cask-updates "$race_head"
  expect_failure 'contains changes outside Casks/mesh.rb' release cask
  git --git-dir="$remote" update-ref refs/heads/automation/cask-updates "$head"
  mkdir "$test_root/cask-hooks"
  printf '#!/bin/sh\necho "reject fixture Cask commit" >&2\nexit 1\n' >"$test_root/cask-hooks/pre-commit"
  chmod +x "$test_root/cask-hooks/pre-commit"
  latest_cask 'cask commit should fail'
  expect_failure 'reject fixture Cask commit' release_env GIT_CONFIG_COUNT=1 GIT_CONFIG_KEY_0=core.hooksPath \
    GIT_CONFIG_VALUE_0="$test_root/cask-hooks" cask
  [[ $(git --git-dir="$remote" rev-parse refs/heads/automation/cask-updates) == "$head" ]] || fail 'a failed Cask commit moved the standing branch'
  latest_cask 'cask controls'
  # An older Cask merged to main moves the branch onto the new main.
  main_head=$(git --git-dir="$remote" rev-parse refs/heads/main)
  git -C "$checkout" switch -qc older "$main_head"
  echo 'older pending Cask merged' >"$checkout/Casks/mesh.rb"
  git -C "$checkout" commit -qam 'older Cask on main'
  new_main=$(git -C "$checkout" rev-parse HEAD)
  git -C "$checkout" push -q origin HEAD:refs/heads/older
  git -C "$checkout" switch -q main
  git --git-dir="$remote" update-ref refs/heads/main "$new_main"
  release cask >/dev/null
  new_head=$(git --git-dir="$remote" rev-parse refs/heads/automation/cask-updates)
  git --git-dir="$remote" merge-base --is-ancestor "$new_main" "$new_head" || fail 'Cask branch did not move onto main'
  [[ $(git --git-dir="$remote" diff --name-only "$new_main" "$new_head") == Casks/mesh.rb ]]
  [[ $(git --git-dir="$remote" show "$new_head:Casks/mesh.rb") == 'cask controls' ]]
  # A Cask already on main opens nothing.
  latest_cask 'older pending Cask merged'
  before=$(wc -l <"$test_root/gh.log")
  grep -Fq 'already installs' <<<"$(release cask)"
  if grep -qE '^(pr|workflow) ' <<<"$(tail -n "+$((before + 1))" "$test_root/gh.log")"; then
    fail 'an unchanged Cask opened a PR or dispatched CI'
  fi
}

check_reserve
check_stage_and_probe
check_publish_refusals
check_publish_then_cask_rerun
check_after_publish
check_cask_controls
echo 'PASS: release reservation, probes, signing, publish revalidation and Cask handoff'
