#!/usr/bin/env bash
# End-to-end test with a real provider: the AWS provider against an emulator.
# The state is in an S3 backend and the coordinator in S3, as in real use.
#
#   AWS_ENDPOINT_URL=http://127.0.0.1:5000 e2e/aws.sh
#
# Needs an AWS emulator such as moto at AWS_ENDPOINT_URL, started fresh, and
# bash, git, jq, go, and terraform or tofu ($TFBRAID_ENGINE). It never talks to
# real AWS: it refuses to run without AWS_ENDPOINT_URL.
set -euo pipefail

: "${AWS_ENDPOINT_URL:?set it to the address of the emulator}"
export AWS_REGION=us-east-1 AWS_DEFAULT_REGION=us-east-1 AWS_ACCESS_KEY_ID=test AWS_SECRET_ACCESS_KEY=test
export TF_IN_AUTOMATION=1 TF_INPUT=0 CHECKPOINT_DISABLE=1
export GIT_CONFIG_GLOBAL=/dev/null GIT_AUTHOR_NAME=e2e GIT_AUTHOR_EMAIL=e2e@example.invalid
export GIT_COMMITTER_NAME=e2e GIT_COMMITTER_EMAIL=e2e@example.invalid

repo=$(cd "$(dirname "$0")/.." && pwd)
work=$(mktemp -d)
[ -n "${E2E_KEEP:-}" ] || trap 'rm -rf "$work"' EXIT # E2E_KEEP=1 keeps the files of a failed run
export TF_PLUGIN_CACHE_DIR=${TF_PLUGIN_CACHE_DIR:-$work/plugins}
mkdir -p "$TF_PLUGIN_CACHE_DIR"
engine=${TFBRAID_ENGINE:-$(command -v terraform || command -v tofu)}
export TFBRAID_ENGINE=$engine TFBRAID_COORDINATOR=s3://tfbraid-e2e-log/v1/prod
tfbraid=$work/tfbraid
(cd "$repo" && CGO_ENABLED=0 go build -o "$tfbraid" ./cmd/tfbraid)

step() { printf '\n== %s\n' "$1"; }
fail() {
  echo "FAILED: $1" >&2
  exit 1
}
# expect <exit code> <command...>: runs it, shows its output on a wrong code.
expect() {
  local want=$1 code=0
  shift
  "$@" >"$work/out" 2>"$work/err" || code=$?
  if [ "$code" != "$want" ]; then
    cat "$work/out" "$work/err" >&2
    fail "exit code $code, want $want: $*"
  fi
}
# attribute <address> <name>: from the shared state.
attribute() {
  "$engine" state pull | jq -r --arg a "$1" --arg n "$2" \
    '.resources[] | select(.type + "." + .name == $a) | .instances[0].attributes[$n]'
}

# A fixed version: a new one must not change what this test shows.
provider='
terraform {
  required_providers {
    aws = {
      source  = "hashicorp/aws"
      version = "6.75.0"
    }
  }
}
provider "aws" {
  region                      = "us-east-1"
  s3_use_path_style           = true
  skip_credentials_validation = true
  skip_requesting_account_id  = true
  skip_metadata_api_check     = true
}'

step "buckets for the state and the coordinator"
mkdir "$work/bootstrap" && cd "$work/bootstrap"
cat >main.tf <<E
$provider
resource "aws_s3_bucket" "state" { bucket = "tfbraid-e2e-state" }
resource "aws_s3_bucket" "log" { bucket = "tfbraid-e2e-log" }
E
"$engine" init >/dev/null
"$engine" apply -auto-approve >/dev/null

step "a repository with applied infrastructure"
mkdir "$work/infra" && cd "$work/infra"
git init -q -b main
printf '.terraform/\n*.tfstate*\n' >.gitignore
cat >main.tf <<E
terraform {
  backend "s3" {
    bucket                      = "tfbraid-e2e-state"
    key                         = "prod/terraform.tfstate"
    region                      = "us-east-1"
    use_path_style              = true
    use_lockfile                = true
    skip_credentials_validation = true
    skip_requesting_account_id  = true
    skip_metadata_api_check     = true
  }
}
$provider
output "timeouts" {
  value = "\${aws_sqs_queue.jobs.visibility_timeout_seconds}/\${aws_sqs_queue.mail.visibility_timeout_seconds}"
}
E
queue() { printf 'resource "aws_sqs_queue" "%s" {\n  name                       = "%s"\n  visibility_timeout_seconds = %s\n}\n' "$1" "$1" "$2"; }
queue jobs 30 >jobs.tf
queue mail 30 >mail.tf
queue slow 30 >slow.tf
topic() { printf 'resource "aws_sns_topic" "%s" {\n  name = "%s"\n}\n' "$1" "$1"; }
git add -A && git commit -q -m base
"$engine" init >/dev/null
"$engine" apply -auto-approve >/dev/null
git add -A && git commit -q --allow-empty -m "lock file"

branch() { # name, then a command that changes files
  git checkout -q -b "$1" main
  shift
  "$@"
  git add -A && git commit -q -m change
  git checkout -q main
}
branch pr-jobs eval 'queue jobs 60 >jobs.tf'
branch pr-mail eval 'queue mail 90 >mail.tf; queue dead 30 >dead.tf'
branch pr-jobs-again eval 'queue jobs 45 >jobs.tf'
# Creating the gate takes two minutes the first time, long enough to be killed
# in. It comes after the queue and the topic, so when it is reached, they are
# done. The new resource is a topic because the emulator's queue URLs are not
# of the form that the provider accepts for an import.
gate() {
  cat <<'E'
resource "terraform_data" "gate" {
  depends_on = [aws_sqs_queue.slow, aws_sns_topic.fresh]
  provisioner "local-exec" {
    command = "test -e \"$GATE\" && exit 0; touch \"$GATE\"; sleep 120"
  }
}
E
}
export GATE=$work/gate-reached
branch pr-crash eval 'queue slow 75 >slow.tf; topic fresh >fresh.tf; gate >gate.tf'

