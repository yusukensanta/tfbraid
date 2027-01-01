# shellcheck shell=bash
# The approval of a plan by a comment on its pull request, as a part of
# approval.sh, which reads this file in a run on issue_comment (ADR 0011). It
# is for a repository whose environments have no required reviewers: there
# GitHub asks nobody, and this script decides.
#
# The body of a comment is the text of a stranger. It is read by jq from the
# file of the event, and what comes out are a commit and a digest, of
# hexadecimal digits. It is never printed, never an argument, and in no
# variable. The questions are in the order of what they give away: before the
# author is known as an approver, only the list is asked for.

approvers=.tfbraid/approvers.json
artifact=tfbraid-plan
entry=tfbraid-plan-report.json
# What an artifact and a report may have, in bytes. A report of tfbraid is a
# few kilobytes.
most_packed=8388608
most_unpacked=4194304

plan_workflow=${INPUT_PLAN_WORKFLOW:-}
matches "$plan_workflow" '^[A-Za-z0-9_][A-Za-z0-9._-]{0,99}\.ya?ml$' ||
  refuse input "set plan-workflow to the file name of the workflow that plans, such as tfbraid-plan.yml, without its directory"
# What a workflow gives and nothing compares would look as if it counted.
[ -z "${INPUT_ENVIRONMENT:-}" ] ||
  refuse input "environment is for the approval by the reviewers of an environment: a comment is not asked of them, so leave it out here"
[ -z "${INPUT_PR:-}" ] || refuse input "pr is the pull request that the comment is on: leave it out here"
# What the workflow does after the apply: it merges with this method, or, with
# nothing here, it does not merge. A comment can approve the apply alone, or the
# apply and the merge with a method that it names (ADR 0011, "Decided on 27
# December 2026"). One that names a merge is an approval only where the workflow
# merges, and with that method: nothing is applied on a word that the run does
# not keep.
merges=${INPUT_MERGE_METHOD:-}
[ -z "$merges" ] || matches "$merges" "$merge_method" ||
  refuse input "merge-method must be merge, squash, or rebase: the method that the job of this workflow merges with after the apply. Leave it out where the workflow does not merge"

# 1. The comment, as it was when it was written. The event has it so, whatever
# was done to the comment since.
asked=$(jq -r --arg repo "$GITHUB_REPOSITORY_ID" --arg methods "$merge_methods" "$common"'
  .comment as $comment | .issue as $issue |
  if (.repository.id | is($repo) | not) or ($comment | type) != "object" or ($issue | type) != "object"
    or ($comment.id | id | not) or ($issue.number | id | not) or ($comment.body | type) != "string" then "unreadable"
  elif .action != "created" then "action"
  elif ($issue.pull_request | type) != "object" then "issue"
  elif $comment.body | test("\\Atfbraid apply (?:[0-9a-f]{40}|[0-9a-f]{64}) sha256:[0-9a-f]{64}(?: and merge with method (?:" + $methods + "))?[ \\t\\r\\n]*\\z") | not then "form"
  elif ($comment.user | person | not) or (.sender | person | not) or .sender.id != $comment.user.id
    or ($comment.user.login | test("\\A[A-Za-z0-9][A-Za-z0-9_-]{0,99}\\z") | not) or $comment.user.type != "User" then "who"
  elif $comment.performed_via_github_app != null then "app"
  else ($comment.body | [scan("[0-9a-f]{40,64}")]) as $ids |
    # The method, of a line that approves the merge as well: its last word. The
    # line without those words approves the apply alone, and is "apply" here.
    ($comment.body | if test(" and merge with method ") then [scan("[a-z]+")] | last else "apply" end) as $also |
    "ok \($ids[0]) sha256:\($ids[1]) \($issue.number) \($comment.id) \($comment.user.id) \($comment.user.login) \($also)" end
' "${GITHUB_EVENT_PATH:?}" 2>/dev/null) || asked=unreadable
an_app="the comment was written by an app that acts for its author: only what a person writes is an approval. Write it in the browser"
case $asked in
  "ok "*) read -r _ head digest number comment author_id author_login also <<<"$asked" ;;
  action) refuse event "only a new comment is an approval, and this run was started by another change of one: let the workflow run on issue_comment with types: [created]" ;;
  issue) refuse event "the comment is on an issue: an approval is a comment on the pull request" ;;
  form) refuse form "the comment is not an approval. One is exactly the line that the comment with the plan shows, and nothing else: tfbraid apply, the full ID of the commit, and the digest with sha256: before it; and, where it also approves the merge, the words and merge with method and the method after that" ;;
  who) refuse who "GitHub names no person as the author of the comment: a bot, or nobody. Only the comment of a user is an approval" ;;
  app) refuse app "$an_app" ;;
  *) refuse unreadable "the event of this run cannot be read as a comment of this repository" ;;
