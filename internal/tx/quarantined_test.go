package tx

import (
	"path/filepath"
	"reflect"
	"slices"
	"strings"
	"testing"
	"time"

	"github.com/yusukensanta/tfbraid/internal/coord"
	"github.com/yusukensanta/tfbraid/internal/coord/sqlite"
	"github.com/yusukensanta/tfbraid/internal/footprint"
	"github.com/yusukensanta/tfbraid/internal/registry"
	"github.com/yusukensanta/tfbraid/internal/report"
	"github.com/yusukensanta/tfbraid/internal/verify"
)

// A transaction that is QUARANTINED gets one answer from every command that
// is told to go on with it: an apply that continues it, a rollback of it, and
// its landing, by its ID and by its pull request. The report is blocked (exit
// code 3), and its finding has recover as the next action, with the command.
// None of them plans, changes the registry, or ends with an error. That is so
// for one that the registry has as QUARANTINED, and for one whose apply fell
// silent and whose lease ran out, which the next reservation quarantines.
func TestAQuarantinedTransactionIsAnsweredAlike(t *testing.T) {
	now := time.Date(2026, 12, 30, 3, 0, 0, 0, time.UTC)
	limits := registry.DefaultOptions()
	actor := registry.Actor{Kind: "agent", Name: "test"}
	late := func() time.Time { return now.Add(limits.Lease + time.Minute) }
	for name, expire := range map[string]bool{"stored as QUARANTINED": true, "its lease has run out": false} {
		t.Run(name, func(t *testing.T) {
			c, err := sqlite.Open(ctx, filepath.Join(t.TempDir(), "log.db"))
			if err != nil {
				t.Fatal(err)
			}
			defer c.Close()
			reg, d, err := registry.Reserve(registry.New(), registry.Tx{
				ID: "CUT", Kind: "change", Actor: actor, PRRef: "o/r#1", Claims: []footprint.Claim{claim("w", "addr:t.a")},
			}, false, now, limits)
			if err != nil || d.Outcome != registry.Granted {
				t.Fatalf("%+v, %v", d, err)
			}
			if reg, err = registry.Advance(reg, "CUT", 1, registry.Applying, now, limits); err != nil {
				t.Fatal(err)
			}
			if expire {
				reg = registry.Expire(reg, late())
			}
			if _, err := coord.Update(ctx, c, func(registry.Registry) (registry.Registry, error) { return reg, nil }); err != nil {
				t.Fatal(err)
			}
			before, _, err := c.Load(ctx)
			if err != nil {
				t.Fatal(err)
			}
			apply := ApplyOptions{PlanOptions: PlanOptions{Coordinator: c, Now: late}, Actor: actor, AutoApprove: true, TxID: "CUT"}
			for command, run := range map[string]func() (report.Report, error){
				"apply": func() (report.Report, error) { return Apply(ctx, apply) },
				"rollback": func() (report.Report, error) {
					return Rollback(ctx, RollbackOptions{Coordinator: c, TxID: "CUT", Actor: actor, AutoApprove: true, Now: late})
				},
				"land": func() (report.Report, error) { return Land(ctx, LandOptions{Coordinator: c, TxID: "CUT", Now: late}) },
				"land of the pull request": func() (report.Report, error) {
					return Land(ctx, LandOptions{Coordinator: c, PRRef: "o/r#1", Now: late})
				},
			} {
				rep, err := run()
				if err != nil || rep.Result != report.Blocked || rep.ExitCode() != 3 || len(rep.Findings) != 1 {
					t.Errorf("%s: %+v, %v", command, rep, err)
					continue
				}
				fd := rep.Findings[0]
				if fd.Code != "IN_DOUBT" || !fd.Blocking ||
					!reflect.DeepEqual(fd.NextActions, []report.Action{{Action: "recover", Command: []string{"tfbraid", "recover", "CUT"}}}) ||
					!reflect.DeepEqual(fd.ConflictsWith, []report.TxRef{{Tx: "CUT", Status: "QUARANTINED", PRRef: "o/r#1"}}) ||
					!strings.Contains(fd.Message, "Transaction CUT is QUARANTINED") || !strings.Contains(fd.Message, `"tfbraid recover CUT"`) {
					t.Errorf("%s: %+v", command, fd)
				}
				if want := strings.Fields(command)[0]; rep.Command != want {
					t.Errorf("%s: the report is of %q", command, rep.Command)
				}
				if command != "rollback" && (rep.Transaction == nil || rep.Transaction.ID != "CUT" || rep.Transaction.Status != "QUARANTINED") {
					t.Errorf("%s: transaction %+v", command, rep.Transaction)
				}
				if command == "rollback" && (rep.Rollback == nil || rep.Rollback.Reverts != "CUT") {
					t.Errorf("rollback: %+v", rep.Rollback)
				}
			}
			// Nothing was written: no command took the place of recover.
			if after, _, err := c.Load(ctx); err != nil || !reflect.DeepEqual(after, before) {
				t.Errorf("the registry changed: %+v, %v", after, err)
			}
			if attempts, err := c.Attempts(ctx, time.Time{}); err != nil || len(attempts) != 0 {
				t.Errorf("attempts: %+v, %v", attempts, err)
			}
		})
	}
}

