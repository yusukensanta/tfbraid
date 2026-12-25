#!/usr/bin/env bash
# End-to-end test with a real provider: the AWS provider against an emulator,
# or against a real AWS account. The state is in an S3 backend and the
# coordinator in S3, as in real use.
#
#   AWS_ENDPOINT_URL=http://127.0.0.1:5000 e2e/aws.sh
#   E2E_REAL_AWS=<account ID> e2e/aws.sh
#
# With E2E_FULL=1 it goes on with what v0.2.1 to v0.2.3 fixed, which adds
# about two thirds to the time of a run.
#
# Needs bash, git, jq, go, the AWS CLI, and terraform or tofu ($TFBRAID_ENGINE).
#
# With AWS_ENDPOINT_URL it needs an AWS emulator such as moto there, started
# fresh. It talks to real AWS only when E2E_REAL_AWS names the account, and
# only if the credentials at hand are of that account: a test must not run in
# an account by accident. Everything it makes
# there has a name that begins with tfbraid-trial-<run>-, and e2e/aws-clean.sh
# removes it at the end, also when the run fails. e2e/trial/README.md says how
# to prepare an account.
set -euo pipefail

if [ -n "${E2E_REAL_AWS:-}" ]; then
  [ -z "${AWS_ENDPOINT_URL:-}" ] || { echo "E2E_REAL_AWS and AWS_ENDPOINT_URL exclude each other" >&2; exit 2; }
  export AWS_REGION=${AWS_REGION:-ap-northeast-1}
  export AWS_DEFAULT_REGION=$AWS_REGION
  account=$(aws sts get-caller-identity --query Account --output text)
  [ "$account" = "$E2E_REAL_AWS" ] || { echo "the credentials are not of the account that E2E_REAL_AWS names" >&2; exit 2; }
  run=${E2E_RUN:-$(od -An -N4 -tx1 /dev/urandom | tr -d ' \n')}
  names=tfbraid-trial-$run-
  state_bucket=${names}state log_bucket=${names}log
  emulator=
else
  : "${AWS_ENDPOINT_URL:?set it to the address of the emulator, or E2E_REAL_AWS to an account ID}"
  export AWS_REGION=us-east-1 AWS_DEFAULT_REGION=us-east-1 AWS_ACCESS_KEY_ID=test AWS_SECRET_ACCESS_KEY=test
  names=
  state_bucket=tfbraid-e2e-state log_bucket=tfbraid-e2e-log
  # What an emulator needs and real AWS must not get.
  emulator='
  use_path_style              = true
  skip_credentials_validation = true
  skip_requesting_account_id  = true
  skip_metadata_api_check     = true'
fi
export TF_IN_AUTOMATION=1 TF_INPUT=0 CHECKPOINT_DISABLE=1
export GIT_CONFIG_GLOBAL=/dev/null GIT_AUTHOR_NAME=e2e GIT_AUTHOR_EMAIL=e2e@example.invalid
export GIT_COMMITTER_NAME=e2e GIT_COMMITTER_EMAIL=e2e@example.invalid

repo=$(cd "$(dirname "$0")/.." && pwd)
work=$(mktemp -d)
finish() {
  code=$?
  # An apply that was started to be killed, and one that waits for the test to
  # let it fail, must not outlive a run that failed before it got there.
  [ -z "${victim:-}" ] || kill -KILL -- "-$victim" 2>/dev/null || true
  [ ! -d "${TWICE:-}" ] || touch "$TWICE/fail"
  # On real AWS, what the run made is removed whatever happened: it costs money.
  if [ -n "${E2E_REAL_AWS:-}" ]; then
    "$repo/e2e/aws-clean.sh" "$names" || code=1
  fi
  [ -n "${E2E_KEEP:-}" ] || rm -rf "$work" # E2E_KEEP=1 keeps the files of a failed run
  exit "$code"
}
trap finish EXIT
export TF_PLUGIN_CACHE_DIR=${TF_PLUGIN_CACHE_DIR:-$work/plugins}
mkdir -p "$TF_PLUGIN_CACHE_DIR"
engine=${TFBRAID_ENGINE:-$(command -v terraform || command -v tofu)}
export TFBRAID_ENGINE=$engine TFBRAID_COORDINATOR=s3://$log_bucket/v1/prod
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

# cloud <service> <arguments...>: the AWS CLI, to see and to change what is
# really there. With an emulator the endpoint is an option here, too: not every
# AWS CLI reads the variable, and without it the call would go to real AWS.
cloud() {
  if [ -n "${AWS_ENDPOINT_URL:-}" ]; then
    aws --endpoint-url "$AWS_ENDPOINT_URL" "$@"
  else
    aws "$@"
  fi
}
# How many objects have a name. With nothing to list, the AWS CLI prints the
# word None for a text output.
topics_named() { cloud sns list-topics --query 'Topics[].TopicArn' --output text | tr '\t' '\n' | grep -c ":$1\$" || true; }
buckets_named() { cloud s3api list-buckets --query 'Buckets[].Name' --output text | tr '\t' '\n' | grep -cx "$1" || true; }
queues_named() { cloud sqs list-queues --queue-name-prefix "$1" --query 'QueueUrls[]' --output text | tr '\t' '\n' | grep -c "/$1\$" || true; }
# await <seconds> <what> <command...>: waits until the command succeeds. It
# asks again every second; it does not guess how long something takes.
await() {
  local limit=$1 what=$2
  shift 2
  for _ in $(seq "$limit"); do
    if "$@"; then return; fi
    sleep 1
  done
  fail "waited $limit seconds in vain for $what"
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
  region = "'$AWS_REGION'"'${emulator//use_path_style /s3_use_path_style}'
}'

