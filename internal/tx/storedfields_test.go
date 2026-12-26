package tx

import (
	"database/sql"
	"encoding/json"
	"errors"
	"fmt"
	"os"
	"path/filepath"
	"reflect"
	"runtime"
	"slices"
	"strings"
	"testing"
	"time"

	"github.com/yusukensanta/tfbraid/internal/coord"
	"github.com/yusukensanta/tfbraid/internal/coord/sqlite"
	"github.com/yusukensanta/tfbraid/internal/errtext"
	"github.com/yusukensanta/tfbraid/internal/registry"
	"github.com/yusukensanta/tfbraid/internal/report"
)

// storedText is a text that has the form of none of the fields.
const storedText = "ANOTHER FORM @x ![i](x.invalid) <b>"

// storedField is a place of the store that has a text.
type storedField struct {
	name string
	set  func(t *testing.T, db string)
}

// storedFields returns every place of the log of SQLite at db that has a text:
// each field of the JSON of the registry, found by its type, and each column
// of each table. So a field or a column that is added later is among them. It
// fails for a field of the registry that the log of the test has nowhere.
func storedFields(t *testing.T, db string) []storedField {
	t.Helper()
	raw := rawDB(t, db)
	var body string
	if err := raw.QueryRow("SELECT body FROM registry").Scan(&body); err != nil {
		t.Fatal(err)
	}
	reg := func() registry.Registry {
		var reg registry.Registry
		if err := json.Unmarshal([]byte(body), &reg); err != nil {
			t.Fatal(err)
		}
		return reg
	}
	var out []storedField
	seen := map[string]bool{}
	instant := time.Date(1999, 9, 9, 9, 9, 9, 0, time.UTC)
	whole := reg()
	eachText(reflect.ValueOf(&whole).Elem(), "registry", seen, func(name string, _ reflect.Value) {
		n := len(out)
		out = append(out, storedField{name, func(t *testing.T, db string) {
			changed, i := reg(), 0
			eachText(reflect.ValueOf(&changed).Elem(), "registry", map[string]bool{}, func(_ string, v reflect.Value) {
				if i == n && v.Kind() == reflect.String {
					v.SetString(storedText)
				} else if i == n {
					v.Set(reflect.ValueOf(instant))
				}
				i++
			})
			data, err := json.Marshal(changed)
			if err != nil {
				t.Fatal(err)
			}
			text := strings.Replace(string(data), instant.Format(time.RFC3339), storedText, 1)
			if !strings.Contains(text, "ANOTHER") {
				t.Fatalf("%s is not stored", name)
			}
			execDB(t, db, "UPDATE registry SET body = ?", text)
		}})
	})
	for _, name := range textsOf(reflect.TypeFor[registry.Registry](), map[reflect.Type]bool{}) {
		if !seen[name] {
			t.Errorf("the log of this test has no %s", name)
		}
	}
	rows, err := raw.Query(`SELECT m.name, c.name FROM sqlite_master m, pragma_table_info(m.name) c
		WHERE m.type = 'table' AND m.name NOT IN ('registry', 'secrets') AND m.name NOT LIKE 'sqlite_%'`)
	if err != nil {
		t.Fatal(err)
	}
	defer rows.Close()
	for rows.Next() {
		var table, column string
		if err := rows.Scan(&table, &column); err != nil {
			t.Fatal(err)
		}
		for form, value := range map[string]string{"": "?1", " as a list": "json_array(?1)"} {
			if form != "" && !slices.Contains([]string{"changed", "changed_paths", "transactions"}, column) {
				continue
			}
			out = append(out, storedField{table + "." + column + form, func(t *testing.T, db string) {
				// The last row stays what it was made for; a key is in one row.
				execDB(t, db, fmt.Sprintf("UPDATE OR IGNORE %s SET %s = %s", table, column, value), storedText)
			}})
		}
	}
	return out
}