step "plan forecasts nothing in the way"
expect 0 "$tfbraid" plan -base main -head pr-jobs -pr e2e/infra#1 -json
digest=$(jq -r .transaction.plan_digest "$work/out")
[ "$(jq -r '.writes | length' "$work/out")" = 1 ] || fail "plan: $(cat "$work/out")"

step "two pull requests apply at the same time"
"$tfbraid" apply -base main -head pr-jobs -pr e2e/infra#1 -digest "$digest" -actor agent:one >"$work/a1" 2>&1 &
first=$!
"$tfbraid" apply -base main -head pr-mail -pr e2e/infra#2 -auto-approve -actor agent:two >"$work/a2" 2>&1 &
second=$!
wait "$first" || { cat "$work/a1"; fail "apply of pr-jobs"; }
wait "$second" || { cat "$work/a2"; fail "apply of pr-mail"; }
[ "$(attribute aws_sqs_queue.jobs visibility_timeout_seconds)" = 60 ] || fail "jobs is not in the state"
[ "$(attribute aws_sqs_queue.mail visibility_timeout_seconds)" = 90 ] || fail "mail is not in the state"
[ -n "$(attribute aws_sqs_queue.dead url)" ] || fail "dead is not in the state"

step "a change to what is applied but not landed is blocked"
expect 3 "$tfbraid" apply -base main -head pr-jobs-again -pr e2e/infra#3 -auto-approve -json
[ "$(jq -r '.findings[0].code' "$work/out")" = WRITE_WRITE ] || fail "blocked: $(cat "$work/out")"

step "merge and land; the output that reads both queues follows"
git merge -q --no-edit pr-jobs && git merge -q --no-edit pr-mail
expect 0 "$tfbraid" land -pr e2e/infra#1
expect 0 "$tfbraid" land -pr e2e/infra#2
[ "$("$engine" output -raw timeouts)" = 60/90 ] || fail "output: $("$engine" output -raw timeouts)"
expect 0 "$engine" plan -detailed-exitcode

step "the process is killed during an apply"
# setsid: tfbraid and its engine die together, as when a runner is lost.
setsid "$tfbraid" apply -base main -head pr-crash -pr e2e/infra#4 -auto-approve -lease 5s >"$work/crash" 2>&1 &
victim=$!
for _ in $(seq 120); do
  [ -e "$GATE" ] && break
  kill -0 "$victim" 2>/dev/null || { cat "$work/crash"; fail "the apply ended before it could be killed"; }
  sleep 1
done
[ -e "$GATE" ] || fail "the apply never reached the slow step"
kill -KILL -- "-$victim"
wait "$victim" 2>/dev/null || true
expect 0 "$tfbraid" status -json
tx=$(jq -r '.transactions[0].id' "$work/out")
[ "$(jq -r '.transactions[0].status' "$work/out")" = APPLYING ] || fail "status: $(cat "$work/out")"
[ "$(attribute aws_sqs_queue.slow visibility_timeout_seconds)" = 30 ] || fail "the dead apply reached the state"
[ -z "$(attribute aws_sns_topic.fresh arn)" ] || fail "the dead apply reached the state"

step "recover brings the state up to date without changing a resource"
sleep 6 # the lease runs out
expect 4 "$tfbraid" recover "$tx" -json
[ "$(attribute aws_sqs_queue.slow visibility_timeout_seconds)" = 75 ] || fail "the update was not read back: $(cat "$work/out")"
created=$(attribute aws_sns_topic.fresh arn)
[ -n "$created" ] || fail "the created topic was not imported: $(cat "$work/out")"
# The gate was being created when the process died. Whether it exists, nobody
# can tell from the record, so a person has to look.
[ "$(jq -r '.findings[0].code + " " + (.findings[0].addresses | join(" "))' "$work/out")" = "IN_DOUBT terraform_data.gate" ] ||
  fail "recover: $(cat "$work/out")"
[ "$(jq -r '.transaction.status' "$work/out")" = QUARANTINED ] || fail "recover: $(cat "$work/out")"
expect 3 "$tfbraid" apply -base main -head pr-crash -pr e2e/infra#4 -auto-approve

step "a person finds nothing left over and releases; the change is applied again"
expect 0 "$tfbraid" recover -release "$tx"
expect 0 "$tfbraid" apply -base main -head pr-crash -pr e2e/infra#4 -auto-approve -json
# What recover brought into the state is as the configuration wants it: only
# the gate is left to create, and the topic is not created a second time.
[ "$(jq -r '[.writes[] | .address + " " + .action] | join(", ")' "$work/out")" = "terraform_data.gate create" ] ||
  fail "writes of the second apply: $(cat "$work/out")"
[ "$(attribute aws_sns_topic.fresh arn)" = "$created" ] || fail "fresh was created again"
git merge -q --no-edit pr-crash
expect 0 "$tfbraid" land -pr e2e/infra#4
expect 0 "$engine" plan -detailed-exitcode
expect 0 "$tfbraid" status -json
[ "$(jq -r '.transactions | length' "$work/out")" = 0 ] || fail "transactions are left: $(cat "$work/out")"

printf '\nAll end-to-end checks passed.\n'