step "buckets for the state and the coordinator"
mkdir "$work/bootstrap" && cd "$work/bootstrap"
cat >main.tf <<E
$provider
resource "aws_s3_bucket" "state" { bucket = "$state_bucket" }
resource "aws_s3_bucket" "log" { bucket = "$log_bucket" }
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
    bucket       = "$state_bucket"
    key          = "prod/terraform.tfstate"
    region       = "$AWS_REGION"
    use_lockfile = true$emulator
  }
}
$provider
output "timeouts" {
  value = "\${aws_sqs_queue.jobs.visibility_timeout_seconds}/\${aws_sqs_queue.mail.visibility_timeout_seconds}"
}
E
queue() { printf 'resource "aws_sqs_queue" "%s" {\n  name                       = "%s"\n  visibility_timeout_seconds = %s\n}\n' "$1" "$names$1" "$2"; }
queue jobs 30 >jobs.tf
queue mail 30 >mail.tf
queue slow 30 >slow.tf
topic() { printf 'resource "aws_sns_topic" "%s" {\n  name = "%s"\n}\n' "$1" "$names$1"; }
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
# An approval is of the digest and of the commit that was planned.
approved=$(jq -r .head_sha "$work/out")
[ "$(jq -r '.writes | length' "$work/out")" = 1 ] || fail "plan: $(cat "$work/out")"
[ "$(jq -r '.apply_command | join(" ")' "$work/out")" = "tfbraid apply -head $approved -digest $digest" ] || fail "plan: $(cat "$work/out")"

step "two pull requests apply at the same time"
"$tfbraid" apply -base main -head "$approved" -pr e2e/infra#1 -digest "$digest" -actor agent:one >"$work/a1" 2>&1 &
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

# A plan job has credentials that can read and nothing else, because planning
# runs code from the pull request. With such credentials given, show that a
# plan needs no more: it reads the state, the registry, and the key of the
# digest, and forecasts the conflict.
if [ -n "${E2E_PLAN_AWS_ACCESS_KEY_ID:-}" ]; then
  step "a plan with read-only credentials forecasts the conflict"
  expect 3 env AWS_ACCESS_KEY_ID="$E2E_PLAN_AWS_ACCESS_KEY_ID" AWS_SECRET_ACCESS_KEY="$E2E_PLAN_AWS_SECRET_ACCESS_KEY" \
    AWS_SESSION_TOKEN="${E2E_PLAN_AWS_SESSION_TOKEN:-}" \
    "$tfbraid" plan -base main -head pr-jobs-again -pr e2e/infra#3 -json
  [ "$(jq -r '.findings[0].code' "$work/out")" = WRITE_WRITE ] || fail "read-only plan: $(cat "$work/out")"
  [ -n "$(jq -r '.transaction.plan_digest // empty' "$work/out")" ] || fail "read-only plan has no digest: $(cat "$work/out")"
fi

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
victim=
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

step "reconcile finds state, configuration, and resources in agreement"
expect 0 "$tfbraid" reconcile -json
[ "$(jq -r '.reconciliation | "\(.config_differences) \(.skipped) \(.recorded)"' "$work/out")" = "0 0 true" ] ||
  fail "reconcile: $(cat "$work/out")"
# Nobody changed a resource outside tfbraid so far, so no drift is found. With
# the emulator a queue or a topic reads back with tags = {} where its creation
# left null in the state, and the engine lists that as a change of the object.
# It is none: reconcile brings the state up to date there, counts it apart, and
# reports no STATE_DRIFT for it. That is all that is asked here beyond what the
# lines above ask: STATE_DRIFT for resources that nobody changed is the fault.
drifted=$(jq -r '[(.findings // [])[] | select(.code == "STATE_DRIFT") | .addresses[]] | join(" ")' "$work/out")
[ -z "$drifted" ] || fail "reconcile reports STATE_DRIFT for resources that nobody changed outside tfbraid: $drifted"
# How many there were is for whoever reads the run: with another provider, or
# with real AWS, it may be none.
echo "NOTE: reconcile found $(jq -r .reconciliation.representation_only "$work/out") resources in the state in another form than the provider reads them, and no drift"
# The state has them as they are read now: a dry run finds none in another
# form. Whatever else it finds does not fail the run here: on a real account a
# resource can read back otherwise for a while, and the steps below start from
# what they change themselves.
"$tfbraid" reconcile -dry-run -json >"$work/out" 2>"$work/err" || true
[ "$(jq -r '.reconciliation.representation_only' "$work/out")" = 0 ] || fail "the state is still in another form after reconcile: $(cat "$work/out" "$work/err")"

step "a queue that an output reads is changed outside tfbraid; a dry run of reconcile finds it and writes nothing"
sqs() { cloud sqs "$@"; }
timeout_of() { sqs get-queue-attributes --queue-url "$1" --attribute-names VisibilityTimeout --query Attributes.VisibilityTimeout --output text; }
# outside <queue> <seconds>: someone changes the queue without tfbraid.
outside() {
  sqs set-queue-attributes --queue-url "$(attribute "aws_sqs_queue.$1" url)" --attributes "VisibilityTimeout=$2"
  # Real SQS takes up to a minute to show a changed attribute everywhere.
  [ -z "${E2E_REAL_AWS:-}" ] || sleep 60
}
differences() { jq -r '[.findings[] | .code + " " + (.addresses | join(",")) + " " + .cause.kind] | join("; ")' "$work/out"; }
jobs=$(attribute aws_sqs_queue.jobs url)
outside jobs 61
expect 4 "$tfbraid" reconcile -dry-run -json
[ "$(differences)" = "CONFIG_DRIFT aws_sqs_queue.jobs outside; STATE_DRIFT aws_sqs_queue.jobs outside" ] || fail "dry run: $(cat "$work/out")"
[ "$(attribute aws_sqs_queue.jobs visibility_timeout_seconds)" = 60 ] || fail "the dry run wrote the state"
expect 0 "$tfbraid" status -json
[ "$(jq -r '.transactions | length' "$work/out")" = 0 ] || fail "the dry run reserved: $(cat "$work/out")"

