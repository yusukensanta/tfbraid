package tx

import (
	"fmt"
	"os"
	"path/filepath"
	"reflect"
	"strconv"
	"strings"
	"testing"

	"github.com/yusukensanta/tfbraid/internal/coord"
	"github.com/yusukensanta/tfbraid/internal/registry"
	"github.com/yusukensanta/tfbraid/internal/report"
)

// The tests of this file are about what a landing asks first (issue 90): that
// the apply of the transaction is finished, and that the base branch has its
// change (DESIGN.md 13.7, "Landing"). The first ones need no engine.

// landScene is a repository with a base branch and a pull request that was
// applied on it: base and head are what its transaction recorded.
type landScene struct {
	t          *testing.T
	repo       string
	base, head string
}

func newLandScene(t *testing.T) *landScene {
	t.Helper()
	s := &landScene{t: t}
	s.repo = gitRepo(t, `
echo a0 > a; echo b0 > b; git add -A; git commit -q -m base
git checkout -q -b pr; echo a1 > a; git commit -q -a -m one; echo b1 > b; git commit -q -a -m two; git checkout -q main`)
	s.base, s.head = s.git("rev-parse main"), s.git("rev-parse pr")
	return s
}

func (s *landScene) git(args string) string {
	s.t.Helper()
	return gitScript(s.t, s.repo, "git "+args)
}

func (s *landScene) script(script string) {
	s.t.Helper()
	gitScript(s.t, s.repo, script)
}

func (s *landScene) tx(id string) registry.Tx {
	return registry.Tx{ID: id, PRRef: "o/r#7", BaseSHA: s.base, HeadSHA: s.head}
}

// mergeScripts bring the pull request into main. moved is a commit that the
// base branch got first, so that a rebase makes other commits.
var mergeScripts = map[string]string{
	"merge commit": "git merge -q --no-ff --no-edit pr",
	"fast-forward": "git merge -q --ff-only pr",
	"squash":       "git merge -q --squash pr; git commit -q -m squashed",
	"rebase":       "echo m > moved; git add -A; git commit -q -m moved; git checkout -q -b rebased pr; git rebase -q main; git checkout -q main; git merge -q --ff-only rebased",
}

// Whether the base branch has a change, by how it was merged and by what the
// base branch got since.
func TestMergeOf(t *testing.T) {
	for how, merge := range mergeScripts {
		for since, script := range map[string]string{
			"nothing since":         "true",
			"the same lines since":  "echo a2 > a; echo b2 > b; git commit -q -a -m later; echo a3 > a; git commit -q -a -m later",
			"taken out again since": "echo a0 > a; echo b0 > b; git commit -q -a -m back",
		} {
			t.Run(subtestName(how, since), func(t *testing.T) {
				s := newLandScene(t)
				s.script(merge + "\n" + script)
				if answer, why, err := (LandOptions{Dir: s.repo}).mergeOf(ctx, s.tx("A"), s.git("rev-parse main")); answer != mergeFound || err != nil {
					t.Errorf("%d, %s, %v", answer, why, err)
				}
				// The base commit of a retry after the merge has the change,
				// and may be the only commit that shows it.
				late := s.tx("A")
				late.BaseSHA = s.git("rev-parse main")
				if since == "nothing since" {
					s.script("echo a9 > a; echo b9 > b; git commit -q -a -m later")
					if answer, why, err := (LandOptions{Dir: s.repo}).mergeOf(ctx, late, s.git("rev-parse main")); answer != mergeFound || err != nil {
						t.Errorf("with a base commit that has the change: %d, %s, %v", answer, why, err)
					}
				}
			})
		}
	}

	absent := map[string]string{
		"not merged":              "true",
		"not merged, base moved":  "echo m > moved; git add -A; git commit -q -m moved",
		"the same lines, another": "echo a5 > a; git commit -q -a -m other",
		"a part of it":            "echo a1 > a; git commit -q -a -m part",
		"merged with edits":       "echo a1 > a; echo b7 > b; git commit -q -a -m edited",
	}
	for name, script := range absent {
		t.Run(name, func(t *testing.T) {
			s := newLandScene(t)
			s.script(script)
			if answer, why, err := (LandOptions{Dir: s.repo}).mergeOf(ctx, s.tx("A"), s.git("rev-parse main")); answer != mergeAbsent || err != nil {
				t.Errorf("%d, %s, %v", answer, why, err)
			}
		})
	}
	// A checkout from before the base commit of the apply.
	s := newLandScene(t)
	s.script("git commit -q --allow-empty -m newer")
	tx := s.tx("A")
	tx.BaseSHA = s.git("rev-parse main")
	if answer, why, err := (LandOptions{Dir: s.repo}).mergeOf(ctx, tx, s.base); answer != mergeAbsent || err != nil {
		t.Errorf("an old checkout: %d, %s, %v", answer, why, err)
	}
}

