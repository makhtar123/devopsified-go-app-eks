#!/usr/bin/env bash
set -euo pipefail

# Print the Compose services whose build definition or source context changed.
base=${1:?Usage: changed-images.sh BASE HEAD}
head=${2:?Usage: changed-images.sh BASE HEAD}

if [[ "$base" =~ ^0+$ ]]; then
  base=$(git mktree </dev/null)
else
  git cat-file -e "$base^{commit}"
fi
git cat-file -e "$head^{commit}"

current=$(docker compose config --format json)
previous='{"services":{}}'
if git cat-file -e "$base:docker-compose.yml" 2>/dev/null; then
  previous=$(git show "$base:docker-compose.yml" |
    docker compose --project-directory "$PWD" -f - config --format json)
fi

builds=$(jq -c '.services | to_entries[] | select(.value.build != null)' <<< "$current")
while IFS= read -r entry; do
  [[ -n "$entry" ]] || continue
  service=$(jq -r '.key' <<< "$entry")
  build=$(jq -cS '.value.build' <<< "$entry")
  old_build=$(jq -cS --arg service "$service" '.services[$service].build' <<< "$previous")

  if [[ "$build" != "$old_build" ]]; then
    printf '%s\n' "$service"
    continue
  fi

  context=$(jq -er '.context' <<< "$build")
  case "$context" in
    "$PWD") context=. ;;
    "$PWD/"*) context=${context#"$PWD/"} ;;
    *) printf 'Build context for %s is outside the repository: %s\n' "$service" "$context" >&2; exit 1 ;;
  esac

  # Unit test edits still run CI, but they do not change the compiled binary.
  changed=$(git diff --name-only "$base" "$head" -- "$context" ':(exclude,glob)**/*_test.go')
  if [[ -n "$changed" ]]; then
    printf '%s\n' "$service"
  fi
done <<< "$builds"
