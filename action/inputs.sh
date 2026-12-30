#!/usr/bin/env bash
# Looks at the inputs that not every command takes, before anything is
# installed or run (action.yml). One that is given with another command is
# refused: whoever asks for isolation, or accepts a loss, and does not get it
# has to hear of it. Any other input that the command does not use gives a
# warning, by the table inputs.txt. It never prints what an input has: that
# could be a secret in the wrong place, or a line that the runner takes for a
# command.
set -euo pipefail

fail() {
  echo "::error title=tfbraid::$1"
  exit 1
}

shared=$(dirname "${BASH_SOURCE[0]}")/shared.sh
[ -r "$shared" ] || fail "the action is not complete: action/shared.sh is missing"
# shellcheck source=action/shared.sh
. "$shared"

cmd=${INPUT_COMMAND:-}

# Only "true" and "false" are an answer. Anything else, such as nothing from a
# variable that is not set, could have been meant as "true".
for name in isolate isolate-credentials; do
  if [ "$name" = isolate ]; then value=${INPUT_ISOLATE:-}; else value=${INPUT_ISOLATE_CREDENTIALS:-}; fi
  case $value in
    false) ;;
    true) [ "$cmd" = plan ] || fail "$name is for command plan only, and nothing was run: with another command nothing is isolated. docs/usage/isolation.md, \"Running the engine apart\", says why" ;;
    *) fail "$name must be \"true\" or \"false\"" ;;
  esac
done

# Whether an input has more than white space.
given() { [ -n "${1//[[:space:]]/}" ]; }

if [ "$cmd" != plan ]; then
  if given "${INPUT_ISOLATE_ENV:-}"; then fail "isolate-env is for command plan only"; fi
  if given "${INPUT_ISOLATE_FILE:-}"; then fail "isolate-file is for command plan only"; fi
fi
if [ "$cmd" != plan ] && [ "$cmd" != apply ] && given "${INPUT_ACCEPT_LOSS:-}"; then
  # tfbraid reconcile has an option of that name, and the action has no input
  # for it, which was decided: it lets the state follow what the base branch
  # finds, for a resource whose object may still be where the provider looked
  # before, and somebody has to have looked there. A run on a schedule has
  # nobody. So the refusal says where it is done.
  [ "$cmd" != reconcile ] ||
    fail "accept-loss is for the commands plan and apply only, and nothing was run: take it out of the step. For reconcile it is by hand only: a person at a machine, who has looked where the resource is, runs tfbraid reconcile -accept-loss with the address in a checkout of the base branch. docs/usage/rollback-and-reconcile.md says what to look for"
  fail "accept-loss is for the commands plan and apply only"
fi

# Names, one on each line. tfbraid refuses NAME=value as well, but its message
# has the text, and the value is likely to be a secret.
while IFS= read -r line; do
  line=${line#"${line%%[![:space:]]*}"}
  line=${line%"${line##*[![:space:]]}"}
  [ -z "$line" ] || matches "$line" '^[A-Za-z_][A-Za-z0-9_]*$' ||
    fail "isolate-env takes the names of variables, one on each line, and never a value: set the variable in env of the step or the job"
done <<<"${INPUT_ISOLATE_ENV:-}"

# What the next steps start before tfbraid can look, such as git, curl, gh, and
# go, reads its settings where these lead, and a program that they name would
# run outside of the isolation. So with isolate none leads into the checkout,
# whether or not git tracks what is there.
if [ "${INPUT_ISOLATE:-}" = true ]; then
  workspace=${GITHUB_WORKSPACE:-}
  [ -n "$workspace" ] || fail "isolate: GITHUB_WORKSPACE is not set, so nothing says where the checkout is"
  inside=$(cd "$workspace" && pwd -P)
  for name in HOME XDG_CONFIG_HOME GIT_CONFIG_GLOBAL GIT_CONFIG_SYSTEM GH_CONFIG_DIR CURL_HOME GOENV; do
    value=${!name:-}
    # A file counts by its directory, and "off" is a value of GOENV.
    case $name=$value in *= | GOENV=off) continue ;; esac
    case $value in
      /*) ;;
      *) fail "isolate: $name has to be an absolute path" ;;
    esac
    at=$value
    [ -d "$at" ] || at=$(dirname "$at")
    if ! at=$(cd "$at" 2>/dev/null && pwd -P); then at=$value; fi
    # What a file leads to if it is a link itself.
    if ! file=$(readlink -f -- "$value" 2>/dev/null); then file=$value; fi
    for place in "$value/" "$at/" "$file/"; do
      case $place in
        "$workspace"/* | "$inside"/*) fail "isolate: $name leads into the checkout, where a change can bring settings that start a program outside of the isolation. Set it to a place outside of the workspace" ;;
      esac
    done
  done
fi

# Every other input that the command does not use is ignored, and whoever gave
# it may believe that it does something: a warning says so, with the name of
# the input and of the command, which are words of the table, and never with
# what the input has. Given is what is not empty and not the default. A
# command that the table does not have is refused by the step that would run it.
table=$(dirname "${BASH_SOURCE[0]}")/inputs.txt
[ -r "$table" ] || fail "the action is not complete: action/inputs.txt is missing"
known=false
unused=""
while read -r name default commands || [ -n "$name" ]; do
  case $name in "" | "#"*) continue ;; esac
  case " $commands " in
    *" $cmd "*)
      [ "$name" != command ] || known=true
      continue
      ;;
  esac
  variable=INPUT_$(printf '%s' "$name" | tr 'a-z-' 'A-Z_')
  value=${!variable:-}
  value=${value#"${value%%[![:space:]]*}"}
  value=${value%"${value##*[![:space:]]}"}
  [ "$default" != - ] || default=""
  if [ -n "$value" ] && [ "$value" != "$default" ]; then unused="$unused $name"; fi
done <"$table"
if [ "$known" = true ] && matches "$cmd" '^[a-z]+$'; then
  for name in $unused; do
    echo "::warning title=tfbraid::the command $cmd does not use the input $name, and nothing was done with it: take it out of the step. A later version of tfbraid refuses it"
    echo "tfbraid: warning: the command $cmd does not use the input $name"
  done
fi

# The table has one line for an input and knows no condition. One case has
# one: reconcile records who asked only for what apply-base applies, and
# without it run.sh passes no actor on, so the input does nothing there. It is
# said as the others are, and the step goes on. The test of apply-base is the
# one of run.sh.
if [ "$cmd" = reconcile ] && [ "${INPUT_APPLY_BASE:-false}" != true ] && given "${INPUT_ACTOR:-}"; then
  echo "::warning title=tfbraid::the command reconcile does not use the input actor without apply-base, and nothing was done with it: take it out of the step, or set apply-base to \"true\""
  echo "tfbraid: warning: the command reconcile does not use the input actor without apply-base"
fi
