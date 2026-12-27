#!/usr/bin/env bash
# Looks at the inputs that not every command takes, before anything is
# installed or run (action.yml). One that is given with another command is
# refused: whoever asks for isolation, or accepts a loss, and does not get it
# has to hear of it. It never prints what an input has: that could be a secret
# in the wrong place, or a line that the runner takes for a command.
set -euo pipefail

fail() {
  echo "::error title=tfbraid::$1"
  exit 1
}

cmd=${INPUT_COMMAND:-}

# Only "true" and "false" are an answer. Anything else, such as nothing from a
# variable that is not set, could have been meant as "true".
for name in isolate isolate-credentials; do
  if [ "$name" = isolate ]; then value=${INPUT_ISOLATE:-}; else value=${INPUT_ISOLATE_CREDENTIALS:-}; fi
  case $value in
    false) ;;
    true) [ "$cmd" = plan ] || fail "$name is for command plan only, and nothing was run: with another command nothing is isolated. docs/usage.md, \"Running the engine apart\", says why" ;;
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
  fail "accept-loss is for the commands plan and apply only"
fi

# Names, one on each line. tfbraid refuses NAME=value as well, but its message
# has the text, and the value is likely to be a secret.
while IFS= read -r line; do
  line=${line#"${line%%[![:space:]]*}"}
  line=${line%"${line##*[![:space:]]}"}
  [[ -z $line || $line =~ ^[A-Za-z_][A-Za-z0-9_]*$ ]] ||
    fail "isolate-env takes the names of variables, one on each line, and never a value: set the variable in env of the step or the job"
done <<<"${INPUT_ISOLATE_ENV:-}"