// eachText calls visit with every string and time that is in v, in order.
func eachText(v reflect.Value, name string, seen map[string]bool, visit func(name string, v reflect.Value)) {
	n := 0
	var walk func(v reflect.Value, name string)
	walk = func(v reflect.Value, name string) {
		switch {
		case v.Type() == reflect.TypeFor[time.Time]():
			if !v.Interface().(time.Time).IsZero() {
				visit(name, v)
				n++
			}
		case v.Kind() == reflect.String:
			if v.Len() > 0 {
				visit(name, v)
				n++
			}
		case v.Kind() == reflect.Pointer:
			if !v.IsNil() {
				walk(v.Elem(), name)
			}
		case v.Kind() == reflect.Slice:
			for i := range v.Len() {
				walk(v.Index(i), fmt.Sprintf("%s[%d]", name, i))
			}
		case v.Kind() == reflect.Struct:
			for i := range v.NumField() {
				f := v.Type().Field(i)
				if tag := f.Tag.Get("json"); tag == "-" {
					continue
				}
				before := n
				walk(v.Field(i), name+"."+f.Name)
				if n > before {
					seen[v.Type().Name()+"."+f.Name] = true
				}
			}
		}
	}
	walk(v, name)
}

// textsOf names the fields of a type, and of the types in it, that have a
// text.
func textsOf(typ reflect.Type, done map[reflect.Type]bool) (out []string) {
	for typ.Kind() == reflect.Pointer || typ.Kind() == reflect.Slice {
		typ = typ.Elem()
	}
	if typ.Kind() != reflect.Struct || typ == reflect.TypeFor[time.Time]() || done[typ] {
		return nil
	}
	done[typ] = true
	for i := range typ.NumField() {
		f := typ.Field(i)
		if f.Tag.Get("json") == "-" {
			continue
		}
		of := f.Type
		for of.Kind() == reflect.Pointer || of.Kind() == reflect.Slice {
			of = of.Elem()
		}
		if of.Kind() == reflect.String || of == reflect.TypeFor[time.Time]() {
			out = append(out, typ.Name()+"."+f.Name)
		}
		out = append(out, textsOf(of, done)...)
	}
	return out
}

// onlyData fails the test if the text of the store is in the report anywhere
// but in a data field: not in the error, not in a message, and in the comment
// only in a code span.
func onlyData(t *testing.T, what string, rep report.Report, err error) {
	t.Helper()
	texts := map[string]string{"comment": outsideCode(rep.Markdown())}
	if err != nil {
		texts["error"] = errtext.Public(err)
	}
	for i, f := range rep.Findings {
		texts[fmt.Sprintf("message of finding %d", i)] = f.Message
	}
	for where, text := range texts {
		for _, part := range []string{"ANOTHER", "@x", "x.invalid", "<b>"} {
			if strings.Contains(text, part) {
				t.Errorf("%s: the %s has the text of the store: %s", what, where, text)
				break
			}
		}
	}
}

func copyDB(t *testing.T, from string) string {
	t.Helper()
	data, err := os.ReadFile(from)
	if err != nil {
		t.Fatal(err)
	}
	to := filepath.Join(t.TempDir(), "log.db")
	if err := os.WriteFile(to, data, 0o600); err != nil {
		t.Fatal(err)
	}
	return to
}

