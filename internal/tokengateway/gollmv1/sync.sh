#!/usr/bin/env bash
# Verifies the pinned gollm API snapshot against its source and toolchain.
# Default: no-network verify, no writes to either checkout. --write copies
# only fully verified output. --check-snapshot verifies the checked-in tree
# alone, with no source, generators, or network.
set -euo pipefail

SNAP="$(cd "$(dirname "${BASH_SOURCE[0]}")" && pwd)"
LOCK="$SNAP/api.lock"

mode=verify
case "${1:-}" in
  "") mode=verify ;;
  --write) mode=write ;;
  --check-snapshot) mode=check ;;
  *) echo "usage: sync.sh [--write|--check-snapshot]" >&2; exit 2 ;;
esac

[ -f "$LOCK" ] || { echo "sync: missing api.lock" >&2; exit 1; }

declare -A LOCK_BLOB LOCK_SHA
meta() { awk -F'\t' -v k="$1" '$1==k{print $2; exit}' "$LOCK"; }
SOURCE_REPO="$(meta source_repo)"
SOURCE_COMMIT="$(meta source_commit)"
GO_VERSION="$(meta go_version)"
PROTOC_VERSION="$(meta protoc_version)"
GEN_GO_VERSION="$(meta protoc_gen_go_version)"
GEN_GRPC_VERSION="$(meta protoc_gen_go_grpc_version)"
IFS=',' read -r -a CLOSURE <<< "$(meta proto_closure)"
IFS=',' read -r -a STUBS <<< "$(meta grpc_stubs)"
while IFS=$'\t' read -r tag name blob sha; do
  [ "$tag" = file ] || continue
  LOCK_BLOB["$name"]="$blob"
  LOCK_SHA["$name"]="$sha"
done < "$LOCK"

GENERATED=(channel.pb.go cost.pb.go model.pb.go model_metadata.pb.go model_proxy.pb.go model_proxy_grpc.pb.go reporter.pb.go reporter_grpc.pb.go)

sha_of() { sha256sum "$1" | cut -d' ' -f1; }
blob_of() { git hash-object "$1"; }

# The snapshot directory holds exactly the eight generated files plus this
# script and the lock. Anything else is an unreviewed entry.
check_snapshot_entries() {
  local want=" api.lock sync.sh "
  for f in "${GENERATED[@]}"; do want+=" $f "; done
  local entry
  while IFS= read -r -d '' entry; do
    local base="${entry##*/}"
    [[ "$want" == *" $base "* ]] || { echo "sync: unexpected snapshot entry $base" >&2; return 1; }
    [ -f "$entry" ] && [ ! -L "$entry" ] || { echo "sync: snapshot entry $base is not a regular file" >&2; return 1; }
  done < <(find "$SNAP" -mindepth 1 -maxdepth 1 -print0)
  for f in "${GENERATED[@]}"; do
    [ -f "$SNAP/$f" ] || { echo "sync: missing snapshot file $f" >&2; return 1; }
  done
}

check_snapshot_digests() {
  local f
  for f in "${GENERATED[@]}"; do
    local got
    got="$(sha_of "$SNAP/$f")"
    [ "$got" = "${LOCK_SHA[$f]}" ] || { echo "sync: snapshot $f sha256 $got != lock ${LOCK_SHA[$f]}" >&2; return 1; }
    local blob
    blob="$(blob_of "$SNAP/$f")"
    [ "$blob" = "${LOCK_BLOB[$f]}" ] || { echo "sync: snapshot $f blob $blob != lock ${LOCK_BLOB[$f]}" >&2; return 1; }
  done
}

if [ "$mode" = check ]; then
  check_snapshot_entries
  check_snapshot_digests
  echo "sync: snapshot ok (${#GENERATED[@]} files, commit $SOURCE_COMMIT)"
  exit 0
fi

: "${GOLLM_SOURCE_DIR:?sync: set GOLLM_SOURCE_DIR to the pinned gollm checkout}"
SRC="$(cd "$GOLLM_SOURCE_DIR" && pwd)"

# Step 1: clean source checkout at the exact pin; no fetch, no switch.
head="$(git -C "$SRC" rev-parse HEAD)"
[ "$head" = "$SOURCE_COMMIT" ] || { echo "sync: source HEAD $head != pin $SOURCE_COMMIT" >&2; exit 1; }
[ -z "$(git -C "$SRC" status --porcelain)" ] || { echo "sync: source checkout is dirty" >&2; exit 1; }

# Step 2: the exact six-proto closure, each blob and digest against the pin
# and the local bytes; imports stay inside the closure or well-known types.
in_closure() { local x; for x in "${CLOSURE[@]}"; do [ "$x" = "$1" ] && return 0; done; return 1; }
for p in "${CLOSURE[@]}"; do
  f="$SRC/api/gollm/v1/$p"
  [ -f "$f" ] || { echo "sync: missing source proto $p" >&2; exit 1; }
  blob="$(git -C "$SRC" rev-parse "$SOURCE_COMMIT:api/gollm/v1/$p")"
  [ "$blob" = "${LOCK_BLOB[$p]}" ] || { echo "sync: source $p blob != lock" >&2; exit 1; }
  sha="$(sha_of "$f")"
  [ "$sha" = "${LOCK_SHA[$p]}" ] || { echo "sync: source $p sha256 != lock" >&2; exit 1; }
  while read -r imp; do
    base="${imp##*/}"
    case "$imp" in
      google/protobuf/*) continue ;;
      gollm/v1/*) in_closure "$base" || { echo "sync: $p imports $imp outside the closure" >&2; exit 1; } ;;
      *) echo "sync: $p imports unknown $imp" >&2; exit 1 ;;
    esac
  done < <(sed -n 's/^import "\(.*\)";.*/\1/p' "$f")
