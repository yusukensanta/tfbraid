package tx

import (
	"errors"
	"fmt"
	"os"
	"path/filepath"
	"reflect"
	"strconv"
	"strings"
	"testing"
	"time"

	"github.com/yusukensanta/tfbraid/internal/coord"
	"github.com/yusukensanta/tfbraid/internal/registry"
	"github.com/yusukensanta/tfbraid/internal/report"
	"os/exec"
	"runtime"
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
	if answer, why, err := (LandOptions{Dir: s.repo}).mergeOf(ctx, tx, s.base); answer != mergeOlder || err != nil {
		t.Errorf("an old checkout: %d, %s, %v", answer, why, err)
	}
}

// A change that only removes something has no effect on a commit from before
// the thing existed: that is no proof of a merge.
func TestMergeOfInACheckoutFromBeforeTheApply(t *testing.T) {
	s := newLandScene(t)
	s.script("echo n > n; git add -A; git commit -q -m thing; git checkout -q -b removal; git rm -q n; git commit -q -m removal; git checkout -q main")
	tx := registry.Tx{ID: "R", BaseSHA: s.git("rev-parse main"), HeadSHA: s.git("rev-parse removal")}
	mergeOf := func(commit string) mergeAnswer {
		t.Helper()
		answer, _, err := (LandOptions{Dir: s.repo}).mergeOf(ctx, tx, commit)
		if err != nil {
			t.Fatal(err)
		}
		return answer
	}
	if got := mergeOf(s.base); got != mergeOlder {
		t.Errorf("before the thing existed: %d", got)
	}
	if got := mergeOf(tx.BaseSHA); got != mergeAbsent {
		t.Errorf("at the base of the apply: %d", got)
	}
	s.script("git merge -q --squash removal; git commit -q -m squashed")
	if got := mergeOf(s.git("rev-parse main")); got != mergeFound {
		t.Errorf("merged: %d", got)
	}
	// The head can be older than the base of the apply.
	tx = registry.Tx{ID: "R", BaseSHA: s.git("rev-parse main"), HeadSHA: s.base}
	if got := mergeOf(s.git("rev-parse main~1")); got != mergeFound {
		t.Errorf("a commit from before the base that contains the head: %d", got)
	}
}

// The base branch contains the head that was applied, and never had what it
// changed: a later commit of the pull request took it out before the merge.
// Only the first-parent history counts, or the head itself would.
func TestMergeOfAChangeThatWasDropped(t *testing.T) {
	s := newLandScene(t)
	s.script("git checkout -q pr; echo a0 > a; echo b0 > b; git commit -q -a -m 'taken out'; git checkout -q main; " + mergeScripts["merge commit"])
	main := s.git("rev-parse main")
	if answer, _, err := (LandOptions{Dir: s.repo}).mergeOf(ctx, s.tx("A"), main); answer != mergeDropped || err != nil {
		t.Errorf("%d, %v", answer, err)
	}
	commits, whole, err := sinceApply(ctx, s.repo, s.base, main)
	if err != nil || !whole || !reflect.DeepEqual(commits, []string{main, s.base}) {
		t.Errorf("the first-parent history: %v, %t, %v", commits, whole, err)
	}
	c := logOf(t)
	applied(t, c, s.tx("A"))
	if f := landedNote(t, c, LandOptions{Dir: s.repo, TxID: "A", SkipOutputs: true}, "NOT_MERGED"); !strings.Contains(f.Message, `"tfbraid reconcile"`) || !strings.Contains(f.Message, "nothing is wrong") ||
		strings.Contains(f.Message, "could not be checked") {
		t.Errorf("%s", f.Message)
	}
}

// Nothing is said of a change that was dropped where the clone cannot show it,
// or where the commit does not follow the base of the apply.
func TestMergeOfDoesNotGuessThatAChangeWasDropped(t *testing.T) {
	// The merge of the pull request, a later commit on the same lines, and a
	// branch that began at the pull request. A clone that is cut at the later
	// commit has the head by way of that branch, and not the merge.
	s := newLandScene(t)
	s.script(mergeScripts["merge commit"] + "; echo a5 > a; echo b5 > b; git commit -q -a -m later; git branch cut; " +
		"git checkout -q -b side pr; git commit -q --allow-empty -m side; git checkout -q main; git merge -q --no-edit side")
	mergeOf := func(tx registry.Tx) mergeAnswer {
		t.Helper()
		answer, _, err := (LandOptions{Dir: s.repo}).mergeOf(ctx, tx, s.git("rev-parse main"))
		if err != nil {
			t.Fatal(err)
		}
		return answer
	}
	if got := mergeOf(s.tx("A")); got != mergeFound {
		t.Errorf("with the history: %d", got)
	}
	s.script("git rev-parse cut > .git/shallow")
	if got := mergeOf(s.tx("A")); got != mergeFound {
		t.Errorf("in a shallow clone: %d", got)
	}

	// A branch that took the commit in and nothing of its content, beside the
	// base branch that the change was applied on.
	s = newLandScene(t)
	s.script("git checkout -q -b other; git merge -q -s ours --no-edit pr; git checkout -q main; echo m > moved; git add -A; git commit -q -m moved")
	tx := s.tx("A")
	tx.BaseSHA = s.git("rev-parse main")
	s.git("checkout -q -B main other")
	if got := mergeOf(tx); got != mergeFound {
		t.Errorf("on a branch without the base of the apply: %d", got)
	}
}

// The base commit of the apply may have the change, as after a retry. It says
// nothing about a commit that does not contain it.
func TestMergeOfDoesNotCountABaseThatIsElsewhere(t *testing.T) {
	s := newLandScene(t)
	s.script("git checkout -q -b release; git commit -q --allow-empty -m release; git checkout -q main; " + mergeScripts["squash"])
	tx := s.tx("A")
	tx.BaseSHA = s.git("rev-parse main")
	if answer, _, err := (LandOptions{Dir: s.repo}).mergeOf(ctx, tx, s.git("rev-parse release")); answer != mergeAbsent || err != nil {
		t.Errorf("%d, %v", answer, err)
	}
}

// Where git cannot compare a commit with the change, as with a head that has
// no commit in common with the base branch in this clone, the answer is that
// it is not known, and never that the change is not merged.
func TestMergeOfThatGitCannotAnswer(t *testing.T) {
	s, c := newLandScene(t), logOf(t)
	s.script("git checkout -q --orphan alone; git commit -q -m alone; git checkout -q main")
	tx := s.tx("A")
	tx.HeadSHA = s.git("rev-parse alone")
	var log strings.Builder
	answer, why, err := (LandOptions{Dir: s.repo, Log: &log}).mergeOf(ctx, tx, s.git("rev-parse main"))
	if answer != mergeUnknown || err != nil || !strings.Contains(why, "could not compare") || !strings.Contains(log.String(), "could not compare commit") {
		t.Errorf("%d, %s, %v; log %s", answer, why, err, log.String())
	}
	applied(t, c, tx)
	landedNote(t, c, LandOptions{Dir: s.repo, TxID: "A", SkipOutputs: true}, "NOT_MERGED")
}