// What the clone lacks is never read as "not merged", and the answer says
// what would make the check possible.
func TestMergeOfCannotTell(t *testing.T) {
	s := newLandScene(t)
	// The change is in the history and not to be seen at its end: only a
	// clone with all of it can tell.
	s.script("echo m > moved; git add -A; git commit -q -m moved\n" + mergeScripts["squash"] + "\necho a2 > a; git commit -q -a -m later")
	main := s.git("rev-parse main")
	clone := func(args string) string {
		dir := filepath.Join(t.TempDir(), "clone")
		gitScript(t, s.repo, "git clone -q "+args+" file://"+s.repo+" "+dir)
		return dir
	}
	oldTx := s.tx("A")
	oldTx.HeadSHA = ""
	noBase := s.tx("A")
	noBase.BaseSHA = strings.Repeat("1", 40)
	shallow := clone("--depth 1 --no-single-branch")
	for name, tt := range map[string]struct {
		dir, commit string
		tx          registry.Tx
		why         []string
	}{
		"no checkout":            {t.TempDir(), "", s.tx("A"), []string{"no commit of the base branch"}},
		"no head recorded":       {s.repo, main, oldTx, []string{"does not say which commit"}},
		"no base in the clone":   {s.repo, main, noBase, []string{"does not have the base commit"}},
		"the head is not there":  {clone("--single-branch --branch main"), main, s.tx("A"), []string{s.head, "git fetch origin " + s.head, "refs/pull/<number>/head"}},
		"shallow, with the head": {shallow, main, s.tx("A"), []string{"shallow", "--unshallow", "fetch-depth: 0"}},
		"shallow, without it":    {clone("--depth 1"), main, s.tx("A"), []string{s.head, "shallow", "fetch-depth: 0"}},
	} {
		answer, why, err := (LandOptions{Dir: tt.dir}).mergeOf(ctx, tt.tx, tt.commit)
		if answer != mergeUnknown || err != nil {
			t.Errorf("%s: %d, %v", name, answer, err)
		}
		for _, text := range tt.why {
			if !strings.Contains(why, text) {
				t.Errorf("%s: %q lacks %q", name, why, text)
			}
		}
	}
	// What it says to do works.
	gitScript(t, shallow, "git fetch -q --unshallow")
	if answer, why, err := (LandOptions{Dir: shallow}).mergeOf(ctx, s.tx("A"), main); answer != mergeFound || err != nil {
		t.Errorf("after git fetch --unshallow: %d, %s, %v", answer, why, err)
	}
	// A shallow clone that shows the change proves it.
	if answer, _, err := (LandOptions{Dir: clone("--depth 5 --no-single-branch")}).mergeOf(ctx, s.tx("A"), main); answer != mergeFound || err != nil {
		t.Errorf("a shallow clone that has the change: %d, %v", answer, err)
	}
}

// The search has a bound, and what is beyond it is not known.
func TestMergeOfIsBounded(t *testing.T) {
	s := newLandScene(t)
	var in strings.Builder
	for i := range maxMergeSearch + 1 {
		from := ""
		if i == 0 {
			from = "from " + s.base + "\n"
		}
		fmt.Fprintf(&in, "commit refs/heads/main\ncommitter t <t@example.invalid> %d +0000\ndata 1\nx\n%s\n", 1700000000+i, from)
	}
	file := filepath.Join(t.TempDir(), "import")
	if err := os.WriteFile(file, []byte(in.String()), 0o600); err != nil {
		t.Fatal(err)
	}
	s.script("git fast-import --quiet < " + file)
	ends := s.git("rev-parse main")
	commits, whole, err := sinceApply(ctx, s.repo, s.base, ends)
	if err != nil || whole || len(commits) != maxMergeSearch+1 || commits[0] != ends || commits[1] != s.base {
		t.Fatalf("%d commits, whole %t, %v", len(commits), whole, err)
	}
	if answer, why, err := (LandOptions{Dir: s.repo}).mergeOf(ctx, s.tx("A"), ends); answer != mergeUnknown || err != nil || !strings.Contains(why, "first "+strconv.Itoa(maxMergeSearch)) {
		t.Errorf("%d, %s, %v", answer, why, err)
	}
	if _, whole, err := sinceApply(ctx, s.repo, s.git("rev-parse main~1"), ends); err != nil || !whole {
		t.Errorf("a short history: whole %t, %v", whole, err)
	}
}

