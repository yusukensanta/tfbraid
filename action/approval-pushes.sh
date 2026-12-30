# shellcheck shell=bash
# Who pushed to a branch, as GitHub tells it. For approval.sh, which sets
# token and answer, a file, and for e2e/pushes.sh, which asks the real GitHub.

# call, which asks GitHub and ends a call that hangs.
# shellcheck source=action/github.sh
. "$(dirname "${BASH_SOURCE[0]}")/github.sh"

# The programs of an approval answer with one line, whose first word is theirs.
# An ID is a number, and written as one is: digits, without a fraction or an
# exponent. In another form, one ID could pass for two. IDs are compared as
# that text.
common='
  def id: type == "number" and (tostring | test("\\A[1-9][0-9]{0,15}\\z"));
  def is($other): id and tostring == $other;
  def person: type == "object" and (.id | id) and (.login | type) == "string";
  def of_the_job: (.login | ascii_downcase) == "github-actions[bot]";
'

most_pushes=1000
most_answer=8388608 # bytes, several times what so many entries have

# who_pushed BRANCH HEAD: sets pushed, to "ok" with the IDs of everyone who
# pushed to BRANCH, given as it stands in a URL. Else to one word for why the
# list does not say it: unknown, late, long, none, who, head, part, fault, or
# unreadable. late is a list that GitHub did not give in time, and fault a
# machine that does not say how long the answer is. It prints nothing, and is
# not called in $( ): the script that is told to end can then end the call.
who_pushed() {
  local branch=$1 head=$2 code=0 size
  pushed=""
  limit=$all_pages take "$most_answer" "$answer" --paginate "repos/$GITHUB_REPOSITORY/activity?ref=refs%2Fheads%2F$branch&per_page=100" || code=$?
  if [ "$code" = 124 ]; then
    pushed=late
  elif ! size=$(size_of "$answer"); then
    pushed=fault
  elif [ "$size" -gt "$most_answer" ]; then
    pushed=long
  elif [ "$code" != 0 ]; then
    pushed=unknown
  fi
  [ -z "$pushed" ] || return 0
  pushed=$(jq -rs --arg head "$head" --arg ref "refs%2Fheads%2F$branch" --argjson most "$most_pushes" "$common"'
    def commit: type == "string" and test("\\A(?:[0-9a-f]{40}|[0-9a-f]{64})\\z");
    def nothing: test("\\A0+\\z");
    if length == 0 or any(.[]; type != "array") then "unreadable" else
      add |
      if length > $most then "long"
      elif length == 0 then "none"
      elif any(.[]; type != "object" or (.ref | @uri) != $ref or (.activity_type | type) != "string"
        or (.before | commit | not) or (.after | commit | not) or (.activity_type == "branch_deletion") != (.after | nothing)) then "unreadable"
      elif any(.[]; .actor | person | not) then "who"
      elif any(.[]; .after == $head) | not then "head"
      elif (any(.[]; .before | nothing) | not) or (map(.before | select(nothing | not)) - map(.after)) != [] then "part"
      else "ok " + (map(select(.activity_type != "branch_deletion") | .actor.id | tostring) | unique | join(" ")) end
    end
  ' "$answer" 2>/dev/null) || pushed=unreadable
}
