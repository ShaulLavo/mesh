#!/usr/bin/env bash
# The steps of .github/workflows/release.yml. Every step rereads GitHub and git,
# so a rerun of any job checks the release again before it changes anything.
set -euo pipefail

repository=ShaulLavo/mesh
# SHA-256 of the mesh-update.pub file ("<base64 key>\n") that every host trusts.
trusted_key_file_sha256=cfc32a282c45e4c782a19912de74ac363e760b7e6d0b6d0277297e405010ee52
update_manifest=mesh-update-v2.json
update_signature=mesh-update-v2.sig
cask_branch=automation/cask-updates
cask_head_attempts=10
cask_head_delay=${MESH_CASK_HEAD_DELAY:-3}
package_assets=(
  checksums.txt
  mesh_darwin_arm64.tar.gz
  mesh_linux_amd64.tar.gz
  mesh_linux_arm64.tar.gz
)
raw_assets=(mesh-darwin-arm64 mesh-linux-amd64 mesh-linux-arm64)

usage() {
  cat >&2 <<'USAGE'
usage: release.sh reserve SOURCE
       release.sh stage TAG DIST
       release.sh probe TAG SOURCE MANIFEST-SHA256 ASSET
       release.sh publish TAG SOURCE MANIFEST-SHA256 PACKAGES-SHA256
       release.sh cask
USAGE
  exit 2
}

fail() {
  printf 'release: %s\n' "$*" >&2
  exit 1
}

sha256_stdin() {
  if command -v sha256sum >/dev/null 2>&1; then
    sha256sum | awk '{print $1}'
    return
  fi
  shasum -a 256 | awk '{print $1}'
}

sha256() {
  sha256_stdin <"$1"
}

work=
trap 'if [[ -n $work ]]; then rm -rf -- "$work"; fi' EXIT

# Sets work to a fresh scratch directory that is removed on exit.
make_work() {
  work=$(mktemp -d "${RUNNER_TEMP:-${TMPDIR:-/tmp}}/mesh-release.XXXXXX")
}

patch_number() {
  [[ $1 =~ ^v0\.1\.(0|[1-9][0-9]*)$ ]] || return 1
  printf '%s\n' "${BASH_REMATCH[1]}"
}

version_newer() {
  local a b
  a=$(patch_number "$1") && b=$(patch_number "$2") || return 1
  (( a > b ))
}

require_sha() {
  [[ $1 =~ ^[0-9a-f]{40}$ ]] || fail "source must be a full lowercase commit SHA, got $1"
}

fetch_history() {
  git fetch -q --force origin '+refs/heads/main:refs/remotes/origin/main' '+refs/tags/*:refs/tags/*'
}

tag_commit() {
  git rev-parse -q --verify "refs/tags/$1^{commit}"
}

# Sets latest_tag and latest_source from GitHub's current latest release.
read_latest() {
  latest_tag=$(gh api "repos/$repository/releases/latest" --jq .tag_name)
  patch_number "$latest_tag" >/dev/null || fail "latest release $latest_tag is not a v0.1 patch release"
  latest_source=$(tag_commit "$latest_tag") || fail "latest release $latest_tag has no tag in origin"
}

require_successor() {
  local source=$1
  if [[ $source != "$latest_source" ]] && git merge-base --is-ancestor "$latest_source" "$source"; then
    return
  fi
  fail "$source does not strictly descend $latest_tag ($latest_source); dispatch Release from a newer main"
}

only_cask_changes() {
  local changed
  changed=$(git diff --name-only --no-renames "$1" "$2") || fail "could not compare $1 with $2"
  [[ -z $changed || $changed == Casks/mesh.rb ]]
}

require_green_ci() {
  local suites passed suite
  suites=$(gh api --paginate "repos/$repository/actions/workflows/ci.yml/runs?head_sha=$1&branch=main&event=push&status=success&per_page=100" \
    --jq ".workflow_runs[] | select(.head_sha == \"$1\" and .head_branch == \"main\" and .event == \"push\" and .status == \"completed\" and .conclusion == \"success\") | .check_suite_id")
  [[ -n $suites ]] || fail "$1 has no successful CI push run on main; wait for CI on main to pass, then dispatch Release again"
  passed=$(gh api --paginate "repos/$repository/commits/$1/check-runs?check_name=Complete%20CI%20gate&per_page=100" \
    --jq '.check_runs[] | select(.name == "Complete CI gate" and .status == "completed" and .conclusion == "success" and .app.slug == "github-actions") | .check_suite.id')
  while read -r suite; do
    if grep -Fxq "$suite" <<<"$passed"; then return; fi
  done <<<"$suites"
  fail "$1 has no successful main CI Complete CI gate; wait for CI on main to pass, then dispatch Release again"
}

