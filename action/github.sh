# How the scripts of the action ask GitHub, and how they write a comment. It
# is read by them (source) and not run. They set token, and define jq so that
# it reads no file of the home directory.

# matches and sha256.
# shellcheck source=action/shared.sh
. "$(dirname "${BASH_SOURCE[0]}")/shared.sh"

# In seconds: how long one call may take; a list that is asked for with all of
# its pages, or a download; and the files of a pull request together.
one_call=30
all_pages=120
all_files=60

# call ARGUMENTS: gh api with the token, and with the standard input and output
# of the caller, or with its output in the file that into names. That is how
# the functions here say where the answer goes: the output of gh alone, and
# not that of the script while it waits, which can have something to say when
# it is told to end. What gh says instead of an answer is not shown: it is text
# from outside. Every call to GitHub of the scripts that comment, approve, and
# merge is made here, so that none can hang: a call that takes longer than
# one_call, or than limit where the caller sets it, is ended, and the code is
# 124 then. macOS has no timeout, so the script looks at the clock itself. Only
# gh is given the token.
#
# Only gh is ended, and not what gh started: such a program can go on, and
# hold what gh wrote to. So no caller reads the answer through a pipe, which
# would wait for it. The answer goes to a file (ask, take). A script that
# keeps the log of its step under the number 9 (approval.sh) has gh started
# without it, for the same reason.
#
# A process that the script starts is a copy of the script until it is gh,
# and for its first moment it still has what the script does when it ends. A
# copy that is ended in that moment does it (approval.sh guards that: own),
# and bash then says something of its own, about a process that the copy
# never started. So a process is started with nowhere to say it, here and in
# take: what gh and the reader say is not shown anyway.
call() {
  local code=0 until=$((SECONDS + ${limit:-$one_call}))
  if [ -n "${into:-}" ]; then
    { GH_TOKEN=$token gh api "$@" <&0 >"$into" 2>/dev/null 9>&- & } 2>/dev/null
  else
    { GH_TOKEN=$token gh api "$@" <&0 2>/dev/null 9>&- & } 2>/dev/null
  fi
  calling=$!
  while kill -0 "$calling" 2>/dev/null; do
    if [ "$SECONDS" -ge "$until" ]; then
      end_process "$calling"
      calling=""
      return 124
    fi
    pause
  done
  wait "$calling" 2>/dev/null || code=$?
  calling=""
  return "$code"
}
# The processes that a call waits for now: gh, and what reads its answer.
calling=""
reading=""

# end_call: ends what a call waits for now. For a script that is told to end
# itself: gh is its own process, and would go on. So would a process that was
# just started, before its ID was noted here: every process that the script
# started and did not wait for is ended. The scripts start no others.
end_call() {
  local job
  [ -z "$calling" ] || end_process "$calling"
  [ -z "$reading" ] || end_process "$reading"
  calling=""
  reading=""
  for job in $(jobs -p); do end_process "$job"; done
}

# pause: waits a moment, between two looks at a process. It is a tenth of a
# second where sleep takes a fraction, which is asked once, and a second where
# it does not: a sleep that fails at once would have the script look without a
# rest, for as long as the call takes.
tick=""
pause() {
  if [ -z "$tick" ]; then
    tick=0.1
    sleep 0.1 2>/dev/null || tick=1
    return 0
  fi
  sleep "$tick" 2>/dev/null || true
}

# end_process ID: the process is asked to end, and ended a second later if it
# has not: a program that does not listen must not hold the script either.
end_process() {
  kill "$1" 2>/dev/null || true
  for _ in 1 2 3 4 5 6 7 8 9 10; do
    kill -0 "$1" 2>/dev/null || break
    pause
    [ "$tick" = 0.1 ] || break
  done
  kill -9 "$1" 2>/dev/null || true
  wait "$1" 2>/dev/null || true
}

