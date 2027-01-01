# shellcheck shell=bash
# What the scripts of the action test and compute alike. It is read by them
# (source) and not run, and it starts nothing by itself.

# matches VALUE EXPRESSION: whether the value fits the extended regular
# expression. A range such as [a-f] is by the order of the locale, and in some
# locales it has capital letters and letters with accents in it. So every such
# test of a script is made in the locale C, whatever the job has set, and
# only here: the variable is local, and what the script starts keeps the
# locale of the job. What the brackets of the expression caught is in
# BASH_REMATCH afterwards, as after [[ =~ ]].
#
# No script tests with [[ =~ ]] itself, and none has a copy of this function:
# a test says so.
matches() {
  local LC_ALL=C
  [[ $1 =~ $2 ]]
}

# The number of a pull request, as the scripts take it: one that GitHub can
# have given, without a sign, a zero before it, or more digits than an ID has.
pull_number='^[1-9][0-9]{0,17}$'

# branch_of_origin BASE: the bare name of the branch that BASE names, for the
# commands that ask GitHub about a branch and have no clone. It is the branch
# by its bare name, such as main, or as plan, apply, and land name it:
# origin/main, remotes/origin/main, or refs/remotes/origin/main, the same
# branch, so that one value serves every command. It is one meaning and not
# two: with origin/ before it, a name is never the branch that is itself
# called origin/main, which is origin/origin/main.
branch_of_origin() {
  case $1 in
    refs/remotes/origin/*) printf '%s' "${1#refs/remotes/origin/}" ;;
    remotes/origin/*) printf '%s' "${1#remotes/origin/}" ;;
    *) printf '%s' "${1#origin/}" ;;
  esac
}

# sha256: the SHA-256 of standard input, as its 64 hexadecimal digits. The
# Linux runners of GitHub have sha256sum; macOS has shasum, and may lack the
# other. It fails where neither is there, and where what the program says is
# no digest: no script goes on with half a name.
sha256() {
  local sum
  if command -v sha256sum >/dev/null; then sum=$(sha256sum); else sum=$(shasum -a 256); fi 2>/dev/null || return 1
  sum=${sum%% *}
  matches "$sum" '^[0-9a-f]{64}$' || return 1
  printf '%s\n' "$sum"
}

# refusal_markdown HEADING MESSAGE: the Markdown of a refusal of run.sh, which
# ended before it ran the command. run.sh writes it, and comment.sh knows such a
# refusal by it: the report alone reads like that of a command that failed.
refusal_markdown() {
  printf '<!-- tfbraid -->\n### %s: error\n\n```text\n%s\n```\n\nThe action refused, and the step ended before the command ran. The log of the step has the rest.\n' "$1" "$2"
}
