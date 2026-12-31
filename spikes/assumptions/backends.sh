#!/usr/bin/env bash
# Checks what the commit of tfbraid relies on (DESIGN.md 3.4 and 13.7, "Commit")
# with the state in a gcs or an azurerm backend: `state pull` gives what was
# written, and of several `state push` from one snapshot the backend accepts
# one (A6 of check.sh, which has the state in a local file).
#
#   STORAGE_EMULATOR_HOST=127.0.0.1:4443 spikes/assumptions/backends.sh tofu gcs
#   AZURITE_BLOB=https://127.0.0.1:10000 AZURITE_CERT=cert.pem AZURITE_ACCOUNTS=account1:<key> \
#     spikes/assumptions/backends.sh tofu azurerm
#
# The first argument is terraform or tofu, or a path of one; the others are the
# backends, and without one it is both. Exits non-zero if a check fails.
#
# It talks to emulators on this machine only, never to Google Cloud or Azure:
# an address that is not of loopback is refused, the engine gets no credentials
# of the environment, and every request for another host goes to a proxy that
# refuses it. An emulator is not the service: docs/validation says what a pass
# here does not show.
#
# gcs needs fake-gcs-server, started with -scheme http and with -public-host
# set to the address in STORAGE_EMULATOR_HOST (without it, the emulator does not
# find the objects that the engine reads).
#
# azurerm needs Azurite with a certificate (--cert, --key) that names both
# IP:127.0.0.1 and DNS:<account>.blob.core.windows.net, and with the account
# and a key of it in AZURITE_ACCOUNTS, as Azurite reads it. The backend has no
# setting that we know for the address of the blob service, so the engine is
# given a proxy that leads from that name to Azurite (spikes/assumptions/tunnel) and AZURITE_CERT as the only
# certificate that it trusts. Linux only: on macOS the engine does not read
# SSL_CERT_FILE.
#
# Needs bash, jq, curl, and for azurerm go and openssl.
set -uo pipefail
TF=$(command -v "${1:-terraform}") || { echo "binary not found: ${1:-terraform}" >&2; exit 2; }
TF=$(realpath "$TF")
shift || true
[ $# -gt 0 ] || set -- gcs azurerm
ROOT=$(cd "$(dirname "$0")/../.." && pwd)
W=$(mktemp -d)
tunnel=
trap 'rm -rf "$W"' EXIT
export CHECKPOINT_DISABLE=1 TF_IN_AUTOMATION=1 TF_INPUT=0 NO_COLOR=1
# As tfbraid pushes (internal/engine).
LOCK=-lock-timeout=5m
# Pushes at the same time from one snapshot, and how often.
PUSHES=${BACKENDS_PUSHES:-6}
ROUNDS=${BACKENDS_ROUNDS:-5}
run=$(od -An -N4 -tx1 /dev/urandom | tr -d ' \n')
fail=0
check() { # id, description, expected, actual
  if [ "$3" = "$4" ]; then echo "ok   $1 $2"; else echo "FAIL $1 $2"; echo "       want: $3"; echo "       got:  $4"; fail=1; fi
}
pull() { "$TF" state pull >"$1" 2>"$W/log" || { echo "state pull failed" >&2; cat "$W/log" >&2; exit 2; }; }
quiet() { "$@" >"$W/log" 2>&1 || { echo "command failed: $*" >&2; cat "$W/log" >&2; exit 2; }; }
die() { echo "$*" >&2; exit 2; }

# Nothing of the environment may lead the engine to a real account.
for v in $(compgen -e); do
  case $v in GOOGLE_*|GCLOUD_*|CLOUDSDK_*|ARM_*|AZURE_*|MSI_*|IDENTITY_*|ACTIONS_ID_TOKEN_*) unset "$v" ;; esac
done
# No proxy listens there. The engines ask no proxy for an address of loopback.
nowhere=http://127.0.0.1:9
unset NO_PROXY no_proxy ALL_PROXY all_proxy