// A reservation that a QUARANTINED transaction is in the way of has recover
// as its first next action for that one: waiting does not end it. Recover
// does not release what it holds, so the wait that follows has it as well,
// beside every other transaction in the way, and the message says so.
func TestForecastNamesRecoverForAQuarantinedBlocker(t *testing.T) {
	conflict := func(key string) []footprint.Conflict {
		c := claim("w", key)
		return []footprint.Conflict{{Code: footprint.WriteWrite, Mine: c, Theirs: c}}
	}
	d := registry.Decision{Outcome: registry.Blocked, Blockers: []registry.Blocker{
		{TxID: "CUT", PRRef: "o/r#1", Status: registry.Quarantined, Conflicts: conflict("addr:t.a")},
	}}
	writes := []report.Write{{Address: "t.a", Origin: "diff"}}
	recoverCut := report.Action{Action: "recover", Command: []string{"tfbraid", "recover", "CUT"}}
	got := forecast(d, writes, verify.Shown{}, nil)
	if len(got) != 1 || !reflect.DeepEqual(got[0].NextActions, []report.Action{recoverCut, {Action: "wait", AfterTx: []string{"CUT"}}}) {
		t.Fatalf("%+v", got)
	}
	for _, part := range []string{
		messages[footprint.WriteWrite] + " Transaction CUT is QUARANTINED", `Run "tfbraid recover CUT" first.`,
		"Recover does not release what the transaction holds", "until it has landed, or was rolled back and the rollback has landed",
		"wait for that after recover, and then run this command again",
	} {
		if !strings.Contains(got[0].Message, part) {
			t.Errorf("the message lacks %q: %s", part, got[0].Message)
		}
	}
	d.Blockers = append(d.Blockers, registry.Blocker{TxID: "BUSY", Status: registry.Applying, Conflicts: conflict("addr:t.a")})
	got = forecast(d, writes, verify.Shown{}, nil)
	if len(got) != 1 || !reflect.DeepEqual(got[0].NextActions, []report.Action{recoverCut, {Action: "wait", AfterTx: []string{"CUT", "BUSY"}}}) {
		t.Fatalf("%+v", got)
	}
	// Without a QUARANTINED one the message is the plain one.
	d.Blockers = d.Blockers[1:]
	if got = forecast(d, writes, verify.Shown{}, nil); len(got) != 1 || got[0].Message != messages[footprint.WriteWrite] {
		t.Fatalf("%+v", got)
	}
	// A QUARANTINED transaction of the pull request that asks is recovered,
	// and not waited for: it ends with the merge, or with this apply.
	d.Blockers = []registry.Blocker{
		{TxID: "CUT", PRRef: "o/r#1", Status: registry.Quarantined, Conflicts: conflict("addr:t.a")},
		{TxID: "BUSY", PRRef: "o/r#2", Status: registry.Applying, Conflicts: conflict("addr:t.a")},
	}
	own := PlanOptions{PRRef: "o/r#1"}
	if got = own.refusedBy(d, writes, verify.Shown{}); len(got) != 1 ||
		!reflect.DeepEqual(got[0].NextActions, []report.Action{recoverCut, {Action: "wait", AfterTx: []string{"BUSY"}}}) {
		t.Fatalf("%+v", got)
	}
	d.Blockers = d.Blockers[:1]
	if got = own.refusedBy(d, writes, verify.Shown{}); len(got) != 1 || !reflect.DeepEqual(got[0].NextActions, []report.Action{recoverCut}) {
		t.Fatalf("%+v", got)
	}
	// The message follows the actions: nothing is waited for, and the
	// command is run again after recover.
	if want := messages[footprint.WriteWrite] + " Transaction CUT is QUARANTINED: its apply was cut off, and waiting does not end that. " +
		`Run "tfbraid recover CUT" first. It is of this pull request: recover leaves it COMMITTED or PARTIAL, with what it holds, ` +
		"and nothing waits for it to land, since that follows the merge. After recover, run this command again: it goes on with the pull request."; got[0].Message != want {
		t.Errorf("the message of its own pull request:\n%s\nwant\n%s", got[0].Message, want)
	}
	if got = (PlanOptions{PRRef: "o/r#3"}).refusedBy(d, writes, verify.Shown{}); len(got) != 1 ||
		!reflect.DeepEqual(got[0].NextActions, []report.Action{recoverCut, {Action: "wait", AfterTx: []string{"CUT"}}}) ||
		strings.Contains(got[0].Message, "of this pull request") || !strings.Contains(got[0].Message, "So wait for that after recover, and then run this command again.") {
		t.Fatalf("%+v", got)
	}
	// One of the pull request that moves is waited for: another apply of
	// the pull request has it.
	d.Blockers = []registry.Blocker{{TxID: "MINE", PRRef: "o/r#1", Status: registry.Applying, Conflicts: conflict("addr:t.a")}}
	if got = own.refusedBy(d, writes, verify.Shown{}); len(got) != 1 || !reflect.DeepEqual(got[0].NextActions, []report.Action{{Action: "wait", AfterTx: []string{"MINE"}}}) {
		t.Fatalf("%+v", got)
	}
	// With a COMMITTED one of the pull request, which a person decides on,
	// recover still comes first, whoever the QUARANTINED one is of; then the
	// person, and then the wait for the others.
	done := registry.Blocker{TxID: "DONE", PRRef: "o/r#1", Status: registry.Committed, Conflicts: conflict("addr:t.a")}
	theirs := registry.Blocker{TxID: "THEIRS", PRRef: "o/r#2", Status: registry.Quarantined, Conflicts: conflict("addr:t.a")}
	recoverTheirs := report.Action{Action: "recover", Command: []string{"tfbraid", "recover", "THEIRS"}}
	mineCut := registry.Blocker{TxID: "CUT", PRRef: "o/r#1", Status: registry.Quarantined, Conflicts: conflict("addr:t.a")}
	busy := registry.Blocker{TxID: "BUSY", PRRef: "o/r#2", Status: registry.Applying, Conflicts: conflict("addr:t.a")}
	for name, tt := range map[string]struct {
		blockers []registry.Blocker
		want     []report.Action
	}{
		"both of it":                   {[]registry.Blocker{done, mineCut}, []report.Action{recoverCut, {Action: "ask_human"}}},
		"both of it, the other order":  {[]registry.Blocker{mineCut, done}, []report.Action{recoverCut, {Action: "ask_human"}}},
		"both of it, and a moving one": {[]registry.Blocker{done, busy, mineCut}, []report.Action{recoverCut, {Action: "ask_human"}, {Action: "wait", AfterTx: []string{"BUSY"}}}},
		"a QUARANTINED one of another": {[]registry.Blocker{done, theirs}, []report.Action{recoverTheirs, {Action: "ask_human"}, {Action: "wait", AfterTx: []string{"THEIRS"}}}},
		"two QUARANTINED":              {[]registry.Blocker{theirs, done, mineCut}, []report.Action{recoverTheirs, recoverCut, {Action: "ask_human"}, {Action: "wait", AfterTx: []string{"THEIRS"}}}},
		"alone":                        {[]registry.Blocker{done}, []report.Action{{Action: "ask_human"}}},
	} {
		d.Blockers = tt.blockers
		if got = own.refusedBy(d, writes, verify.Shown{}); len(got) != 1 || !reflect.DeepEqual(got[0].NextActions, tt.want) ||
			!strings.Contains(got[0].Message, " Transaction DONE is of this pull request: it applied an earlier commit") {
			t.Errorf("%s: %+v", name, got)
		}
	}
}

