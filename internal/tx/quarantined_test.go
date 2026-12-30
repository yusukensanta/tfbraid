package tx

import (
	"path/filepath"
	"reflect"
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
// as its next action for that one: waiting does not end it. Another
// transaction in the way is still waited for.
func TestForecastNamesRecoverForAQuarantinedBlocker(t *testing.T) {
	conflict := func(key string) []footprint.Conflict {
		c := claim("w", key)
		return []footprint.Conflict{{Code: footprint.WriteWrite, Mine: c, Theirs: c}}
	}
	d := registry.Decision{Outcome: registry.Blocked, Blockers: []registry.Blocker{
		{TxID: "CUT", PRRef: "o/r#1", Status: registry.Quarantined, Conflicts: conflict("addr:t.a")},
	}}
	writes := []report.Write{{Address: "t.a", Origin: "diff"}}
	got := forecast(d, writes, verify.Shown{})
	if len(got) != 1 || !reflect.DeepEqual(got[0].NextActions, []report.Action{{Action: "recover", Command: []string{"tfbraid", "recover", "CUT"}}}) {
		t.Fatalf("%+v", got)
	}
	d.Blockers = append(d.Blockers, registry.Blocker{TxID: "BUSY", Status: registry.Applying, Conflicts: conflict("addr:t.a")})
	got = forecast(d, writes, verify.Shown{})
	if len(got) != 1 || !reflect.DeepEqual(got[0].NextActions, []report.Action{
		{Action: "recover", Command: []string{"tfbraid", "recover", "CUT"}}, {Action: "wait", AfterTx: []string{"BUSY"}},
	}) {
		t.Fatalf("%+v", got)
	}
}
