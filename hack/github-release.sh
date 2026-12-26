#!/bin/sh
# Publishes a release on GitHub: one commit per release, with the tree of the
# release tag and no other history.
#
#   git remote add github git@github.com:wx-one/cloud-provider-wx-one.git
#   hack/github-release.sh v0.1.0
set -eu
tag=${1:?usage: $0 <tag>}
git verify-commit "$tag^{commit}" 2>/dev/null || git verify-tag "$tag"
git fetch -q github
if git ls-remote --exit-code github "refs/tags/$tag" >/dev/null; then
  echo "$tag is already on GitHub" >&2
  exit 1
fi
parent=$(git rev-parse -q --verify refs/remotes/github/main || true)
commit=$(git commit-tree -S ${parent:+-p "$parent"} -m "cloud-provider-wx-one ${tag#v}" "$tag^{tree}")
git push github "$commit:refs/heads/main"
# the tag of the same name here points at the internal commit
object=$(printf 'object %s\ntype commit\ntag %s\ntagger %s\n\n%s\n' "$commit" "$tag" "$(git var GIT_COMMITTER_IDENT)" "$tag" | git mktag)
git push github "$object:refs/tags/$tag"