esac

# What the comment approves beside the apply: the merge with the method that it
# names, or nothing. Only one of the three methods, whatever the line had.
if [ "$also" = apply ]; then
  approved_method=""
elif matches "$also" "$merge_method"; then
  approved_method=$also
else
  refuse unreadable "the event of this run cannot be read as a comment of this repository"
fi
if [ -n "$approved_method" ] && [ "$approved_method" != "$merges" ]; then
  if [ -z "$merges" ]; then
    refuse method "the comment approves the apply and a merge, and this workflow does not merge: nothing is applied on an approval of more than the run does. Write the line that approves the apply alone, as the comment with the plan shows it"
  fi
  refuse method "the comment approves a merge with the method $approved_method, and this workflow merges with $merges: nothing is applied or merged on an approval of another method. Write the line as the comment with the last plan shows it"
fi

# A later job asks again, and says what the first one found: it is the same,
# or nothing is applied. All three, so that an output with a wrong name is not
# a comparison that is left out.
if [ -n "${INPUT_HEAD:-}${INPUT_DIGEST:-}${INPUT_ACTOR:-}" ]; then
  [ "${INPUT_HEAD:-}" = "$head" ] && [ "${INPUT_DIGEST:-}" = "$digest" ] && [ "${INPUT_ACTOR:-}" = "human:$author_login" ] ||
    refuse input "head, digest, and actor are not what the comment says: give none of them, or all three as the job that asked first gave them, with actor as human: and its approver"
fi

# 2. The list, as the default branch has it now: without a ref, GitHub takes
# that branch. The ID says who it is, since a login can change hands. The
# login has to fit as well, since it is what people read who review the list.
fetch "repos/$GITHUB_REPOSITORY/contents/$approvers" ||
  refuse unavailable "there is no list of approvers, $approvers on the default branch, or GitHub did not give it (permission contents: read?)"
# Where a key stands twice in an object, jq takes the last one, and who
# reviews the list can have read the first. Read piece by piece, the list then
# has more values than it has as a whole.
pieces=$(jq -rj '.content | gsub("[\\r\\n]"; "") | @base64d' "$answer" 2>/dev/null |
  jq -n --stream '[inputs | select(length == 2)] | length' 2>/dev/null) || pieces=0
matches "$pieces" '^[0-9]+$' || pieces=0
listed=$(jq -rs --argjson pieces "$pieces" --arg path "$approvers" --arg id "$author_id" --arg login "$author_login" "$common"'
  if length != 1 or (.[0] | type) != "object" or .[0].type != "file" or .[0].path != $path or .[0].encoding != "base64"
    or (.[0].content | type) != "string" then "unreadable"
  else .[0].content | gsub("[\\r\\n]"; "") | @base64d | fromjson |
    if type != "object" or keys != ["approvers", "version"] or .version != 1 or (.approvers | type) != "array"
      or any(.approvers[]; type != "object" or keys != ["id", "login"] or (.id | id | not) or (.login | type) != "string"
        or (.login | test("\\A[A-Za-z0-9][A-Za-z0-9_-]{0,99}\\z") | not)) then "unreadable"
    elif ([tostream | select(length == 2)] | length) != $pieces then "twice"
    elif (.approvers | length) == 0 then "empty"
    elif any(.approvers[]; (.id | is($id)) and (.login | ascii_downcase) == ($login | ascii_downcase)) then "ok"
    elif any(.approvers[]; .id | is($id)) then "renamed"
    else "stranger" end
  end
' "$answer" 2>/dev/null) || listed=unreadable
case $listed in
  ok) ;;
  empty) refuse approvers "the list of approvers, $approvers on the default branch, is empty: nobody can approve with a comment" ;;
  twice) refuse approvers "the list of approvers, $approvers on the default branch, has a key twice in one object, so it says two things: nobody can approve with a comment until it is corrected" ;;
  renamed) refuse not-listed "the list of approvers, $approvers on the default branch, has the author of the comment under another login. Correct it there: ID and login both have to fit" ;;
  stranger) refuse not-listed "the author of the comment is not on the list of approvers, $approvers on the default branch" ;;
  *) refuse approvers "the list of approvers, $approvers on the default branch, cannot be read. It is an object with version 1 and approvers, each with login and id (a number), and nothing else" ;;
esac

# 3. The comment, as it is now. One that was edited or deleted since is an
# approval that was taken back. The field for an app has to be there: without
# it nobody can tell that there was none.
fetch "repos/$GITHUB_REPOSITORY/issues/comments/$comment" ||
  refuse unavailable "GitHub did not give the comment again: it was deleted, or the job may not read it (permission pull-requests: read?)"