// What a finding says of the QUARANTINED transactions in the way is what its
// next actions are. For one of another pull request: recover, and then the
// wait for a landing that the other pull request brings about, which can be
// a wait for people. For one of the pull request that asks: recover, and
// then the command again, with no wait.
func TestHoldsAfterRecoverSaysWhoseTheLandingIs(t *testing.T) {
	cut, cut2 := report.TxRef{Tx: "CUT", Status: "QUARANTINED", PRRef: "o/r#1"}, report.TxRef{Tx: "CUT2", Status: "QUARANTINED", PRRef: "o/r#1"}
	far, far2 := report.TxRef{Tx: "FAR", Status: "QUARANTINED", PRRef: "o/r#2"}, report.TxRef{Tx: "FAR2", Status: "QUARANTINED"}
	busy := report.TxRef{Tx: "BUSY", Status: "APPLYING", PRRef: "o/r#1"}
	first := func(ref report.TxRef) bool { return ref.PRRef == "o/r#1" }
	const (
		landing = "unless it finds that nothing was applied, the transaction is COMMITTED or PARTIAL then, " +
			"and is in the way until it has landed, or was rolled back and the rollback has landed. " +
			"That landing is for the pull request of the transaction: its people or its jobs retry the apply or merge, and land it, " +
			"so the wait can be one for people. So wait for that after recover, and then run this command again."
		one   = ` Transaction FAR is QUARANTINED: its apply was cut off, and waiting does not end that. Run "tfbraid recover FAR" first.`
		two   = ` The transactions FAR, FAR2 are QUARANTINED: their applies were cut off, and waiting does not end that. Run "tfbraid recover" for each of them first.`
		mine  = ` Transaction CUT is QUARANTINED: its apply was cut off, and waiting does not end that. Run "tfbraid recover CUT" first.`
		mine2 = ` The transactions CUT, CUT2 are QUARANTINED: their applies were cut off, and waiting does not end that. Run "tfbraid recover" for each of them first.`
		its   = " It is of this pull request: recover leaves it COMMITTED or PARTIAL, with what it holds, and nothing waits for it to land, since that follows the merge."
		their = " They are of this pull request: recover leaves each COMMITTED or PARTIAL, with what it holds, and nothing waits for them to land, since that follows the merge."
		again = " After recover, run this command again: it goes on with the pull request."
	)
	for name, tt := range map[string]struct {
		holders []report.TxRef
		own     func(report.TxRef) bool
		want    string
	}{
		"none":                    {[]report.TxRef{busy}, first, ""},
		"of another":              {[]report.TxRef{far, busy, far}, first, one + " Recover does not release what the transaction holds: " + landing},
		"two of others":           {[]report.TxRef{far, far2}, first, two + " Recover does not release what a transaction holds: " + landing},
		"nobody asks":             {[]report.TxRef{cut}, nil, strings.ReplaceAll(one, "FAR", "CUT") + " Recover does not release what the transaction holds: " + landing},
		"its own":                 {[]report.TxRef{busy, cut}, first, mine + its + again},
		"two of its own":          {[]report.TxRef{cut, cut2, cut}, first, mine2 + their + again},
		"its own and of another":  {[]report.TxRef{far, cut}, first, mine + its + one + " Recover does not release what the transaction holds: " + landing},
		"two of each, in between": {[]report.TxRef{far, cut, far2, cut2}, first, mine2 + their + two + " Recover does not release what a transaction holds: " + landing},
	} {
		if got := holdsAfterRecover(tt.holders, tt.own); got != tt.want {
			t.Errorf("%s:\n%s\nwant\n%s", name, got, tt.want)
		}
	}
}