// storedLog makes a log at path that has every field: transactions of every
// use, a ticket, a landing that is forgotten, a switch of the mode, events,
// writes, verifications, and attempts. landed is a commit of the base branch,
// and lineage that of the state.
func storedLog(t *testing.T, c coord.Coordinator, landed, lineage string) {
	t.Helper()
	now := time.Now()
	logTx(t, c, registry.Tx{ID: "GONE", PRRef: "o/r#9", Reverts: "OLD", Inputs: []string{"x.tfvars"}, Lineage: "", Engine: "tofu 1", PlanDigest: "sha256:1",
		BaseSHA: landed, HeadSHA: landed}, toCommitted...)
	logTxAt(t, c, now.Add(-time.Hour), registry.Tx{ID: "Q", PRRef: "o/r#8", BaseSHA: landed, HeadSHA: landed}, registry.Applying)
	logTx(t, c, registry.Tx{ID: "P", PRRef: "o/r#7", BaseSHA: landed, HeadSHA: landed}, toPartial...)
	logTx(t, c, registry.Tx{ID: "R", PRRef: "o/r#5", BaseSHA: landed, HeadSHA: landed, Lineage: lineage}, registry.Applying)
	if err := c.Heartbeat(ctx, "R", 1, now.Add(time.Hour)); err != nil {
		t.Fatal(err)
	}
	if _, err := coord.Update(ctx, c, func(reg registry.Registry) (registry.Registry, error) {
		reg, err := registry.Advance(reg, "GONE", 1, registry.Landed, now, registry.DefaultOptions())
		if err != nil {
			return reg, err
		}
		if reg, err = registry.LandedAt(reg, "GONE", 1, landed); err != nil {
			return reg, err
		}
		reg.ForgottenBase = registry.Landing{TxID: "OLDER", PRRef: "o/r#1", SHA: landed}
		reg.Tickets = append(reg.Tickets, registry.Ticket{TxID: "WAITS", PRRef: "o/r#6", Claims: reg.Txs[0].Claims, Since: now, Until: now.Add(time.Hour)})
		for i := range reg.Txs {
			reg.Txs[i].Claims = append(slices.Clone(reg.Txs[i].Claims[:1]), claim("w", "addr:terraform_data.x"+strings.ToLower(reg.Txs[i].ID)))
			reg.Txs[i].Claims[0].Changed, reg.Txs[i].Claims[0].Reason = []string{"input"}, "diff: update"
		}
		if reg, err = registry.SwitchMode(reg, registry.ModeChange{To: registry.Strict, At: now, Actor: reconcileActor,
			Drift: &registry.DriftCount{From: now, To: now, Landed: 100, Drifted: 1, Causes: []string{"GONE"}}}); err != nil {
			return reg, err
		}
		return registry.SwitchMode(reg, registry.ModeChange{To: registry.Aggressive, At: now, Actor: registry.Actor{Kind: "human", Name: "me"}, Reason: "looked at it"})
	}); err != nil {
		t.Fatal(err)
	}
	attempt := coord.Attempt{ID: newID(now), TxID: newID(now), Kind: "change", ActorKind: "agent", BeganAt: now, EndedAt: now, Outcome: coord.AttemptCommitted}
	if err := errors.Join(c.RecordAttempt(ctx, attempt), c.RecordVerification(ctx, coord.Verification{Seq: 1, CommitSHA: landed, At: now, ByTransaction: 1, Transactions: []string{"GONE"}})); err != nil {
		t.Fatal(err)
	}
	for _, id := range []string{"Q", "GONE"} {
		address := "terraform_data." + strings.ToLower(id)
		if err := errors.Join(
			c.AppendEvent(ctx, id, coord.Event{At: now, Type: coord.EventRecoverRun, IDKey: coord.EventActor, IDValue: "human:me"}),
			c.AppendEvent(ctx, id, coord.Event{At: now, Type: eventWritePlanned, Address: address, Action: "create"}),
			c.AppendEvent(ctx, id, coord.Event{At: now, Type: "apply_start", Address: address, Action: "create"}),
			c.RecordWrites(ctx, id, 1, []coord.Write{{Address: address, Action: "create", ChangedPaths: []string{"input"}, RollbackClass: "reversible"}}),
		); err != nil {
			t.Fatal(err)
		}
	}
}

