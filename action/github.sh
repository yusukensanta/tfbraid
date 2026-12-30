# How the scripts of the action ask GitHub. It is read by them (source) and not
# run. They set token, and define jq so that it reads no file of the home
# directory.

# In seconds: how long one call may take; a list that is asked for with all of
# its pages, or a download; and the files of a pull request together.
one_call=30
all_pages=120
all_files=60

# call ARGUMENTS: gh api with the token, and with the standard input and output
# of the caller. What gh says instead of an answer is not shown: it is text
# from outside. Every call to GitHub of the scripts that comment, approve, and
# merge is made here, so that none can hang: a call that takes longer than
# one_call, or than limit where the caller sets it, is ended, and the code is
# 124 then. macOS has no timeout, so the script looks at the clock itself. Only
# gh is given the token.
call() {
  local pid code=0 until=$((SECONDS + ${limit:-$one_call}))
  GH_TOKEN=$token gh api "$@" <&0 2>/dev/null &
  pid=$!
  while kill -0 "$pid" 2>/dev/null; do
    if [ "$SECONDS" -ge "$until" ]; then
      # Asked to end, and ended a second later if it has not: a program that
      # does not listen must not hold the script either.
      kill "$pid" 2>/dev/null || true
      for _ in 1 2 3 4 5 6 7 8 9 10; do
        kill -0 "$pid" 2>/dev/null || break
        sleep 0.1
      done
      kill -9 "$pid" 2>/dev/null || true
      wait "$pid" 2>/dev/null || true
      return 124
    fi
    sleep 0.1
  done
  wait "$pid" 2>/dev/null || code=$?
  return "$code"
}

# ask ARGUMENTS: what GitHub answers, as text. It is read from a file, so that
# the caller does not wait for what an ended call left behind.
ask() {
  local out code=0
  out=$(mktemp "${RUNNER_TEMP:?}/tfbraid-github.XXXXXX")
  call "$@" >"$out" || code=$?
  cat "$out"
  rm -f "$out"
  return "$code"
}

# how_many PULL HEAD: how many files the pull request changes, if its last
# commit is HEAD now, or nothing.
how_many() {
  local answer
  answer=$(ask "$1") || return 0
  jq -rs --arg head "$2" '
    if length == 1 and (.[0] | type) == "object" and .[0].head.sha == $head and (.[0].changed_files | type) == "number"
    then .[0].changed_files | tostring | select(test("\\A[1-9][0-9]{0,8}\\z")) else empty end' <<<"$answer" 2>/dev/null || true
}

# control_files PULL HEAD: whether the pull request changes files that decide
# about later runs, in one line: "none"; the kinds, in words of this script; or
# "unreadable". No name of a file is in it.
#
# These are what GitHub Actions runs (.github/), who has to review (CODEOWNERS,
# where GitHub reads it), and what tfbraid checks by (.tfbraid/, which is at the
# top of the repository only). A link or a submodule under the name of the
# directory itself counts, and so does another case of the letters, and the name
# that a file had before.
#
# The list is of the last commit of the moment. So the pull request is asked
# before and after it, and each entry has to name HEAD, which GitHub puts at the
# end of contents_url. Of a file that was removed that is not known for certain
# and not asked. GitHub lists 3000 files at most, and says how many there are.
control_files() {
  local count page all="[]" answer until=$((SECONDS + all_files))
  count=$(how_many "$1" "$2")
  if [ -z "$count" ] || [ "$count" -ge 3000 ]; then echo unreadable; return 0; fi
  for ((page = 1; (page - 1) * 100 < count; page++)); do
    if [ "$SECONDS" -ge "$until" ]; then echo unreadable; return 0; fi
    answer=$(ask "$1/files?per_page=100&page=$page") || { echo unreadable; return 0; }
    # Only what is looked at below: the answer has the text of the changes, too.
    all=$(jq -cs --arg head "$2" '
      if length != 2 or any(.[]; type != "array") then error("no list") else
        .[0] + (.[1] | map(
          if type == "object" and (.filename | type) == "string" and .filename != "" and (.status | type) == "string"
            and (.status != "renamed" or (.previous_filename | type) == "string")
            and (.status == "removed" or ((.contents_url | type) == "string" and (.contents_url | endswith("?ref=" + $head))))
          then [.filename, (.previous_filename // empty)] else error("no file") end))
      end' <<<"$all$answer" 2>/dev/null) || { echo unreadable; return 0; }
  done
  if [ "$(how_many "$1" "$2")" != "$count" ]; then echo unreadable; return 0; fi
  jq -r --argjson count "$count" '
    if length != $count or (map(.[0]) | unique | length) != $count then "unreadable" else
      [.[][] | tostring | ascii_downcase] as $names |
      def under($dir): any($names[]; . == $dir or startswith($dir + "/"));
      [ (select(under(".github")) | "files in `.github/`, which say what GitHub Actions runs"),
        (select(any($names[]; IN("codeowners", ".github/codeowners", "docs/codeowners"))) | "a `CODEOWNERS` file, which says who has to review"),
        (select(under(".tfbraid")) | "files in `.tfbraid/`, which say what tfbraid checks by")
      ] | if length == 0 then "none" else join("; ") end
    end' <<<"$all" 2>/dev/null || echo unreadable
}
