#!/usr/bin/env bash
# Generates Go bindings from the repository's existing proto sources. The .proto files are not
# modified; go_package is supplied with M mappings. Run from anywhere: go/scripts/gen.sh
set -euo pipefail
ROOT="$(cd "$(dirname "$0")/../.." && pwd)"
OUT="$ROOT/go/gen"
MOD=github.com/latenighthack/social/go
rm -rf "$OUT" && mkdir -p "$OUT"
# proto root dir -> list of files (relative to that root)
ROOTS=(account/api/proto common/api/proto contacts/api/proto login/core/api/proto messages/api/proto
       profiles/api/proto read-receipts/api/proto remote-content/api/proto rooms/api/proto typing/api/proto)
INCLUDES=(); FILES=(); MAPS=()
for r in "${ROOTS[@]}"; do
  INCLUDES+=("-I" "$ROOT/$r")
  while IFS= read -r f; do
    rel="${f#$ROOT/$r/}"
    FILES+=("$rel")
    pkgdir="$(dirname "$rel")"            # e.g. login/v1
    gopkg="${pkgdir//\//}"                 # e.g. loginv1
    MAPS+=("M$rel=$MOD/gen/$pkgdir;$gopkg")
  done < <(find "$ROOT/$r" -name '*.proto' | sort)
done
GO_OPTS=(); GRPC_OPTS=()
for m in "${MAPS[@]}"; do GO_OPTS+=("--go_opt=$m"); GRPC_OPTS+=("--go-grpc_opt=$m"); done
protoc "${INCLUDES[@]}" --go_out="$ROOT/go" --go_opt=module=$MOD "${GO_OPTS[@]}" \
  --go-grpc_out="$ROOT/go" --go-grpc_opt=module=$MOD "${GRPC_OPTS[@]}" "${FILES[@]}"
