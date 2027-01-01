# Helpers for the pipeline, which sources this file. Run from the repository root.

# changed_modules BASE HEAD prints the directory of every Go module that changed between the merge base of BASE and
# HEAD, one per line, "." for the root module. A file belongs to the deepest module that holds it, and only .go,
# go.mod and go.sum files count: documentation and CI publish nothing.
changed_modules() {
  local base=$1 head=$2 file module dir best
  local modules
  modules=$(find . -name go.mod -not -path './.git/*' -exec dirname {} \; | sed 's|^\./||')

  git diff --name-only "$base...$head" | { grep -E '(\.go|/go\.mod|/go\.sum|^go\.mod|^go\.sum)$' || true; } | while read -r file; do
    best="."
    for dir in $modules; do
      [ "$dir" = "." ] && continue
      if [[ "$file" == "$dir"/* ]] && [ ${#dir} -gt ${#best} ]; then
        best=$dir
      fi
    done
    # A module deleted by the change has no go.mod any more and publishes nothing.
    if [ -f "$best/go.mod" ]; then
      echo "$best"
    fi
  done | sort -u
}

# tag_prefix MODULE prints the prefix Go expects in front of the version of the module: nothing for the root module,
# "aws/" for the aws module.
tag_prefix() {
  if [ "$1" = "." ]; then
    echo ""
  else
    echo "$1/"
  fi
}

# push_tags SHA TAG... tags the commit and pushes every tag in one go. Never forced: an existing tag means a number
# was computed twice, and moving it would break the module for everyone who already resolved it.
push_tags() {
  local sha=$1 tag
  shift

  if [ $# -eq 0 ]; then
    echo "No new tag to push." >> "$GITHUB_STEP_SUMMARY"
    return
  fi

  git config user.name "github-actions[bot]"
  git config user.email "41898282+github-actions[bot]@users.noreply.github.com"
  for tag in "$@"; do
    git tag "$tag" "$sha"
    echo "Tag: \`$tag\`" >> "$GITHUB_STEP_SUMMARY"
  done
  git push origin $(printf 'refs/tags/%s ' "$@")
}