# take MOST FILE ARGUMENTS: call, with the answer in FILE, of which no more
# than MOST bytes and one are read: the rest is not fetched. For an answer
# whose size someone else decides. The caller compares the size of FILE.
#
# The answer is read from a named pipe by a process of its own, which this
# function can end. Where gh has ended and something that it started still
# holds the pipe, nobody can tell that the answer is whole: the reader is
# ended when the time of the call is over, and the code is 124 as well.
take() {
  local most=$1 file=$2 pipe=$2.pipe code=0 until=$((SECONDS + ${limit:-$one_call} + 1))
  shift 2
  rm -f "$pipe"
  mkfifo -m 600 "$pipe" 2>/dev/null || return 1
  { head -c "$((most + 1))" <"$pipe" >"$file" 2>/dev/null 9>&- & } 2>/dev/null
  reading=$!
  into=$pipe call "$@" || code=$?
  if [ "$code" != 124 ]; then
    while kill -0 "$reading" 2>/dev/null; do
      if [ "$SECONDS" -ge "$until" ]; then
        code=124
        break
      fi
      pause
    done
  fi
  if [ "$code" = 124 ]; then end_process "$reading"; else wait "$reading" 2>/dev/null || true; fi
  reading=""
  rm -f "$pipe"
  return "$code"
}