// Which change a rollback takes out: that of the last attempt, or of the one
// before it that has a change, if the last applied the base branch after the
// merge.
func TestChangeOf(t *testing.T) {
	s, c := newLandScene(t), logOf(t)
	s.script(`git checkout -q -b fixed pr; echo a2 > a; git commit -q -a -m fix
git checkout -q -b rewritten main; echo a7 > a; git commit -q -a -m other; git checkout -q main
` + mergeScripts["squash"])
	main, fixed, rewritten := s.git("rev-parse main"), s.git("rev-parse fixed"), s.git("rev-parse rewritten")
	type commits struct{ base, head string }
	for name, tt := range map[string]struct {
		tx       commits
		attempts []commits
		want     commits
		refused  string
	}{
		"its own":                     {commits{s.base, s.head}, []commits{{s.base, fixed}, {s.base, s.head}}, commits{s.base, s.head}, ""},
		"retried from the base":       {commits{main, main}, []commits{{s.base, s.head}, {main, main}}, commits{s.base, s.head}, ""},
		"retried twice":               {commits{main, main}, []commits{{s.base, s.head}, {main, main}, {main, main}}, commits{s.base, s.head}, ""},
		"retried with the head":       {commits{main, s.head}, []commits{{s.base, s.head}, {main, s.head}}, commits{s.base, s.head}, ""},
		"a fix on top":                {commits{main, main}, []commits{{s.base, s.head}, {s.base, fixed}, {main, main}}, commits{s.base, fixed}, ""},
		"a history rewritten":         {commits{main, main}, []commits{{s.base, s.head}, {s.base, rewritten}, {main, main}}, commits{}, "do not follow each other"},
		"no journal":                  {commits{main, main}, nil, commits{}, "no change of its own"},
		"no commits in the journal":   {commits{main, main}, []commits{{"--help", "main"}}, commits{}, "no change of its own"},
		"only ever the base as it is": {commits{main, main}, []commits{{main, main}}, commits{}, "no change of its own"},
	} {
		t.Run(name, func(t *testing.T) {
			id := strings.ToUpper(strings.ReplaceAll(name, " ", ""))
			tx := registry.Tx{ID: id, BaseSHA: tt.tx.base, HeadSHA: tt.tx.head}
			logTx(t, c, tx, toPartial...)
			for i, a := range tt.attempts {
				value := fmt.Sprintf(`{"epoch": %d, "base": %q, "head": %q}`, i+1, a.base, a.head)
				if err := c.AppendEvent(ctx, id, coord.Event{Type: eventApprovalChecked, IDKey: "approval", IDValue: value}); err != nil {
					t.Fatal(err)
				}
			}
			got, err := changeOf(ctx, c, s.repo, tx)
			f := (LandOptions{Dir: s.repo, Coordinator: c}).unfinished(ctx, tx)
			if offered := strings.Contains(f.Message, "tfbraid rollback"); offered != (tt.refused == "") {
				t.Errorf("land offers a rollback: %t: %s", offered, f.Message)
			}
			if n := (LandOptions{Dir: s.repo, Coordinator: c}).notMerged(ctx, tx, s.base, false); strings.Contains(n.Message, "tfbraid rollback") != (tt.refused == "") {
				t.Errorf("land offers a rollback: %s", n.Message)
			}
			// What a landing with Checked says of a rollback of it that ran
			// on the base branch as it was, about a commit of now.
			rollback := registry.Tx{ID: "RB" + id, Kind: "rollback", Reverts: id, BaseSHA: main, HeadSHA: main}
			has, untold, undoneErr := (LandOptions{Dir: s.repo, Coordinator: c}).hasUndone(ctx, rollback, main)
			if has || undoneErr != nil || strings.Contains(untold, "git could not read") {
				t.Errorf("hasUndone: %t, %q, %v", has, untold, undoneErr)
			}
			if tt.refused != "" {
				if !errors.Is(err, errNoChange) || !strings.Contains(err.Error(), tt.refused) {
					t.Errorf("%v", err)
				}
				// No change at all is nothing that could have been merged,
				// and no note. A change that cannot be told is said as that.
				if none := strings.Contains(tt.refused, "no change of its own"); none != (untold == "") || none != errors.Is(err, errNoOwnChange) ||
					!none && untold != "transaction "+id+" was applied in attempts of commits that do not follow each other, so nothing says which change it stands for." {
					t.Errorf("hasUndone says %q of a transaction that changeOf refuses with %v", untold, err)
				}
				return
			}
			// What comes from the journal was in the base branch, whatever the
			// transaction still holds: a conflict must not read as "not merged".
			status := tx.Status
			if tt.tx != tt.want {
				status = registry.Landed
			}
			if got.Status != status {
				t.Errorf("status %q, want %q", got.Status, status)
			}
			if err != nil || (commits{got.BaseSHA, got.HeadSHA}) != tt.want {
				t.Errorf("%s to %s, %v; want %v", got.BaseSHA, got.HeadSHA, err, tt.want)
			}
		})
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
	for _, text := range []string{"transaction A", s.base[:12], s.head[:12], `"tfbraid rollback -base origin/main A"`, "-unmerged", "fetch the base branch", "a later commit of it, or whoever merged it", "neighbouring lines", "mostly harmless"} {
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

// With Checked, a landing that the clone cannot check is refused, whatever it
// is that the clone lacks, for a change and for a rollback alike: nothing
// changes in the registry, and the finding says how to make the check
// possible, and that a person who looked lands with -unmerged. Without
// Checked the same landing goes on with a note, as before, and so it does
// with the word of a person.
func TestLandWithCheckedRefusesWhereItCannotTell(t *testing.T) {
	s := newLandScene(t)
	// The change is in the history and not to be seen at its end, and the
	// revert of it is a commit on no branch of a clone.
	s.script("echo m > moved; git add -A; git commit -q -m moved\n" + mergeScripts["squash"] + "\necho a2 > a; git commit -q -a -m later")
	main := s.git("rev-parse main")
	s.script("git checkout -q --detach main; echo a0 > a; echo b0 > b; git commit -q -a -m 'the change taken out'")
	revert := s.git("rev-parse HEAD")
	s.script("git checkout -q main; git checkout -q --orphan alone; git commit -q -m alone; git checkout -q main")
	clone := func(args string) string {
		dir := filepath.Join(t.TempDir(), "clone")
		gitScript(t, s.repo, "git clone -q "+args+" file://"+s.repo+" "+dir)
		return dir
	}
	change := func(edit func(*registry.Tx)) registry.Tx {
		tx := s.tx("A")
		if edit != nil {
			edit(&tx)
		}
		return tx
	}
	rollback := registry.Tx{Kind: "rollback", Reverts: "X", BaseSHA: main, HeadSHA: revert}
	long := newLandScene(t)
	var in strings.Builder
	for i := range maxMergeSearch + 1 {
		from := ""
		if i == 0 {
			from = "from " + long.base + "\n"
		}
		fmt.Fprintf(&in, "commit refs/heads/main\ncommitter t <t@example.invalid> %d +0000\ndata 1\nx\n%s\n", 1700000000+i, from)
	}
	file := filepath.Join(t.TempDir(), "import")
	if err := os.WriteFile(file, []byte(in.String()), 0o600); err != nil {
		t.Fatal(err)
	}
	long.script("git fast-import --quiet < " + file + "; git reset -q --hard")

	unshallow, byID := []string{"git", "fetch", "--unshallow", "origin"}, []string{"git", "fetch", "origin", s.head}
	for name, tt := range map[string]struct {
		dir   string
		tx    registry.Tx
		why   string
		fetch []string
	}{
		"no checkout":                {t.TempDir(), change(nil), "no commit of the base branch", nil},
		"no head recorded":           {s.repo, change(func(tx *registry.Tx) { tx.HeadSHA = "" }), "does not say which commit", nil},
		"no base in the clone":       {s.repo, change(func(tx *registry.Tx) { tx.BaseSHA = strings.Repeat("1", 40) }), "does not have the base commit", nil},
		"the head is not there":      {clone("--single-branch --branch main"), change(nil), "does not have the commit " + s.head, byID},
		"shallow, with the head":     {clone("--depth 1 --no-single-branch"), change(nil), "This clone is shallow", unshallow},
		"shallow, without the head":  {clone("--depth 1"), change(nil), "This clone is shallow", unshallow},
		"beyond the bound":           {long.repo, long.tx("A"), "first " + strconv.Itoa(maxMergeSearch), nil},
		"git cannot compare":         {s.repo, change(func(tx *registry.Tx) { tx.HeadSHA = s.git("rev-parse alone") }), "could not compare", nil},
		"a rollback, without commit": {clone("--single-branch --branch main"), rollback, "does not have the commit " + revert, fetchCommand("origin", "tfbraid-rollback-X")},
		"a rollback, shallow":        {clone("--depth 1"), rollback, "This clone is shallow", unshallow},
		"a rollback of the base":     {clone("--single-branch --branch main"), registry.Tx{Kind: "rollback", Reverts: "X", BaseSHA: s.git("rev-parse alone"), HeadSHA: s.git("rev-parse alone")}, "does not have the commit", []string{"git", "fetch", "origin", s.git("rev-parse alone")}},
	} {
		t.Run(name, func(t *testing.T) {
			c := logOf(t)
			tt.tx.ID = "A"
			applied(t, c, tt.tx)
			var log strings.Builder
			opt := LandOptions{Dir: tt.dir, TxID: "A", SkipOutputs: true, Checked: true, Log: &log}
			f := refusedLanding(t, c, opt, "NOT_MERGED")
			for _, text := range []string{"could not be checked", tt.why, "Nothing was landed", "keeps its reservation", "-checked", `"tfbraid land -unmerged -base origin/main A"`} {
				if !strings.Contains(f.Message, text) {
					t.Errorf("the message lacks %q: %s", text, f.Message)
				}
			}
			if strings.Contains(f.Message, "not refused") || !strings.Contains(log.String(), "could not check") {
				t.Errorf("%s; log %s", f.Message, log.String())
			}
			if strings.Contains(f.Message, "It is a rollback") != (tt.tx.Kind == "rollback" && tt.tx.HeadSHA != tt.tx.BaseSHA) {
				t.Errorf("the word about a rollback: %s", f.Message)
			}
			want := []report.Action{{Action: "fetch", Command: tt.fetch}, {Action: "retry"}, {Action: "ask_human"}}
			if !reflect.DeepEqual(f.NextActions, want) {
				t.Errorf("next actions %+v, want %+v", f.NextActions, want)
			}
			if tx, _ := loaded(t, c).Find("A"); tx.Status != registry.Committed || tx.LandedSHA != "" {
				t.Errorf("after the refusal the transaction is %s, landed at %q", tx.Status, tx.LandedSHA)
			}
			// Both words together are for no landing.
			opt.Unmerged = true
			if rep, err := Land(ctx, withCoordinator(opt, c)); err == nil || !strings.Contains(err.Error(), "-checked and -unmerged") || rep.Transaction != nil {
				t.Errorf("with both: %+v, %v", rep, err)
			}
			if tx, _ := loaded(t, c).Find("A"); tx.Status != registry.Committed {
				t.Errorf("with both, the transaction is %s", tx.Status)
			}
			// Without Checked it lands with the note, as before.
			opt.Checked, opt.Unmerged = false, false
			if f := landedNote(t, c, opt, "NOT_MERGED"); !strings.Contains(f.Message, "could not be checked") || !strings.Contains(f.Message, "not refused") {
				t.Errorf("without -checked: %s", f.Message)
			}
		})
	}
}

// Checked refuses only what cannot be told. A change that the base branch
// has lands with it, and so does one whose head it contains without its
// change, which is a note of its own; one that it certainly lacks is refused
// as without it, and a repair has no merge to check.
func TestLandWithCheckedLandsWhatItCanTell(t *testing.T) {
	for how, merge := range mergeScripts {
		s, c := newLandScene(t), logOf(t)
		applied(t, c, s.tx("A"))
		opt := LandOptions{Dir: s.repo, TxID: "A", SkipOutputs: true, Checked: true}
		f := refusedLanding(t, c, opt, "NOT_MERGED")
		if !strings.Contains(f.Message, "does not have the change") || strings.Contains(f.Message, "could not be checked") || strings.Contains(f.Message, "-checked") {
			t.Errorf("%s, before the merge: %s", how, f.Message)
		}
		s.script(merge + "\necho a2 > a; git commit -q -a -m later")
		opt.Coordinator = c
		if rep, err := Land(ctx, opt); err != nil || rep.Result != report.OK || rep.Transaction.Status != "LANDED" || len(rep.Findings) != 0 {
			t.Errorf("%s, after the merge: %+v, %v", how, rep, err)
		}
	}
	s, c := newLandScene(t), logOf(t)
	s.script("git checkout -q pr; echo a0 > a; echo b0 > b; git commit -q -a -m 'taken out again'; git checkout -q main; git merge -q --no-ff --no-edit pr")
	applied(t, c, s.tx("A"))
	if f := landedNote(t, c, LandOptions{Dir: s.repo, TxID: "A", SkipOutputs: true, Checked: true}, "NOT_MERGED"); !strings.Contains(f.Message, "never had its change in that form") {
		t.Errorf("a change that was dropped: %s", f.Message)
	}
	logTx(t, c, registry.Tx{ID: "REPAIR", Kind: "repair", BaseSHA: s.base, HeadSHA: s.base}, toPartial...)
	rep, err := Land(ctx, LandOptions{Dir: t.TempDir(), Base: "", TxID: "REPAIR", SkipOutputs: true, Checked: true, Coordinator: c})
	if err != nil || rep.Result != report.OK || rep.Transaction.Status != "LANDED" || len(rep.Findings) != 0 {
		t.Errorf("a repair: %+v, %v", rep, err)
	}
}

func withCoordinator(opt LandOptions, c coord.Coordinator) LandOptions {
	opt.Coordinator = c
	return opt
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
	for _, text := range []string{"-unfinished", "for both -base and -head", `"tfbraid rollback -base origin/main A"`} {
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
	// Beside the base branch there is no commit to push: it is the base branch.
	s.script("git checkout -q -b beside " + s.base + "; git commit -q --allow-empty -m beside")
	if f := refusedLanding(t, c, opt, "NOT_MERGED"); len(f.NextActions) != 2 || f.NextActions[1].Action != "ask_human" {
		t.Errorf("next actions %+v", f.NextActions)
	}
	s.git("checkout -q main")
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
	if got := land(LandOptions{Base: "main"}); got != merged {
		t.Errorf("landed again with -base: %s, want %s", got, merged)
	}
	if got := land(LandOptions{Unmerged: true}); got != other {
		t.Errorf("landed again with -unmerged: %s, want %s", got, other)
	}
}

// A transaction that landed without a record gets none from a checkout that is
// older than what it was applied on.
func TestLandAgainInAnOlderCheckoutRecordsNothing(t *testing.T) {
	s, c := newLandScene(t), logOf(t)
	s.script("git commit -q --allow-empty -m newer")
	tx := s.tx("A")
	tx.BaseSHA = s.git("rev-parse main")
	applied(t, c, tx)
	landedAt(t, c, "A", "")
	s.git("checkout -q " + s.base)
	var log strings.Builder
	rep, err := Land(ctx, LandOptions{Dir: s.repo, TxID: "A", SkipOutputs: true, Coordinator: c, Log: &log})
	if got, _ := loaded(t, c).Find("A"); err != nil || rep.Result != report.OK || got.LandedSHA != "" || !strings.Contains(log.String(), "does not have its change") {
		t.Errorf("recorded %q, %+v, %v; log %s", got.LandedSHA, rep, err, log.String())
	}
}

// A checkout of the pull request contains what was applied. With -unmerged
// that is a contradiction, and nothing lands until the base branch is named.
// Without, a clone that tracks the default branch warns.
func TestLandInTheCheckoutOfThePullRequest(t *testing.T) {
	s, c := newLandScene(t), logOf(t)
	s.git("checkout -q pr")
	for _, id := range []string{"A", "B", "C"} {
		applied(t, c, s.tx(id))
	}
	opt := LandOptions{Dir: s.repo, TxID: "A", SkipOutputs: true, Unmerged: true}
	// Which branch the pull request is for is not known, so no command names one.
	if f := refusedLanding(t, c, opt, "NOT_MERGED"); !strings.Contains(f.Message, `"tfbraid land -unmerged -base origin/BRANCH A"`) || len(f.NextActions) != 2 || len(f.NextActions[1].Command) != 0 {
		t.Errorf("%+v", f)
	}
	s.script("git update-ref refs/remotes/origin/main main; git symbolic-ref refs/remotes/origin/HEAD refs/remotes/origin/main")
	refusedLanding(t, c, opt, "NOT_MERGED")
	opt.Base = "origin/main"
	landedNote(t, c, opt, "NOT_MERGED")
	if tx, _ := loaded(t, c).Find("A"); tx.LandedSHA != s.base {
		t.Errorf("landed with %s", tx.LandedSHA)
	}
	land := func(opt LandOptions) string {
		t.Helper()
		var log strings.Builder
		opt.Dir, opt.SkipOutputs, opt.Coordinator, opt.Log = s.repo, true, c, &log
		if rep, err := Land(ctx, opt); err != nil || rep.Result != report.OK || len(rep.Findings) != 0 {
			t.Fatalf("%+v, %v", rep, err)
		}
		return log.String()
	}
	if log := land(LandOptions{TxID: "B"}); !strings.Contains(log, "not in the default branch of origin") {
		t.Errorf("no warning: %q", log)
	}
	// On the default branch, after the merge, the option is only not needed.
	s.script("git checkout -q main; git merge -q --no-ff --no-edit pr; git update-ref refs/remotes/origin/main main")
	if log := land(LandOptions{TxID: "C", Unmerged: true}); log != "" {
		t.Errorf("a warning on the default branch: %q", log)
	}
}

// The pull request got other commits since the apply, so its checkout lacks the
// one that was applied. Where the clone knows the default branch, -unmerged is
// refused as well; where it does not, the log says what to look at.
func TestLandInTheCheckoutOfAnAmendedPullRequest(t *testing.T) {
	s, c := newLandScene(t), logOf(t)
	for _, id := range []string{"A", "B"} {
		applied(t, c, s.tx(id))
	}
	s.script("git checkout -q -b amended main; git commit -q --allow-empty -m amended")
	opt := LandOptions{Dir: s.repo, TxID: "A", SkipOutputs: true, Unmerged: true}
	var log strings.Builder
	opt.Log = &log
	landedNote(t, c, opt, "NOT_MERGED")
	if !strings.Contains(log.String(), "nothing in this clone says whether it is") {
		t.Errorf("no warning: %q", log.String())
	}
	s.script("git update-ref refs/remotes/origin/main main; git symbolic-ref refs/remotes/origin/HEAD refs/remotes/origin/main")
	opt.TxID = "B"
	if f := refusedLanding(t, c, opt, "NOT_MERGED"); !strings.Contains(f.Message, "is not in the default branch of origin") || strings.Contains(f.Message, "landed all the same") {
		t.Errorf("%s", f.Message)
	}
	s.git("checkout -q main") // the base branch, which does not have the change
	landedNote(t, c, opt, "NOT_MERGED")
}

// Outputs are not settled with other files than those of the commit that is
// recorded: an output that was changed since would go back.
func TestLandDoesNotSettleOutputsWithAnotherCheckout(t *testing.T) {
	f := newApplyFixture(t)
	id := f.apply(f.options("d")).Transaction.ID
	f.run(f.repo, "git", "merge", "-q", "--no-ff", "--no-edit", "d")
	merge := strings.TrimSpace(f.run(f.repo, "git", "rev-parse", "main"))
	// A later commit changes the output, and somebody has applied it.
	f.commit(map[string]string{"out.tf": `output "both" { value = "new:${terraform_data.d.output}+${terraform_data.e.output}" }`})
	f.run(f.root, f.bin, "apply", "-auto-approve")
	want := f.state()
	if !strings.Contains(want, "both=new:d1+e0") {
		t.Fatalf("%s", want)
	}
	f.run(f.repo, "git", "checkout", "-q", "--detach", merge)
	if n := landedNote(t, f.c, LandOptions{Dir: f.root, Engine: f.bin, TxID: id, Base: "main"}, "NOT_SETTLED"); !strings.Contains(n.Message, `"tfbraid reconcile"`) {
		t.Errorf("%s", n.Message)
	}
	if got := f.state(); got != want {
		t.Errorf("the state went from [%s] to [%s]", want, got)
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

// A transaction that was finished from the base branch after the merge can be
// rolled back like any other, before it lands and after. While the retry has
// failed again, the refusal of land offers that rollback, and it is one.
func TestRollbackOfATransactionThatWasFinishedAfterTheMerge(t *testing.T) {
	engineBinary(t)
	for _, when := range []string{"while it is PARTIAL", "before it lands", "after it landed"} {
		t.Run(when, func(t *testing.T) {
			t.Parallel()
			// A failure without a provisioner, whose effect nothing can undo:
			// p is created, its postcondition fails, and q is not begun. The
			// retry gets as far as r, which fails the same way.
			flag, second := filepath.Join(t.TempDir(), "fail"), filepath.Join(t.TempDir(), "fail")
			for _, file := range []string{flag, second} {
				if err := os.WriteFile(file, nil, 0o600); err != nil {
					t.Fatal(err)
				}
			}
			sc := mergedCase()
			sc.a["p.tf"] = failingWhile(filepath.ToSlash(flag))
			sc.a["r.tf"] = strings.NewReplacer(`"q"`, `"s"`, `"p"`, `"r"`, "terraform_data.p", "terraform_data.r", `input = "p0"`, "input = terraform_data.q.output").
				Replace(failingWhile(filepath.ToSlash(second)))
			f := newStaleFixture(t, sc)
			first := f.apply(f.options("pr-a"))
			if first.Transaction == nil || first.Transaction.Status != "PARTIAL" {
				t.Fatalf("%s", observed(first, f.state()))
			}
			id := first.Transaction.ID
			f.mergeA(mergeKinds[squash].merge, false)
			job := strings.TrimSpace(f.dev.run(f.dev.repo, "git", "rev-parse", "main"))
			// The base branch moves on before the retry.
			f.dev.commit(map[string]string{"notes.md": "more\n"})
			f.dev.run(f.dev.repo, "git", "push", "-q", "origin", "main")
			f.ci.run(f.ci.repo, "git", "fetch", "-q", "origin")
			if err := os.Remove(flag); err != nil {
				t.Fatal(err)
			}
			if when != "while it is PARTIAL" {
				if err := os.Remove(second); err != nil {
					t.Fatal(err)
				}
			}
			retry := f.options("pr-a")
			retry.Head = "origin/main"
			again := f.apply(retry)
			land := LandOptions{Dir: f.dev.root, Engine: f.dev.bin, TxID: id}
			switch when {
			case "while it is PARTIAL":
				if again.Transaction.Status != "PARTIAL" {
					t.Fatalf("%s", observed(again, f.state()))
				}
				if fd := refusedLanding(t, f.c, land, "PARTIAL_APPLY"); !strings.Contains(fd.Message, "tfbraid rollback -base origin/main "+id) {
					t.Errorf("no rollback is offered: %s", fd.Message)
				}
				if err := os.Remove(second); err != nil { // the plan of the rollback reads r again
					t.Fatal(err)
				}
			case "after it landed":
				// The job that failed is run again, on the commit of its first
				// run: that is older than what was applied.
				f.dev.run(f.dev.repo, "git", "checkout", "-q", "--detach", job)
				fd := refusedLanding(t, f.c, land, "NOT_MERGED")
				if len(fd.NextActions) != 2 || fd.NextActions[0].Action != "fetch" || fd.NextActions[1].Action != "retry" ||
					!strings.Contains(fd.Message, "older than") || !strings.Contains(fd.Message, "tfbraid land -base origin/main "+id) {
					t.Errorf("%+v", fd)
				}
				f.dev.run(f.dev.repo, "git", "fetch", "-q", "origin")
				land.Base, land.Coordinator = "origin/main", f.c // as the finding says
				if rep, err := Land(ctx, land); err != nil || rep.Result != report.OK || !strings.HasPrefix(findingsOf(rep), "NOT_SETTLED blocking=false") || len(rep.Findings) != 1 {
					t.Fatalf("%+v, %v", rep, err)
				}
			}
			rep, err := Rollback(ctx, RollbackOptions{
				Dir: f.ci.root, Base: "origin/main", Engine: f.ci.bin, Coordinator: f.c, TxID: id, AutoApprove: true,
				Actor: registry.Actor{Kind: "agent", Name: "test"},
			})
			if err != nil || rep.Result != report.OK || rep.Transaction == nil || rep.Transaction.Status != "COMMITTED" || rep.Rollback.RevertCommit == "" {
				t.Fatalf("%s, %v", observed(rep, f.state()), err)
			}
			if got := f.state(); got != notApplied {
				t.Errorf("after the rollback the state has [%s], want [%s]", got, notApplied)
			}
			// The commit that it names takes the change out and nothing else.
			if files := f.ci.run(f.ci.repo, "git", "diff", "--name-only", "origin/main", rep.Rollback.RevertCommit); files != "a.tf\np.tf\nr.tf\n" {
				t.Errorf("the revert commit changes %q", files)
			}
		})
	}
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

// With Checked, the commit to record follows the base commit that the
// transaction recorded: a branch that left the base branch before that is
// refused, although merging the head there changes no file, and so is a
// commit for which the clone cannot tell. Without Checked the same landings
// go on, as before.
func TestLandWithCheckedRecordsOnlyWhatFollowsTheBase(t *testing.T) {
	// A rollback of a merged change, whose commit is on no branch, and a
	// branch from before the change: taking the change out changes nothing
	// where it never was.
	rollbackScene := func(t *testing.T) (s *landScene, rollback registry.Tx) {
		s = newLandScene(t)
		s.script(mergeScripts["squash"])
		merged := s.git("rev-parse main")
		s.script("git checkout -q --detach main; git revert --no-edit HEAD >/dev/null")
		revert := s.git("rev-parse HEAD")
		s.script("git checkout -q -b side " + s.base + "; echo z > z; git add -A; git commit -q -m side; git checkout -q main")
		return s, registry.Tx{ID: "RB", Kind: "rollback", Reverts: "A", BaseSHA: merged, HeadSHA: revert}
	}
	// A change that was applied on a later commit of the base branch than the
	// one that a side branch left it at, and merged into that side branch.
	changeScene := func(t *testing.T) (s *landScene, change registry.Tx) {
		s = newLandScene(t)
		s.script("echo m > moved; git add -A; git commit -q -m moved; git checkout -q -b side " + s.base + "; git merge -q --no-ff --no-edit pr; git checkout -q main")
		change = s.tx("RB")
		change.BaseSHA = s.git("rev-parse main")
		return s, change
	}
	for name, scene := range map[string]func(*testing.T) (*landScene, registry.Tx){"a rollback": rollbackScene, "a change": changeScene} {
		t.Run(name, func(t *testing.T) {
			s, tx := scene(t)
			c := logOf(t)
			applied(t, c, tx)
			var log strings.Builder
			opt := LandOptions{Dir: s.repo, TxID: "RB", SkipOutputs: true, Checked: true, Base: "side", Log: &log}
			f := refusedLanding(t, c, opt, "NOT_MERGED")
			for _, text := range []string{"does not contain commit " + tx.BaseSHA[:12], s.git("rev-parse side")[:12], "Nothing was landed", "keeps its reservation", "-checked", "without -checked"} {
				if !strings.Contains(f.Message, text) {
					t.Errorf("the message lacks %q: %s", text, f.Message)
				}
			}
			if strings.Contains(f.Message, "could not be checked") || !strings.Contains(log.String(), "does not contain commit "+tx.BaseSHA) {
				t.Errorf("%s; log %s", f.Message, log.String())
			}
			if want := []report.Action{{Action: "fetch"}, {Action: "ask_human"}}; !reflect.DeepEqual(f.NextActions, want) {
				t.Errorf("next actions %+v, want %+v", f.NextActions, want)
			}
			// By the ID of the commit as by the name of the branch.
			opt.Base = s.git("rev-parse side")
			refusedLanding(t, c, opt, "NOT_MERGED")
			if tx, _ := loaded(t, c).Find("RB"); tx.Status != registry.Committed || tx.LandedSHA != "" {
				t.Errorf("after the refusals the transaction is %s, landed at %q", tx.Status, tx.LandedSHA)
			}
			// Without Checked nothing changed: git finds the change there.
			opt.Checked, opt.Coordinator = false, c
			if rep, err := Land(ctx, opt); err != nil || rep.Result != report.OK || rep.Transaction.Status != "LANDED" || len(rep.Findings) != 0 {
				t.Errorf("without -checked: %+v, %v", rep, err)
			}
		})
	}

	// A base commit that the clone does not have, or that is not recorded:
	// whether the commit follows it cannot be told, and that is refused. The
	// merge was found, so -unmerged is no way out, and the next actions are
	// what can help: the fetch of the commit by its ID, or only a person.
	// The head is in the commit, so without Checked there is nothing to say.
	gone := strings.Repeat("1", 40)
	for name, tt := range map[string]struct {
		base    string
		texts   []string
		actions []report.Action
	}{
		"no base in the clone": {gone, []string{"does not have the commit " + gone, `"git fetch origin ` + gone + `"`, "Bring what is missing into the clone, and land again"},
			[]report.Action{{Action: "fetch", Command: []string{"git", "fetch", "origin", gone}}, {Action: "retry"}, {Action: "ask_human"}}},
		"no base recorded": {"", []string{"does not say which commit of the base branch it was applied on", "No fetch brings that"},
			[]report.Action{{Action: "ask_human"}}},
	} {
		t.Run(name, func(t *testing.T) {
			s, c := newLandScene(t), logOf(t)
			s.script(mergeScripts["merge commit"])
			tx := s.tx("A")
			tx.BaseSHA = tt.base
			applied(t, c, tx)
			opt := LandOptions{Dir: s.repo, TxID: "A", SkipOutputs: true, Checked: true}
			f := refusedLanding(t, c, opt, "NOT_MERGED")
			for _, text := range append(tt.texts, "has the change of transaction A", "could not be checked", "follows it", "Nothing was landed", "keeps its reservation", "-checked",
				`lands at a machine without -checked, as in "tfbraid land -base origin/main A"`) {
				if !strings.Contains(f.Message, text) {
					t.Errorf("the message lacks %q: %s", text, f.Message)
				}
			}
			if strings.Contains(f.Message, "-unmerged") || strings.Contains(f.Message, "Fetch the base branch") ||
				(tt.base == "") == strings.Contains(f.Message, "Bring what is missing") {
				t.Errorf("advice that cannot help: %s", f.Message)
			}
			if !reflect.DeepEqual(f.NextActions, tt.actions) {
				t.Errorf("next actions %+v, want %+v", f.NextActions, tt.actions)
			}
			opt.Checked, opt.Coordinator = false, c
			if rep, err := Land(ctx, opt); err != nil || rep.Result != report.OK || rep.Transaction.Status != "LANDED" || len(rep.Findings) != 0 {
				t.Errorf("without -checked: %+v, %v", rep, err)
			}
		})
	}
	// A shallow clone that has the head in its history, so that the merge is
	// found, and the base commit without the way to it.
	t.Run("shallow", func(t *testing.T) {
		s, c := newLandScene(t), logOf(t)
		s.script(mergeScripts["fast-forward"] + "\necho later > later; git add -A; git commit -q -m later; echo more > later; git commit -q -a -m more")
		dir := filepath.Join(t.TempDir(), "clone")
		gitScript(t, s.repo, "git clone -q --depth 3 file://"+s.repo+" "+dir+"; git -C "+dir+" fetch -q --depth 1 origin "+s.base)
		applied(t, c, s.tx("A"))
		f := refusedLanding(t, c, LandOptions{Dir: dir, TxID: "A", SkipOutputs: true, Checked: true}, "NOT_MERGED")
		if !strings.Contains(f.Message, "could not be checked") || !strings.Contains(f.Message, "follows the base commit of the apply") || !strings.Contains(f.Message, "shallow") ||
			strings.Contains(f.Message, "-unmerged") {
			t.Errorf("%s", f.Message)
		}
		want := []report.Action{{Action: "fetch", Command: []string{"git", "fetch", "--unshallow", "origin"}}, {Action: "retry"}, {Action: "ask_human"}}
		if !reflect.DeepEqual(f.NextActions, want) {
			t.Errorf("next actions %+v, want %+v", f.NextActions, want)
		}
	})
}

// What the binary cannot refuse with Checked: the commit that a rollback
// applied, by its ID or by the branch that it was pushed to, before the base
// branch has it. It follows the base commit of the rollback and contains
// itself, and after a fast-forward the base branch is that very commit, so
// nothing in the commits tells the two apart. Which branch is the base branch
// is for the caller to say: the action takes only origin/NAME for a landing by
// its ID, and no branch of that name (action/landtx_test.go).
func TestLandWithCheckedTakesTheBaseBranchAtItsWord(t *testing.T) {
	for name, base := range map[string]string{"the branch of the rollback": "tfbraid-rollback-A", "the ID of its commit": "", "the base branch after a fast-forward": "main"} {
		t.Run(name, func(t *testing.T) {
			s, c := newLandScene(t), logOf(t)
			s.script(mergeScripts["squash"])
			merged := s.git("rev-parse main")
			s.script("git checkout -q --detach main; git revert --no-edit HEAD >/dev/null")
			revert := s.git("rev-parse HEAD")
			s.script("git checkout -q main; git branch tfbraid-rollback-A " + revert)
			if base == "main" {
				s.script("git merge -q --ff-only tfbraid-rollback-A")
			}
			applied(t, c, registry.Tx{ID: "RB", Kind: "rollback", Reverts: "A", BaseSHA: merged, HeadSHA: revert})
			rep, err := Land(ctx, LandOptions{Dir: s.repo, TxID: "RB", SkipOutputs: true, Checked: true, Base: cmpOr(base, revert), Coordinator: c})
			if err != nil || rep.Result != report.OK || rep.Transaction.Status != "LANDED" || len(rep.Findings) != 0 {
				t.Fatalf("%+v, %v", rep, err)
			}
			if tx, _ := loaded(t, c).Find("RB"); tx.LandedSHA != revert {
				t.Errorf("recorded %q, want %s", tx.LandedSHA, revert)
			}
		})
	}
}

// A transaction that has landed gets another commit recorded by a second
// landing with Checked only where a first landing with Checked would record
// it. Else the record stays, and the run is blocked. Without Checked, a
// person who names a commit gets it recorded, as before.
func TestLandWithCheckedMovesARecordOnlyToWhatItChecked(t *testing.T) {
	s, c := newLandScene(t), logOf(t)
	s.script("git checkout -q -b side; echo z > z; git add -A; git commit -q -m side; git checkout -q main\n" + mergeScripts["squash"])
	first := s.git("rev-parse main")
	s.script("echo later > later; git add -A; git commit -q -m later; git checkout -q --orphan alone; git commit -q -m alone; git checkout -q main")
	applied(t, c, s.tx("A"))
	landedAt(t, c, "A", first)
	single := filepath.Join(t.TempDir(), "clone")
	gitScript(t, s.repo, "git clone -q --single-branch --branch main file://"+s.repo+" "+single)
	for name, tt := range map[string]struct{ dir, base, why string }{
		"from before the change":      {s.repo, s.base, "does not have the change"},
		"a branch without the change": {s.repo, "side", "does not have the change"},
		"another history":             {s.repo, "alone", "could not be checked"},
		"a clone without the head":    {single, "origin/main", "could not be checked: this clone does not have the commit " + s.head},
	} {
		t.Run(name, func(t *testing.T) {
			var log strings.Builder
			opt := LandOptions{Dir: tt.dir, TxID: "A", SkipOutputs: true, Checked: true, Base: tt.base, Log: &log}
			f := refusedLanding(t, c, opt, "NOT_MERGED")
			for _, text := range []string{"has landed", "commit " + first[:12] + " recorded", tt.why, "The record stays as it is", "-checked", "without -checked"} {
				if !strings.Contains(f.Message, text) {
					t.Errorf("the message lacks %q: %s", text, f.Message)
				}
			}
			if strings.Contains(f.Message, "keeps its reservation") || !strings.Contains(log.String(), "its record stays as it is") {
				t.Errorf("%s; log %s", f.Message, log.String())
			}
			if tx, _ := loaded(t, c).Find("A"); tx.Status != registry.Landed || tx.LandedSHA != first {
				t.Errorf("the transaction is %s, landed at %q", tx.Status, tx.LandedSHA)
			}
		})
	}
	// The same commit again is the second run of a job, and blocks nothing.
	opt := LandOptions{Dir: s.repo, TxID: "A", SkipOutputs: true, Checked: true, Base: first, Coordinator: c}
	if rep, err := Land(ctx, opt); err != nil || rep.Result != report.OK || len(rep.Findings) != 0 {
		t.Errorf("the recorded commit again: %+v, %v", rep, err)
	}
	// A later commit of the base branch has the change, and is recorded.
	opt.Base = "main"
	if rep, err := Land(ctx, opt); err != nil || rep.Result != report.OK || len(rep.Findings) != 0 {
		t.Errorf("a later commit: %+v, %v", rep, err)
	}
	if tx, _ := loaded(t, c).Find("A"); tx.LandedSHA != s.git("rev-parse main") {
		t.Errorf("recorded %q, want the base branch as it is", tx.LandedSHA)
	}
	// Without Checked, the commit that a person names is recorded, whatever
	// it has.
	opt.Checked, opt.Base = false, "side"
	if rep, err := Land(ctx, opt); err != nil || rep.Result != report.OK || len(rep.Findings) != 0 {
		t.Errorf("without -checked: %+v, %v", rep, err)
	}
	if tx, _ := loaded(t, c).Find("A"); tx.LandedSHA != s.git("rev-parse side") {
		t.Errorf("without -checked, recorded %q", tx.LandedSHA)
	}
	// A rollback of a merged change, landed, is not moved to a branch from
	// before the change either, which has "the change" of the rollback.
	s, c = newLandScene(t), logOf(t)
	s.script(mergeScripts["squash"])
	merged := s.git("rev-parse main")
	s.script("git revert --no-edit HEAD >/dev/null; git checkout -q -b side " + s.base + "; echo z > z; git add -A; git commit -q -m side; git checkout -q main")
	applied(t, c, registry.Tx{ID: "RB", Kind: "rollback", Reverts: "A", BaseSHA: merged, HeadSHA: s.git("rev-parse main")})
	landedAt(t, c, "RB", s.git("rev-parse main"))
	f := refusedLanding(t, c, LandOptions{Dir: s.repo, TxID: "RB", SkipOutputs: true, Checked: true, Base: "side"}, "NOT_MERGED")
	if !strings.Contains(f.Message, "does not contain commit "+merged[:12]) || !strings.Contains(f.Message, "The record stays as it is") {
		t.Errorf("a rollback: %s", f.Message)
	}
}

// branchGone deletes the branch of the pull request, and the commits that no
// ref has then.
const branchGone = "git branch -q -D pr; git reflog expire --expire=now --all; git gc -q --prune=now"

// After a squash or a rebase whose branch was deleted, the clone of a landing
// lacks the commits of the change that a rollback undid, and rule 2 of
// Checked could not tell (issue 261). The commits are fetched from origin by
// their ID, which GitHub answers while refs/pull/N/head has them. The landing
// is then refused like any other of a change that was merged since. Where
// origin does not give them, the note stays, and says so.
func TestLandWithCheckedFetchesTheChangeThatARollbackUndid(t *testing.T) {
	rollback := func(s *landScene) registry.Tx {
		return registry.Tx{ID: "RB", Kind: "rollback", Reverts: "A", BaseSHA: s.base, HeadSHA: s.base}
	}
	// scene is origin after the merge, with the branch deleted and the head
	// kept under the ref of the pull request, and a clone of its branches.
	scene := func(t *testing.T, merge, clone string) (s *landScene, c coord.Coordinator, dir string) {
		s, c = newLandScene(t), logOf(t)
		applied(t, c, s.tx("A"))
		applied(t, c, rollback(s))
		s.script(merge + "\ngit update-ref refs/pull/7/head pr\n" + branchGone + "\necho later > later; git add -A; git commit -q -m later")
		dir = filepath.Join(t.TempDir(), "clone")
		gitScript(t, s.repo, "git clone -q "+clone+" file://"+s.repo+" "+dir)
		if out := gitScript(t, dir, "git cat-file -e "+s.head+"^{commit} 2>/dev/null || echo missing"); out != "missing" {
			t.Fatalf("the clone has the head of the change: %s", out)
		}
		return s, c, dir
	}
	refs := func(dir string) string {
		return gitScript(t, dir, "git for-each-ref; git rev-parse HEAD; ls .git/FETCH_HEAD 2>/dev/null || true")
	}
	for _, how := range []string{"squash", "rebase"} {
		t.Run(how, func(t *testing.T) {
			s, c, dir := scene(t, mergeScripts[how], "")
			// Origin has moved on and has tags, and the clone is set up to
			// fetch and to remove all that it can.
			s.script("git tag v1; echo more > more; git add -A; git commit -q -m more; git tag -a -m v2 v2; git branch new")
			gitScript(t, dir, `git tag mine; git update-ref refs/remotes/origin/gone HEAD
git config fetch.prune true; git config fetch.pruneTags true; git config fetch.recurseSubmodules yes
git config remote.origin.tagOpt --tags; git config --add remote.origin.fetch '+refs/pull/*:refs/remotes/pull/*'`)
			before := refs(dir)
			var log strings.Builder
			opt := LandOptions{Dir: dir, TxID: "RB", SkipOutputs: true, Checked: true, Base: "origin/main", Log: &log}
			f := refusedLanding(t, c, opt, "NOT_MERGED")
			for _, text := range []string{"rollback of transaction A", "has all of that change: it was merged since", "Nothing was landed", "keeps its reservation"} {
				if !strings.Contains(f.Message, text) {
					t.Errorf("the message lacks %q: %s", text, f.Message)
				}
			}
			if !strings.Contains(log.String(), "does not have commit "+s.head) || !strings.Contains(log.String(), "fetching it from origin by its ID") {
				t.Errorf("the log does not say what was fetched: %s", log.String())
			}
			// The fetch added objects, and nothing else: no ref, no tag, no
			// FETCH_HEAD.
			if after := refs(dir); after != before {
				t.Errorf("the refs of the clone changed:\n%s\nbefore:\n%s", after, before)
			}
			// The same landing again fetches nothing: the commits are there.
			log.Reset()
			refusedLanding(t, c, opt, "NOT_MERGED")
			if strings.Contains(log.String(), "fetching") {
				t.Errorf("fetched again: %s", log.String())
			}
			// Without Checked nothing is fetched, and it lands as before.
			s, c, dir = scene(t, mergeScripts[how], "")
			log.Reset()
			rep, err := Land(ctx, LandOptions{Dir: dir, TxID: "RB", SkipOutputs: true, Base: "origin/main", Coordinator: c, Log: &log})
			if err != nil || rep.Result != report.OK || rep.Transaction.Status != "LANDED" || len(rep.Findings) != 0 || strings.Contains(log.String(), "fetching") {
				t.Errorf("without -checked: %+v, %v; log %s", rep, err, log.String())
			}
			if out := gitScript(t, dir, "git cat-file -e "+s.head+"^{commit} 2>/dev/null || echo missing"); out != "missing" {
				t.Errorf("without -checked the head was fetched: %s", out)
			}
		})
	}

	// A change that was not merged, and whose commits the clone lacks: they
	// are fetched, the base branch has nothing of the change, and the
	// rollback lands with nothing to say.
	t.Run("not merged", func(t *testing.T) {
		_, c, dir := scene(t, "true", "")
		rep, err := Land(ctx, LandOptions{Dir: dir, TxID: "RB", SkipOutputs: true, Checked: true, Base: "origin/main", Coordinator: c})
		if err != nil || rep.Result != report.OK || rep.Transaction.Status != "LANDED" || len(rep.Findings) != 0 {
			t.Errorf("%+v, %v", rep, err)
		}
	})

	// Where the commits cannot be fetched, the landing is not refused, and
	// the note says what was tried or why nothing was.
	note := func(t *testing.T, c coord.Coordinator, dir string, said ...string) string {
		t.Helper()
		var log strings.Builder
		f := landedNote(t, c, LandOptions{Dir: dir, TxID: "RB", SkipOutputs: true, Checked: true, Base: "HEAD", Log: &log}, "NOT_MERGED")
		for _, text := range append(said, "could not be checked: this clone does not have the commits of that change", "The landing is not refused for this") {
			if !strings.Contains(f.Message, text) {
				t.Errorf("the message lacks %q: %s", text, f.Message)
			}
		}
		if strings.Contains(f.Message, "merged since") || len(f.NextActions) != 0 {
			t.Errorf("%s, next actions %+v", f.Message, f.NextActions)
		}
		return log.String()
	}
	t.Run("origin has the commits no more", func(t *testing.T) {
		s, c, dir := scene(t, mergeScripts["squash"], "")
		s.script("git update-ref -d refs/pull/7/head; git reflog expire --expire=now --all; git gc -q --prune=now")
		log := note(t, c, dir, "origin did not give commit "+s.head+" by its ID", `"git fetch origin `+s.head+`"`, "What git said is in the log of this run")
		if !strings.Contains(log, "origin did not give commit "+s.head+": git fetch: ") {
			t.Errorf("the log lacks what git said: %s", log)
		}
	})
	t.Run("no origin", func(t *testing.T) {
		_, c, dir := scene(t, mergeScripts["squash"], "")
		gitScript(t, dir, "git remote remove origin")
		if log := note(t, c, dir, "it has no remote that is called origin"); strings.Contains(log, "fetching") {
			t.Errorf("fetched: %s", log)
		}
	})
	t.Run("a shallow clone", func(t *testing.T) {
		// Deep enough for the base commit of the rollback, and cut there.
		s, c, dir := scene(t, mergeScripts["squash"], "--depth 3")
		if log := note(t, c, dir, "they are not fetched into a shallow clone", "git fetch --unshallow origin"); strings.Contains(log, "fetching") {
			t.Errorf("fetched: %s", log)
		}
		if out := gitScript(t, dir, "git cat-file -e "+s.head+"^{commit} 2>/dev/null || echo missing"); out != "missing" {
			t.Errorf("the head was fetched into a shallow clone: %s", out)
		}
	})
	// The time is for the fetches of both commits together, and not for each.
	t.Run("one time for both commits", func(t *testing.T) {
		s, c := newLandScene(t), logOf(t)
		// The base of the change, too, is a commit that no branch has.
		s.script("git checkout -q -b gone main; git commit -q --allow-empty -m gone; git checkout -q main")
		undone := s.tx("A")
		undone.BaseSHA = s.git("rev-parse gone")
		applied(t, c, undone)
		applied(t, c, rollback(s))
		s.script("git update-ref refs/pull/7/head pr; git update-ref refs/pull/8/head gone; git branch -q -D gone\n" + branchGone)
		dir := filepath.Join(t.TempDir(), "clone")
		gitScript(t, s.repo, "git clone -q file://"+s.repo+" "+dir)
		// Each fetch alone ends in the time, and the two do not.
		defer func(d time.Duration) { undoneFetchTime = d }(undoneFetchTime)
		undoneFetchTime = 5 * time.Second
		gitScript(t, dir, `git config remote.origin.uploadpack 'sleep 3; git-upload-pack'`)
		note(t, c, dir, "the fetch of commit "+s.head+" from origin by its ID did not end within the two minutes")
	})
	t.Run("a fetch that does not end", func(t *testing.T) {
		defer func(d, h time.Duration) { undoneFetchTime, heldOutput = d, h }(undoneFetchTime, heldOutput)
		undoneFetchTime, heldOutput = 500*time.Millisecond, 100*time.Millisecond
		s, c, dir := scene(t, mergeScripts["squash"], "")
		// The program that serves the fetch waits, and leaves a file with its
		// process ID, which says afterwards that it was ended.
		pid := filepath.Join(t.TempDir(), "pid")
		gitScript(t, dir, `git config remote.origin.uploadpack 'echo $$ > `+pid+`; exec sleep 600 #'; git config remote.origin.url `+s.repo)
		start := time.Now()
		note(t, c, dir, "the fetch of commit "+s.head+" from origin by its ID did not end within the two minutes")
		if took := time.Since(start); took > 20*time.Second {
			t.Errorf("the landing took %s", took)
		}
		id, err := os.ReadFile(pid)
		if err != nil {
			t.Fatalf("the program of the fetch was not started: %v", err)
		}
		for range 50 {
			if gitScript(t, dir, "kill -0 "+strings.TrimSpace(string(id))+" 2>/dev/null && echo runs || echo ended") == "ended" {
				return
			}
			time.Sleep(100 * time.Millisecond)
		}
		t.Errorf("process %s, which the fetch started, still runs", strings.TrimSpace(string(id)))
	})
}

// A rollback that applied the base branch as it was undid a change that was
// not merged. With Checked it does not land on a commit that has that change:
// the pull request was merged since, and the base branch says what the
// rollback undid. Without Checked it lands, as before.
func TestLandWithCheckedRefusesARollbackWhoseChangeWasMergedSince(t *testing.T) {
	rollback := func(s *landScene) registry.Tx {
		return registry.Tx{ID: "RB", Kind: "rollback", Reverts: "A", BaseSHA: s.base, HeadSHA: s.base}
	}
	for how, merge := range mergeScripts {
		t.Run(how, func(t *testing.T) {
			s, c := newLandScene(t), logOf(t)
			applied(t, c, s.tx("A"))
			applied(t, c, rollback(s))
			s.script(merge + "\necho later > later; git add -A; git commit -q -m later")
			var log strings.Builder
			opt := LandOptions{Dir: s.repo, TxID: "RB", SkipOutputs: true, Checked: true, Base: "main", Log: &log}
			f := refusedLanding(t, c, opt, "NOT_MERGED")
			for _, text := range []string{"rollback of transaction A", s.git("rev-parse main")[:12], "merged since", "Nothing was landed", "keeps its reservation", "without -checked", `"tfbraid reconcile"`} {
				if !strings.Contains(f.Message, text) {
					t.Errorf("the message lacks %q: %s", text, f.Message)
				}
			}
			if want := []report.Action{{Action: "ask_human"}}; !reflect.DeepEqual(f.NextActions, want) || !strings.Contains(log.String(), "has the change of transaction A") {
				t.Errorf("next actions %+v; log %s", f.NextActions, log.String())
			}
			// Taken out of the base branch again, it lands.
			s.script("echo a0 > a; echo b0 > b; git commit -q -a -m 'taken out again'")
			opt.Coordinator = c
			if rep, err := Land(ctx, opt); err != nil || rep.Result != report.OK || rep.Transaction.Status != "LANDED" || len(rep.Findings) != 0 {
				t.Errorf("after the change was taken out: %+v, %v", rep, err)
			}
		})
	}
	// Without Checked nothing changed.
	s, c := newLandScene(t), logOf(t)
	applied(t, c, s.tx("A"))
	applied(t, c, rollback(s))
	s.script(mergeScripts["squash"])
	if rep, err := Land(ctx, LandOptions{Dir: s.repo, TxID: "RB", SkipOutputs: true, Base: "main", Coordinator: c}); err != nil || rep.Result != report.OK || rep.Transaction.Status != "LANDED" || len(rep.Findings) != 0 {
		t.Errorf("without -checked: %+v, %v", rep, err)
	}
	// And it does not move the record of one that has landed.
	s, c = newLandScene(t), logOf(t)
	applied(t, c, s.tx("A"))
	applied(t, c, rollback(s))
	landedAt(t, c, "RB", s.base)
	s.script(mergeScripts["squash"])
	if f := refusedLanding(t, c, LandOptions{Dir: s.repo, TxID: "RB", SkipOutputs: true, Checked: true, Base: "main"}, "NOT_MERGED"); !strings.Contains(f.Message, "has all of the change of transaction A") || !strings.Contains(f.Message, "The record stays as it is") {
		t.Errorf("a record: %s", f.Message)
	}

	// What lands with Checked: a base branch that never got the change, with
	// whatever else it got; and one for which the clone cannot tell. That is
	// not refused, and it is a note in the report, which says what was
	// missing: the pull request is closed before the rollback lands, by
	// people.
	for name, tt := range map[string]struct {
		known, single bool
		after, said   string
	}{
		"not merged": {true, false, "", ""},
		// The branch is deleted, and origin has its commits no more.
		"merged, a clone without":     {true, true, mergeScripts["squash"] + "\n" + branchGone, "this clone does not have the commits of that change, as after the branch of its pull request was deleted, and origin did not give commit"},
		"merged, no such transaction": {false, false, mergeScripts["squash"], "the coordinator does not have transaction A"},
		// Another commit made one of the two edits of the change: that is no
		// merge of it, and nothing of "was merged since" would be true.
		"a part of the change": {true, false, "echo a1 > a; git commit -q -a -m 'the same edit to one file'", "that commit has a part of that change and not all of it"},
		// The whole change, and the same line changed again since: git
		// gives a conflict, which is no answer and never a "has".
		"merged, and changed again": {true, false, mergeScripts["squash"] + "\necho a2 > a; git commit -q -a -m again", "git gives no plain answer"},
	} {
		t.Run(name, func(t *testing.T) {
			s, c := newLandScene(t), logOf(t)
			if tt.known {
				applied(t, c, s.tx("A"))
			}
			applied(t, c, rollback(s))
			s.script(tt.after + "\necho later > later; git add -A; git commit -q -m later")
			dir := s.repo
			if tt.single {
				dir = filepath.Join(t.TempDir(), "clone")
				gitScript(t, s.repo, "git clone -q --single-branch --branch main file://"+s.repo+" "+dir)
			}
			var log strings.Builder
			opt := LandOptions{Dir: dir, TxID: "RB", SkipOutputs: true, Checked: true, Base: "HEAD", Log: &log}
			if tt.said == "" {
				opt.Coordinator = c
				if rep, err := Land(ctx, opt); err != nil || rep.Result != report.OK || rep.Transaction.Status != "LANDED" || len(rep.Findings) != 0 || strings.Contains(log.String(), "could not check") {
					t.Fatalf("%+v, %v; log %s", rep, err, log.String())
				}
				return
			}
			f := landedNote(t, c, opt, "NOT_MERGED")
			for _, text := range []string{"rollback of transaction A", s.git("rev-parse main")[:12], "could not be checked: " + tt.said, "The landing is not refused for this", `"tfbraid reconcile"`} {
				if !strings.Contains(f.Message, text) {
					t.Errorf("the message lacks %q: %s", text, f.Message)
				}
			}
			if strings.Contains(f.Message, "merged since") || len(f.NextActions) != 0 {
				t.Errorf("%s, next actions %+v", f.Message, f.NextActions)
			}
			if !strings.Contains(log.String(), "could not check whether commit") || !strings.Contains(log.String(), tt.said) {
				t.Errorf("the log: %s", log.String())
			}
		})
	}

	// The whole change, made by other commits than those of the pull request:
	// the base branch says what the rollback undid, however it got there.
	t.Run("the whole change by other commits", func(t *testing.T) {
		s, c := newLandScene(t), logOf(t)
		applied(t, c, s.tx("A"))
		applied(t, c, rollback(s))
		s.script("echo a1 > a; git commit -q -a -m 'one edit'; echo b1 > b; git commit -q -a -m 'the other'")
		f := refusedLanding(t, c, LandOptions{Dir: s.repo, TxID: "RB", SkipOutputs: true, Checked: true, Base: "main"}, "NOT_MERGED")
		if !strings.Contains(f.Message, "has all of that change") {
			t.Errorf("%s", f.Message)
		}
	})

	// The rollback ran on a commit that had a part of the change already, as
	// one of its two edits. What the base branch got since is then not the
	// change: nothing is refused, although the commit now has all of it.
	t.Run("a base that had a part of it", func(t *testing.T) {
		s, c := newLandScene(t), logOf(t)
		applied(t, c, s.tx("A"))
		s.script("echo a1 > a; git commit -q -a -m 'the same edit to one file'")
		ran := s.git("rev-parse main")
		applied(t, c, registry.Tx{ID: "RB", Kind: "rollback", Reverts: "A", BaseSHA: ran, HeadSHA: ran})
		s.script("echo b1 > b; git commit -q -a -m 'the other edit'")
		rep, err := Land(ctx, LandOptions{Dir: s.repo, TxID: "RB", SkipOutputs: true, Checked: true, Base: "main", Coordinator: c})
		if err != nil || rep.Result != report.OK || rep.ExitCode() != 0 || rep.Transaction.Status != "LANDED" || len(rep.Findings) != 1 || rep.Findings[0].Blocking || rep.Findings[0].Code != "NOT_MERGED" {
			t.Fatalf("%+v, %v", rep, err)
		}
		if f := rep.Findings[0]; !strings.Contains(f.Message, "the commit that the rollback ran on has a part of that change itself") {
			t.Errorf("%s", f.Message)
		}
		// The note is in the summary of a step, which is this text.
		if text := rep.Markdown(); !strings.Contains(text, "NOT_MERGED") || !strings.Contains(text, "could not be checked: the commit that the rollback ran on") {
			t.Errorf("the markdown of the report lacks the note:\n%s", text)
		}
	})

	// A rollback of a merged change applied a commit of its own, and is not
	// asked: the base branch had the change when it ran. The change comes
	// back later, and the landing has nothing to say of that.
	t.Run("a rollback of a merged change", func(t *testing.T) {
		s, c := newLandScene(t), logOf(t)
		applied(t, c, s.tx("A"))
		s.script(mergeScripts["squash"])
		merged := s.git("rev-parse main")
		s.script("git revert --no-edit HEAD >/dev/null")
		applied(t, c, registry.Tx{ID: "RB", Kind: "rollback", Reverts: "A", BaseSHA: merged, HeadSHA: s.git("rev-parse main")})
		s.script("echo a1 > a; echo b1 > b; git commit -q -a -m 'the change again'")
		var log strings.Builder
		rep, err := Land(ctx, LandOptions{Dir: s.repo, TxID: "RB", SkipOutputs: true, Checked: true, Base: "main", Coordinator: c, Log: &log})
		if err != nil || rep.Result != report.OK || rep.Transaction.Status != "LANDED" || len(rep.Findings) != 0 || strings.Contains(log.String(), "could not check") {
			t.Errorf("%+v, %v; log %s", rep, err, log.String())
		}
	})

	// A second landing that moves the record says the same as a first one.
	t.Run("a record that moves", func(t *testing.T) {
		s, c := newLandScene(t), logOf(t)
		applied(t, c, rollback(s))
		landedAt(t, c, "RB", s.base)
		s.script("echo later > later; git add -A; git commit -q -m later")
		rep, err := Land(ctx, LandOptions{Dir: s.repo, TxID: "RB", SkipOutputs: true, Checked: true, Base: "main", Coordinator: c})
		if err != nil || rep.Result != report.OK || len(rep.Findings) != 1 || rep.Findings[0].Blocking || rep.Findings[0].Code != "NOT_MERGED" ||
			!strings.Contains(rep.Findings[0].Message, "the coordinator does not have transaction A") {
			t.Fatalf("%+v, %v", rep, err)
		}
		if tx, _ := loaded(t, c).Find("RB"); tx.LandedSHA != s.git("rev-parse main") {
			t.Errorf("recorded %q", tx.LandedSHA)
		}
		// The same commit again has nothing to move, and nothing to say.
		if rep, err := Land(ctx, LandOptions{Dir: s.repo, TxID: "RB", SkipOutputs: true, Checked: true, Base: "main", Coordinator: c}); err != nil || rep.Result != report.OK || len(rep.Findings) != 0 {
			t.Errorf("again: %+v, %v", rep, err)
		}
	})
}

// A rollback of a transaction that changed no file, as one of an empty commit
// or of the base commit itself, has nothing that could have been merged
// since. With Checked it lands without a note: before, the note said that git
// could not read the change, which was not so.
func TestLandWithCheckedOfARollbackOfNoChange(t *testing.T) {
	for name, head := range map[string]string{
		"the base commit itself": "",
		"an empty commit":        "git checkout -q -b empty main; git commit -q --allow-empty -m nothing; git checkout -q main",
	} {
		t.Run(name, func(t *testing.T) {
			s, c := newLandScene(t), logOf(t)
			undone := registry.Tx{ID: "A", PRRef: "o/r#7", BaseSHA: s.base, HeadSHA: s.base}
			if head != "" {
				s.script(head)
				undone.HeadSHA = s.git("rev-parse empty")
			}
			applied(t, c, undone)
			applied(t, c, registry.Tx{ID: "RB", Kind: "rollback", Reverts: "A", BaseSHA: s.base, HeadSHA: s.base})
			s.script("echo later > later; git add -A; git commit -q -m later")
			var log strings.Builder
			rep, err := Land(ctx, LandOptions{Dir: s.repo, TxID: "RB", SkipOutputs: true, Checked: true, Base: "main", Coordinator: c, Log: &log})
			if err != nil || rep.Result != report.OK || rep.Transaction.Status != "LANDED" || len(rep.Findings) != 0 || strings.Contains(log.String(), "could not") {
				t.Errorf("%+v, %v; log %s", rep, err, log.String())
			}
		})
	}
}

// A repair applied a commit of the base branch, and a second landing with
// Checked is not asked for a merge, as a first one is not: its record moves
// to the commit that is named, also where the clone lacks its commits.
func TestLandWithCheckedMovesTheRecordOfARepair(t *testing.T) {
	s, c := newLandScene(t), logOf(t)
	gone := strings.Repeat("3", 40)
	applied(t, c, registry.Tx{ID: "R", Kind: "repair", BaseSHA: gone, HeadSHA: gone})
	landedAt(t, c, "R", s.base)
	s.script("echo later > later; git add -A; git commit -q -m later")
	rep, err := Land(ctx, LandOptions{Dir: s.repo, TxID: "R", SkipOutputs: true, Checked: true, Base: "main", Coordinator: c})
	if err != nil || rep.Result != report.OK || len(rep.Findings) != 0 {
		t.Fatalf("%+v, %v", rep, err)
	}
	if tx, _ := loaded(t, c).Find("R"); tx.LandedSHA != s.git("rev-parse main") {
		t.Errorf("recorded %q, want the commit that was named", tx.LandedSHA)
	}
	// A change with the same commits is asked, and its record stays.
	applied(t, c, registry.Tx{ID: "C", BaseSHA: gone, HeadSHA: gone})
	landedAt(t, c, "C", s.base)
	refusedLanding(t, c, LandOptions{Dir: s.repo, TxID: "C", SkipOutputs: true, Checked: true, Base: "main"}, "NOT_MERGED")
}

// A change that was applied on the branch of another pull request has the
// tip of that branch as its base commit. After that branch is merged with a
// squash, the base branch never contains it, and Checked refuses the landing
// although the change is merged: the clone cannot tell this from a branch
// that left the base branch. The message says so, and a person lands it.
func TestLandWithCheckedRefusesAStackedChange(t *testing.T) {
	s, c := newLandScene(t), logOf(t)
	s.script(`git checkout -q -b parent; echo p > p; git add -A; git commit -q -m parent
git checkout -q -b child; echo c > c; git add -A; git commit -q -m child; git checkout -q main
git merge -q --squash parent; git commit -q -m 'parent, squashed'
git merge -q --squash child; git commit -q -m 'child, squashed'`)
	stacked := registry.Tx{ID: "S", PRRef: "o/r#8", BaseSHA: s.git("rev-parse parent"), HeadSHA: s.git("rev-parse child")}
	applied(t, c, stacked)
	opt := LandOptions{Dir: s.repo, TxID: "S", SkipOutputs: true, Checked: true, Base: "main"}
	f := refusedLanding(t, c, opt, "NOT_MERGED")
	for _, text := range []string{"does not contain commit " + stacked.BaseSHA[:12], "the branch of another pull request that was merged with a squash or a rebase", "lands at a machine without -checked"} {
		if !strings.Contains(f.Message, text) {
			t.Errorf("the message lacks %q: %s", text, f.Message)
		}
	}
	if strings.Contains(f.Message, "-unmerged") {
		t.Errorf("the merge was found, and -unmerged is no way out: %s", f.Message)
	}
	opt.Checked, opt.Coordinator = false, c
	if rep, err := Land(ctx, opt); err != nil || rep.Result != report.OK || rep.Transaction.Status != "LANDED" || len(rep.Findings) != 0 {
		t.Errorf("without -checked: %+v, %v", rep, err)
	}
}

// For a rollback, the commit that a clone lacks is on the branch that the
// rollback was pushed to, or on the base branch, and on no ref of a pull
// request: the message names where it is.
func TestMergeOfSaysWhereTheCommitOfARollbackIs(t *testing.T) {
	s := newLandScene(t)
	s.script(mergeScripts["squash"])
	gone := strings.Repeat("2", 40)
	for name, tt := range map[string]struct {
		tx   registry.Tx
		want string
	}{
		"of a merged change": {registry.Tx{Kind: "rollback", Reverts: "A", BaseSHA: s.git("rev-parse main"), HeadSHA: gone}, "tfbraid-rollback-A"},
		"of the base branch": {registry.Tx{Kind: "rollback", Reverts: "A", BaseSHA: gone, HeadSHA: gone}, "Fetch the base branch"},
	} {
		answer, why, err := (LandOptions{Dir: s.repo}).mergeOf(ctx, tt.tx, s.git("rev-parse main"))
		if answer != mergeUnknown || err != nil || !strings.Contains(why, "does not have the commit "+gone) || !strings.Contains(why, tt.want) ||
			strings.Contains(why, "pull") || strings.Contains(why, "squash") {
			t.Errorf("%s: %d, %s, %v", name, answer, why, err)
		}
	}
}

// undoneScene is a rollback of a change that was squashed since, with the
// branch of its pull request deleted: origin, with what the coordinator has
// of the two, and a clone of its branches that lacks the head of the change.
// a alters the transaction of the change before it is recorded.
func undoneScene(t *testing.T, clone string, a func(*landScene, *registry.Tx)) (s *landScene, c coord.Coordinator, dir string) {
	t.Helper()
	s, c = newLandScene(t), logOf(t)
	undone := s.tx("A")
	if a != nil {
		a(s, &undone)
	}
	applied(t, c, undone)
	applied(t, c, registry.Tx{ID: "RB", Kind: "rollback", Reverts: "A", BaseSHA: s.base, HeadSHA: s.base})
	s.script(mergeScripts["squash"] + "\ngit update-ref refs/pull/7/head pr\n" + branchGone)
	dir = filepath.Join(t.TempDir(), "clone")
	gitScript(t, s.repo, "git clone -q "+clone+" file://"+s.repo+" "+dir)
	return s, c, dir
}

// hasObject says whether the clone has the object, and git fetches none for it.
func hasObject(t *testing.T, dir, id string) bool {
	t.Helper()
	return gitScript(t, dir, "GIT_NO_LAZY_FETCH=1 git cat-file -e "+id+" 2>/dev/null && echo yes || echo no") == "yes"
}

// What a landing with Checked fetches, how, and what it says where it gets
// nothing.
func TestLandWithCheckedFetchOfAnUndoneChange(t *testing.T) {
	opt := func(dir string, log *strings.Builder) LandOptions {
		return LandOptions{Dir: dir, TxID: "RB", SkipOutputs: true, Checked: true, Base: "origin/main", Log: log}
	}
	note := func(t *testing.T, c coord.Coordinator, dir string, said ...string) (message, logged string) {
		t.Helper()
		var log strings.Builder
		f := landedNote(t, c, opt(dir, &log), "NOT_MERGED")
		for _, text := range said {
			if !strings.Contains(f.Message, text) {
				t.Errorf("the message lacks %q: %s", text, f.Message)
			}
		}
		return f.Message, log.String()
	}

	// In a repository of SHA-1, 64 hex digits are the name of a ref to git.
	// The coordinator can name it: nothing of that ref is fetched.
	t.Run("an ID of another length", func(t *testing.T) {
		name := strings.Repeat("ab", 32)
		s, c, dir := undoneScene(t, "", func(_ *landScene, undone *registry.Tx) { undone.HeadSHA = name })
		s.script("git checkout -q --orphan foreign; echo foreign > foreign; git add -A; git commit -q -m foreign; git branch " + name + "; git checkout -q -f main")
		foreign := s.git("rev-parse foreign")
		_, log := note(t, c, dir, "names a commit by an ID of another length", "neither looked for nor fetched")
		if strings.Contains(log, "fetching") || hasObject(t, dir, foreign) {
			t.Errorf("fetched: %s", log)
		}
	})

	// The command, and what is in its environment, as git gets them. The
	// options -c are for versions of git that the test may not have.
	t.Run("the command", func(t *testing.T) {
		if runtime.GOOS == "windows" {
			t.Skip("the program is a script of sh")
		}
		s, c, dir := undoneScene(t, "", nil)
		real, err := exec.LookPath("git")
		if err != nil {
			t.Fatal(err)
		}
		bin := t.TempDir()
		calls := filepath.Join(bin, "calls")
		script := "#!/bin/sh\necho \"prompt=${GIT_TERMINAL_PROMPT-unset} lazy=${GIT_NO_LAZY_FETCH-unset} $*\" >> '" + calls + "'\nexec '" + real + "' \"$@\"\n"
		if err := os.WriteFile(filepath.Join(bin, "git"), []byte(script), 0o755); err != nil {
			t.Fatal(err)
		}
		t.Setenv("GIT_TERMINAL_PROMPT", "1")
		t.Setenv("PATH", bin+string(os.PathListSeparator)+os.Getenv("PATH"))
		var log strings.Builder
		refusedLanding(t, c, opt(dir, &log), "NOT_MERGED")
		out, err := os.ReadFile(calls)
		if err != nil {
			t.Fatal(err)
		}
		var fetches, asked int
		for line := range strings.SplitSeq(string(out), "\n") {
			switch {
			case strings.Contains(line, " fetch "):
				fetches++
				want := " -C " + dir + " -c remote.origin.followRemoteHEAD=never -c gc.auto=0 -c maintenance.auto=false " +
					"fetch --quiet --no-tags --no-recurse-submodules --refmap= --no-write-fetch-head origin " + s.head
				if !strings.HasPrefix(line, "prompt=0 ") || !strings.HasSuffix(line, want) {
					t.Errorf("the fetch is %q, want prompt=0 and %q", line, want)
				}
			case strings.HasSuffix(line, "cat-file -e "+s.head+"^{commit}"):
				asked++
				if !strings.Contains(line, " lazy=1 ") {
					t.Errorf("git may fetch by itself for %q", line)
				}
			}
		}
		if fetches != 1 || asked < 2 {
			t.Errorf("%d fetches, asked %d times:\n%s", fetches, asked, out)
		}
	})

	// What a fetch leaves running, as a kept connection of ssh, holds the
	// pipe of its errors: the landing does not wait for it.
	t.Run("a process that the fetch leaves behind", func(t *testing.T) {
		if runtime.GOOS == "windows" {
			t.Skip("the programs are of sh")
		}
		defer func(h time.Duration) { heldOutput = h }(heldOutput)
		heldOutput = 100 * time.Millisecond
		s, c, dir := undoneScene(t, "", nil)
		pid := filepath.Join(t.TempDir(), "pid")
		gitScript(t, dir, `git config remote.origin.uploadpack 'sleep 60 </dev/null >/dev/null & echo $! > `+pid+`; git-upload-pack'; git config remote.origin.url `+s.repo)
		t.Cleanup(func() { gitScript(t, dir, "kill $(cat "+pid+") 2>/dev/null || true") })
		start := time.Now()
		var log strings.Builder
		refusedLanding(t, c, opt(dir, &log), "NOT_MERGED")
		if took := time.Since(start); took > 30*time.Second {
			t.Errorf("the landing took %s", took)
		}
	})

	for name, gone := range map[string]string{"only the head can be had": "base", "only the base can be had": "head"} {
		t.Run(name, func(t *testing.T) {
			var base string
			s, c, dir := undoneScene(t, "--single-branch", func(s *landScene, undone *registry.Tx) {
				s.script("git checkout -q -b other main; git commit -q --allow-empty -m other; git checkout -q main")
				base = s.git("rev-parse other")
				undone.BaseSHA = base
			})
			s.script("git update-ref refs/pull/8/head other; git branch -q -D other")
			lost, kept, ref := base, s.head, "refs/pull/8/head"
			if gone == "head" {
				lost, kept, ref = s.head, base, "refs/pull/7/head"
			}
			s.script("git update-ref -d " + ref + "; git reflog expire --expire=now --all; git gc -q --prune=now")
			if hasObject(t, dir, lost) || hasObject(t, dir, kept) {
				t.Fatal("the clone has a commit of the change before the landing")
			}
			note(t, c, dir, "origin did not give commit "+lost+" by its ID", "as for a failure of the network or of DNS")
			if hasObject(t, dir, lost) {
				t.Errorf("the clone has the commit that origin lost")
			}
			if gone == "head" && !hasObject(t, dir, kept) {
				t.Errorf("the base was not fetched")
			}
		})
	}

	t.Run("an ID of no commit", func(t *testing.T) {
		var blob string
		_, c, dir := undoneScene(t, "--single-branch", func(s *landScene, undone *registry.Tx) {
			blob = gitScript(t, s.repo, "echo only-on-origin | git hash-object -w --stdin")
			gitScript(t, s.repo, "git update-ref refs/blobs/one "+blob)
			undone.HeadSHA = blob
		})
		message, _ := note(t, c, dir, "from origin ended well and brought no commit of that ID", blob)
		if strings.Contains(message, "in the log") {
			t.Errorf("the message points at the log: %s", message)
		}
	})

	// git names the URL of origin in what it prints.
	for name, how := range map[string]string{
		"a query in the URL of origin": `git config remote.origin.url 'http://user:hunter2@127.0.0.1:1/r.git?sig=zzsignature'`,
		"a URL that the server prints": `git config remote.origin.uploadpack 'echo "cannot reach https://user:hunter2@host.invalid/r?sig=zzsignature" >&2; exit 1 #'
git config remote.origin.url "$(git config remote.origin.url | sed s,file://,,)"`,
	} {
		t.Run(name, func(t *testing.T) {
			t.Setenv("NO_PROXY", "127.0.0.1")
			t.Setenv("no_proxy", "127.0.0.1")
			_, c, dir := undoneScene(t, "", nil)
			gitScript(t, dir, how)
			_, log := note(t, c, dir, "origin did not give commit")
			if !strings.Contains(log, "git fetch: ") || !strings.Contains(log, "://") || strings.Contains(log, "hunter2") || strings.Contains(log, "zzsignature") {
				t.Errorf("the log: %s", log)
			}
		})
	}

	// The last attempt of the change ran on the base branch with the change,
	// and added nothing: the change is that of the attempt before, whose
	// commits the journal alone has (changeOf).
	t.Run("the commits of an earlier attempt", func(t *testing.T) {
		s, c, dir := undoneScene(t, "", func(_ *landScene, undone *registry.Tx) { undone.HeadSHA = undone.BaseSHA })
		value := fmt.Sprintf(`{"epoch": 1, "base": %q, "head": %q}`, s.base, s.head)
		if err := c.AppendEvent(ctx, "A", coord.Event{Type: eventApprovalChecked, IDKey: "approval", IDValue: value}); err != nil {
			t.Fatal(err)
		}
		if hasObject(t, dir, s.head) {
			t.Fatal("the clone has the head")
		}
		var log strings.Builder
		f := refusedLanding(t, c, opt(dir, &log), "NOT_MERGED")
		if !strings.Contains(f.Message, "it was merged since") || !strings.Contains(log.String(), "fetching it from origin by its ID") {
			t.Errorf("%s; log %s", f.Message, log.String())
		}
	})

	// git in a partial clone fetches what it is asked for and lacks, unless it
	// is told not to, which git 2.45 and newer can be.
	t.Run("a partial clone", func(t *testing.T) {
		var major, minor int
		version := gitScript(t, t.TempDir(), "git version")
		if _, err := fmt.Sscanf(version, "git version %d.%d", &major, &minor); err != nil {
			t.Fatalf("%q: %v", version, err)
		}
		if major < 2 || major == 2 && minor < 45 {
			t.Skipf("%s fetches a missing object by itself: GIT_NO_LAZY_FETCH is of git 2.45", version)
		}
		s, c, dir := undoneScene(t, "", nil)
		s.script("git config uploadpack.allowFilter true; git config uploadpack.allowAnySHA1InWant true")
		dir = filepath.Join(t.TempDir(), "partial")
		gitScript(t, s.repo, "git clone -q --filter=blob:none file://"+s.repo+" "+dir)
		if hasObject(t, dir, s.head) {
			t.Fatal("the clone has the head")
		}
		var log strings.Builder
		refusedLanding(t, c, opt(dir, &log), "NOT_MERGED")
		if !strings.Contains(log.String(), "fetching it from origin by its ID") {
			t.Errorf("git fetched the commit by itself: %s", log.String())
		}
	})
}