gcs() { # prints the backend block
  [[ "${STORAGE_EMULATOR_HOST:-}" =~ ^127\.0\.0\.1:[0-9]+$ ]] ||
    die "gcs: set STORAGE_EMULATOR_HOST to the address of fake-gcs-server on this machine, as 127.0.0.1:4443"
  export STORAGE_EMULATOR_HOST HTTPS_PROXY=$nowhere HTTP_PROXY=$nowhere https_proxy=$nowhere http_proxy=$nowhere
  # The engine looks for credentials before it asks the emulator, which reads none.
  export GOOGLE_OAUTH_ACCESS_TOKEN=made-up
  local bucket=tfbraid-backends
  code=$(curl -sS --noproxy '*' -o "$W/log" -w '%{http_code}' -H 'Content-Type: application/json' \
    -d "{\"name\": \"$bucket\"}" "http://$STORAGE_EMULATOR_HOST/storage/v1/b") || die "gcs: no answer from $STORAGE_EMULATOR_HOST"
  [ "$code" = 200 ] || [ "$code" = 409 ] || { cat "$W/log" >&2; die "gcs: the bucket was not created ($code)"; }
  # What an emulator without -public-host answers, the engine takes for an empty state.
  printf probe | curl -sS --noproxy '*' -o /dev/null -H 'Content-Type: text/plain' --data-binary @- \
    "http://$STORAGE_EMULATOR_HOST/upload/storage/v1/b/$bucket/o?uploadType=media&name=$run/probe"
  [ "$(curl -sS --noproxy '*' "http://$STORAGE_EMULATOR_HOST/$bucket/$run/probe")" = probe ] ||
    die "gcs: the emulator does not give back an object by its path: start it with -public-host $STORAGE_EMULATOR_HOST"
  printf 'terraform {\n  backend "gcs" {\n    bucket = "%s"\n    prefix = "%s"\n  }\n}\n' "$bucket" "$run"
}

azurerm() { # prints the backend block
  [[ "${AZURITE_BLOB:-}" =~ ^https://(127\.0\.0\.1:[0-9]+)$ ]] ||
    die "azurerm: set AZURITE_BLOB to the address of Azurite on this machine, as https://127.0.0.1:10000"
  local at=${BASH_REMATCH[1]} account key container=tfbraid-backends
  [ -r "${AZURITE_CERT:-}" ] || die "azurerm: set AZURITE_CERT to the certificate that Azurite shows"
  [[ "${AZURITE_ACCOUNTS:-}" =~ ^([a-z0-9]+):([A-Za-z0-9+/=]+)$ ]] ||
    die "azurerm: set AZURITE_ACCOUNTS to <account>:<key>, as Azurite was started with it"
  account=${BASH_REMATCH[1]} key=${BASH_REMATCH[2]}
  AZURITE_CERT=$(realpath "$AZURITE_CERT")

  # Create the container, signed with the key of the account as the engine signs.
  local date hex signature
  date=$(LC_ALL=C date -u '+%a, %d %b %Y %H:%M:%S GMT')
  hex=$(printf %s "$key" | base64 -d | od -An -v -tx1 | tr -d ' \n')
  signature=$(printf 'PUT\n\n\n\n\n\n\n\n\n\n\n\nx-ms-date:%s\nx-ms-version:2021-08-06\n/%s/%s/%s\nrestype:container' \
    "$date" "$account" "$account" "$container" | openssl dgst -sha256 -mac HMAC -macopt "hexkey:$hex" -binary | base64)
  code=$(curl -sS --noproxy '*' --cacert "$AZURITE_CERT" -o "$W/log" -w '%{http_code}' -X PUT -H 'Content-Length: 0' \
    -H "x-ms-date: $date" -H "x-ms-version: 2021-08-06" -H "Authorization: SharedKey $account:$signature" \
    "$AZURITE_BLOB/$account/$container?restype=container") || die "azurerm: no answer from $AZURITE_BLOB"
  [ "$code" = 201 ] || [ "$code" = 409 ] || { cat "$W/log" >&2; die "azurerm: the container was not created ($code)"; }

  (cd "$ROOT" && go build -o "$W/tunnel" ./spikes/assumptions/tunnel) || die "azurerm: the proxy was not built"
  "$W/tunnel" "$account.blob.core.windows.net:443" "$at" >"$W/tunnel.addr" &
  tunnel=$!
  local proxy=
  for _ in $(seq 50); do proxy=$(head -n 1 "$W/tunnel.addr"); [ -z "$proxy" ] || break; sleep 0.1; done
  [ -n "$proxy" ] || die "azurerm: the proxy did not start"
  proxy=http://$proxy
  export HTTPS_PROXY=$proxy HTTP_PROXY=$proxy https_proxy=$proxy http_proxy=$proxy
  export SSL_CERT_FILE=$AZURITE_CERT SSL_CERT_DIR=$W/no-certificates ARM_ACCESS_KEY=$key
  printf 'terraform {\n  backend "azurerm" {\n    storage_account_name = "%s"\n    container_name       = "%s"\n    key                  = "%s/terraform.tfstate"\n  }\n}\n' \
    "$account" "$container" "$run"
}

# values <state file>: what the two resources have, as "d e"
values() { jq -r '[.resources[] | {(.name): .instances[0].attributes.input.value}] | add | "\(.d) \(.e)"' "$1"; }
# write <state> <name> <value>: the state with one instance written and the serial one higher,
# as the commit makes it
write() {
  jq --arg n "$2" --arg v "$3" '.serial += 1 | (.resources[] | select(.name == $n) | .instances[0].attributes)
    |= (.input.value = $v | .output.value = $v)' "$1"
}

checks() { # backend
  local b=$1
  trap '[ -z "$tunnel" ] || kill "$tunnel" 2>/dev/null' EXIT
  mkdir "$W/$b"; cd "$W/$b" || exit 2
  "$b" >backend.tf || exit 2
  cat >main.tf <<'E'
resource "terraform_data" "d" { input = "d0" }
resource "terraform_data" "e" { input = "e0" }
E
  quiet "$TF" init; quiet "$TF" apply -auto-approve "$LOCK"
  echo "# $("$TF" version | head -1), backend $b"

  pull snap.json
  check "$b-pull" "state pull gives what the apply wrote" "d0 e0" "$(values snap.json)"

  write snap.json d d1 >mD.json; write snap.json e e1 >mE.json
  "$TF" state push "$LOCK" mD.json >/dev/null 2>&1; check "$b-A6a" "first state push from a snapshot succeeds" 0 $?
  "$TF" state push "$LOCK" mE.json >/dev/null 2>&1; check "$b-A6b" "second push from the same snapshot is refused" 1 $?
  pull theirs.json
  check "$b-A6b" "the state is that of the first push" "d1 e0" "$(values theirs.json)"
  jq --argjson s "$(jq .serial theirs.json)" '.serial = $s' mE.json >eq.json
  "$TF" state push "$LOCK" eq.json >/dev/null 2>&1; check "$b-A6c" "equal serial with different content is refused" 1 $?
  write theirs.json e e1 >mE.json
  "$TF" state push "$LOCK" mE.json >/dev/null 2>&1; check "$b-A6d" "push succeeds after re-merging" 0 $?
  pull theirs.json
  check "$b-A6d" "the state has both writes" "d1 e1" "$(values theirs.json)"

  # Several at the same time: each waits for the lock of the backend, as a commit does.
  local r i accepted got want="" one="" other=""
  for r in $(seq "$ROUNDS"); do
    pull snap.json
    local pids=()
    for i in $(seq "$PUSHES"); do
      write snap.json d "r$r-$i" >"p$i.json"
      "$TF" state push "$LOCK" "p$i.json" >"p$i.log" 2>&1 & pids+=($!)
    done
    accepted=""
    for i in $(seq "$PUSHES"); do wait "${pids[$((i - 1))]}" && accepted+="r$r-$i "; done
    pull theirs.json
    read -r got _ < <(values theirs.json)
    want+="1 "; one+="$(wc -w <<<"$accepted" | tr -d ' ') "
    [ "${accepted% }" = "$got" ] || other+="accepted:${accepted% },state:$got "
  done
  check "$b-A6e" "of $PUSHES pushes at the same time from one snapshot, one is accepted ($ROUNDS rounds)" "$want" "$one"
  check "$b-A6f" "the state is that of the accepted push" "" "${other% }"
  exit $fail
}

for b in "$@"; do
  case $b in gcs|azurerm) ;; *) die "unknown backend: $b (gcs or azurerm)" ;; esac
done
for b in "$@"; do
  # In a shell of its own: each backend sets the environment of the engine.
  (checks "$b"); status=$?
  [ $status -le 1 ] || exit $status
  [ $status -eq 0 ] || fail=1
done
exit $fail