// The next actions for transactions in the way come from one place: recover
// with its command for each one that is QUARANTINED, and then one wait for
// all of them, in the order given and each transaction once. The wait has
// the QUARANTINED ones too, since recover leaves them holding what they
// held; it does not have those that end with the merge of the pull request
// that asks.
func TestAfterHolders(t *testing.T) {
	cut, cut2 := report.TxRef{Tx: "CUT", Status: "QUARANTINED"}, report.TxRef{Tx: "CUT2", Status: "QUARANTINED", PRRef: "o/r#2"}
	busy, queued := report.TxRef{Tx: "BUSY", Status: "APPLYING"}, report.TxRef{Tx: "QUEUED", Status: "WAITING"}
	recoverOf := func(id string) report.Action {
		return report.Action{Action: "recover", Command: []string{"tfbraid", "recover", id}}
	}
	wait := func(again []string, ids ...string) report.Action {
		return report.Action{Action: "wait", AfterTx: ids, Command: again}
	}
	again := []string{"tfbraid", "reconcile"}
	second := func(ref report.TxRef) bool { return ref.PRRef == "o/r#2" }
	for name, tt := range map[string]struct {
		holders []report.TxRef
		own     func(report.TxRef) bool
		again   []string
		want    []report.Action
	}{
		"none":             {nil, nil, nil, nil},
		"moving":           {[]report.TxRef{busy, queued}, nil, nil, []report.Action{wait(nil, "BUSY", "QUEUED")}},
		"quarantined":      {[]report.TxRef{cut}, nil, nil, []report.Action{recoverOf("CUT"), wait(nil, "CUT")}},
		"two quarantined":  {[]report.TxRef{cut, cut2, cut}, nil, nil, []report.Action{recoverOf("CUT"), recoverOf("CUT2"), wait(nil, "CUT", "CUT2")}},
		"mixed":            {[]report.TxRef{busy, cut, busy}, nil, nil, []report.Action{recoverOf("CUT"), wait(nil, "BUSY", "CUT")}},
		"mixed, a command": {[]report.TxRef{cut, busy}, nil, again, []report.Action{recoverOf("CUT"), wait(again, "CUT", "BUSY")}},
		"its own":          {[]report.TxRef{cut, cut2, busy}, second, nil, []report.Action{recoverOf("CUT"), recoverOf("CUT2"), wait(nil, "CUT", "BUSY")}},
		"only its own":     {[]report.TxRef{cut2}, second, nil, []report.Action{recoverOf("CUT2")}},
	} {
		if got := afterHolders(tt.holders, tt.own, tt.again); !reflect.DeepEqual(got, tt.want) {
			t.Errorf("%s: %+v", name, got)
		}
	}
	if got := holdsAfterRecover([]report.TxRef{busy, queued}, nil); got != "" {
		t.Errorf("no QUARANTINED one: %q", got)
	}
	if got := holdsAfterRecover([]report.TxRef{cut, busy, cut2, cut}, nil); !strings.Contains(got, "The transactions CUT, CUT2 are QUARANTINED") ||
		!strings.Contains(got, "wait for that after recover") {
		t.Errorf("two: %q", got)
	}
}