step "reconcile brings the state up to date, changes no resource, and reports what the configuration lacks"
expect 4 "$tfbraid" reconcile -json
[ "$(differences)" = "CONFIG_DRIFT aws_sqs_queue.jobs outside; STATE_DRIFT aws_sqs_queue.jobs outside" ] || fail "reconcile: $(cat "$work/out")"
[ "$(jq -r '.transaction.kind + " " + .transaction.status + " \(.reconciliation.repaired)"' "$work/out")" = "repair LANDED 1" ] ||
  fail "reconcile: $(cat "$work/out")"
[ "$(jq -r '.findings[0].next_actions | map(.action + ":" + ((.command // []) | join(" "))) | join(", ")' "$work/out")" = "repair_config:, apply_base:tfbraid reconcile -apply" ] ||
  fail "next actions: $(cat "$work/out")"
[ "$(attribute aws_sqs_queue.jobs visibility_timeout_seconds)" = 61 ] || fail "the state does not have what the queue really has"
[ "$(timeout_of "$jobs")" = 61 ] || fail "reconcile changed the queue"
# The output keeps what the configuration wants: the plan that settles it
# would change the queue. A full plan of the base branch wants exactly that
# one change.
[ "$("$engine" output -raw timeouts)" = 60/90 ] || fail "output: $("$engine" output -raw timeouts)"
"$engine" plan -out="$work/full.plan" >/dev/null
[ "$("$engine" show -json "$work/full.plan" | jq -r '[.resource_changes[] | select(.change.actions != ["no-op"]) | .address] | join(" ")')" = aws_sqs_queue.jobs ] ||
  fail "the full plan differs from what reconcile reported"

step "the configuration is changed to what is there; the output follows, and nothing differs any more"
queue jobs 61 >jobs.tf
git add -A && git commit -q -m "jobs: as the queue is"
expect 0 "$tfbraid" reconcile -json
[ "$(jq -r '"\(.findings | length) \(.reconciliation.drifted) \(.reconciliation.recorded)"' "$work/out")" = "0 0 true" ] ||
  fail "reconcile: $(cat "$work/out")"
# No transaction lands for a change of the configuration that changes no
# resource. The run settled the output that reads the queue.
[ "$("$engine" output -raw timeouts)" = 61/90 ] || fail "output: $("$engine" output -raw timeouts)"
expect 0 "$engine" plan -detailed-exitcode
expect 0 "$tfbraid" status -json
[ "$(jq -r '.transactions | length' "$work/out")" = 0 ] || fail "transactions are left: $(cat "$work/out")"

step "another queue is changed outside; reconcile -apply repairs the state and puts the queue back"
mail=$(attribute aws_sqs_queue.mail url)
outside mail 91
expect 0 "$tfbraid" reconcile -apply -auto-approve -actor agent:e2e -json
[ "$(differences)" = "CONFIG_DRIFT aws_sqs_queue.mail outside; STATE_DRIFT aws_sqs_queue.mail outside" ] || fail "reconcile -apply: $(cat "$work/out")"
[ "$(jq -r '.findings | map(.blocking) | any' "$work/out")" = false ] || fail "a difference is left: $(cat "$work/out")"
[ "$(jq -r '.transaction.kind + " " + .transaction.status + " " + (.writes | map(.address + " " + .action) | join(", "))' "$work/out")" = "repair LANDED aws_sqs_queue.mail update" ] ||
  fail "reconcile -apply: $(cat "$work/out")"
# Two transactions: one read the queue again, and one applied the base branch.
[ "$(jq -r '.reconciliation | "\(.repaired) \(.config_differences) \(.applied) \(.state_repair_tx != null)"' "$work/out")" = "1 1 1 true" ] ||
  fail "reconcile -apply: $(cat "$work/out")"
[ "$(jq -r '.reconciliation.state_repair_tx == .transaction.id' "$work/out")" = false ] || fail "one transaction did both: $(cat "$work/out")"
[ "$(timeout_of "$mail")" = 90 ] || fail "the queue is not as the configuration wants it"
[ "$(attribute aws_sqs_queue.mail visibility_timeout_seconds)" = 90 ] || fail "mail is not in the state"
[ "$("$engine" output -raw timeouts)" = 61/90 ] || fail "output: $("$engine" output -raw timeouts)"
expect 0 "$engine" plan -detailed-exitcode
expect 0 "$tfbraid" status -json
[ "$(jq -r '.transactions | length' "$work/out")" = 0 ] || fail "transactions are left: $(cat "$work/out")"

step "without an approval, reconcile -apply plans the repair and applies nothing"
dead=$(attribute aws_sqs_queue.dead url)
outside dead 31
expect 3 "$tfbraid" reconcile -apply -json
[ "$(jq -r '.result + " " + .transaction.kind + " " + .transaction.status + " " + (.writes | map(.address + " " + .action) | join(", "))' "$work/out")" = "blocked repair PLANNED aws_sqs_queue.dead update" ] ||
  fail "reconcile -apply without approval: $(cat "$work/out")"