// refusedLanding checks that a landing was refused with the finding, and that
// nothing changed in the registry.
func refusedLanding(t *testing.T, c coord.Coordinator, opt LandOptions, code string) report.Finding {
	t.Helper()
	opt.Coordinator = c
	before := loaded(t, c)
	rep, err := Land(ctx, opt)
	if err != nil || rep.Result != report.Blocked || rep.ExitCode() != 3 {
		t.Fatalf("want a landing that is refused with %s: %+v, %v", code, rep, err)
	}
	if after := loaded(t, c); !reflect.DeepEqual(after, before) {
		t.Errorf("a landing that was refused changed the registry")
	}
	for _, f := range rep.Findings {
		if f.Code == code && f.Blocking {
			return f
		}
	}
	t.Fatalf("no blocking %s: %s", code, findingsOf(rep))
	return report.Finding{}
}

// landedNote checks that a landing went through with one note, and returns it.
func landedNote(t *testing.T, c coord.Coordinator, opt LandOptions, code string) report.Finding {
	t.Helper()
	opt.Coordinator = c
	rep, err := Land(ctx, opt)
	if err != nil || rep.Result != report.OK || rep.Transaction.Status != "LANDED" || len(rep.Findings) != 1 ||
		rep.Findings[0].Code != code || rep.Findings[0].Blocking {
		t.Fatalf("want a landing with the note %s: %+v, %v", code, rep, err)
	}
	return rep.Findings[0]
}

// A change that is certainly not in the base branch does not land, before
// anything is settled: the engine is not there, and is not asked for. The
// flag lands it, and the report says so.
func TestLandRefusesWhatIsNotMerged(t *testing.T) {
	s, c := newLandScene(t), logOf(t)
	s.git("update-ref refs/remotes/origin/main main")
	s.git("remote add origin " + s.repo)
	applied(t, c, s.tx("A"))
	opt := LandOptions{Dir: s.repo, TxID: "A", Engine: noEngine}
	f := refusedLanding(t, c, opt, "NOT_MERGED")
	for _, text := range []string{"transaction A", s.base[:12], s.head[:12], `"tfbraid rollback A"`, "-unmerged", "fetch the base branch"} {
		if !strings.Contains(f.Message, text) {
			t.Errorf("the message lacks %q: %s", text, f.Message)
		}
	}
	if want := []report.Action{{Action: "fetch"}, {Action: "ask_human"}}; !reflect.DeepEqual(f.NextActions, want) {
		t.Errorf("next actions %+v", f.NextActions)
	}
	opt.Base = "origin/main"
	if f := refusedLanding(t, c, opt, "NOT_MERGED"); !reflect.DeepEqual(f.NextActions[0].Command, []string{"git", "fetch", "origin", "+refs/heads/main:refs/remotes/origin/main"}) {
		t.Errorf("next actions %+v", f.NextActions)
	}
	var log strings.Builder
	opt.Unmerged, opt.SkipOutputs, opt.Log = true, true, &log
	if f := landedNote(t, c, opt, "NOT_MERGED"); !strings.Contains(f.Message, "because -unmerged was given") || !strings.Contains(log.String(), "-unmerged") {
		t.Errorf("%s; log %s", f.Message, log.String())
	}

	// The other flag is no word about the merge.
	applied(t, c, s.tx("B"))
	refusedLanding(t, c, LandOptions{Dir: s.repo, TxID: "B", SkipOutputs: true, Unfinished: true}, "NOT_MERGED")
}