# Drafts reserve a number even if the corresponding tag has not been pushed.
reserved_tag() {
  local source=$1 tag target tags drafts reusable='' highest=$latest_tag
  tags=$(git tag -l 'v0.1.*' --sort=-version:refname) || fail 'could not read git tags'
  while read -r tag; do
    version_newer "$tag" "$highest" || continue
    highest=$tag
    break
  done <<<"$tags"
  drafts=$(gh api --paginate "repos/$repository/releases?per_page=100" \
    --jq '.[] | select(.draft == true) | [.tag_name, .target_commitish] | @tsv') || fail 'could not list release drafts'
  while IFS=$'\t' read -r tag target; do
    version_newer "$tag" "$latest_tag" || continue
    if version_newer "$tag" "$highest"; then highest=$tag; fi
    target=$(tag_commit "$tag" || printf '%s\n' "$target")
    [[ $target == "$source" ]] || continue
    if [[ -z $reusable ]] || version_newer "$reusable" "$tag"; then reusable=$tag; fi
  done <<<"$drafts"
  if [[ -n $reusable ]]; then
    printf '%s existing\n' "$reusable"
    return
  fi
  printf 'v0.1.%s new\n' "$(( $(patch_number "$highest") + 1 ))"
}

release_is_draft() {
  gh release view "$1" --repo "$repository" --json isDraft --jq .isDraft
}