still=$(jq -rs --slurpfile event "$GITHUB_EVENT_PATH" --arg id "$comment" --arg who "$author_id" --arg issue "/repos/$GITHUB_REPOSITORY/issues/$number" "$common"'
  if length != 1 or (.[0] | type) != "object" then "unreadable" else
    .[0] |
    if (.id | is($id) | not) or (.issue_url | type) != "string" or (.issue_url | endswith($issue) | not)
      or (.user | person | not) or (.user.id | is($who) | not) or .user.type != "User"
      or (.created_at | type) != "string" or (.updated_at | type) != "string"
      or (has("performed_via_github_app") | not) then "unreadable"
    elif .performed_via_github_app != null then "app"
    elif .body != $event[0].comment.body or .created_at != .updated_at then "edited"
    else "ok" end
  end
' "$answer" 2>/dev/null) || still=unreadable
case $still in
  ok) ;;
  app) refuse app "$an_app" ;;
  edited) refuse edited "the comment was edited since it was written, and only a comment as it was written is an approval: write a new one" ;;
  *) refuse unreadable "what GitHub says about the comment cannot be read" ;;
esac

# all of a list that comes in pages, each an object that also says how many
# there are. A list that lacks one of them is "cut", whatever was in it.
whole='
  def all_of($key):
    if length == 0 or any(.[]; type != "object" or (.total_count | type) != "number" or (.[$key] | type) != "array") then "unreadable"
    else .[0].total_count as $count | [.[][$key][]] |
      if any(.[]; type != "object" or (.id | id | not)) then "unreadable"
      elif (map(.id) | unique | length) != $count then "cut"
      else . end
    end;
'

# 4. Every run of the plan for that commit: who started one does not approve.
# Runs of a fork can have the same commit, and are nobody of this repository
# and no plan of it, so they are left out. One that has not ended can have
# another answer.
limit=$all_pages fetch --paginate "repos/$GITHUB_REPOSITORY/actions/workflows/$plan_workflow/runs?event=pull_request&head_sha=$head&per_page=100" ||
  refuse unavailable "GitHub did not give the runs of the workflow $plan_workflow (permission actions: read? Is it the name of the file?)"
plan=$(jq -rs --arg head "$head" --arg number "$number" --arg repo "$GITHUB_REPOSITORY_ID" --arg self "$self" "$common$whole"'
  all_of("workflow_runs") | if type == "string" then . else
    if any(.[]; .event != "pull_request" or .head_sha != $head) then "unreadable" else
      map(select((.head_repository | type) == "object" and (.head_repository.id | is($repo)))) |
      if length == 0 then "none"
      elif any(.[]; (.status | type) != "string" or (.run_started_at | type) != "string"
        or (.run_started_at | test("\\A[0-9]{4}-[0-9]{2}-[0-9]{2}T[0-9]{2}:[0-9]{2}:[0-9]{2}Z\\z") | not)
        or (.pull_requests | type) != "array" or any(.pull_requests[]; type != "object" or (.number | id | not))) then "unreadable"
      elif any(.[]; .status != "completed") then "running"
      elif any(.[]; (.actor | person | not) or (.triggering_actor | person | not)) then "who"
      elif $self != "true" and any(.[]; any(.actor, .triggering_actor; of_the_job)) then "job"
      else
        ([.[] | .actor.id, .triggering_actor.id] | unique | map(tostring) | join(" ")) as $starters |
        map(select(any(.pull_requests[]; .number | is($number)))) |
        if length == 0 then "none" else max_by([.run_started_at, .id]) | "ok \(.id) \(.run_started_at) \($starters)" end
      end
    end
  end
' "$answer" 2>/dev/null) || plan=unreadable
case $plan in
  "ok "*) read -r _ run started starters <<<"$plan" ;;
  none) refuse no-plan "GitHub has no plan of commit $head for this pull request by the workflow $plan_workflow. A fork is not applied. Otherwise approve the plan of the last commit" ;;
  running) refuse running "a plan of commit $head has not ended yet: wait for it, read it, and write a new comment" ;;
  job) refuse job "the start of a plan of this commit $nobody. Otherwise push to the pull request as a person, which makes a new plan" ;;
  who) refuse who "GitHub does not say who started a plan of this commit, so nobody can tell whether the approver is someone else" ;;
  cut) refuse unavailable "GitHub did not give all runs of the plan of this commit, so nobody can tell whether the approver started one of them: try again with a new comment, or push a new commit" ;;
  *) refuse unreadable "what GitHub says about the plans of this commit cannot be read" ;;
esac
# Before anything that the change made is looked at.
if [ "$self" != true ] && [[ " $starters " == *" $author_id "* ]]; then
  refuse self "the approver started a plan of this commit: someone else has to approve. Where one person works alone, the input self-approval: \"true\" allows it"