digest=$(jq -r .transaction.plan_digest "$work/out")
[ "$(jq -r '.findings[0].next_actions[1].command | join(" ")' "$work/out")" = "tfbraid reconcile -apply -digest $digest" ] ||
  fail "next action: $(cat "$work/out")"
# The state is up to date all the same: that changes no resource.
[ "$(attribute aws_sqs_queue.dead visibility_timeout_seconds)" = 31 ] || fail "the state does not have what the queue really has"
[ "$(timeout_of "$dead")" = 31 ] || fail "the repair was applied without an approval"
expect 0 "$tfbraid" status -json
[ "$(jq -r '.transactions | length' "$work/out")" = 0 ] || fail "the planned repair reserved: $(cat "$work/out")"

step "the approved repair is applied; state, configuration, and resources agree again"
expect 0 "$tfbraid" reconcile -apply -digest "$digest" -actor agent:e2e -json
[ "$(jq -r '.transaction.kind + " " + .transaction.status + " " + .transaction.plan_digest + " \(.reconciliation.applied)"' "$work/out")" = "repair LANDED $digest 1" ] ||
  fail "reconcile -apply -digest: $(cat "$work/out")"
[ "$(timeout_of "$dead")" = 30 ] || fail "the queue is not as the configuration wants it"
expect 0 "$engine" plan -detailed-exitcode
expect 0 "$tfbraid" reconcile -json
[ "$(jq -r '"\(.findings | length) \(.reconciliation.drifted) \(.reconciliation.config_differences) \(.reconciliation.recorded)"' "$work/out")" = "0 0 0 true" ] ||
  fail "reconcile: $(cat "$work/out")"
expect 0 "$tfbraid" status -json
[ "$(jq -r '.transactions | length' "$work/out")" = 0 ] || fail "transactions are left: $(cat "$work/out")"

# Two changes to one real object under different addresses (DESIGN.md 13.5),
# with the built-in rules for AWS. Against the emulator only: the roles of the
# trial on real AWS cannot make security groups.
if [ -z "${E2E_REAL_AWS:-}" ]; then
  step "two pull requests add rules to one security group at the same time"
  printf 'resource "aws_security_group" "web" {\n  name = "%sweb"\n}\n' "$names" >web.tf
  git add -A && git commit -q -m "a security group"
  "$engine" apply -auto-approve >/dev/null
  rule() { printf 'resource "aws_vpc_security_group_ingress_rule" "%s" {\n  security_group_id = aws_security_group.web.id\n  cidr_ipv4         = "10.0.0.0/8"\n  ip_protocol       = "tcp"\n  from_port         = %s\n  to_port           = %s\n}\n' "$1" "$2" "$2"; }
  branch pr-http eval 'rule http 80 >http.tf'
  branch pr-https eval 'rule https 443 >https.tf'
  branch pr-group eval 'printf "resource \"aws_security_group\" \"web\" {\n  name = \"%sweb\"\n  tags = { owner = \"e2e\" }\n}\n" "$names" >web.tf'
  group="real:aws/aws_security_group/$(attribute aws_security_group.web id)"
  expect 0 "$tfbraid" plan -base main -head pr-http -pr e2e/infra#5 -json
  [ "$(jq -r --arg k "$group" '[.footprint[] | select(.key == $k) | .mode] | join(" ")' "$work/out")" = c ] ||
    fail "the rule does not claim its group: $(cat "$work/out")"
  "$tfbraid" apply -base main -head pr-http -pr e2e/infra#5 -auto-approve >"$work/a1" 2>&1 &
  first=$!
  "$tfbraid" apply -base main -head pr-https -pr e2e/infra#6 -auto-approve >"$work/a2" 2>&1 &
  second=$!
  wait "$first" || { cat "$work/a1"; fail "apply of pr-http"; }
  wait "$second" || { cat "$work/a2"; fail "apply of pr-https"; }

  step "a change of the group itself waits for both"
  expect 3 "$tfbraid" apply -base main -head pr-group -pr e2e/infra#7 -auto-approve -json
  [ "$(jq -r --arg k "$group" '[.findings[] | select(.code == "REAL_RESOURCE") | .keys[] | select(.key == $k)] | length > 0' "$work/out")" = true ] ||
    fail "blocked: $(cat "$work/out")"
  git merge -q --no-edit pr-http && git merge -q --no-edit pr-https
  expect 0 "$tfbraid" land -pr e2e/infra#5
  expect 0 "$tfbraid" land -pr e2e/infra#6
  expect 0 "$tfbraid" apply -base main -head pr-group -pr e2e/infra#7 -auto-approve
  git merge -q --no-edit pr-group
  expect 0 "$tfbraid" land -pr e2e/infra#7
  expect 0 "$engine" plan -detailed-exitcode
fi

# The rest adds about two thirds to the time of a run, so it runs only when
# E2E_FULL is set, as the job e2e of verify.yml and the trial on real AWS set
# it. It is what v0.2.1 to v0.2.3 fixed, with a real provider: instance keys
# that need escaping, two applies of one pull request, a crash in the middle
# of creations, a pull request that was merged before it was applied, and a
# clone that was not fetched.
if [ -z "${E2E_FULL:-}" ]; then
  printf '\nAll end-to-end checks passed, without those that E2E_FULL=1 adds.\n'
  exit 0
fi