// Every finding that names the transactions in the way answers a QUARANTINED
// one with recover and then with the wait for its landing: the conflict of a
// reservation (above), the whole state that is held while a plan cannot be
// made, the resources that a plan does not find, and what reconcile leaves
// alone.
func TestEveryFindingNamesRecoverForAQuarantinedHolder(t *testing.T) {
	now := time.Date(2026, 12, 30, 3, 0, 0, 0, time.UTC)
	recoverCut := report.Action{Action: "recover", Command: []string{"tfbraid", "recover", "CUT"}}
	cut := registry.Tx{ID: "CUT", PRRef: "o/r#1", Status: registry.Quarantined, Claims: []footprint.Claim{claim("w", "*")}}
	busy := registry.Tx{ID: "BUSY", PRRef: "o/r#2", Status: registry.Applying, LeaseUntil: now.Add(time.Hour), Claims: []footprint.Claim{claim("w", "*")}}
	for name, tt := range map[string]struct {
		txs  []registry.Tx
		want []report.Action
	}{
		"quarantined": {[]registry.Tx{cut}, []report.Action{recoverCut, {Action: "wait", AfterTx: []string{"CUT"}}}},
		"mixed":       {[]registry.Tx{busy, cut}, []report.Action{recoverCut, {Action: "wait", AfterTx: []string{"BUSY", "CUT"}}}},
		"moving":      {[]registry.Tx{busy}, []report.Action{{Action: "wait", AfterTx: []string{"BUSY"}}}},
	} {
		reg := registry.Registry{Txs: tt.txs}
		opt := PlanOptions{Now: func() time.Time { return now }}
		says := func(message string) bool {
			return strings.Contains(message, "Recover does not release what the transaction holds") == (name != "moving")
		}
		for _, command := range []string{"plan", "apply"} {
			f, ok := opt.wholeStateHeld(reg, command)
			if !ok || f.Code != "EXCLUSIVE_CHANGE" || !f.Blocking || len(f.ConflictsWith) != len(tt.txs) || !reflect.DeepEqual(f.NextActions, tt.want) || !says(f.Message) {
				t.Errorf("%s, %s, the whole state: %+v", name, command, f)
			}
		}
		fs, err := (&prepared{}).mayBeElsewhere(opt, reg, []string{"t.a"}, nil)
		if err != nil || len(fs) != 1 || fs[0].Code != "STATE_DRIFT" || !fs[0].Blocking || !says(fs[0].Message) ||
			!reflect.DeepEqual(fs[0].NextActions, append(slices.Clone(tt.want), report.Action{Action: "ask_human"})) {
			t.Errorf("%s, not found: %+v, %v", name, fs, err)
		}
		var refs []report.TxRef
		for _, tx := range tt.txs {
			refs = append(refs, report.TxRef{Tx: tx.ID, Status: string(tx.Status), PRRef: tx.PRRef})
		}
		want := slices.Clone(tt.want)
		want[len(want)-1].Command = []string{"tfbraid", "reconcile"}
		if f := notSettled(map[string][]report.TxRef{"t.a": refs, "t.b": refs}); f.Code != "NOT_SETTLED" || !reflect.DeepEqual(f.NextActions, want) || !says(f.Message) {
			t.Errorf("%s, not settled: %+v", name, f)
		}
	}
	// A QUARANTINED transaction of the same pull request is in the way all
	// the same: it is recovered, and like a moving one of it not waited for.
	opt := PlanOptions{Now: func() time.Time { return now }, PRRef: "o/r#1"}
	mine := busy
	mine.ID, mine.PRRef = "MINE", "o/r#1"
	landsFirst := "Plan again when the transaction has landed, on a base branch that has its change."
	for name, tt := range map[string]struct {
		txs       []registry.Tx
		conflicts []string
		want      []report.Action
	}{
		"quarantined":             {[]registry.Tx{cut}, []string{"CUT"}, []report.Action{recoverCut}},
		"with one of another":     {[]registry.Tx{busy, cut}, []string{"BUSY", "CUT"}, []report.Action{recoverCut, {Action: "wait", AfterTx: []string{"BUSY"}}}},
		"with a moving one of it": {[]registry.Tx{mine, cut}, []string{"CUT"}, []report.Action{recoverCut}},
		"a moving one of it":      {[]registry.Tx{mine}, nil, nil},
	} {
		for _, command := range []string{"plan", "apply"} {
			f, ok := opt.wholeStateHeld(registry.Registry{Txs: tt.txs}, command)
			var got []string
			for _, ref := range f.ConflictsWith {
				got = append(got, ref.Tx)
			}
			if ok != (tt.want != nil) || !slices.Equal(got, tt.conflicts) || !reflect.DeepEqual(f.NextActions, tt.want) ||
				strings.Contains(f.Message, landsFirst) != slices.Contains(tt.conflicts, "BUSY") {
				t.Errorf("of the same pull request, %s, %s, the whole state: %t %+v", name, command, ok, f)
			}
			if ok && (!f.Blocking || !strings.HasPrefix(f.Message, "Another transaction holds the whole state. This change could not be planned beside it: ") ||
				!strings.Contains(f.Message, " What the engine said is in the log of the run. Transaction CUT is QUARANTINED")) {
				t.Errorf("of the same pull request, %s, %s: %+v", name, command, f)
			}
		}
	}
	// It may be the very transaction that is rolled back, or repaired.
	if f, ok := opt.wholeStateHeld(registry.Registry{Txs: []registry.Tx{cut}}, "rollback"); ok {
		t.Errorf("a rollback: %+v", f)
	}
	fs, err := (&prepared{}).mayBeElsewhere(opt, registry.Registry{Txs: []registry.Tx{cut}}, []string{"t.a"}, nil)
	if err != nil || len(fs) != 1 || !reflect.DeepEqual(fs[0].NextActions, []report.Action{recoverCut, {Action: "ask_human"}}) {
		t.Errorf("of the same pull request: %+v, %v", fs, err)
	}
	busy.PRRef = "o/r#1"
	fs, err = (&prepared{}).mayBeElsewhere(opt, registry.Registry{Txs: []registry.Tx{busy}}, []string{"t.a"}, nil)
	if err != nil || len(fs) != 1 || !reflect.DeepEqual(fs[0].NextActions, []report.Action{{Action: "ask_human"}}) {
		t.Errorf("a moving one of the same pull request: %+v, %v", fs, err)
	}
}

// passedOverText is the message of a landing by pull request for a
// transaction of that pull request that it passed over.
func passedOverText(cut, landing string) string {
	return "Transaction " + cut + " of the same pull request is QUARANTINED: an apply of the pull request was cut off, and nobody knows yet what it changed. " +
		"This landing is of transaction " + landing + ", and it is done. It does not touch transaction " + cut + ", which keeps what it holds, " +
		"and is in the way of every change of those resources. " +
		`"tfbraid recover ` + cut + `" finds out what it did and brings the state up to date; then land it as well, by running this command again. ` +
		`Until the transaction is recovered and has landed, or is released with "tfbraid recover -release ` + cut + `", ` +
		"every landing of this pull request ends like this one, with the result needs_attention."
}

// passedOverBy requires the finding of a landing by pull request for the
// transaction that it passed over: it blocks nothing of the landing, which
// is done, and makes the result needs_attention.
func passedOverBy(t *testing.T, fd report.Finding, cut, landing, pr string) {
	t.Helper()
	if fd.Code != "IN_DOUBT" || !fd.Blocking || fd.Addresses != nil || fd.Keys != nil ||
		!reflect.DeepEqual(fd.NextActions, []report.Action{{Action: "recover", Command: []string{"tfbraid", "recover", cut}}}) ||
		!reflect.DeepEqual(fd.ConflictsWith, []report.TxRef{{Tx: cut, Status: "QUARANTINED", PRRef: pr}}) {
		t.Errorf("%+v", fd)
	}
	if want := passedOverText(cut, landing); fd.Message != want {
		t.Errorf("the message:\n%s\nwant\n%s", fd.Message, want)
	}
}

