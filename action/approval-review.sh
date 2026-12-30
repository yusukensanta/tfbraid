# shellcheck shell=bash
# The approval of a run by the reviewers of its environment, as a part of
# approval.sh, which reads this file in a run on workflow_run (ADR 0009).
# GitHub started that run at the end of a plan, so its file is the one of the
# default branch and the commit is from its event.

[ -z "${INPUT_PLAN_WORKFLOW:-}" ] ||
  refuse input "plan-workflow is for an approval by a comment: in a run on workflow_run, GitHub names the plan"
[ -z "${INPUT_MERGE_METHOD:-}" ] ||
  refuse input "merge-method is for an approval by a comment, which says whether it approves a merge: after a review, the job that merges takes the method from the comment of the plan"
environment=${INPUT_ENVIRONMENT:-}
matches "$environment" '^[A-Za-z0-9][A-Za-z0-9 ._/-]{0,200}$' ||
  refuse input "set environment to the name of the environment that this job names, whose reviewers approve"
head=${INPUT_HEAD:-}
matches "$head" '^([0-9a-f]{40}|[0-9a-f]{64})$' ||
  refuse input "set head to the commit that was planned, with all 40 or 64 digits of its ID, from the job that posted the plan"
number=${INPUT_PR:-}
[[ $number == "${GITHUB_REPOSITORY:?}#"* ]] && number=${number#"$GITHUB_REPOSITORY#"} && matches "$number" "$pull_number" ||
  refuse input "set pr to a pull request of this repository, as owner/repo#number"

# The plan that this run answers: who pushed or opened, and who started that
# run again if someone did. The event has both as they were when it ended. It
# also lists the open pull requests with that commit or branch, and the one to
# apply has to be among them: the author of another one is another person. An
# empty list is a refusal. GitHub names no pull request of a fork, and none
# that was closed by then; and a workflow that takes the number from this list,
# as it should, never comes here without one.
plan=$(jq -r --arg head "$head" --arg number "$number" --arg repo "$GITHUB_REPOSITORY_ID" --arg self "$self" "$common"'
  .workflow_run as $run | .repository.id as $own |
  if ($run | type) != "object" or ($own | is($repo) | not) then "unreadable"
  elif $run.event != "pull_request" then "event"
  elif ($run.head_repository | type) != "object" or ($run.head_repository.id | is($repo) | not) then "fork"
  elif $run.head_sha != $head then "head"
  elif ($run.pull_requests | type) != "array" or any($run.pull_requests[]; type != "object" or (.number | id | not)) then "unreadable"
  elif any($run.pull_requests[]; .number | is($number)) | not then "number"
  elif ($run.actor | person | not) or ($run.triggering_actor | person | not) then "who"
  elif $self != "true" and any($run.actor, $run.triggering_actor; of_the_job) then "job"
  else "ok \($run.actor.id) \($run.triggering_actor.id)" end
' "${GITHUB_EVENT_PATH:?}" 2>/dev/null) || plan=unreadable
case $plan in
  "ok "*) starters=${plan#ok } ;;
  event) refuse event "the run that this one answers was not started by a pull request" ;;
  fork) refuse fork "the plan is of a pull request from another repository, or GitHub does not say from which: a fork is not applied" ;;
  head) refuse input "the plan that this run answers is of another commit than head names" ;;
  number) refuse input "the plan that this run answers is not of the pull request that pr names, or GitHub names none for it" ;;
  job) refuse job "the start of the plan $nobody. Otherwise push to the pull request as a person, which makes a new plan" ;;
  who) refuse who "GitHub does not say who started the plan, so nobody can tell whether the approver is someone else" ;;
  *) refuse unreadable "the event of this run cannot be read as the end of a plan of this repository" ;;
esac

# 2. The approvals of this run. The list has no times, so nobody can say which
# of two entries is the later one: one rejection for the environment refuses.
# Every page counts, and an entry of another form refuses, whatever it is of.
limit=$all_pages fetch --paginate "repos/$GITHUB_REPOSITORY/actions/runs/$GITHUB_RUN_ID/approvals" ||
  refuse unavailable "GitHub did not say who approved this run (permission actions: read?)"
said=$(jq -rs --arg environment "$environment" "$common"'
  if length == 0 or any(.[]; type != "array") then "unreadable" else
    add |
    if any(.[]; type != "object" or (.state | type) != "string" or (.environments | type) != "array"
      or any(.environments[]; type != "object" or (.name | type) != "string")) then "unreadable" else
      map(select(any(.environments[]; .name == $environment))) |
      if length == 0 then "none"
      elif any(.[]; .state == "rejected") then "rejected"
      elif any(.[]; .state == "skipped") then "skipped"
      elif any(.[]; .state != "approved") then "undecided"
      elif any(.[]; (.user | person | not) or .user.type != "User" 
        or (.user.login | test("\\A[A-Za-z0-9][A-Za-z0-9_-]{0,99}\\z") | not)) then "who"
      else "ok " + (map("\(.user.id):\(.user.login)") | join(" ")) end
    end
  end
' "$answer" 2>/dev/null) || said=unreadable
case $said in
  "ok "*) ;;
  none) refuse not-approved "nobody approved this run: GitHub started the job, and has no approval of it for the environment \"$environment\". Either the environment has no required reviewers, or it was never made and GitHub made it without any rule, or its name is written in another way here. In a private repository, required reviewers need GitHub Enterprise. Set the reviewers and plan again. Where there can be none, start the apply by hand, as docs/usage/github-actions.md of tfbraid says under Apply by hand: whoever may write to the repository can do that. The other way is a comment, as the same page says under Approve with a comment" ;;
  rejected) refuse rejected "this run was rejected for the environment \"$environment\"" ;;
  # GitHub records this where an administrator starts a waiting job. Its
  # documentation of the answer does not name the state; the trial showed it.
  skipped) refuse skipped "nobody approved this run: an administrator started the job and skipped the rules of the environment \"$environment\". That is no approval, and it counts against the run, whatever else was said: plan again, and let a reviewer approve the new run with Review deployments" ;;
  undecided) refuse undecided "GitHub has an answer for the environment \"$environment\" that is neither an approval nor a rejection. It counts against the run, whatever else was said: plan again, which makes a new run to approve" ;;
  who) refuse who "GitHub names no person as the approver: an app, or nobody. Only the approval of a user counts, and another entry counts against the run, whatever else was said: plan again, which makes a new run to approve" ;;
  *) refuse unreadable "what GitHub says about the approvals of this run cannot be read" ;;
esac
