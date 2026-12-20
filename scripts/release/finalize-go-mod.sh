#!/usr/bin/env bash
# Release-time edit of go/go.mod: replace the local sibling-checkout `replace` lines with
# released Lockers and ktbuf Go modules, then tidy. Run after the upstream Go tags exist.
#
#   scripts/release/finalize-go-mod.sh <lockers-go-version> <ktbuf-go-version>
#   scripts/release/finalize-go-mod.sh v0.1.23 v1.4.0
#
# Versions are module versions (vX.Y.Z), not the subdirectory tag names: the Go modules live
# in a `go/` subdirectory upstream, so their git tags are go/vX.Y.Z but `go get` takes vX.Y.Z.
# Needs network access to the Go module proxy. Commit the resulting go.mod and go.sum.
set -euo pipefail

if [[ $# -ne 2 ]]; then
  echo "usage: $0 <lockers-go-version> <ktbuf-go-version>   (e.g. v0.1.23 v1.4.0)" >&2
  exit 2
fi
lockers="$1"
ktbuf="$2"
semver='^v[0-9]+\.[0-9]+\.[0-9]+(-[0-9A-Za-z.-]+)?$'
for v in "$lockers" "$ktbuf"; do
  if [[ ! "$v" =~ $semver ]]; then echo "not a vX.Y.Z version: $v" >&2; exit 2; fi
done

cd "$(dirname "$0")/../../go"

# Drop both local replaces (a no-op if the line is already gone) and pin the released versions
# in the same edit: the replaced require is a v0.0.0 placeholder, which `go get` cannot resolve.
go mod edit \
  -dropreplace=github.com/latenighthack/lockers/go \
  -dropreplace=github.com/latenighthack/ktbuf/go \
  -require="github.com/latenighthack/lockers/go@${lockers}" \
  -require="github.com/latenighthack/ktbuf/go@${ktbuf}"

# GOFLAGS=-mod=mod lets `go get` rewrite go.mod/go.sum even if the environment sets -mod=readonly;
# GOWORK=off and GOFLAGS must not point at a go.work that re-introduces local paths.
export GOWORK=off
GOFLAGS=-mod=mod go get "github.com/latenighthack/lockers/go@${lockers}" "github.com/latenighthack/ktbuf/go@${ktbuf}"
GOFLAGS=-mod=mod go mod tidy

if grep -n '^replace\|=>' go.mod; then
  echo "go.mod still contains replace directives" >&2
  exit 1
fi
go mod verify
go vet ./...
echo "go/go.mod finalized: lockers/go ${lockers}, ktbuf/go ${ktbuf}. Run 'cd go && go test -race ./...' before committing."