step "instance keys with \${ and %{ in them: every instance is created and is in the state"
# The keys come from a file, so the configuration needs no escaping, and the
# engine gets them as they are.
keys() {
  cat <<'E'
{"plain": "key-plain", "dollar${brace}": "key-dollar", "percent%{brace}": "key-percent"}
E
}
keyed() { printf 'resource "aws_sns_topic" "keyed" {\n  for_each = jsondecode(file("${path.module}/keys.json"))\n  name     = "%s${each.value}"\n}\n' "$names"; }
branch pr-keys eval 'keys >keys.json; keyed >keyed.tf'
expect 0 "$tfbraid" apply -base main -head pr-keys -pr e2e/infra#8 -auto-approve -json
[ "$(jq -r '[.writes[] | .action] | join(" ")' "$work/out")" = "create create create" ] || fail "writes: $(cat "$work/out")"
# The state has an instance for every key of the file, under that key, and
# tfbraid names each as the engine does.
keys_in_state() { "$engine" state pull | jq -c '[.resources[] | select(.type == "aws_sns_topic" and .name == "keyed") | .instances[].index_key] | sort'; }
[ "$(keys_in_state)" = "$(keys | jq -c keys)" ] || fail "the state has not every instance: $(keys_in_state)"
[ "$(jq -c '[.writes[].address] | sort' "$work/out")" = "$("$engine" show -json | jq -c '[.values.root_module.resources[] | select(.type == "aws_sns_topic" and .name == "keyed") | .address] | sort')" ] ||
  fail "the report names the instances in another way than the engine: $(cat "$work/out")"
for name in key-plain key-dollar key-percent; do
  [ "$(topics_named "$names$name")" = 1 ] || fail "topic $name: there are $(topics_named "$names$name")"
done
git merge -q --no-edit pr-keys
expect 0 "$tfbraid" land -pr e2e/infra#8
expect 0 "$engine" plan -detailed-exitcode

step "two applies of one pull request at once: the second waits, plans again, and creates nothing a second time"
# The first apply creates the topic and then fails, at a moment that the test
# chooses: its provisioner waits for a file. The second apply plans while the
# first is applying, so its plan creates the topic, too. It waits, and goes on
# under the transaction of the first when that has failed.
export TWICE=$work/twice
mkdir "$TWICE"
twice() {
  topic once
  cat <<'E'
resource "terraform_data" "fails" {
  depends_on = [aws_sns_topic.once]
  provisioner "local-exec" {
    command = "test -e \"$TWICE/pass\" && exit 0; touch \"$TWICE/reached\"; while [ -d \"$TWICE\" ] && [ ! -e \"$TWICE/fail\" ]; do sleep 1; done; exit 3"
  }
}
E
}
branch pr-twice eval 'twice >twice.tf'
"$tfbraid" apply -base main -head pr-twice -pr e2e/infra#9 -auto-approve -json >"$work/a1" 2>"$work/a1.err" &
first=$!
await 300 "the first apply to create the topic and reach the step that fails" test -e "$TWICE/reached"
[ -z "$(attribute aws_sns_topic.once arn)" ] || fail "the first apply wrote the state before it ended"
"$tfbraid" apply -base main -head pr-twice -pr e2e/infra#9 -auto-approve -wait 10m -json >"$work/a2" 2>"$work/a2.err" &
second=$!
waiting() { "$tfbraid" status -json 2>/dev/null | jq -e '[.transactions[] | select(.status == "WAITING")] | length == 1' >/dev/null; }
await 300 "the second apply to wait for the first" waiting
touch "$TWICE/fail"
code=0
wait "$first" || code=$?
[ "$code" = 4 ] || { cat "$work/a1" "$work/a1.err"; fail "the first apply ended with $code, want 4"; }
[ "$(jq -r '.transaction.status + " " + .findings[0].code' "$work/a1")" = "PARTIAL PARTIAL_APPLY" ] || fail "the first apply: $(cat "$work/a1")"
tx=$(jq -r .transaction.id "$work/a1")
once=$(attribute aws_sns_topic.once arn)
[ -n "$once" ] || fail "what the first apply created is not in the state"
code=0
wait "$second" || code=$?
[ "$code" = 4 ] || { cat "$work/a2" "$work/a2.err"; fail "the second apply ended with $code, want 4"; }
[ "$(jq -r '.transaction.id + " " + .transaction.status' "$work/a2")" = "$tx PARTIAL" ] || fail "the second apply did not go on with the transaction of the first: $(cat "$work/a2")"
# Its plan from before would have created the topic again. What failed is
# marked in the state, and is replaced.
[ "$(jq -r '[.writes[] | .address + " " + .action] | join(", ")' "$work/a2")" = "terraform_data.fails replace" ] ||
  fail "writes of the second apply: $(cat "$work/a2")"
# Nobody changed the topic outside tfbraid. With the emulator it reads back
# with tags = {} where its creation left null in the state: the apply plans
# from what it read and does not report that as a change from outside. The
# fault is DRIFT_IN_RANGE that names what the first apply created, and only
# that fails the run: what else the apply notes is not asked here.
drifted=$(jq -r '[(.findings // [])[] | select(.code == "DRIFT_IN_RANGE") | .addresses[] | select(. == "aws_sns_topic.once")] | join(" ")' "$work/a2")
[ -z "$drifted" ] || fail "the second apply reports DRIFT_IN_RANGE, changed outside tfbraid, for what the first apply created: $drifted"
sed -n 's/^tfbraid: \([0-9]* resources were read again and are as they were\).*/NOTE: the second apply: \1/p' "$work/a2.err"
touch "$TWICE/pass"
expect 0 "$tfbraid" apply -base main -head pr-twice -pr e2e/infra#9 -auto-approve -json
[ "$(jq -r '.transaction.id + " " + ([.writes[] | .address + " " + .action] | join(", "))' "$work/out")" = "$tx terraform_data.fails replace" ] ||
  fail "the retry: $(cat "$work/out")"