// quarantinedBeside reserves a transaction beside what the registry has,
// with a write of its own, begins its apply, and leaves it: QUARANTINED in
// the registry if stored, and else with a lease that runs out.
func quarantinedBeside(t *testing.T, c coord.Coordinator, tx registry.Tx, stored bool, late time.Time) {
	t.Helper()
	limits := registry.DefaultOptions()
	_, err := coord.Update(ctx, c, func(reg registry.Registry) (registry.Registry, error) {
		tx.Kind, tx.Actor, tx.SnapshotSeq = "change", registry.Actor{Kind: "agent", Name: "test"}, reg.Seq
		tx.Claims = []footprint.Claim{claim("w", "addr:terraform_data."+strings.ToLower(tx.ID))}
		reg, d, err := registry.Reserve(reg, tx, false, time.Now(), limits)
		if err != nil || d.Outcome != registry.Granted {
			t.Fatalf("%+v, %v", d, err)
		}
		if reg, err = registry.Advance(reg, tx.ID, 1, registry.Applying, time.Now(), limits); err != nil || !stored {
			return reg, err
		}
		return registry.Expire(reg, late), nil
	})
	if err != nil {
		t.Fatal(err)
	}
}

// A landing by pull request lands the transaction that can land, and says
// which other transaction of the pull request is QUARANTINED: that one is
// not a later attempt of the first but a transaction of its own, which keeps
// what it holds. The landing is done, and the result is needs_attention
// (exit code 4) with recover for that transaction: a job that lands is not
// green while an apply of the pull request is cut off. A second run of the
// job says the same. A QUARANTINED transaction of another pull request is
// not named, and a landing by ID says nothing of a transaction that it was
// not asked for.
func TestLandOfAPullRequestNamesItsQuarantinedTransaction(t *testing.T) {
	limits := registry.DefaultOptions()
	late := func() time.Time { return time.Now().Add(limits.Lease + time.Minute) }
	for name, stored := range map[string]bool{"stored as QUARANTINED": true, "its lease has run out": false} {
		t.Run(name, func(t *testing.T) {
			s, c := newLandScene(t), logOf(t)
			s.script(mergeScripts["merge commit"])
			applied(t, c, s.tx("A"))
			quarantinedBeside(t, c, s.tx("CUT"), stored, late())
			quarantinedBeside(t, c, registry.Tx{ID: "FAR", PRRef: "o/r#8", BaseSHA: s.base, HeadSHA: s.head}, stored, late())
			quarantinedBeside(t, c, registry.Tx{ID: "NONE", BaseSHA: s.base, HeadSHA: s.head}, stored, late())
			held := func() {
				t.Helper()
				for _, id := range []string{"CUT", "FAR", "NONE"} {
					cut, ok := registry.Expire(loaded(t, c), late()).Find(id)
					if !ok || cut.Status != registry.Quarantined || !cut.Status.Holds() || len(cut.Claims) != 1 {
						t.Errorf("the QUARANTINED transaction: %+v", cut)
					}
				}
			}
			opt := LandOptions{Coordinator: c, Dir: s.repo, PRRef: "o/r#7", SkipOutputs: true, Now: late}
			// Twice: the landing, and a second run of its job.
			for range 2 {
				rep, err := Land(ctx, opt)
				if err != nil || rep.Result != report.NeedsAttention || rep.ExitCode() != 4 || rep.Transaction.ID != "A" || rep.Transaction.Status != "LANDED" || len(rep.Findings) != 1 {
					t.Fatalf("%+v, %v", rep, err)
				}
				passedOverBy(t, rep.Findings[0], "CUT", "A", "o/r#7")
				if md := rep.Markdown(); !strings.Contains(md, "\n**Attention: IN_DOUBT.** Transaction CUT of the same pull request is QUARANTINED") ||
					!strings.Contains(md, "- held by transaction `CUT` (`QUARANTINED`) of `o/r#7`\n\nWhat can be done: recover.\n") || strings.Contains(md, "Blocked") {
					t.Errorf("the comment:\n%s", md)
				}
				if a, _ := loaded(t, c).Find("A"); a.Status != registry.Landed {
					t.Errorf("transaction A is %s", a.Status)
				}
				held()
			}
			byID := opt
			byID.PRRef, byID.TxID = "", "A"
			if rep, err := Land(ctx, byID); err != nil || rep.Result != report.OK || len(rep.Findings) != 0 {
				t.Errorf("by ID: %+v, %v", rep, err)
			}
			held()
		})
	}
	// Without one, a landing by pull request has no such finding, and ends
	// ok.
	s, c := newLandScene(t), logOf(t)
	s.script(mergeScripts["merge commit"])
	applied(t, c, s.tx("A"))
	applied(t, c, registry.Tx{ID: "OTHER", PRRef: "o/r#8", BaseSHA: s.base, HeadSHA: s.head})
	if rep, err := Land(ctx, LandOptions{Coordinator: c, Dir: s.repo, PRRef: "o/r#7", SkipOutputs: true}); err != nil ||
		rep.Result != report.OK || rep.Transaction.Status != "LANDED" || len(rep.Findings) != 0 {
		t.Errorf("%+v, %v", rep, err)
	}
}