// These tests check the form of what is read from a store: of each field in
// turn, a report has the text in a data field or not at all. The commands here
// need no engine.
func TestTextOfAStoreIsOnlyData(t *testing.T) {
	if runtime.GOOS == "windows" {
		t.Skip("the log cannot be replaced while it is open there")
	}
	noGitConfig(t)
	repo := gitRepo(t, "echo x > x; git add -A; git commit -q -m base; git checkout -q -b pr; echo y > y; git add -A; git commit -q -m pr; git checkout -q main")
	path := filepath.Join(t.TempDir(), "log.db")
	c, err := sqlite.Open(ctx, path)
	if err != nil {
		t.Fatal(err)
	}
	sha := strings.TrimSpace(gitScript(t, repo, "git rev-parse main"))
	storedLog(t, c, sha, "a-lineage")
	if err := c.Close(); err != nil {
		t.Fatal(err)
	}
	now := func() time.Time { return time.Now().Add(time.Minute) }
	base := baseBranch{name: "main", sha: sha}
	commands := map[string]func(c coord.Coordinator) (report.Report, error){
		"status": func(c coord.Coordinator) (report.Report, error) { return Status(ctx, c, false, now()) },
		"status -actor": func(c coord.Coordinator) (report.Report, error) {
			return List(ctx, ListOptions{Coordinator: c, Actor: "human:me", Now: now(), Log: discard{}})
		},
		"status -pr": func(c coord.Coordinator) (report.Report, error) {
			return List(ctx, ListOptions{Coordinator: c, PRRef: "o/r#8", Now: now(), Log: discard{}})
		},
		"mode": func(c coord.Coordinator) (report.Report, error) {
			return ShowMode(ctx, ModeOptions{Coordinator: c, Now: now, Log: discard{}})
		},
		"recover -forget-base": func(c coord.Coordinator) (report.Report, error) {
			return ForgetBase(ctx, ForgetBaseOptions{Coordinator: c, Now: now, Log: discard{}})
		},
		"the base commit": func(c coord.Coordinator) (report.Report, error) {
			rep := report.New("plan", now())
			reg, _, err := c.Load(ctx)
			if err == nil {
				landings := reg.Landings(reg.Seq)
				for _, l := range landings {
					rep.Findings = append(rep.Findings, staleBase(ctx, repo, base, []registry.Landing{l}, false), baseApart(base, []registry.Landing{l}))
				}
				_, short := appliedBy(reg.Txs, func(tx registry.Tx) bool { return tx.ID == "GONE" }, "another")
				rep.Findings = append(rep.Findings, report.Finding{Code: "MERGED_NOT_APPLIED", Message: short})
			}
			return rep, err
		},
	}
	for _, id := range []string{"Q", "P", "GONE"} {
		commands["recover -show "+id] = func(c coord.Coordinator) (report.Report, error) {
			return Recover(ctx, RecoverOptions{Coordinator: c, TxID: id, Show: true, Now: now, Log: discard{}})
		}
		commands["recover "+id] = func(c coord.Coordinator) (report.Report, error) {
			return Recover(ctx, RecoverOptions{Dir: repo, Engine: "no-such-engine", Coordinator: c, TxID: id, Now: now, Log: discard{}})
		}
		commands["rollback "+id] = func(c coord.Coordinator) (report.Report, error) {
			return Rollback(ctx, RollbackOptions{Dir: repo, Base: "main", Engine: "no-such-engine", Coordinator: c, TxID: id, Now: now, Log: discard{}})
		}
		for what, opt := range map[string]LandOptions{"": {}, " -unmerged -unfinished": {Unmerged: true, Unfinished: true}, " -base pr": {Base: "pr"}} {
			opt.Dir, opt.Engine, opt.TxID, opt.SkipOutputs, opt.Now, opt.Log = repo, "no-such-engine", id, true, now, discard{}
			commands["land"+what+" "+id] = func(c coord.Coordinator) (report.Report, error) {
				opt := opt // the fields run side by side
				opt.Coordinator = c
				return Land(ctx, opt)
			}
		}
	}
	withEachField(t, path, commands)
}