[ "$(attribute aws_sns_topic.once arn)" = "$once" ] || fail "once was created again"
[ "$(topics_named "${names}once")" = 1 ] || fail "there are $(topics_named "${names}once") topics named once"
git merge -q --no-edit pr-twice
expect 0 "$tfbraid" land -pr e2e/infra#9
expect 0 "$engine" plan -detailed-exitcode

step "the process is killed while it creates: objects exist of which no record has the end"
# held <name>: a provisioner for a resource. It runs when the provider has
# created the object and before the engine reports the end of the creation. A
# process that is killed there leaves what a job leaves that dies between the
# answer of AWS and its record: an object that exists, and a creation that has
# begun and has no end. The second time it lets the creation pass.
export HOLD=$work/hold
mkdir "$HOLD"
held() { printf '  provisioner "local-exec" {\n    command = "test -e \\"$HOLD/%s\\" && exit 0; touch \\"$HOLD/%s\\"; sleep 600"\n  }\n' "$1" "$1"; }
# The rule of a bucket has a natural key and an import ID, so recover can look
# for it. The rule of a topic has no import ID, and a VPC has no name that AWS
# keeps unique: a second create makes a second one. Those two are left to a
# person. The bucket "later" comes after the topic and is never begun. The VPC
# is for the emulator only: the roles of the trial on real AWS cannot make one.
bucket_names=${names:-tfbraid-e2e-}
holds="found unsure" in_doubt="aws_sns_topic.unsure" creations="aws_s3_bucket.found aws_s3_bucket.later aws_sns_topic.unsure"
if [ -z "${E2E_REAL_AWS:-}" ]; then
  holds="$holds lost" in_doubt="$in_doubt aws_vpc.lost" creations="$creations aws_vpc.lost"
fi
doubt() {
  printf 'resource "aws_s3_bucket" "found" {\n  bucket = "%sfound"\n%s\n}\n' "$bucket_names" "$(held found)"
  printf 'resource "aws_sns_topic" "unsure" {\n  name = "%sunsure"\n%s\n}\n' "$names" "$(held unsure)"
  printf 'resource "aws_s3_bucket" "later" {\n  bucket     = "%slater"\n  depends_on = [aws_sns_topic.unsure]\n}\n' "$bucket_names"
  [ -n "${E2E_REAL_AWS:-}" ] || printf 'resource "aws_vpc" "lost" {\n  cidr_block = "10.99.0.0/16"\n  tags       = { Name = "%slost" }\n%s\n}\n' "$names" "$(held lost)"
}
vpcs_named() { cloud ec2 describe-vpcs --filters "Name=tag:Name,Values=$1" --query 'length(Vpcs)' --output text; }
branch pr-doubt eval 'doubt >doubt.tf'
setsid "$tfbraid" apply -base main -head pr-doubt -pr e2e/infra#10 -auto-approve -lease 5s >"$work/crash" 2>&1 &
victim=$!
all_held() {
  kill -0 "$victim" 2>/dev/null || { cat "$work/crash"; fail "the apply ended before it could be killed"; }
  for name in $holds; do [ -e "$HOLD/$name" ] || return 1; done
}
await 300 "the apply to create its objects" all_held
kill -KILL -- "-$victim"
wait "$victim" 2>/dev/null || true
victim=
expect 0 "$tfbraid" status -json
tx=$(jq -r '.transactions[0].id' "$work/out")
[ "$(jq -r '.transactions[0].status' "$work/out")" = APPLYING ] || fail "status: $(cat "$work/out")"
# What is really there, and what the state knows of it.
[ "$(buckets_named "${bucket_names}found") $(buckets_named "${bucket_names}later") $(topics_named "${names}unsure")" = "1 0 1" ] ||
  fail "after the kill there are $(buckets_named "${bucket_names}found") buckets found, $(buckets_named "${bucket_names}later") later, $(topics_named "${names}unsure") topics unsure"
[ -n "${E2E_REAL_AWS:-}" ] || [ "$(vpcs_named "${names}lost")" = 1 ] || fail "after the kill there are $(vpcs_named "${names}lost") VPCs"
[ -z "$(attribute aws_s3_bucket.found id)$(attribute aws_sns_topic.unsure arn)$(attribute aws_vpc.lost id)" ] || fail "the dead apply reached the state"

step "recover -show lists, from the log alone, every creation that may have left an object"
quarantined() { "$tfbraid" status -json 2>/dev/null | jq -e '.transactions[0].status == "QUARANTINED"' >/dev/null; }
await 60 "the lease of the dead apply to run out" quarantined
expect 4 "$tfbraid" recover -show "$tx" -json
[ "$(jq -r '.findings[0].code + " " + (.findings[0].addresses | sort | join(" "))' "$work/out")" = "IN_DOUBT $creations" ] || fail "recover -show: $(cat "$work/out")"
[ "$(jq -r '.findings[0].next_actions | map(.action + ":" + (.command | join(" "))) | join(", ")' "$work/out")" = "recover:tfbraid recover $tx" ] ||
  fail "next action: $(cat "$work/out")"
[ -z "$(attribute aws_s3_bucket.found id)" ] || fail "recover -show wrote the state"

step "recover finds the bucket by its name and that the other was never made; what has no such rule is left to a person"
expect 4 "$tfbraid" recover "$tx" -json
[ "$(jq -r '.transaction.status + " " + ([.findings[] | .code] | join(" ")) + " " + (.findings[0].addresses | sort | join(" "))' "$work/out")" = "QUARANTINED IN_DOUBT $in_doubt" ] ||
  fail "recover: $(cat "$work/out")"
[ "$(jq -r '.findings[0].next_actions | map(.action + ":" + (.command | join(" "))) | join(", ")' "$work/out")" = "ask_human:tfbraid recover -release $tx" ] ||
  fail "next action: $(cat "$work/out")"