fi

# 5. The plan that this workflow knows: the report of the run that started
# last. Code of the change ran in the job that made it, so it is no proof, and
# the digest that counts is the one that the apply computes. It finds a line
# of another plan before anything is applied. A run that was started again has
# the time of the last start. Should GitHub still list what an earlier attempt
# left, it is older than that, and no answer of the last attempt.
limit=$all_pages fetch --paginate "repos/$GITHUB_REPOSITORY/actions/runs/$run/artifacts?name=$artifact&per_page=100" ||
  refuse unavailable "GitHub did not say what the plan left (permission actions: read?)"
made=$(jq -rs --arg name "$artifact" --arg started "$started" --argjson most "$most_packed" "$common$whole"'
  all_of("artifacts") | if type == "string" then . else
    if any(.[]; .name != $name or (.expired | type) != "boolean" or (.size_in_bytes | type) != "number" or (.created_at | type) != "string"
      or (.created_at | test("\\A[0-9]{4}-[0-9]{2}-[0-9]{2}T[0-9]{2}:[0-9]{2}:[0-9]{2}Z\\z") | not)) then "unreadable"
    else map(select((.expired | not) and .created_at >= $started)) |
      if length == 0 then "none"
      else max_by([.created_at, .id]) | if .size_in_bytes > $most then "large" else "ok \(.id)" end end
    end
  end
' "$answer" 2>/dev/null) || made=unreadable
gone="the last plan of this commit left no report, or GitHub does not keep it any more: plan again, and approve that plan"
case $made in
  "ok "*) made=${made#ok } ;;
  none) refuse no-plan "$gone" ;;
  large) refuse plan-report "the artifact of the plan is larger than a report is" ;;
  cut) refuse unavailable "GitHub did not give the whole list of what the plan left: try again with a new comment" ;;
  *) refuse unreadable "what GitHub says about the artifact of the plan cannot be read" ;;
esac

# The artifact is a zip that the change could have made. Its size is bounded
# before and after it is unpacked, one entry of it is read, by its whole name,
# and it is read as a stream: nothing of it becomes a file. The download is
# read through take, which stops at the bound.
unzip() { env -u UNZIP -u UNZIPOPT -u ZIPINFO -u ZIPINFOOPT unzip "$@" 2>/dev/null </dev/null; }
type -P unzip >/dev/null || refuse runner "command approval needs unzip to read the plan"
code=0
limit=$all_pages take "$most_packed" "$answer" "repos/$GITHUB_REPOSITORY/actions/artifacts/$made/zip" || code=$?
[ "$code" != 124 ] || late
size=$(size_of "$answer") || refuse runner "this machine does not say how long the artifact of the plan is, and one without an end is not read"
# Before what gh said of its end: it ends badly where the rest is not read.
[ "$size" -le "$most_packed" ] || refuse plan-report "the artifact of the plan is larger than a report is"
[ "$code" = 0 ] || refuse unavailable "GitHub did not give the artifact of the plan"
bad_zip="the artifact of the plan cannot be read: it has to have the report as one plain file, $entry, at its top"
names=$(unzip -Z1 "$answer") || refuse plan-report "$bad_zip"
[ "$(grep -cxF -e "$entry" <<<"$names")" = 1 ] || refuse plan-report "$bad_zip"
# A line as ls writes it. What is a link or a directory begins with a letter.
kind=$(unzip -Zs "$answer" "$entry") || refuse plan-report "$bad_zip"
[[ $kind == [-?]* && $kind != *$'\n'* ]] || refuse plan-report "$bad_zip"
report=$(unzip -p "$answer" "$entry" | head -c $((most_unpacked + 1)) | jq -rs --arg head "$head" --arg digest "$digest" '
  if length != 1 or (.[0] | type) != "object" then "unreadable" else
    .[0] |
    if .schema_version != "1" or .command != "plan" or (.result | type) != "string" then "unreadable"
    elif .head_sha != $head then "head"
    elif .result != "ok" and .result != "blocked" then "result"
    elif (.transaction | type) != "object" or .transaction.plan_digest != $digest then "digest"
    else "ok" end
  end
' 2>/dev/null) || report=unreadable
case $report in
  ok) ;;
  head) refuse plan-report "the report of the plan is of another commit than the comment names, or of none" ;;
  result) refuse plan-result "the plan of this commit did not end with something to apply" ;;
  digest) refuse digest "the digest of the comment is not that of the last plan of this commit: read that plan, and approve it with the line that its comment shows" ;;
  *) refuse plan-report "the report of the plan is not one of tfbraid plan, or it is larger than a report is" ;;
esac

said="ok $author_id:$author_login"
