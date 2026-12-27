set -euo pipefail

go_bin=$1
repo=omnara-ai/omnara
tmp=$(mktemp -d)
trap 'rm -rf "$tmp"' EXIT

tag=$(gh api --paginate "repos/$repo/releases?per_page=100" \
    --jq '.[] | select(.draft == false and .prerelease == false) | .tag_name' |
    jq -eRrs 'split("\n") | map(select(test("^cluster-v[0-9]+\\.[0-9]+\\.[0-9]+$"))) |
        max_by(ltrimstr("cluster-v") | split(".") | map(tonumber))')
commit=$(gh release download "$tag" --repo "$repo" -p cluster-release.json -O - |
    jq -er --arg version "${tag#cluster-}" 'select(.version == $version) | .source_commit | select(test("^[a-f0-9]{40}$"))')
unset GH_TOKEN GITHUB_TOKEN

export OMNARA_UPGRADE_BASE="$tmp/release"
git clone --quiet --depth 1 --branch "$tag" --no-checkout "https://github.com/$repo.git" "$OMNARA_UPGRADE_BASE"
if [[ $(git -C "$OMNARA_UPGRADE_BASE" rev-parse "refs/tags/$tag^{commit}") != "$commit" ]]; then
    echo "Release manifest does not match $tag" >&2
    exit 1
fi
git -C "$OMNARA_UPGRADE_BASE" checkout --quiet --detach "$commit"
echo "Rolling upgrade from $tag ($commit) to $(git rev-parse HEAD)"

"$go_bin" test -json -count=1 -timeout=15m -tags='integration servicee2e upgrade' \
    -run '^TestRollingUpgrade(SQL|Services)$' ./internal/dbmigrate ./internal/e2e |
    tee "$tmp/results.json" | jq -jr --unbuffered '.Output // empty'

jq -es 'all(.[]; .Action != "skip") and
    any(.[]; .Action == "pass" and .Test == "TestRollingUpgradeSQL") and
    any(.[]; .Action == "pass" and .Test == "TestRollingUpgradeServices")' "$tmp/results.json" >/dev/null || {
    echo "Both rolling upgrade tests must pass without skipped tests or subtests" >&2
    exit 1
}