done

# Step 3: the four exact tool versions from local binaries; no downloads.
export GOTOOLCHAIN=local GOWORK=off
command -v go >/dev/null || { echo "sync: go not on PATH" >&2; exit 1; }
command -v protoc >/dev/null || { echo "sync: protoc not on PATH" >&2; exit 1; }
command -v protoc-gen-go >/dev/null || { echo "sync: protoc-gen-go not on PATH" >&2; exit 1; }
command -v protoc-gen-go-grpc >/dev/null || { echo "sync: protoc-gen-go-grpc not on PATH" >&2; exit 1; }
[ "$(go version | awk '{print $3}')" = "$GO_VERSION" ] || { echo "sync: go version != $GO_VERSION" >&2; exit 1; }
[ "$(protoc --version)" = "$PROTOC_VERSION" ] || { echo "sync: protoc version != $PROTOC_VERSION" >&2; exit 1; }
[ "$(protoc-gen-go --version 2>&1 | awk '{print $2}')" = "$GEN_GO_VERSION" ] || { echo "sync: protoc-gen-go version != $GEN_GO_VERSION" >&2; exit 1; }
[ "$(protoc-gen-go-grpc --version 2>&1 | awk '{print $2}')" = "$GEN_GRPC_VERSION" ] || { echo "sync: protoc-gen-go-grpc version != $GEN_GRPC_VERSION" >&2; exit 1; }

# Step 4: a temporary output directory outside both checkouts, removed on exit.
TMP="$(mktemp -d)"
trap 'rm -rf "$TMP"' EXIT
PROTOC_BIN="$(command -v protoc)"
INCLUDE="$(dirname "$PROTOC_BIN")/include"
protos=()
for p in "${CLOSURE[@]}"; do protos+=("gollm/v1/$p"); done

# Step 5: all six message protos together, source api/ as the include root.
protoc --proto_path="$SRC/api" --proto_path="$INCLUDE" \
  --go_out=paths=source_relative:"$TMP" "${protos[@]}"

# Step 6: gRPC stubs only for model_proxy and reporter.
stub_protos=()
for p in "${STUBS[@]}"; do stub_protos+=("gollm/v1/$p"); done
protoc --proto_path="$SRC/api" --proto_path="$INCLUDE" \
  --go-grpc_out=paths=source_relative:"$TMP" "${stub_protos[@]}"

# Step 7: exactly eight generated files, each blob and digest against the
# lock and the pinned source tree; refuse extra, missing, symlinked, changed.
OUT="$TMP/gollm/v1"
mapfile -t produced < <(cd "$OUT" && find . -maxdepth 1 -type f -printf '%f\n' | sort)
[ "${#produced[@]}" -eq "${#GENERATED[@]}" ] || { echo "sync: generated ${#produced[@]} files, want ${#GENERATED[@]}" >&2; exit 1; }
for f in "${GENERATED[@]}"; do
  [ -f "$OUT/$f" ] && [ ! -L "$OUT/$f" ] || { echo "sync: generated $f missing or symlinked" >&2; exit 1; }
  sha="$(sha_of "$OUT/$f")"
  [ "$sha" = "${LOCK_SHA[$f]}" ] || { echo "sync: generated $f sha256 != lock" >&2; exit 1; }
  blob="$(blob_of "$OUT/$f")"
  [ "$blob" = "${LOCK_BLOB[$f]}" ] || { echo "sync: generated $f blob != lock" >&2; exit 1; }
  src_sha="$(sha_of "$SRC/api/gollm/v1/$f")"
  [ "$sha" = "$src_sha" ] || { echo "sync: generated $f != pinned source tree" >&2; exit 1; }
done
for f in "${produced[@]}"; do
  case " ${GENERATED[*]} " in *" $f "*) ;; *) echo "sync: unexpected generated file $f" >&2; exit 1 ;; esac
done

if [ "$mode" = verify ]; then
  # Step 8: byte-for-byte against the checked-in snapshot; only api.lock and
  # sync.sh may sit beside the generated files.
  check_snapshot_entries
  for f in "${GENERATED[@]}"; do
    cmp -s "$OUT/$f" "$SNAP/$f" || { echo "sync: snapshot $f differs from verified output" >&2; exit 1; }
  done
  echo "sync: verify ok (commit $SOURCE_COMMIT, ${#GENERATED[@]} files)"
  exit 0
fi

# Step 9: --write copies only the eight verified outputs. Refuse unexpected
# destination entries or unreviewed edits to a generated file.
check_snapshot_entries
for f in "${GENERATED[@]}"; do
  if [ -f "$SNAP/$f" ]; then
    cur="$(sha_of "$SNAP/$f")"
    [ "$cur" = "${LOCK_SHA[$f]}" ] || { echo "sync: refusing to overwrite edited snapshot $f" >&2; exit 1; }
  fi
done
for f in "${GENERATED[@]}"; do
  cp "$OUT/$f" "$SNAP/$f"
done

# Step 10: rerun default verify; the generated diff against the verified
# output must be empty. The script never stages or commits.
check_snapshot_entries
check_snapshot_digests
for f in "${GENERATED[@]}"; do
  cmp -s "$OUT/$f" "$SNAP/$f" || { echo "sync: post-write $f differs" >&2; exit 1; }
done
echo "sync: write ok (commit $SOURCE_COMMIT, ${#GENERATED[@]} files)"