// Where the clone cannot tell, the landing goes on, with a note and a line of
// the log that say how to make the check possible. So does that of a
// transaction whose record lacks what the check needs.
func TestLandGoesOnWhereItCannotTell(t *testing.T) {
	s, c := newLandScene(t), logOf(t)
	dir := filepath.Join(t.TempDir(), "clone")
	gitScript(t, s.repo, "git clone -q --single-branch --branch main file://"+s.repo+" "+dir)
	for id, tx := range map[string]registry.Tx{"GONE": s.tx("GONE"), "BARE": {ID: "BARE"}} {
		applied(t, c, tx)
		var log strings.Builder
		f := landedNote(t, c, LandOptions{Dir: dir, TxID: id, SkipOutputs: true, Log: &log}, "NOT_MERGED")
		if !strings.Contains(f.Message, "could not be checked") || !strings.Contains(log.String(), "could not check") {
			t.Errorf("%s: %s; log %s", id, f.Message, log.String())
		}
		if id == "GONE" && (!strings.Contains(f.Message, "git fetch origin "+s.head) || !strings.Contains(log.String(), "git fetch origin "+s.head)) {
			t.Errorf("nothing says how to get the commit: %s; log %s", f.Message, log.String())
		}
		if tx, _ := loaded(t, c).Find(id); tx.LandedSHA != s.base {
			t.Errorf("%s landed with %q", id, tx.LandedSHA)
		}
	}
}

// A PARTIAL transaction does not land without the flag, with every finding
// that applies. A repair does: it has no retry, and no merge to wait for.
func TestLandRefusesWhatIsNotFinished(t *testing.T) {
	s, c := newLandScene(t), logOf(t)
	logTx(t, c, s.tx("A"), toPartial...)
	if err := c.RecordWrites(ctx, "A", 1, []coord.Write{
		{Address: "t.done", Action: "create", RollbackClass: "reversible", Outcome: "applied"},
		{Address: "t.not", Action: "create", RollbackClass: "reversible", Outcome: "not_started"},
		{Address: "t.failed", Action: "create", RollbackClass: "reversible", Outcome: "failed"},
	}); err != nil {
		t.Fatal(err)
	}
	opt := LandOptions{Dir: s.repo, TxID: "A", Engine: noEngine}
	refusedLanding(t, c, opt, "NOT_MERGED")
	f := refusedLanding(t, c, opt, "PARTIAL_APPLY")
	if got := strings.Join(f.Addresses, " "); got != "t.failed t.not" {
		t.Errorf("left: %s", got)
	}
	if want := []report.Action{{Action: "retry", Command: []string{"tfbraid", "apply", "-tx", "A"}}}; !reflect.DeepEqual(f.NextActions, want) {
		t.Errorf("next actions %+v", f.NextActions)
	}
	for _, text := range []string{"-unfinished", "for both -base and -head", `"tfbraid rollback A"`} {
		if !strings.Contains(f.Message, text) {
			t.Errorf("the message lacks %q: %s", text, f.Message)
		}
	}
	if strings.Contains(f.Message, "t.not") {
		t.Errorf("the message has an address: %s", f.Message)
	}
	s.script(mergeScripts["squash"])
	refusedLanding(t, c, opt, "PARTIAL_APPLY")
	opt.Unmerged = true // no word about the apply
	refusedLanding(t, c, opt, "PARTIAL_APPLY")
	opt.Unfinished, opt.Unmerged, opt.SkipOutputs = true, false, true
	if f := landedNote(t, c, opt, "PARTIAL_APPLY"); !strings.Contains(f.Message, "because -unfinished was given") || len(f.Addresses) != 2 {
		t.Errorf("%+v", f)
	}

	logTx(t, c, registry.Tx{ID: "REPAIR", Kind: "repair", BaseSHA: s.base, HeadSHA: s.base}, toPartial...)
	rep, err := Land(ctx, LandOptions{Dir: s.repo, TxID: "REPAIR", SkipOutputs: true, Coordinator: c})
	if err != nil || rep.Result != report.OK || rep.Transaction.Status != "LANDED" || len(rep.Findings) != 0 {
		t.Errorf("a repair: %+v, %v", rep, err)
	}
}

