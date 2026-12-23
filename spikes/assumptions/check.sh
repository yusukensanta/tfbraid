#!/usr/bin/env bash
# Checks the Terraform/OpenTofu behaviours that DESIGN.md relies on.
# Uses only the built-in terraform_data resource: no provider download, no cloud.
#
#   spikes/assumptions/check.sh /path/to/terraform   (or tofu)
#
# Needs bash and jq. Exits non-zero if any assumption does not hold.
set -uo pipefail
TF=$(command -v "${1:-terraform}") || { echo "binary not found: ${1:-terraform}" >&2; exit 2; }
TF=$(realpath "$TF")
W=$(mktemp -d); trap 'rm -rf "$W"' EXIT
export CHECKPOINT_DISABLE=1 TF_IN_AUTOMATION=1 TF_INPUT=0 NO_COLOR=1
fail=0
check() { # id, description, expected, actual
  if [ "$3" = "$4" ]; then echo "ok   $1 $2"; else echo "FAIL $1 $2"; echo "       want: $3"; echo "       got:  $4"; fail=1; fi
}
quiet() { "$@" >"$W/log" 2>&1 || { echo "command failed: $*" >&2; cat "$W/log" >&2; exit 2; }; }
backend() { printf 'terraform {\n  backend "local" { path = "%s" }\n}\n' "$1"; }
cfg() { # a b d e
  cat <<E
resource "terraform_data" "a" { input = "$1" }
resource "terraform_data" "b" { input = "$2" }
resource "terraform_data" "c" {
  input = terraform_data.a.output == "a1" && terraform_data.b.output == "b1" ? "BOTH" : "ok"
}
resource "terraform_data" "d" { input = "$3" }
resource "terraform_data" "e" { input = "$4" }
output "both" { value = "\${terraform_data.d.output}+\${terraform_data.e.output}" }
E
}
# changed <plan args>: sorted "address:action" list of the plan in the current directory
changed() {
  quiet "$TF" plan -out=p "$@"
  "$TF" show -json p | jq -r '[.resource_changes[]? | select(.change.actions != ["no-op"])
    | "\(.address):\(.change.actions | join("/"))"] | sort | join(" ")' | sed 's/terraform_data\.//g'
}
# Feed tx with process substitution, not a pipe: it must change the caller's directory.
tx() { # dir: transaction workspace = config on stdin + private copy of the shared state
  mkdir -p "$W/$1"; cat >"$W/$1/main.tf"; backend tx.tfstate >"$W/$1/tfbraid_override.tf"
  cp "$W/shared.tfstate" "$W/$1/tx.tfstate"; cd "$W/$1" || exit 2; quiet "$TF" init
}
merge() { # base theirs ours name...: replace the named root resources in theirs with ours
  local base=$1 theirs=$2 ours=$3; shift 3
  jq -n --slurpfile b "$base" --slurpfile t "$theirs" --slurpfile o "$ours" --args '
    $ARGS.positional as $w | def pick(s): [s.resources[] | select(.name as $n | $w | index($n))];
    if pick($b[0]) != pick($t[0]) then error("conflict") else
    $t[0] | .serial += 1
      | .resources = ([.resources[] | select(.name as $n | $w | index($n) | not)] + pick($o[0])) end' "$@"
}

mkdir "$W/main"; cd "$W/main" || exit 2
{ backend "$W/shared.tfstate"; cfg a0 b0 d0 e0; } >main.tf
quiet "$TF" init; quiet "$TF" apply -auto-approve
echo "# $("$TF" version | head -1)"

# --- scoping -----------------------------------------------------------------
tx foreign < <(cfg a0 b0 d1 e0 | grep -v -e '"e"' -e 'output "both"')
check A1a "full plan from a branch lacking another PR's resource deletes it" "d:update e:delete" "$(changed)"
check A1b "-target leaves that resource alone" "d:update" "$(changed -target=terraform_data.d)"
tx scope < <(cfg a1 b1 d0 e0)
check A2a "-target does not include downstream dependents" "a:update" "$(changed -target=terraform_data.a)"
check A2b "-target pulls in changed upstream dependencies" "a:update b:update c:update" "$(changed -target=terraform_data.c)"

# --- differential plan ---------------------------------------------------------
tx base < <(cfg a0 b0 d1 e0); base=$(changed -refresh=false)
tx head < <(cfg a0 b0 d1 e1); head=$(changed -refresh=false)
check A3 "plan(head) minus plan(base) isolates the PR's own change" "e:update" \
  "$(comm -13 <(tr ' ' '\n' <<<"$base") <(tr ' ' '\n' <<<"$head") | xargs)"
{ cfg a0 b0 d0 e0; echo 'resource "terraform_data" "f" { input = file("${path.module}/f.txt") }'; } >"$W/f.tf"
mkdir "$W/file"; echo v1 >"$W/file/f.txt"; tx file <"$W/f.tf"; quiet "$TF" apply -auto-approve; echo v2 >f.txt
check A4 "a change in a non-tf file read by file() shows up in the plan" "f:update" "$(changed -refresh=false)"