[ "$(attribute aws_s3_bucket.found id)" = "${bucket_names}found" ] || fail "the bucket that exists was not imported: $(cat "$work/out")"
[ -z "$(attribute aws_s3_bucket.later id)$(attribute aws_sns_topic.unsure arn)$(attribute aws_vpc.lost id)" ] || fail "recover put into the state what it did not find: $(cat "$work/out")"
# Recover changed no resource, and while the transaction is in doubt nobody
# creates anything of it: an apply is refused.
expect 3 "$tfbraid" apply -base main -head pr-doubt -pr e2e/infra#10 -auto-approve
[ "$(buckets_named "${bucket_names}found") $(buckets_named "${bucket_names}later") $(topics_named "${names}unsure")" = "1 0 1" ] || fail "something was created or deleted meanwhile"

step "a person imports the topic; recover takes it off the list"
arn=$(cloud sns list-topics --query 'Topics[].TopicArn' --output text | tr '\t' '\n' | grep ":${names}unsure\$")
git checkout -q pr-doubt # an import needs the configuration of the change
expect 0 "$engine" import aws_sns_topic.unsure "$arn"
git checkout -q main
if [ -n "${E2E_REAL_AWS:-}" ]; then
  # Nothing is in doubt any more, and the bucket that was never begun is left.
  expect 4 "$tfbraid" recover "$tx" -json
  [ "$(jq -r '.transaction.status + " " + ([.findings[] | .code + " " + (.addresses | join(" "))] | join(", "))' "$work/out")" = "PARTIAL PARTIAL_APPLY aws_s3_bucket.later" ] ||
    fail "recover after the import: $(cat "$work/out")"
  [ "$(jq -r '.findings[0].next_actions | map(.action + ":" + (.command | join(" "))) | join(", ")' "$work/out")" = "retry:tfbraid apply -tx $tx" ] ||
    fail "next action: $(cat "$work/out")"
  left="aws_s3_bucket.later create"
else
  expect 4 "$tfbraid" recover "$tx" -json
  [ "$(jq -r '.transaction.status + " " + ([.findings[] | .code + " " + (.addresses | join(" "))] | join(", "))' "$work/out")" = "QUARANTINED IN_DOUBT aws_vpc.lost" ] ||
    fail "recover after the import: $(cat "$work/out")"
  step "the person finds the VPC, deletes it, and releases the transaction"
  vpc=$(cloud ec2 describe-vpcs --filters "Name=tag:Name,Values=${names}lost" --query 'Vpcs[].VpcId' --output text)
  cloud ec2 delete-vpc --vpc-id "$vpc"
  expect 0 "$tfbraid" recover -release "$tx"
  left="aws_s3_bucket.later create, aws_vpc.lost create"
fi

step "the change is applied again: it creates what is missing and nothing a second time"
expect 0 "$tfbraid" apply -base main -head pr-doubt -pr e2e/infra#10 -auto-approve -json
[ "$(jq -r '[.writes[] | .address + " " + .action] | sort | join(", ")' "$work/out")" = "$left" ] || fail "writes of the second apply: $(cat "$work/out")"
[ "$(buckets_named "${bucket_names}found") $(buckets_named "${bucket_names}later") $(topics_named "${names}unsure")" = "1 1 1" ] ||
  fail "at the end there are $(buckets_named "${bucket_names}found") buckets found, $(buckets_named "${bucket_names}later") later, $(topics_named "${names}unsure") topics unsure"
[ "$(attribute aws_sns_topic.unsure arn)" = "$arn" ] || fail "the topic in the state is not the one that was imported"
[ -n "${E2E_REAL_AWS:-}" ] || [ "$(vpcs_named "${names}lost")" = 1 ] || fail "at the end there are $(vpcs_named "${names}lost") VPCs"
git merge -q --no-edit pr-doubt
expect 0 "$tfbraid" land -pr e2e/infra#10
expect 0 "$engine" plan -detailed-exitcode
expect 0 "$tfbraid" status -json
[ "$(jq -r '.transactions | length' "$work/out")" = 0 ] || fail "transactions are left: $(cat "$work/out")"

step "a pull request is merged before it was applied: apply says so and names the resource"
slow=$(attribute aws_sqs_queue.slow url)
before=$(timeout_of "$slow")
branch pr-unapplied eval 'queue slow 80 >slow.tf'
git merge -q --no-edit pr-unapplied
expect 3 "$tfbraid" apply -base main -head pr-unapplied -pr e2e/infra#11 -auto-approve -json
[ "$(jq -r '.result + " " + ([.findings[] | .code + " " + (.addresses | join(" "))] | join(", "))' "$work/out")" = "blocked MERGED_NOT_APPLIED aws_sqs_queue.slow" ] ||
  fail "apply of what is merged: $(cat "$work/out")"
[ "$(jq -r '.findings[0].next_actions | map(.action + ":" + (.command | join(" "))) | join(", ")' "$work/out")" = "apply_base:tfbraid reconcile -apply" ] ||
  fail "next action: $(cat "$work/out")"
[ "$(attribute aws_sqs_queue.slow visibility_timeout_seconds) $(timeout_of "$slow")" = "$before $before" ] || fail "the refused apply changed something"
expect 0 "$tfbraid" status -json
[ "$(jq -r '.transactions | length' "$work/out")" = 0 ] || fail "the refused apply reserved: $(cat "$work/out")"
# A plan says the same as a note, and is not blocked.
expect 0 "$tfbraid" plan -base main -head pr-unapplied -pr e2e/infra#11 -json
[ "$(jq -r '.result + " " + ([.findings[] | .code + " \(.blocking) " + (.addresses | join(" "))] | join(", "))' "$work/out")" = "ok MERGED_NOT_APPLIED false aws_sqs_queue.slow" ] ||
  fail "plan of what is merged: $(cat "$work/out")"