# size_of FILE: how many bytes it has, as digits. It fails where the machine
# does not say.
size_of() {
  local size
  size=$(wc -c <"$1" 2>/dev/null) || return 1
  size=${size//[[:space:]]/}
  matches "$size" '^[0-9]+$' || return 1
  printf '%s\n' "$size"
}

# ask ARGUMENTS: what GitHub answers, as text. It is read from a file, so that
# the caller does not wait for what an ended call left behind. Where there is
# no place for that file, nothing is asked, and the call fails.
ask() {
  local out code=0
  out=$(mktemp "${RUNNER_TEMP:-/nonexistent}/tfbraid-github.XXXXXX" 2>/dev/null) || return 1
  into=$out call "$@" || code=$?
  cat "$out"
  rm -f "$out"
  return "$code"
}

# What a comment may have. GitHub takes 65536 characters and says no more
# about how it counts. So the count here is the one that gives the most: bytes,
# of which a character has one or more, and two for the end of each line, in
# case a line break is stored as two characters.
most_comment=64000
# How much of the end of a report is kept where its middle is cut, in bytes.
most_end=8192

# fitted: standard input, as much of it as a comment holds. What fits is given
# as it is. Otherwise whole lines from the beginning are kept, which have the
# marker, the result, and what the workflow says itself with the line to copy;
# then a line says that the report is cut and where all of it is; then comes
# the end of a report of tfbraid, from the last line that names the transaction
# and the plan digest, which has the command of the apply. The cut is never
# inside a line, and what comes out is never more than a comment holds: what
# closes a block counts as well.
#
# A block of code that the cut leaves open is closed before the note, and so
# are a <details> and a comment of HTML, or the note would be a part of them.
# This is told as far as it can be: for marks at the beginning of a line.
#
# The end is kept only where every line of the text down to it, and the end
# itself, is of a kind that this script follows wholly (plain, below), and the
# end is outside of every block there. Otherwise it is left out, and the note
# says so. The rule is this way around because Markdown and HTML have more
# that goes on over several lines, and hides them or shows them as code, than
# a list of them could hold: an attribute, a title, text in backticks, a
# block of HTML, a formula. A line that was hidden in the whole text, or shown
# as code, must not be shown as the end of the report after the cut, with a
# digest and a command to copy. So the script does not ask what a line it
# does not follow begins. A report as the tests have tfbraid write it has
# only lines that are followed, and keeps its end; one with a mark outside of
# backticks that is not followed loses the end, with the note. The beginning
# stays in every case, with the line that an approver copies.
fitted() {
  local where="the summary of the run"
  if matches "${GITHUB_SERVER_URL:-}" '^https://[A-Za-z0-9.-]+(:[0-9]+)?$' && matches "${GITHUB_REPOSITORY:-}" '^[A-Za-z0-9._-]+/[A-Za-z0-9._-]+$' &&
    matches "${GITHUB_RUN_ID:-}" '^[1-9][0-9]*$'; then
    where="$where, $GITHUB_SERVER_URL/$GITHUB_REPOSITORY/actions/runs/$GITHUB_RUN_ID,"
  fi
  local note="(The report is cut here: a comment cannot hold all of it. The whole report is in $where and in the file of the output comment-file of the job that ran tfbraid." out lines bytes
  # awk counts bytes where it is told that a character is one (LC_ALL=C).
  out=$(LC_ALL=C NOTE=$note awk -v max="$most_comment" -v most_end="$most_end" '
    # What the cut closes before its note: what is open after the lines that
    # were kept, as far as it can be told. fence is the mark of a block of
    # code; comment, a comment of HTML; details, how many. unsure says that a
    # line had something that this program cannot tell, of which nothing is
    # counted; lists that the text has a list item or a block quote; and html
    # that the lines since the last empty one have a line that begins with a
    # tag: Markdown takes these lines as they are, marks of a block of code
    # and of a comment as well. Whether the end is kept is not decided by
    # this, but by plain, below.
    function fresh() { fence = ""; comment = 0; details = 0; unsure = 0; lists = 0; html = 0 }
    # closing: how much it takes to close what is open, counted as lines are.
    function closing() { return (fence != "" ? length(fence) + 2 : 0) + (comment ? 5 : 0) + details * 12 }
    # tagged TEXT: whether it has one of the marks of HTML that are followed.
    function tagged(t) { t = tolower(t); return index(t, "<details") || index(t, "</details") || index(t, "<!--") }
    # tags TEXT FIRST: the marks of HTML in the text, in their order. A
    # </details> that closes nothing is not counted. FIRST says that the text
    # is the beginning of a line, where a comment that the line does not close
    # is a block of HTML, which goes on to its end whatever is in between.
    function tags(t, first,    a, b, c, at) {
      t = tolower(t)
      while (1) {
        a = index(t, "<details"); b = index(t, "</details"); c = index(t, "<!--")
        at = 0
        if (a) at = a
        if (b && (!at || b < at)) at = b
        if (c && (!at || c < at)) at = c
        if (!at) return
        if (at == c) {
          t = substr(t, c + 4)
          # <!--> and <!--->: a comment that is closed at once for one
          # program that shows Markdown, and an open one for another.
          if (substr(t, 1, 1) == ">" || substr(t, 1, 2) == "->") { unsure = 1; return }
          else if (index(t, "-->")) t = substr(t, index(t, "-->") + 3)
          else { if (first && c == 1) comment = 1; else unsure = 1; return }
        } else if (at == a) { details++; t = substr(t, a + 8) }
        else { if (details > 0) details--; t = substr(t, b + 9) }
        first = 0
      }
    }
    # follow LINE: what is open after it.
    function follow(s,    t, c, n, indent, marked, low, inside) {
      t = s
      for (indent = 0; substr(t, 1, 1) == " "; indent++) t = substr(t, 2)
      if (fence != "") {
        c = substr(t, 1, 1)
        n = 0
        if (c == substr(fence, 1, 1)) while (substr(t, n + 1, 1) == c) n++
        if (indent < 4 && n >= length(fence) && substr(t, n + 1) ~ /^[ \t\r]*$/) fence = ""
        return
      }
      if (comment) {
        n = index(s, "-->")
        if (n) { comment = 0; tags(substr(s, n + 3), 0) }
        return
      }
      if (substr(t, 1, 1) == "\t") indent = 4
      if (t ~ /^[ \t\r]*$/) { html = 0; return }
      # A list item can be empty, with what it has on the next line.
      marked = 0
      while (match(t, /^(>[ \t]*|[-+*]([ \t]+|\r?$)|[[:digit:]]+[.)]([ \t]+|\r?$))/)) { t = substr(t, RLENGTH + 1); marked = 1 }
      if (marked) lists = 1
      c = substr(t, 1, 1)
      n = 0
      if (c == "`" || c == "~") while (substr(t, n + 1, 1) == c) n++
      # A line of backticks with one more behind them is text, not a block.
      if (n >= 3 && !(c == "`" && index(substr(t, n + 1), "`"))) {
        if (marked || html || (indent > 0 && lists)) unsure = 1
        else if (indent < 4) fence = substr(t, 1, n)
        return
      }
      # A block of HTML that goes on to a mark of its own, whatever is in it.
      low = tolower(t)
      if (low ~ /^<(pre|script|style|textarea|\?|![[:alpha:]]|!\[cdata\[)/) { unsure = 1; return }
      inside = html
      if (low ~ /^<(\/|[[:alpha:]])/) html = 1
      if (!tagged(t)) return
      if (marked || indent >= 4 || index(t, "`") || (inside && index(low, "<!--"))) { unsure = 1; return }
      tags(t, 1)
    }
    # What follows decides whether the end is kept, and is the other way
    # around: plain says whether a line is of a kind that this program follows
    # wholly, and the end is kept only below lines that all are. Anything else
    # can be something that goes on over several lines, in which the end
    # would be hidden or shown as code: an attribute or a title in quotes, a
    # text in backticks, a tag that is none. So nothing is looked for by name.
    #
    # The state: what is open in sfence and sdetails, stag where the line
    # before was a tag of the list below, and slists once the text has a list
    # item or a block quote.
    function begin() { sfence = ""; sdetails = 0; stag = 0; slists = 0 }
    # words TEXT: whether the text, of one line, has nothing that can go on
    # in another line or be a tag. Text in backticks that the same line closes
    # is as it is, whatever it has, but for a bar: in a table the bars part
    # the line first, and the backticks are in two cells then. Outside of it
    # there is no backslash, which takes the meaning from the mark behind it;
    # no < before a letter, /, !, or ?; no $, which begins a formula; no [
    # without its ] and no ]:, which names a link for the whole text; and no
    # link but of the form [text](address), with an address that has no
    # space, quote, bracket, or backtick: a title can go on, and backticks
    # in an address are none.
    function words(s,    i, j, k, n, ch, run, found, depth) {
      n = length(s)
      depth = 0
      for (i = 1; i <= n; i++) {
        ch = substr(s, i, 1)
        if (ch == "`") {
          run = 0
          while (substr(s, i + run, 1) == "`") run++
          # It ends at the next row of as many backticks.
          found = 0
          for (j = i + run; j <= n; j += k) {
            k = 0
            while (substr(s, j + k, 1) == "`") k++
            if (k == run) { found = 1; break }
            if (k == 0) k = 1
          }
          if (!found || index(substr(s, i, j - i), "|")) return 0
          i = j + run - 1
        }
        else if (ch == "\\" || ch == "$") return 0
        else if (ch == "<" && substr(s, i + 1, 1) ~ /[[:alpha:]\/!?]/) return 0
        else if (ch == "[") depth++
        else if (ch == "]") {
          if (--depth < 0 || substr(s, i + 1, 1) == ":") return 0
          if (substr(s, i + 1, 1) == "(" && substr(s, i + 2) !~ /^[^] \t"\047()<>[`\\]*\)/) return 0
        }
      }
      return depth == 0
    }
    # plain LINE: whether the line is of a kind that is followed wholly,
    # after the lines before it.
    function plain(s,    t, c, n, indent, marked) {
      # A character such as a carriage return can end a line for the program
      # that shows the text, inside a block of code as well.
      t = s
      gsub(/\t/, "", t)
      if (t ~ /[[:cntrl:]]/) return 0
      t = s
      for (indent = 0; substr(t, 1, 1) == " "; indent++) t = substr(t, 2)
      if (sfence != "") {
        c = substr(t, 1, 1)
        n = 0
        if (c == substr(sfence, 1, 1)) while (substr(t, n + 1, 1) == c) n++
        if (indent < 4 && n >= length(sfence) && substr(t, n + 1) ~ /^[ \t]*$/) sfence = ""
        return 1
      }
      if (t == "") { stag = 0; return 1 }
      # A tab at the beginning counts as spaces do, as many as its place says.
      if (substr(t, 1, 1) == "\t") return 0
      # The tags that are followed, each alone on its line and in this form
      # only. The comment is the marker that tfbraid and the action begin a
      # comment with, and ends on its line. The others are what a workflow
      # puts around a long text, and begin a block of HTML that goes on to
      # the next empty line: Markdown reads no line of it. So the line below
      # one of them is empty or another of them.
      if (s ~ /^<!-- tfbraid(:[[:alnum:]_-]+:[[:xdigit:]]+)? -->$/) return 1
      if (s == "<details>") { sdetails++; stag = 1; return 1 }
      if (s == "</details>") { stag = 1; return sdetails-- > 0 }
      if (s ~ /^<summary>[^<>]*<\/summary>$/) { stag = 1; return 1 }
      if (stag) return 0
      # A list item or a block quote: what is indented below it can be a
      # part of it, and a block of code there ends where the item ends.
      marked = 0
      while (match(t, /^(>[ \t]*|[-+*]([ \t]+|$)|[[:digit:]]+[.)]([ \t]+|$))/)) { t = substr(t, RLENGTH + 1); marked = 1 }
      if (marked) slists = 1
      c = substr(t, 1, 1)
      n = 0
      if (c == "`" || c == "~") while (substr(t, n + 1, 1) == c) n++
      if (n >= 3 && !(c == "`" && index(substr(t, n + 1), "`"))) {
        if (marked || (indent > 0 && slists)) return 0
        if (indent < 4) { sfence = substr(t, 1, n); return 1 }
      }
      return words(s)
    }
    { line[NR] = $0; size[NR] = length($0) + 2; total += size[NR] }
    END {
      if (total <= max) { for (i = 1; i <= NR; i++) print line[i]; exit }
      # The end: from the last line that names the transaction, if it is not
      # long itself, and only where every line of the text down to that line
      # is plain, that line is outside of every block and below an empty
      # line, and the end is plain as well and leaves nothing open. A line inside a block of code is
      # shown as code, and anyone can have put it there, with marks behind it
      # that make it stand by itself. Without the middle it would be shown as
      # the end of the report, with a digest and a command to copy. Where the
      # text has a line that is not plain, nobody can tell here what the
      # middle had open.
      from = 0
      for (i = NR; i >= 1; i--) if (line[i] ~ /^Transaction `[^`]*` is `[^`]*`\. Plan digest: `/) { from = i; break }
      end = NR + 1
      kept = 0
      left = 0
      if (from) {
        begin()
        sure = 1
        for (i = 1; i < from && sure; i++) sure = plain(line[i])
        if (sfence != "" || sdetails) sure = 0
        # A list item, a block quote, or a table goes on into a line right
        # below it, and a mark that is indented below that line is a block of
        # code of the item. Only below an empty line does a line that is not
        # indented begin anew. A tag right above the line is such a line
        # too: its block of HTML goes on to the next empty line.
        if (from > 1 && line[from - 1] != "") sure = 0
        begin()
        for (i = from; i <= NR; i++) {
          kept += size[i]
          if (!sure) continue
          # In the end nothing is indented by four outside of a block of
          # code: it would be code, or a part of something above.
          if (sfence == "" && line[i] ~ /^    /) sure = 0
          else sure = plain(line[i])
        }
        if (sfence != "" || sdetails) sure = 0
        if (kept > most_end) kept = 0
        else if (!sure) { kept = 0; left = 1 }
        else end = from
      }
      short = ENVIRON["NOTE"] ")"
      follows = ENVIRON["NOTE"] " Its end follows.)"
      without = ENVIRON["NOTE"] " Its end is left out: it cannot be told here that it would be shown outside of a block.)"
      # The longest note, and the empty lines around it.
      room = max - kept - length(without) - 8
      fresh()
      n = 0
      for (i = 1; i < end; i++) {
        was_fence = fence; was_comment = comment; was_details = details; was_unsure = unsure; was_lists = lists; was_html = html
        follow(line[i])
        if (size[i] + closing() > room) {
          fence = was_fence; comment = was_comment; details = was_details; unsure = was_unsure; lists = was_lists; html = was_html
          break
        }
        room -= size[i]
        out[++n] = line[i]
      }
      note = (end <= NR) ? follows : (left ? without : short)
      if (fence != "") out[++n] = fence
      if (comment) out[++n] = "-->"
      for (i = 0; i < details; i++) out[++n] = "</details>"
      out[++n] = ""
      out[++n] = note
      if (end <= NR) out[++n] = ""
      for (i = end; i <= NR; i++) out[++n] = line[i]
      # Counted once more, as a whole: nothing goes out that is too long.
      total = 0
      for (i = 1; i <= n; i++) total += length(out[i]) + 2
      if (total > max) {
        n = 0
        if (size[1] + length(short) + 4 <= max) out[++n] = line[1]
        out[++n] = ""
        out[++n] = short
      }
      for (i = 1; i <= n; i++) print out[i]
    }') || return 1
  # Counted once more, by another program: what goes out does not depend on
  # how the awk of the machine counts. Where it is too much, the first line
  # stays, which is the marker of the comment, with the note.
  if read -r lines bytes _ < <(printf '%s\n' "$out" | LC_ALL=C wc -lc) && matches "$lines$bytes" '^[0-9]+$' && [ "$((lines + bytes))" -le "$most_comment" ]; then
    printf '%s\n' "$out"
  else
    out=${out%%$'\n'*}
    [ "$(LC_ALL=C printf '%s' "$out" | LC_ALL=C wc -c)" -le 1024 ] 2>/dev/null || out=""
    printf '%s\n\n%s)\n' "$out" "$note"
  fi
}

# post_comment NUMBER ABOUT DIRECTORY AUTHOR new|old: standard input as the
# comment of the command ABOUT for the root module DIRECTORY on the pull
# request NUMBER. It is the one place that writes a comment, for run.sh,
# comment.sh, and merge.sh, so that each finds what another wrote, none sends
# more than GitHub takes, and no call can hang.
#
# There is one comment for each command and directory, which begins with a
# marker and is replaced by every run. Only a comment that AUTHOR wrote, who
# the token writes as, is replaced, the last such one. The marker is no secret:
# anyone who can comment on the pull request can begin a comment with it, and
# that comment is never touched. With old, nothing is written if there is none.
# Where GitHub does not say which comments there are, a new one is written.
#
# It fails where the comment was not written, with the reason in not_posted, in
# words of this script. The caller says whether that fails the step.
post_comment() {
  local number=$1 dir=$3 author=$4 key marker comments listed id text body how code=0
  not_posted=""
  text=$(cat)
  key=$(printf '%s' "$dir" | sha256 | cut -c1-12) || key=""
  if [ -z "$key" ]; then
    not_posted="could not write the comment: this machine has neither sha256sum nor shasum, which name it"
    return 1
  fi
  marker="<!-- tfbraid:$2:$key -->"
  comments="repos/$GITHUB_REPOSITORY/issues/$number/comments"
  # A list that GitHub did not give whole is no list: one that was ended in
  # the middle of its pages has the pages before, and the comment of this
  # script can be on a later one. jq gets the author and the marker as values,
  # not as text of its program.
  id=""
  if listed=$(limit=$all_pages ask "$comments?per_page=100" --paginate); then
    id=$(jq -r --arg author "$author" --arg marker "$marker" '
      .[] | select(.user.login == $author and (.body | type == "string" and startswith($marker))) | .id' <<<"$listed" 2>/dev/null |
      tail -n 1) || id=""
  fi
  # An ID is a number, and becomes a part of a path below.
  matches "$id" '^[0-9]+$' || id=""
  [ -n "$id" ] || [ "$5" = new ] || return 0
  if ! body=$(printf '%s\n%s\n' "$marker" "$text" | fitted) || [[ $body != "$marker"* ]]; then
    not_posted="could not write the comment: its text could not be made ready"
    return 1
  fi
  if [ -n "$id" ]; then
    how="could not update the comment"
    printf '%s\n' "$body" | call -X PATCH "repos/$GITHUB_REPOSITORY/issues/comments/$id" -F "body=@-" --silent >/dev/null || code=$?
  else
    how="could not write the comment"
    printf '%s\n' "$body" | call -X POST "$comments" -F "body=@-" --silent >/dev/null || code=$?
  fi
  case $code in
    0) return 0 ;;
    124) not_posted="$how: GitHub did not answer in time, and the call was ended" ;;
    *) not_posted="$how (permission pull-requests: write?)" ;;
  esac
  return 1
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