# --- write skew ------------------------------------------------------------------
tx skew < <(cfg a1 b0 d0 e0); quiet "$TF" apply -auto-approve -target=terraform_data.a
cfg a1 b1 d0 e0 >main.tf; quiet "$TF" apply -auto-approve -target=terraform_data.b
check A5 "disjoint write sets can still leave a reader (c) unconverged" "c:update" "$(changed -refresh=false)"

# --- parallel apply, merge, compare-and-swap push -----------------------------------
cp "$W/shared.tfstate" "$W/snap.json"
tx tD < <(cfg a0 b0 d1 e0); quiet "$TF" plan -out=p -target=terraform_data.d; quiet "$TF" apply p
tx tE < <(cfg a0 b0 d0 e1); quiet "$TF" plan -out=p -target=terraform_data.e; quiet "$TF" apply p
cd "$W/main" || exit 2
merge "$W/snap.json" "$W/snap.json" "$W/tD/tx.tfstate" d >"$W/mD.json"
merge "$W/snap.json" "$W/snap.json" "$W/tE/tx.tfstate" e >"$W/mE.json"
"$TF" state push "$W/mD.json" >/dev/null 2>&1; check A6a "first state push from a snapshot succeeds" 0 $?
"$TF" state push "$W/mE.json" >/dev/null 2>&1; check A6b "second push from the same snapshot is refused" 1 $?
"$TF" state pull >"$W/theirs.json"
jq --argjson s "$(jq .serial "$W/theirs.json")" '.serial = $s' "$W/mE.json" >"$W/eq.json"
"$TF" state push "$W/eq.json" >/dev/null 2>&1; check A6c "equal serial with different content is refused" 1 $?
merge "$W/snap.json" "$W/theirs.json" "$W/tE/tx.tfstate" e >"$W/mE.json"
"$TF" state push "$W/mE.json" >/dev/null 2>&1; check A6d "push succeeds after re-merging" 0 $?
{ backend "$W/shared.tfstate"; cfg a0 b0 d1 e1; } >main.tf
check A7 "merged state matches the merged config (full refresh plan)" "" "$(changed)"

# --- outputs ---------------------------------------------------------------------------
both() { "$TF" state pull | jq -r .outputs.both.value; }
check A8a "an output that aggregates both transactions is stale after the merge" no "$([ "$(both)" = d1+e1 ] && echo yes || echo no)"
check A8b "settle plan (-refresh=false, output deps targeted) changes no resource" "" \
  "$(changed -refresh=false -target=terraform_data.d -target=terraform_data.e)"
quiet "$TF" apply p; check A8c "settle apply corrects the output" d1+e1 "$(both)"

# --- moved blocks --------------------------------------------------------------------------
tx moved < <({ cfg a0 b0 d1 e1 | sed 's/"terraform_data" "a"/"terraform_data" "a2"/; s/terraform_data\.a\./terraform_data.a2./'
  printf 'moved {\n  from = terraform_data.a\n  to   = terraform_data.a2\n}\n'; })
"$TF" plan -target=terraform_data.d >"$W/log" 2>&1
check A9 "a pending moved block makes unrelated targeted plans fail" 1 "$(grep -c 'Moved resource instances excluded by targeting' "$W/log")"

# --- configuration symbols --------------------------------------------------------------------
sym() { # local value, extra line
  printf 'locals { l = "%s" }\nresource "terraform_data" "g" { input = local.l }\n%s\n' "$1" "${2:-}"
}
new='resource "terraform_data" "n" { input = local.l }'
tx sym < <(sym v0); quiet "$TF" apply -auto-approve
sym v0 "$new" >main.tf; check A10a "PR 1 (new reader of local.l) writes only n" "n:create" "$(changed -refresh=false)"
quiet "$TF" apply -auto-approve -target=terraform_data.n
sym v1 >main.tf; check A10b "PR 2 (changes local.l) writes only g, once n is masked" "g:update" \
  "$(changed -refresh=false -target=terraform_data.g)"
quiet "$TF" apply p; sym v1 "$new" >main.tf
check A10c "yet the merged config leaves n unconverged" "n:update" "$(changed -refresh=false)"

# --- workspace name and scoped private refresh ---------------------------------------------------
tx ws < <(cfg a0 b0 d1 e1; echo 'output "ws" { value = terraform.workspace }')
mkdir -p terraform.tfstate.d/prod; mv tx.tfstate terraform.tfstate.d/prod/terraform.tfstate
export TF_WORKSPACE=prod  # after init: init would try to migrate the seeded state
check A11a "state seeded under terraform.tfstate.d is used with TF_WORKSPACE" "" "$(changed)"
check A11b "terraform.workspace keeps its name in the private workspace" prod \
  "$("$TF" show -json p | jq -r .output_changes.ws.after)"
unset TF_WORKSPACE
exit $fail
