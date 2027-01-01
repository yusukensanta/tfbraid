//go:build !windows

package action

import (
	"strings"
	"testing"
)

// An apply with a digest names the commit that was approved. Nothing stands
// in for it: not what is checked out, and not the head of the pull request as
// the event has it. tfbraid is given what head has, and refuses all but the
// commit itself (TestTheBinaryRefusesAHeadWithADigest).
func TestRunApplyWithDigestNeedsTheCommit(t *testing.T) {
	t.Parallel()
	for name, set := range map[string]map[string]string{
		"no head":                          {},
		"the head of the event":            {"PR_HEAD_SHA": approvedCommit, "PR_NUMBER": "7"},
		"HEAD":                             {"INPUT_HEAD": "HEAD"},
		"a branch":                         {"INPUT_HEAD": "main"},
		"the ref of the pull request":      {"INPUT_HEAD": "refs/pull/7/head"},
		"a short ID":                       {"INPUT_HEAD": approvedCommit[:12]},
		"an ID with something behind it":   {"INPUT_HEAD": approvedCommit + "~1"},
		"an ID in capitals":                {"INPUT_HEAD": strings.ToUpper(approvedCommit)},
		"an ID of another length":          {"INPUT_HEAD": approvedCommit + "0"},
		"an ID with a line break and more": {"INPUT_HEAD": approvedCommit + "\nmain"},
	} {
		t.Run(name, func(t *testing.T) {
			t.Parallel()
			a := newAction(t, "apply")
			a.env["INPUT_DIGEST"] = approvedDigest
			for k, v := range set {
				a.env[k] = v
			}
			out, code := a.run()
			if args := a.read("args"); code != 0 || !strings.Contains(args, " -head "+a.env["INPUT_HEAD"]+" ") {
				t.Errorf("exit %d, arguments of tfbraid: %q\n%s", code, args, out)
			}
		})
	}

	a := newAction(t, "apply")
	a.env["INPUT_DIGEST"], a.env["INPUT_HEAD"], a.env["PR_HEAD_SHA"] = approvedDigest, approvedCommit, strings.Repeat("9", 40)
	if out, code := a.run(); code != 0 {
		t.Fatalf("exit %d\n%s", code, out)
	}
	if args := a.read("args"); !strings.Contains(args, " -head "+approvedCommit+" ") || !strings.Contains(args, " -digest "+approvedDigest+" ") || strings.Contains(args, "-auto-approve") {
		t.Errorf("arguments of tfbraid: %s", args)
	}
	// SHA-256 repositories have longer IDs.
	long := newAction(t, "apply")
	long.env["INPUT_DIGEST"], long.env["INPUT_HEAD"] = approvedDigest, strings.Repeat("0123456789abcdef", 4)
	if out, code := long.run(); code != 0 || !strings.Contains(long.read("args"), " -head "+strings.Repeat("0123456789abcdef", 4)+" ") {
		t.Errorf("exit %d\n%s", code, out)
	}

	// Without a digest nobody approved a commit: a plan, and an apply of
	// whatever the plan is, take the head of the event, or what is checked out.
	for _, command := range []string{"plan", "apply"} {
		for head, set := range map[string]map[string]string{
			"HEAD":                  {},
			strings.Repeat("9", 40): {"PR_HEAD_SHA": strings.Repeat("9", 40), "PR_NUMBER": "7"},
			"some-branch":           {"INPUT_HEAD": "some-branch", "PR_HEAD_SHA": strings.Repeat("9", 40)},
		} {
			a := newAction(t, command)
			a.env["INPUT_AUTO_APPROVE"] = "true"
			for k, v := range set {
				a.env[k] = v
			}
			if out, code := a.run(); code != 0 || !strings.Contains(a.read("args"), " -head "+head+" ") {
				t.Errorf("%s with %v: exit %d, arguments %q\n%s", command, set, code, a.read("args"), out)
			}
		}
	}
}

// The plan gives the commit that it was made of as an output, beside the
// digest: the two that an approval passes on to the apply.
func TestRunGivesTheCommitOfThePlan(t *testing.T) {
	t.Parallel()
	a := newAction(t, "plan")
	if out, code := a.run(); code != 0 {
		t.Fatalf("exit %d\n%s", code, out)
	}
	if output := a.read("output"); !strings.Contains(output, "commit="+approvedCommit+"\n") || !strings.Contains(output, "digest="+approvedDigest+"\n") {
		t.Errorf("outputs:\n%s", output)
	}
	// Only an ID becomes an output, whatever a report says.
	bad := newAction(t, "plan")
	bad.report(`{"schema_version": "1", "command": "plan", "result": "ok", "head_sha": "main\nresult=ok"}`)
	if out, code := bad.run(); code != 0 || !strings.Contains(bad.read("output"), "commit=\n") {
		t.Errorf("exit %d, outputs:\n%s\n%s", code, bad.read("output"), out)
	}
}
