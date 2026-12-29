#!/bin/sh
set -eu

repo_root=$(git rev-parse --show-toplevel)
cd "$repo_root"

require_binaries=0
if [ "${1:-}" = "--require-binaries" ]; then
  require_binaries=1
fi

if ! git check-ignore -q dist/metadata.json; then
  printf 'expected top-level dist/metadata.json to be git-ignored\n' >&2
  exit 1
fi

if git check-ignore -q cmd/yeoul/main.go; then
  printf 'tracked source cmd/yeoul/main.go must not be git-ignored\n' >&2
  exit 1
fi

if git check-ignore -q pkg/dist/nested.go; then
  printf 'only top-level /dist/ should be git-ignored, not nested dist/ paths\n' >&2
  exit 1
fi

if [ "$require_binaries" -eq 1 ]; then
  status_out=$(git status --porcelain)
  if [ -n "$status_out" ]; then
    printf 'working tree is not clean before checking VCS stamp:\n%s\n' "$status_out" >&2
    exit 1
  fi

  found=0
  for bin in "$repo_root"/dist/*/bin/yeoul "$repo_root"/dist/*/bin/yeould; do
    [ -x "$bin" ] || continue
    found=$((found + 1))
    meta=$(go version -m "$bin")
    if printf '%s\n' "$meta" | grep -q 'vcs\.modified=true'; then
      printf 'binary %s is stamped with vcs.modified=true\n%s\n' "$bin" "$meta" >&2
      exit 1
    fi
    if printf '%s\n' "$meta" | grep -Eq '^[[:space:]]+mod[[:space:]]+github\.com/mrchypark/yeoul[[:space:]]+.*\+dirty'; then
      printf 'binary %s has +dirty module version\n%s\n' "$bin" "$meta" >&2
      exit 1
    fi
    if ! printf '%s\n' "$meta" | grep -q 'vcs\.modified=false'; then
      printf 'binary %s is missing vcs.modified=false stamp\n%s\n' "$bin" "$meta" >&2
      exit 1
    fi
  done

  if [ "$found" -eq 0 ]; then
    printf 'no built binaries found under dist/*/bin/{yeoul,yeould}\n' >&2
    exit 1
  fi
fi