// withEachField runs each command on a copy of the log at path for each of its
// fields, in which that field has the text.
func withEachField(t *testing.T, path string, commands map[string]func(c coord.Coordinator) (report.Report, error)) {
	t.Helper()
	fields := storedFields(t, path)
	t.Logf("%d fields, %d commands", len(fields), len(commands))
	slots := make(chan struct{}, 4)
	for _, f := range fields {
		t.Run(f.name, func(t *testing.T) {
			t.Parallel()
			slots <- struct{}{}
			defer func() { <-slots }()
			changed := copyDB(t, path)
			f.set(t, changed)
			for what, run := range commands {
				c, err := sqlite.Open(ctx, copyDB(t, changed))
				if err != nil {
					t.Fatal(err)
				}
				rep, err := run(c)
				onlyData(t, what, rep, err)
				c.Close()
			}
		})
	}
}

// The same for the commands that plan, with an engine. They only read.
func TestTextOfAStoreIsOnlyDataOfAPlan(t *testing.T) {
	f := newApplyFixture(t)
	landed := f.appliedAndLanded("d")
	held := f.apply(f.options("e")).Transaction.ID
	f.branch("e2", map[string]string{"e.tf": `resource "terraform_data" "e" { input = "e2" }`})
	storedLog(t, f.c, strings.TrimSpace(f.run(f.repo, "git", "rev-parse", "main")), f.tx(held).Lineage)
	now := func() time.Time { return time.Now().Add(time.Minute) }
	plan := func(head, pr string) func(c coord.Coordinator) (report.Report, error) {
		return func(c coord.Coordinator) (report.Report, error) {
			return Plan(ctx, PlanOptions{Dir: f.root, Base: "main", Head: head, Engine: f.bin, Coordinator: c, PRRef: pr, Now: now, Log: discard{}})
		}
	}
	withEachField(t, f.db, map[string]func(c coord.Coordinator) (report.Report, error){
		"plan beside others":     plan("e2", "o/r#2"),
		"plan of what is merged": plan("d", "o/r#d"),
		"rollback of what landed": func(c coord.Coordinator) (report.Report, error) {
			return Rollback(ctx, RollbackOptions{Dir: f.root, Base: "main", Engine: f.bin, Coordinator: c, TxID: landed, Now: now, Log: discard{}})
		},
		"reconcile": func(c coord.Coordinator) (report.Report, error) {
			return Reconcile(ctx, ReconcileOptions{Dir: f.root, Base: "main", Engine: f.bin, Coordinator: c, DryRun: true, Now: now, Log: discard{}})
		},
	})
}

type discard struct{}

func (discard) Write(p []byte) (int, error) { return len(p), nil }

func rawDB(t *testing.T, path string) *sql.DB {
	t.Helper()
	db, err := sql.Open("sqlite", path)
	if err != nil {
		t.Fatal(err)
	}
	db.SetMaxOpenConns(1)
	t.Cleanup(func() { db.Close() })
	return db
}

// execDB changes a log past every check of its schema.
func execDB(t *testing.T, path, query string, args ...any) {
	t.Helper()
	db := rawDB(t, path)
	for _, q := range []string{"PRAGMA foreign_keys = OFF", "PRAGMA ignore_check_constraints = ON"} {
		if _, err := db.Exec(q); err != nil {
			t.Fatal(err)
		}
	}
	// SQLite itself keeps a text out of the number of a row.
	res, err := db.Exec(query, args...)
	if err != nil && strings.Contains(err.Error(), "datatype mismatch") {
		return
	} else if err != nil {
		t.Fatalf("%s: %v", query, err)
	}
	if n, err := res.RowsAffected(); (n == 0 || err != nil) && !strings.Contains(query, " tx_api_calls ") { // nothing writes that table yet
		t.Errorf("%s changed nothing: the log of the test has no row there", query)
	}
	db.Close()
}