reserve() {
  [[ $# -eq 1 ]] || usage
  local source=$1 reservation tag state
  require_sha "$source"
  fetch_history
  # grep -q would exit at the first match and fail rev-list with SIGPIPE under pipefail.
  grep -Fxq "$source" <<<"$(git rev-list --first-parent origin/main)" ||
    fail "$source is not on the first-parent history of main"
  read_latest
  if [[ $source == "$latest_source" ]] ||
    { git merge-base --is-ancestor "$latest_source" "$source" && only_cask_changes "$latest_source" "$source"; }; then
    printf 'state=published\ntag=%s\nsource=%s\n' "$latest_tag" "$latest_source"
    return
  fi
  require_successor "$source"
  require_green_ci "$source"
  reservation=$(reserved_tag "$source")
  read -r tag state <<<"$reservation"
  if [[ $state == new ]]; then
    gh release create "$tag" --repo "$repository" --draft --target "$source" \
      --title "Mesh $tag" --notes "Mesh $tag from $source." >&2
  fi
  if ! tag_commit "$tag" >/dev/null; then
    git -c user.name='github-actions[bot]' -c user.email='41898282+github-actions[bot]@users.noreply.github.com' \
      tag -a "$tag" "$source" -m "Mesh $tag"
    git push -q origin "refs/tags/$tag"
  fi
  printf 'state=draft\ntag=%s\nsource=%s\n' "$tag" "$source"
}

package_digest() {
  local path
  for path in "$@"; do
    sha256 "$path" || return 1
  done | sha256_stdin
}

# Record what was built so probe and publish can check the downloaded bytes.
stage() {
  [[ $# -eq 2 ]] || usage
  local tag=$1 dist=$2 manifest_sha packages_sha
  local packages=("$dist/homebrew/Casks/mesh.rb" "${package_assets[@]/#/$dist/}")
  [[ $(release_is_draft "$tag") == true ]] || fail "$tag is not a draft release"
  make_work
  "${MESH_UPDATE_ASSETS:?set MESH_UPDATE_ASSETS to the mesh-update-assets binary}" prepare "$tag" "$dist" "$work/update"
  manifest_sha=$(sha256 "$work/update/$update_manifest")
  packages_sha=$(package_digest "${packages[@]}")
  gh release upload "$tag" --repo "$repository" --clobber \
    "${packages[@]}" "$work/update/$update_manifest" "${raw_assets[@]/#/$work/update/}" >&2
  printf 'manifest_sha256=%s\npackages_sha256=%s\n' "$manifest_sha" "$packages_sha"
}

download() {
  local tag=$1 directory=$2 name patterns=()
  shift 2
  for name in "$@"; do
    patterns+=(--pattern "$name")
  done
  gh release download "$tag" --repo "$repository" --dir "$directory" "${patterns[@]}"
}

require_manifest() {
  [[ $(sha256 "$1") == "$2" ]] || fail "the draft's $update_manifest differs from the one this run built ($2)"
}

# The fingerprint version --json reports: SHA-256 of the raw 32-byte key.
update_key_fingerprint() {
  printf '%s' "$1" | base64 --decode | sha256_stdin
}

# Runs the draft's raw binary for this platform and checks the build it reports.
probe() {
  [[ $# -eq 4 ]] || usage
  local tag=$1 source=$2 manifest_sha=$3 asset=$4 digest report platform key
  make_work
  download "$tag" "$work" "$update_manifest" "$asset"
  require_manifest "$work/$update_manifest" "$manifest_sha"
  digest=$(jq -er --arg name "$asset" '.assets[] | select(.filename == $name) | .sha256' "$work/$update_manifest")
  [[ $(sha256 "$work/$asset") == "$digest" ]] || fail "$asset differs from the manifest"
  chmod +x "$work/$asset"
  report=$("$work/$asset" version --json)
  platform=${asset#mesh-}
  jq -e --arg tag "$tag" --arg source "$source" --arg digest "$digest" --arg platform "${platform/-//}" \
    '.version == $tag and .commit == $source and .digest == $digest and .modified == false
      and (.platform.os + "/" + .platform.arch) == $platform' <<<"$report" >/dev/null ||
    fail "$asset reports $report, want $tag from $source with digest $digest"
  key=$(update_key_fingerprint "${MESH_UPDATE_PUBLIC_KEY:?}") || fail 'MESH_UPDATE_PUBLIC_KEY is not valid base64'
  jq -e --arg key "$key" '.updateKey == $key' <<<"$report" >/dev/null ||
    fail "$asset embeds a different update key than MESH_UPDATE_PUBLIC_KEY"
  printf 'release: %s reports %s, %s, digest %s\n' "$asset" "$tag" "$source" "$digest"
}

require_trusted_key() {
  local actual
  actual=$(printf '%s\n' "${MESH_UPDATE_PUBLIC_KEY:-}" | sha256_stdin)
  [[ $actual == "$trusted_key_file_sha256" ]] ||
    fail "the MESH_UPDATE_PUBLIC_KEY variable is not the key the hosts trust"
}

sign_manifest() {
  local work=$1 key=$1/signing.key status=0
  [[ -n ${MESH_UPDATE_SIGNING_KEY:-} ]] || fail 'MESH_UPDATE_SIGNING_KEY is missing from the mesh-release environment. On the machine that holds the key, run: gh secret set MESH_UPDATE_SIGNING_KEY --env mesh-release -R ShaulLavo/mesh < ~/.config/mesh/mesh-update.key'
  (umask 077 && printf '%s\n' "$MESH_UPDATE_SIGNING_KEY" >"$key")
  openssl pkeyutl -sign -rawin -inkey "$key" -in "$work/$update_manifest" -out "$work/$update_signature" || status=$?
  rm -f -- "$key"
  (( status == 0 )) || fail "openssl could not sign $update_manifest with MESH_UPDATE_SIGNING_KEY"
  [[ $(wc -c <"$work/$update_signature") -eq 64 ]] || fail 'the signature is not a raw 64-byte Ed25519 signature'
}

release_assets() {
  gh api --paginate --slurp "repos/$repository/releases/$1/assets?per_page=100" |
    jq -c 'add | sort_by(.name) | map({id,name,state,digest})'
}

local_asset_digests() {
  local file digest
  for file in "$@"; do
    digest=$(sha256 "$file") || return 1
    printf '%s\tsha256:%s\n' "${file##*/}" "$digest"
  done
}

require_asset_seal() {
  local release_id=$1 before=$2 after actual expected previous_ids current_ids
  shift 2
  expected=$(local_asset_digests "$@" | LC_ALL=C sort)
  after=$(release_assets "$release_id")
  actual=$(jq -er '
    if all(.[]; .state == "uploaded" and (.id | type == "number" and . > 0))
    then .[] | [.name, .digest] | @tsv
    else error("asset seal has an incomplete upload") end' <<<"$after" | LC_ALL=C sort)
  [[ $actual == "$expected" ]] || fail 'draft asset seal differs from the verified files'
  local select_ids="map(select(.name != \$signature) | [.name, .id])"
  previous_ids=$(jq -c --arg signature "$update_signature" "$select_ids" <<<"$before")
  current_ids=$(jq -c --arg signature "$update_signature" "$select_ids" <<<"$after")
  [[ $current_ids == "$previous_ids" ]] || fail 'draft asset seal differs from the original asset IDs'
}

publish() {
  [[ $# -eq 4 ]] || usage
  local tag=$1 source=$2 manifest_sha=$3 packages_sha=$4 draft actual release_info release_id before
  require_sha "$source"
  fetch_history
  read_latest
  [[ $(tag_commit "$tag") == "$source" ]] || fail "tag $tag does not name $source"
  release_info=$(gh release view "$tag" --repo "$repository" --json databaseId,isDraft --jq '[.databaseId, .isDraft] | @tsv')
  IFS=$'\t' read -r release_id draft <<<"$release_info"
  if [[ $draft == false ]]; then
    printf 'release: %s is already published\n' "$tag"
    return
  fi
  [[ $draft == true && $release_id =~ ^[1-9][0-9]*$ ]] || fail "could not confirm $tag is a draft with a release ID"
  require_successor "$source"
  version_newer "$tag" "$latest_tag" || fail "$tag does not advance the latest release $latest_tag"
  require_trusted_key
  make_work
  local names=("$update_manifest" "${raw_assets[@]}" mesh.rb "${package_assets[@]}")
  before=$(release_assets "$release_id")
  download "$tag" "$work" "${names[@]}"
  require_manifest "$work/$update_manifest" "$manifest_sha"
  actual=$(package_digest "$work/mesh.rb" "${package_assets[@]/#/$work/}")
  [[ $actual == "$packages_sha" ]] || fail "draft $tag packages differ from the ones this run built"
  sign_manifest "$work"
  "${MESH_UPDATE_ASSETS:?set MESH_UPDATE_ASSETS to the mesh-update-assets binary}" verify "$tag" "$work" "$work"
  gh release upload "$tag" --repo "$repository" --clobber "$work/$update_signature"
  require_asset_seal "$release_id" "$before" "${names[@]/#/$work/}" "$work/$update_signature"
  # The original probe may be cancelled. Check the workflow attempt itself
  # immediately before making the verified draft visible.
  gh api "repos/$repository/actions/runs/$GITHUB_RUN_ID/attempts/$GITHUB_RUN_ATTEMPT" |
    jq -e '.status == "in_progress" and has("conclusion") and .conclusion == null' >/dev/null ||
    fail 'release attempt is no longer active or could not be verified'
  gh api --method PATCH "repos/$repository/releases/$release_id" -F draft=false -f make_latest=true --jq .html_url
  printf 'release: published %s from %s\n' "$tag" "$source"
}

# Brings the standing Cask PR to the current latest release's mesh.rb, so a
# rerun of an older run never moves the Cask backward.
cask() {
  [[ $# -eq 0 ]] || usage
  local tag checkout
  tag=$(gh api "repos/$repository/releases/latest" --jq .tag_name)
  make_work
  download "$tag" "$work" mesh.rb
  checkout=$work/checkout
  gh auth setup-git
  git clone -q --branch main "https://github.com/$repository.git" "$checkout"
  if cmp -s "$work/mesh.rb" "$checkout/Casks/mesh.rb"; then
    printf 'release: Casks/mesh.rb on main already installs %s\n' "$tag"
    return
  fi
  local head
  head=$(update_cask_branch "$checkout" "$work/mesh.rb" "$tag")
  hand_off_cask_pr "$tag" "$head"
}

update_cask_branch() {
  local checkout=$1 cask_file=$2 tag=$3 old='' remote tree
  git -C "$checkout" config user.name github-actions || return 1
  git -C "$checkout" config user.email github-actions@users.noreply.github.com || return 1
  remote=$(git -C "$checkout" ls-remote --branches origin "refs/heads/$cask_branch") || return 1
  if [[ -n $remote ]]; then
    git -C "$checkout" fetch -q origin "refs/heads/$cask_branch:refs/remotes/origin/$cask_branch" || return 1
    old=$(git -C "$checkout" rev-parse "origin/$cask_branch") || return 1
    [[ $(git -C "$checkout" diff --name-only "origin/main...$old") == Casks/mesh.rb ]] ||
      fail "$cask_branch contains changes outside Casks/mesh.rb; delete the branch on GitHub and rerun the publish job"
  fi
  mkdir -p "$checkout/Casks" || return 1
  cp "$cask_file" "$checkout/Casks/mesh.rb" || return 1
  git -C "$checkout" add Casks/mesh.rb || return 1
  tree=$(git -C "$checkout" write-tree) || return 1
  if [[ -n $old && $tree == $(git -C "$checkout" rev-parse "$old^{tree}") ]] &&
    git -C "$checkout" merge-base --is-ancestor origin/main "$old"; then
    printf '%s\n' "$old"
    return
  fi
  git -C "$checkout" commit -qm "Brew cask update for mesh version $tag" || return 1
  git -C "$checkout" push -q --force-with-lease="refs/heads/$cask_branch:$old" origin "HEAD:refs/heads/$cask_branch" || return 1
  git -C "$checkout" rev-parse HEAD
}

# GitHub can report the PR's previous head for a few seconds after the push, so
# only a different head is worth asking again.
check_cask_pr_identity() {
  local pr=$1 head=$2 identity expected attempt
  expected=$(printf '%s\tmain\t%s\tfalse' "$repository" "$cask_branch")
  for ((attempt = 1; attempt <= cask_head_attempts; attempt++)); do
    identity=$(gh pr view "$pr" --repo "$repository" --json headRepository,baseRefName,headRefName,headRefOid,isCrossRepository \
      --jq '[.headRepository.nameWithOwner, .baseRefName, .headRefName, .isCrossRepository, .headRefOid] | @tsv')
    [[ $identity != "$(printf '%s\t%s' "$expected" "$head")" ]] || return 0
    [[ $identity == "$expected"$'\t'* ]] || break
    ((attempt == cask_head_attempts)) || sleep "$cask_head_delay"
  done
  fail "Cask PR $pr does not match $cask_branch at $head"
}

# Dispatch CI without waiting for approval of the bot-created PR's workflow.
hand_off_cask_pr() {
  local tag=$1 head=$2 pr existing title body draft run auto_merge
  title="Update Cask for $tag"
  body="## Quick summary

Update the Homebrew Cask to the published Mesh $tag release. This standing PR receives newer releases while CI is pending."
  existing=$(gh api --method GET "repos/$repository/pulls" -f head="${repository%/*}:$cask_branch" \
    -f base=main -f state=open --jq '.[0].number // empty')
  pr=$existing
  if [[ -z $pr ]]; then
    pr=$(gh pr create --repo "$repository" --head "$cask_branch" --base main --title "$title" --body "$body")
  fi
  [[ -n $pr ]] || fail "no PR found for $cask_branch"
  check_cask_pr_identity "$pr" "$head"
  draft=$(gh pr view "$pr" --repo "$repository" --json isDraft --jq .isDraft)
  case $draft in
    false) ;;
    true) fail "Cask PR $pr is a draft; mark it ready for review on GitHub and rerun the publish job" ;;
    *) fail "unexpected draft state for Cask PR $pr: $draft" ;;
  esac
  if [[ -n $existing ]]; then
    gh pr edit "$pr" --repo "$repository" --title "$title" --body "$body"
  fi
  run=$(gh run list --repo "$repository" --workflow ci.yml --branch "$cask_branch" --commit "$head" \
    --event workflow_dispatch --limit 1 --json status,conclusion --jq '.[0] // empty')
  if [[ -z $run ]] || jq -e '.status == "completed" and .conclusion != "success"' <<<"$run" >/dev/null; then
    gh api --method POST "repos/$repository/statuses/$head" \
      -f context='Complete CI gate' -f state=pending -f description='Waiting for dispatched CI'
    gh workflow run ci.yml --repo "$repository" --ref "$cask_branch"
  fi
  auto_merge=$(gh pr view "$pr" --repo "$repository" --json autoMergeRequest --jq '.autoMergeRequest != null')
  case $auto_merge in
    false) gh pr merge "$pr" --repo "$repository" --auto --squash --match-head-commit "$head" ;;
    true) ;;
    *) fail "unexpected auto-merge state for Cask PR $pr: $auto_merge" ;;
  esac
  printf 'release: Cask PR %s waits for dispatched CI before auto-merge\n' "$pr"
}

[[ $# -ge 1 ]] || usage
command=$1
shift
case $command in
  reserve|stage|probe|publish|cask) "$command" "$@" ;;
  *) usage ;;
esac