step "reconcile -apply applies the base branch; the same apply then has nothing left to do"
expect 0 "$tfbraid" reconcile -apply -auto-approve -actor agent:e2e -json
[ "$(jq -r '.transaction.status + " " + (.writes | map(.address + " " + .action) | join(", "))' "$work/out")" = "LANDED aws_sqs_queue.slow update" ] ||
  fail "reconcile -apply: $(cat "$work/out")"
[ "$(attribute aws_sqs_queue.slow visibility_timeout_seconds) $(timeout_of "$slow")" = "80 80" ] || fail "the base branch was not applied"
expect 0 "$tfbraid" apply -base main -head pr-unapplied -pr e2e/infra#11 -auto-approve -json
[ "$(jq -r '.result + " \(.findings | length) \(.writes | length)"' "$work/out")" = "ok 0 0" ] || fail "the same apply afterwards: $(cat "$work/out")"
expect 0 "$engine" plan -detailed-exitcode
expect 0 "$tfbraid" status -json
[ "$(jq -r '.transactions | length' "$work/out")" = 0 ] || fail "transactions are left: $(cat "$work/out")"

step "a second clone that was not fetched since another change landed: its plan and its apply are refused"
git init -q --bare -b main "$work/origin.git"
git remote add origin "$work/origin.git"
git push -q origin main
git clone -q "$work/origin.git" "$work/other"
(cd "$work/other" && "$engine" init >/dev/null)
# One pull request changes the queue jobs in the first clone: applied, merged,
# pushed, landed.
jobs=$(attribute aws_sqs_queue.jobs url)
branch pr-ahead eval 'queue jobs 62 >jobs.tf'
expect 0 "$tfbraid" apply -base main -head pr-ahead -pr e2e/infra#12 -auto-approve
git merge -q --no-edit pr-ahead
git push -q origin main
expect 0 "$tfbraid" land -pr e2e/infra#12
# Another one, in the other clone, reads what the first changed: a queue with
# the timeout of jobs. On its base, jobs still has the old timeout, and a plan
# from there would put it back.
cd "$work/other"
git checkout -q -b pr-behind origin/main
printf 'resource "aws_sqs_queue" "echo" {\n  name                       = "%secho"\n  visibility_timeout_seconds = aws_sqs_queue.jobs.visibility_timeout_seconds\n}\n' "$names" >echo.tf
git add -A && git commit -q -m change
refused() { # <command>: how a plan and an apply on such a base end
  [ "$(jq -r '.result + " " + ([.findings[] | .code + " " + (.conflicts_with | map(.pr_ref) | join(" "))] | join(", "))' "$work/out")" = "blocked STALE_BASE e2e/infra#12" ] ||
    fail "$1 on a base that is behind: $(cat "$work/out")"
  [ "$(jq -r '.findings[0].next_actions | map(.action + ":" + (.command | join(" "))) | join(", ")' "$work/out")" = "fetch:git fetch origin +refs/heads/main:refs/remotes/origin/main" ] ||
    fail "next action of $1: $(cat "$work/out")"
}
expect 3 "$tfbraid" plan -base origin/main -head pr-behind -pr e2e/infra#13 -json
refused plan
expect 3 "$tfbraid" apply -base origin/main -head pr-behind -pr e2e/infra#13 -auto-approve -json
refused apply
[ "$(attribute aws_sqs_queue.jobs visibility_timeout_seconds) $(timeout_of "$jobs")" = "62 62" ] || fail "the change that had landed was undone"
[ -z "$(attribute aws_sqs_queue.echo url)" ] || fail "the refused apply reached the state"
[ "$(queues_named "${names}echo")" = 0 ] || fail "the refused apply created the queue"
expect 0 "$tfbraid" status -json
[ "$(jq -r '.transactions | length' "$work/out")" = 0 ] || fail "the refused apply reserved: $(cat "$work/out")"

step "after the fetch that the report names, the apply goes through, and the state has both changes"
git fetch -q origin +refs/heads/main:refs/remotes/origin/main
expect 0 "$tfbraid" apply -base origin/main -head pr-behind -pr e2e/infra#13 -auto-approve -json
[ "$(jq -r '[.writes[] | .address + " " + .action] | join(", ")' "$work/out")" = "aws_sqs_queue.echo create" ] || fail "writes: $(cat "$work/out")"
echoed=$(attribute aws_sqs_queue.echo url)
[ "$(attribute aws_sqs_queue.jobs visibility_timeout_seconds) $(attribute aws_sqs_queue.echo visibility_timeout_seconds)" = "62 62" ] ||
  fail "the state has not both changes"
[ "$(timeout_of "$jobs") $(timeout_of "$echoed")" = "62 62" ] || fail "the queues are not as both changes want them"
git checkout -q main
git merge -q --ff-only origin/main
git merge -q --no-edit pr-behind
git push -q origin main
expect 0 "$tfbraid" land -pr e2e/infra#13
expect 0 "$engine" plan -detailed-exitcode
# The first clone follows, and finds nothing to do.
cd "$work/infra"
git pull -q --ff-only origin main
expect 0 "$engine" plan -detailed-exitcode
expect 0 "$tfbraid" status -json
[ "$(jq -r '.transactions | length' "$work/out")" = 0 ] || fail "transactions are left: $(cat "$work/out")"

printf '\nAll end-to-end checks passed.\n'