// Two transactions of the pull request are QUARANTINED beside the one that
// lands: each has its finding, the one that was cut off last first, whatever
// the order of the registry.
func TestLandOfAPullRequestNamesTheNewestCutFirst(t *testing.T) {
	s, c := newLandScene(t), logOf(t)
	s.script(mergeScripts["merge commit"])
	applied(t, c, s.tx("A"))
	for _, id := range []string{"OLD", "NEW", "MID"} {
		quarantinedBeside(t, c, s.tx(id), true, time.Now().Add(time.Hour))
	}
	at := time.Now()
	if _, err := coord.Update(ctx, c, func(reg registry.Registry) (registry.Registry, error) {
		reg.Txs = slices.Clone(reg.Txs)
		for i, tx := range reg.Txs {
			if n := slices.Index([]string{"OLD", "MID", "NEW"}, tx.ID); n >= 0 {
				reg.Txs[i].UpdatedAt = at.Add(time.Duration(n) * time.Minute)
			}
		}
		return reg, nil
	}); err != nil {
		t.Fatal(err)
	}
	rep, err := Land(ctx, LandOptions{Coordinator: c, Dir: s.repo, PRRef: "o/r#7", SkipOutputs: true})
	if err != nil || rep.Result != report.NeedsAttention || rep.Transaction.ID != "A" || rep.Transaction.Status != "LANDED" || len(rep.Findings) != 3 {
		t.Fatalf("%+v, %v", rep, err)
	}
	for i, id := range []string{"NEW", "MID", "OLD"} {
		passedOverBy(t, rep.Findings[i], id, "A", "o/r#7")
	}
}

// notLandedBeside requires the finding of a landing by pull request that was
// not done for the QUARANTINED transaction CUT of the pull request: all of
// it but the message is as for a landing that is done, and the message is
// the one given, to the letter.
func notLandedBeside(t *testing.T, fd report.Finding, want string) {
	t.Helper()
	if fd.Code != "IN_DOUBT" || !fd.Blocking || fd.Addresses != nil || fd.Keys != nil ||
		!reflect.DeepEqual(fd.NextActions, []report.Action{{Action: "recover", Command: []string{"tfbraid", "recover", "CUT"}}}) ||
		!reflect.DeepEqual(fd.ConflictsWith, []report.TxRef{{Tx: "CUT", Status: "QUARANTINED", PRRef: "o/r#7"}}) {
		t.Errorf("%+v", fd)
	}
	if fd.Message != want {
		t.Errorf("the message:\n%s\nwant\n%s", fd.Message, want)
	}
	// Whatever else it says: not what is true of a landing that is done.
	for _, text := range []string{"it is done", "ends like this one", "needs_attention"} {
		if strings.Contains(fd.Message, text) {
			t.Errorf("the message of a landing that was not done has %q: %s", text, fd.Message)
		}
	}
}

// What a landing by pull request that was not done says of the QUARANTINED
// transaction CUT of the pull request: of a transaction A that it was to
// land, and of one that had landed before.
const (
	notLandedText = "Transaction CUT of the same pull request is QUARANTINED: an apply of the pull request was cut off, and nobody knows yet what it changed. " +
		"This landing is of transaction A, and it was not done: another finding of this report, or its error, says why. " +
		"Transaction CUT is cut off whatever becomes of this landing: it keeps what it holds, and is in the way of every change of those resources. " +
		`"tfbraid recover CUT" finds out what it did and brings the state up to date; then land it as well, by running this command again. ` +
		`Until the transaction is recovered and has landed, or is released with "tfbraid recover -release CUT", ` +
		"no landing of this pull request ends with the result ok."
	notMovedText = "Transaction CUT of the same pull request is QUARANTINED: an apply of the pull request was cut off, and nobody knows yet what it changed. " +
		"This landing is of transaction A, which had landed before, and this run did not finish: another finding of this report, or its error, says why. " +
		"Transaction CUT is cut off whatever becomes of this landing: it keeps what it holds, and is in the way of every change of those resources. " +
		`"tfbraid recover CUT" finds out what it did and brings the state up to date; then land it as well, by running this command again. ` +
		`Until the transaction is recovered and has landed, or is released with "tfbraid recover -release CUT", ` +
		"no landing of this pull request ends with the result ok."
)

// A landing by pull request that is refused stays refused beside a
// QUARANTINED transaction of the pull request: the result is blocked, as
// for the refusal alone, and the report names the transaction as well.
// Nothing landed, and the finding for the transaction says so: it does not
// say that the landing is done, nor that it ends needs_attention.
func TestLandThatIsRefusedBesideAQuarantinedTransaction(t *testing.T) {
	s, c := newLandScene(t), logOf(t) // not merged
	applied(t, c, s.tx("A"))
	quarantinedBeside(t, c, s.tx("CUT"), true, time.Now().Add(time.Hour))
	rep, err := Land(ctx, LandOptions{Coordinator: c, Dir: s.repo, PRRef: "o/r#7", SkipOutputs: true})
	if err != nil || rep.Result != report.Blocked || rep.ExitCode() != 3 || rep.Transaction.ID != "A" || rep.Transaction.Status != "COMMITTED" ||
		len(rep.Findings) != 2 || rep.Findings[1].Code != "NOT_MERGED" || !rep.Findings[1].Blocking {
		t.Fatalf("%+v, %v", rep, err)
	}
	notLandedBeside(t, rep.Findings[0], notLandedText)
	if md := rep.Markdown(); !strings.Contains(md, "\n**Blocked: IN_DOUBT.** Transaction CUT of the same pull request is QUARANTINED") || strings.Contains(md, "Attention") {
		t.Errorf("the comment:\n%s", md)
	}
	if a, _ := loaded(t, c).Find("A"); a.Status != registry.Committed {
		t.Errorf("transaction A is %s", a.Status)
	}
}