// The change of a rollback is the commit that takes the change out again. Until
// the base branch has it, the rollback holds what it wrote. One that applied
// the base branch as it was has nothing to merge.
func TestLandOfARollback(t *testing.T) {
	s, c := newLandScene(t), logOf(t)
	s.script(mergeScripts["squash"])
	merged := s.git("rev-parse main")
	s.script("git checkout -q --detach main; git revert --no-edit HEAD >/dev/null")
	revert := s.git("rev-parse HEAD")
	s.script("git checkout -q main")

	applied(t, c, registry.Tx{ID: "RB", Kind: "rollback", Reverts: "A", BaseSHA: merged, HeadSHA: revert})
	opt := LandOptions{Dir: s.repo, TxID: "RB", SkipOutputs: true, Coordinator: c}
	f := refusedLanding(t, c, opt, "NOT_MERGED")
	push := []string{"git", "push", "origin", revert + ":refs/heads/tfbraid-rollback-A"}
	if len(f.NextActions) != 2 || f.NextActions[1].Action != "repair_config" || !reflect.DeepEqual(f.NextActions[1].Command, push) {
		t.Errorf("next actions %+v", f.NextActions)
	}
	s.script("git merge -q --squash " + revert + "; git commit -q -m 'the revert, squashed'; echo a4 > a; git commit -q -a -m later")
	if rep, err := Land(ctx, opt); err != nil || rep.Result != report.OK || len(rep.Findings) != 0 || rep.Transaction.Status != "LANDED" {
		t.Errorf("a rollback whose commit is merged: %+v, %v", rep, err)
	}

	logTx(t, c, registry.Tx{ID: "PART", Kind: "rollback", Reverts: "X", BaseSHA: merged, HeadSHA: merged}, toPartial...)
	opt.TxID = "PART"
	if f := refusedLanding(t, c, opt, "PARTIAL_APPLY"); !reflect.DeepEqual(f.NextActions, []report.Action{{Action: "retry", Command: []string{"tfbraid", "rollback", "X"}}}) {
		t.Errorf("next actions %+v", f.NextActions)
	}
	applied(t, c, registry.Tx{ID: "ASIS", Kind: "rollback", Reverts: "Y", BaseSHA: merged, HeadSHA: merged})
	opt.TxID = "ASIS"
	if rep, err := Land(ctx, opt); err != nil || rep.Result != report.OK || len(rep.Findings) != 0 {
		t.Errorf("a rollback that applied the base branch as it was: %+v, %v", rep, err)
	}
}

// A second landing in a checkout that certainly lacks the change leaves the
// record as it is, and fails no job. Whoever names a commit is believed.
func TestLandAgainKeepsTheRecordWhereTheChangeIsNot(t *testing.T) {
	s, c := newLandScene(t), logOf(t)
	s.script("git checkout -q -b other; git commit -q --allow-empty -m other; git checkout -q main\n" + mergeScripts["squash"])
	merged, other := s.git("rev-parse main"), s.git("rev-parse other")
	applied(t, c, s.tx("A"))
	var log strings.Builder
	land := func(opt LandOptions) string {
		t.Helper()
		log.Reset()
		opt.Dir, opt.TxID, opt.SkipOutputs, opt.Coordinator, opt.Log = s.repo, "A", true, c, &log
		if rep, err := Land(ctx, opt); err != nil || rep.Result != report.OK {
			t.Fatalf("%+v, %v", rep, err)
		}
		tx, _ := loaded(t, c).Find("A")
		return tx.LandedSHA
	}
	if got := land(LandOptions{}); got != merged {
		t.Fatalf("landed with %s", got)
	}
	s.git("checkout -q other")
	if got := land(LandOptions{}); got != merged || !strings.Contains(log.String(), "does not have its change") {
		t.Errorf("landed again with %s; log %s", got, log.String())
	}
	if got := land(LandOptions{Base: "other"}); got != other {
		t.Errorf("landed again with -base: %s, want %s", got, other)
	}
}

