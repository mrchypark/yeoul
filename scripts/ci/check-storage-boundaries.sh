#!/bin/sh
set -eu

script_dir=$(CDPATH='' cd "$(dirname "$0")" && pwd)
repo_root=$(CDPATH='' cd "${script_dir}/../.." && pwd)

matches=$(
  git -C "${repo_root}" grep -n -E '["`][[:space:]]*(OPTIONAL[[:space:]]+MATCH|MATCH|CREATE|MERGE|DELETE|RETURN|CALL|UNWIND) ' -- '*.go' \
    ':!internal/storage/lattice/**' \
    ':!internal/storage/rhiza/rhiza.go' \
    ':!internal/storage/rhiza/managed.go' \
    ':!internal/storage/rhiza/types.go' \
    ':!*_test.go' || true
)

if [ -n "${matches}" ]; then
  printf 'raw Cypher must stay in an authorized storage adapter:\n%s\n' "${matches}" >&2
  exit 1
fi

printf 'Storage boundary contract passed\n'