// A landing by pull request that fails beside a QUARANTINED transaction of
// the pull request returns its error, and the report that the command makes
// its failed report of has the finding for the transaction: with the words
// of a landing that was not done. Here the change is merged, and the outputs
// cannot be settled because there is no engine at the path given.
func TestLandThatFailsBesideAQuarantinedTransaction(t *testing.T) {
	s, c := newLandScene(t), logOf(t)
	s.script(mergeScripts["merge commit"])
	applied(t, c, s.tx("A"))
	quarantinedBeside(t, c, s.tx("CUT"), true, time.Now().Add(time.Hour))
	rep, err := Land(ctx, LandOptions{Coordinator: c, Dir: s.repo, Engine: filepath.Join(t.TempDir(), "no-engine"), PRRef: "o/r#7"})
	if err == nil || !strings.Contains(err.Error(), "settle outputs") {
		t.Fatalf("%+v, %v", rep, err)
	}
	// The result is for the command to set: not the one of a landing that is
	// done.
	if rep.Result == report.NeedsAttention || rep.Transaction == nil || rep.Transaction.ID != "A" || rep.Transaction.Status != "COMMITTED" || len(rep.Findings) != 1 {
		t.Fatalf("%+v", rep)
	}
	notLandedBeside(t, rep.Findings[0], notLandedText)
	if a, _ := loaded(t, c).Find("A"); a.Status != registry.Committed {
		t.Errorf("transaction A is %s", a.Status)
	}
	if cut, _ := loaded(t, c).Find("CUT"); cut.Status != registry.Quarantined || len(cut.Claims) != 1 {
		t.Errorf("the QUARANTINED transaction: %+v", cut)
	}
}

// A landing by pull request, with Checked, of a transaction that has landed
// already does not move its record to a commit that does not have the
// change: the run is blocked, and the record stays. Beside a QUARANTINED
// transaction of the pull request the finding for that one says that the
// transaction had landed before and that this run did not finish. Where the
// record stands with nothing to move, the landing is done, as before.
func TestLandThatMovesNoRecordBesideAQuarantinedTransaction(t *testing.T) {
	s, c := newLandScene(t), logOf(t)
	s.script(mergeScripts["squash"])
	first := s.git("rev-parse main")
	applied(t, c, s.tx("A"))
	landedAt(t, c, "A", first)
	quarantinedBeside(t, c, s.tx("CUT"), true, time.Now().Add(time.Hour))
	opt := LandOptions{Coordinator: c, Dir: s.repo, PRRef: "o/r#7", SkipOutputs: true, Checked: true, Base: s.base}
	rep, err := Land(ctx, opt)
	if err != nil || rep.Result != report.Blocked || rep.ExitCode() != 3 || rep.Transaction.ID != "A" || rep.Transaction.Status != "LANDED" ||
		len(rep.Findings) != 2 || rep.Findings[1].Code != "NOT_MERGED" || !rep.Findings[1].Blocking {
		t.Fatalf("%+v, %v", rep, err)
	}
	notLandedBeside(t, rep.Findings[0], notMovedText)
	if a, _ := loaded(t, c).Find("A"); a.Status != registry.Landed || a.LandedSHA != first {
		t.Errorf("transaction A is %s, landed at %q", a.Status, a.LandedSHA)
	}
	// A name that is no commit is an error, and no more is done.
	opt.Checked, opt.Base = false, "no-such-commit"
	rep, err = Land(ctx, opt)
	if err == nil || rep.Result == report.NeedsAttention || len(rep.Findings) != 1 {
		t.Fatalf("%+v, %v", rep, err)
	}
	notLandedBeside(t, rep.Findings[0], notMovedText)
	// The recorded commit again: the record stands, and the landing is done.
	opt.Checked, opt.Base = true, first
	rep, err = Land(ctx, opt)
	if err != nil || rep.Result != report.NeedsAttention || rep.ExitCode() != 4 || len(rep.Findings) != 1 {
		t.Fatalf("%+v, %v", rep, err)
	}
	passedOverBy(t, rep.Findings[0], "CUT", "A", "o/r#7")
}

// cutOff makes a transaction QUARANTINED in the registry, as an apply that
// was cut off leaves it.
func (f *applyFixture) cutOff(id string) {
	f.t.Helper()
	_, err := coord.Update(ctx, f.c, func(reg registry.Registry) (registry.Registry, error) {
		reg.Txs = slices.Clone(reg.Txs)
		for i := range reg.Txs {
			if reg.Txs[i].ID == id {
				reg.Txs[i].Status, reg.Txs[i].LeaseUntil, reg.Txs[i].UpdatedAt = registry.Quarantined, time.Time{}, time.Now()
			}
		}
		return reg, nil
	})
	if err != nil || f.status(id) != registry.Quarantined {
		f.t.Fatalf("transaction %s is %s, %v", id, f.status(id), err)
	}
}

// busy puts a transaction of another pull request that is being applied
// into the registry, with its claims, whatever else holds them: no
// reservation would give it beside a holder of the whole state.
func (f *applyFixture) busy(id, pr string, claims ...footprint.Claim) {
	f.t.Helper()
	_, err := coord.Update(ctx, f.c, func(reg registry.Registry) (registry.Registry, error) {
		reg.Txs = append(slices.Clone(reg.Txs), registry.Tx{
			ID: id, PRRef: pr, Kind: "change", Actor: registry.Actor{Kind: "agent", Name: "other"}, Status: registry.Applying, Epoch: 1,
			LeaseUntil: time.Now().Add(time.Hour), CreatedAt: time.Now(), UpdatedAt: time.Now(), Claims: claims,
		})
		return reg, nil
	})
	if err != nil {
		f.t.Fatal(err)
	}
}