// With an engine: a pull request that was applied lands after its merge, in
// each way of merging, also when the base branch has changed the same lines
// since; and before its merge it does not.
func TestLandAfterTheMerge(t *testing.T) {
	engineBinary(t)
	for _, kind := range mergeKinds {
		for _, later := range []bool{false, true} {
			t.Run(subtestName(kind.name, "a later commit "+strconv.FormatBool(later)), func(t *testing.T) {
				t.Parallel()
				f := newStaleFixture(t, mergedCase())
				first := f.apply(f.options("pr-a"))
				land := LandOptions{Dir: f.dev.root, Engine: f.dev.bin, PRRef: "o/r#pr-a"}
				refusedLanding(t, f.c, land, "NOT_MERGED")
				f.mergeA(kind.merge, kind.contained)
				if later {
					f.dev.commit(map[string]string{"a.tf": staleResource("a", "a2")})
				}
				land.Coordinator = f.c
				rep, err := Land(ctx, land)
				if err != nil || rep.Result != report.OK || len(rep.Findings) != 0 || rep.Transaction.ID != first.Transaction.ID || rep.Transaction.Status != "LANDED" {
					t.Fatalf("%+v, %v", rep, err)
				}
				if got := f.state(); got != isApplied {
					t.Errorf("the state has [%s]", got)
				}
			})
		}
	}
	// The branch of the pull request is gone after a squash, and the clone of
	// the job was made since. And a clone with a depth.
	for name, args := range map[string][]string{"head missing": nil, "shallow": {"--depth", "1"}} {
		t.Run(name, func(t *testing.T) {
			t.Parallel()
			f := newStaleFixture(t, mergedCase())
			f.apply(f.options("pr-a"))
			f.mergeA(mergeKinds[squash].merge, false)
			f.dev.run(f.dev.repo, "git", "push", "-q", "origin", ":pr-a")
			dir := filepath.Join(t.TempDir(), "land")
			f.dev.run(f.dev.repo, "git", append(append([]string{"clone", "-q"}, args...), "file://"+f.remote, dir)...)
			f.dev.run(dir, f.dev.bin, "init")
			fd := landedNote(t, f.c, LandOptions{Dir: dir, Engine: f.dev.bin, PRRef: "o/r#pr-a"}, "NOT_MERGED")
			if !strings.Contains(fd.Message, "does not have the commit") || strings.Contains(fd.Message, "shallow") != (name == "shallow") {
				t.Errorf("%s", fd.Message)
			}
		})
	}
}

// partialScene is a pull request A whose apply fails part way until allow is
// called.
func partialScene(t *testing.T) (f *staleFixture, first report.Report, allow func()) {
	t.Helper()
	pass := filepath.ToSlash(filepath.Join(t.TempDir(), "pass"))
	sc := mergedCase()
	sc.a["bad.tf"] = `resource "terraform_data" "bad" {
  input = terraform_data.a.output
  provisioner "local-exec" {
    command = "test -e '` + pass + `'"
  }
}
`
	f = newStaleFixture(t, sc)
	first = f.apply(f.options("pr-a"))
	if first.Transaction == nil || first.Transaction.Status != "PARTIAL" {
		t.Fatalf("%s", observed(first, f.state()))
	}
	return f, first, func() {
		if err := os.WriteFile(pass, nil, 0o600); err != nil {
			t.Fatal(err)
		}
	}
}

// A pull request is merged while its transaction is PARTIAL. The landing is
// refused, and what its finding says leads to the end: the transaction is
// applied again from the base branch that has the change, and lands.
func TestLandOfAPartialTransactionAfterTheMerge(t *testing.T) {
	engineBinary(t)
	for _, kind := range mergeKinds {
		for _, later := range []bool{false, true} {
			t.Run(subtestName(kind.name, "a later commit "+strconv.FormatBool(later)), func(t *testing.T) {
				t.Parallel()
				f, first, allow := partialScene(t)
				f.mergeA(kind.merge, kind.contained)
				if later {
					// The head of the pull request does not merge any more.
					f.dev.commit(map[string]string{"a.tf": staleResource("a", "a2")})
					f.dev.run(f.dev.repo, "git", "push", "-q", "origin", "main")
					f.ci.run(f.ci.repo, "git", "fetch", "-q", "origin")
				}
				land := LandOptions{Dir: f.dev.root, Engine: f.dev.bin, PRRef: "o/r#pr-a"}
				fd := refusedLanding(t, f.c, land, "PARTIAL_APPLY")
				if got := strings.Join(fd.Addresses, " "); got != "terraform_data.bad" {
					t.Errorf("left: %s", got)
				}

				allow()
				command := fd.NextActions[0].Command
				retry := f.options("pr-a")
				retry.PRRef, retry.TxID = "", command[len(command)-1]
				retry.Base, retry.Head = "origin/main", "origin/main" // as the message says
				if later {
					// The same by the pull request, with an approval.
					retry.PRRef, retry.TxID = "o/r#pr-a", ""
					planned, _ := f.planLogged(retry.PlanOptions)
					if planned.Result != report.OK || planned.Transaction == nil {
						t.Fatalf("the plan of the retry: %s", observed(planned, f.state()))
					}
					retry.AutoApprove, retry.Head, retry.Digest = false, planned.HeadSHA, planned.Transaction.PlanDigest
				}
				again := f.apply(retry)
				if again.Result != report.OK || again.Transaction == nil || again.Transaction.ID != first.Transaction.ID || again.Transaction.Status != "COMMITTED" {
					t.Fatalf("the retry after the merge: %s", observed(again, f.state()))
				}
				land.Coordinator, land.PRRef, land.TxID = f.c, "", first.Transaction.ID
				rep, err := Land(ctx, land)
				if err != nil || rep.Result != report.OK || len(rep.Findings) != 0 || rep.Transaction.Status != "LANDED" {
					t.Fatalf("%+v, %v", rep, err)
				}
			})
		}
	}
	t.Run("landed as it is", func(t *testing.T) {
		t.Parallel()
		f, _, _ := partialScene(t)
		f.mergeA(mergeKinds[squash].merge, false)
		landedNote(t, f.c, LandOptions{Dir: f.dev.root, Engine: f.dev.bin, PRRef: "o/r#pr-a", Unfinished: true}, "PARTIAL_APPLY")
	})
	// Nothing is left to do, and a retry that writes nothing ends no
	// transaction: the log of the retry names the way out, and it works.
	t.Run("nothing left", func(t *testing.T) {
		t.Parallel()
		f, first, _ := partialScene(t)
		f.mergeA(mergeKinds[squash].merge, false)
		f.dev.commit(map[string]string{"bad.tf": ""})
		f.dev.run(f.dev.repo, "git", "push", "-q", "origin", "main")
		f.ci.run(f.ci.repo, "git", "fetch", "-q", "origin")
		f.dev.run(f.dev.root, f.dev.bin, "state", "rm", "terraform_data.bad")
		retry := f.options("pr-a")
		retry.Head = "origin/main"
		again, log := f.applyLogged(retry)
		if again.Result != report.OK || len(again.Writes) != 0 || !strings.Contains(log, "nothing is left to do for transaction "+first.Transaction.ID) || !strings.Contains(log, "-unfinished") {
			t.Fatalf("%s\n%s", observed(again, f.state()), log)
		}
		land := LandOptions{Dir: f.dev.root, Engine: f.dev.bin, PRRef: "o/r#pr-a"}
		refusedLanding(t, f.c, land, "PARTIAL_APPLY")
		land.Unfinished = true
		landedNote(t, f.c, land, "PARTIAL_APPLY")
	})
}

// A rollback of a merged change, with an engine: it lands when the commit that
// its finding pushes is merged, and not before.
func TestLandOfARollbackAfterItsMerge(t *testing.T) {
	engineBinary(t)
	sc := staleCases()[0]
	f := newStaleFixture(t, sc)
	first := f.applyA(sc)
	f.land(first, true)
	rep, err := Rollback(ctx, RollbackOptions{
		Dir: f.ci.root, Base: "origin/main", Engine: f.ci.bin, Coordinator: f.c, TxID: first.Transaction.ID,
		Actor: registry.Actor{Kind: "agent", Name: "test"}, AutoApprove: true,
	})
	if err != nil || rep.Result != report.OK {
		t.Fatalf("%+v, %v", rep, err)
	}
	f.ci.run(f.ci.repo, "git", "checkout", "-q", "--detach", "origin/main")
	land := LandOptions{Dir: f.ci.root, Engine: f.ci.bin, TxID: rep.Transaction.ID}
	push := refusedLanding(t, f.c, land, "NOT_MERGED").NextActions[1].Command
	f.ci.run(f.ci.repo, push[0], push[1:]...)
	f.dev.run(f.dev.repo, "git", "fetch", "-q", "origin")
	f.dev.run(f.dev.repo, "git", "merge", "-q", "--squash", "origin/tfbraid-rollback-"+first.Transaction.ID)
	f.dev.run(f.dev.repo, "git", "commit", "-q", "-m", "revert")
	f.dev.run(f.dev.repo, "git", "push", "-q", "origin", "main")
	f.ci.run(f.ci.repo, "git", "fetch", "-q", "origin")
	f.ci.run(f.ci.repo, "git", "checkout", "-q", "--detach", "origin/main")
	land.Coordinator = f.c
	if rep, err := Land(ctx, land); err != nil || rep.Result != report.OK || len(rep.Findings) != 0 || rep.Transaction.Status != "LANDED" {
		t.Errorf("%+v, %v", rep, err)
	}
}
