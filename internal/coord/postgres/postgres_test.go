package postgres

import (
	"context"
	"crypto/rand"
	"crypto/tls"
	"database/sql"
	"errors"
	"fmt"
	"net"
	"os"
	"reflect"
	"regexp"
	"strings"
	"sync"
	"sync/atomic"
	"testing"
	"time"

	"github.com/jackc/pgx/v5/pgconn"
	"github.com/jackc/pgx/v5/stdlib"

	"github.com/yusukensanta/tfbraid/internal/coord"
	"github.com/yusukensanta/tfbraid/internal/coord/coordtest"
	"github.com/yusukensanta/tfbraid/internal/errtext"
	"github.com/yusukensanta/tfbraid/internal/registry"
)

var ctx = context.Background()

func TestParse(t *testing.T) {
	for where, want := range map[string]Address{
		"db.example.com/tfbraid/prod":       {"db.example.com", 5432, "tfbraid", "prod"},
		"db.example.com:6432/Tf-braid.1/p":  {"db.example.com", 6432, "Tf-braid.1", "p"},
		"127.0.0.1:5433/postgres/tfbraid_1": {"127.0.0.1", 5433, "postgres", "tfbraid_1"},
		"[::1]/postgres/tfbraid":            {"::1", 5432, "postgres", "tfbraid"},
		"[2001:db8::1]:5433/postgres/a":     {"2001:db8::1", 5433, "postgres", "a"},
		"localhost/d/s":                     {"localhost", 5432, "d", "s"},
	} {
		got, err := Parse(where)
		if err != nil || got != want {
			t.Errorf("%s: %+v, %v", where, got, err)
			continue
		}
		// One place has one name, but for the port that is the default.
		if again, err := Parse(got.String()); err != nil || again != got {
			t.Errorf("%s is written %s, which is read as %+v, %v", where, got, again, err)
		}
	}
	for _, where := range []string{
		"", "db.example.com", "db.example.com/tfbraid", "db.example.com/tfbraid/", "db.example.com//prod", "/tfbraid/prod",
		"db.example.com/tfbraid/prod/more", "db.example.com/tfbraid/prod/",
		// Who connects, and with what, is not part of an address.
		"role@db.example.com/tfbraid/prod", "role:HIDDEN@db.example.com/tfbraid/prod", ":HIDDEN@db.example.com/tfbraid/prod",
		"db.example.com/tfbraid/prod?password=HIDDEN", "db.example.com/tfbraid/prod?sslmode=disable", "db.example.com/tfbraid?sslmode=disable/prod",
		"db.example.com/tfbraid/prod?options=-c%20search_path=HIDDEN", "db.example.com/tfbraid/prod#HIDDEN",
		"db.example.com/tfbraid?password=HIDDEN/prod", "db.example.com?password=HIDDEN/tfbraid/prod",
		"host=db.example.com password=HIDDEN dbname=tfbraid/tfbraid/prod",
		// More than one server, a socket, and what is no name of a host.
		"a.example.com,b.example.com/tfbraid/prod", "%2Fvar%2Frun%2Fpostgresql/tfbraid/prod", "DB.example.com/tfbraid/prod",
		"db..example.com/tfbraid/prod", "-db.example.com/tfbraid/prod", "db.example.com:0/tfbraid/prod", "db.example.com:65536/tfbraid/prod",
		"db.example.com:05432/tfbraid/prod", "db.example.com:/tfbraid/prod", "::1/tfbraid/prod", "[::1/tfbraid/prod", "[127.0.0.1]/tfbraid/prod",
		"[0:0:0:0:0:0:0:1]/tfbraid/prod", "127.000.0.1/tfbraid/prod", "db.example.com:5432:5432/tfbraid/prod",
		// The schema is written into a statement, in quotes.
		"db.example.com/tfbraid/Prod", "db.example.com/tfbraid/1prod", `db.example.com/tfbraid/prod"`, "db.example.com/tfbraid/pr od",
		"db.example.com/tfbraid/prod;drop", "db.example.com/tfbraid/pg_catalog", "db.example.com/tfbraid/pg_temp", "db.example.com/tfbraid/prod-1",
		"db.example.com/tfbraid/" + strings.Repeat("a", 64), "db.example.com/tfbraid/pröd", "db.example.com/tf braid/prod", "db.example.com/tf'braid/prod",
		"db.example.com/" + strings.Repeat("a", 64) + "/prod", "db.example.com/tfbraid/prod\n", "db.example.com/tfbraid/_prod",
	} {
		got, err := Parse(where)
		if !errors.Is(err, ErrAddress) || got != (Address{}) {
			t.Errorf("%q: %+v, %v", where, got, err)
		}
	}
	// The error says the form and repeats nothing.
	if text := ErrAddress.Error(); !strings.Contains(text, Form) || !strings.Contains(text, "PGPASSFILE") {
		t.Error(text)
	}
}

// Whatever the environment says, a server elsewhere is reached with TLS and
// its certificate is checked with its name; and no setting of the session is
// taken from there.
func TestTheConnectionIsNotWeakened(t *testing.T) {
	for _, name := range []string{"PGHOST", "PGPORT", "PGDATABASE", "PGSERVICE", "PGSERVICEFILE", "PGSSLROOTCERT", "PGSSLCERT", "PGSSLKEY", "PGPASSFILE", "PGCONNECT_TIMEOUT", "PGSSLNEGOTIATION", "PGSSLSNI"} {
		t.Setenv(name, "")
		os.Unsetenv(name)
	}
	t.Setenv("HOME", t.TempDir())
	t.Setenv("PGSSLMODE", "disable")
	t.Setenv("PGOPTIONS", "-c search_path=other -c default_transaction_read_only=off -c statement_timeout=0")
	t.Setenv("PGUSER", "tfbraid_apply")
	t.Setenv("PGPASSWORD", "HIDDEN")
	t.Setenv("PGAPPNAME", "other")
	t.Setenv("PGTZ", "Asia/Tokyo")
	t.Setenv("PGSSLMINPROTOCOLVERSION", "TLSv1")
	t.Setenv("PGCONNECT_TIMEOUT", "3600")
	remote, err := Parse("db.example.com:6432/tfbraid/prod")
	if err != nil {
		t.Fatal(err)
	}
	cfg, err := remote.config(true)
	if err != nil {
		t.Fatal(err)
	}
	if cfg.TLSConfig == nil || cfg.TLSConfig.MinVersion < tls.VersionTLS12 || cfg.TLSConfig.InsecureSkipVerify || cfg.TLSConfig.ServerName != "db.example.com" || cfg.TLSConfig.VerifyPeerCertificate != nil || len(cfg.Fallbacks) != 0 {
		t.Errorf("TLS: %+v, %d other ways", cfg.TLSConfig, len(cfg.Fallbacks))
	}
	if cfg.Host != "db.example.com" || cfg.Port != 6432 || cfg.Database != "tfbraid" || cfg.User != "tfbraid_apply" || cfg.Password != "HIDDEN" || cfg.ConnectTimeout != connectTimeout {
		t.Errorf("%s:%d/%s as %s, within %s", cfg.Host, cfg.Port, cfg.Database, cfg.User, cfg.ConnectTimeout)
	}
	want := map[string]string{
		"application_name": "tfbraid", "search_path": `"prod"`, "statement_timeout": "30000", "lock_timeout": "30000",
		"idle_in_transaction_session_timeout": "30000", "client_encoding": "UTF8", "standard_conforming_strings": "on",
		"default_transaction_read_only": "on", "synchronous_commit": "on",
	}
	if !reflect.DeepEqual(cfg.RuntimeParams, want) {
		t.Errorf("the settings of the session:\ngot  %v\nwant %v", cfg.RuntimeParams, want)
	}
	if cfg, err := remote.config(false); err != nil || cfg.RuntimeParams["default_transaction_read_only"] != "" {
		t.Errorf("%v, %v", cfg, err)
	}
	// On this machine nothing leaves it, and a name is not enough for that.
	for where, encrypted := range map[string]bool{"127.0.0.1/d/s": false, "[::1]/d/s": false, "127.0.0.2/d/s": false, "localhost/d/s": true, "10.0.0.1/d/s": true, "[fe80::1]/d/s": true} {
		at, err := Parse(where)
		if err != nil {
			t.Fatal(err)
		}
		cfg, err := at.config(false)
		if err != nil || (cfg.TLSConfig != nil) != encrypted || len(cfg.Fallbacks) != 0 {
			t.Errorf("%s: TLS %v, %v", where, cfg.TLSConfig != nil, err)
		}
	}
	// A service file cannot lead elsewhere, and what it cannot be read for
	// is in no report.
	t.Setenv("PGSERVICE", "other")
	t.Setenv("PGSERVICEFILE", t.TempDir()+"/HIDDEN-none.conf")
	if _, err := remote.config(false); err == nil || strings.Contains(errtext.Public(err), "HIDDEN") || !strings.Contains(errtext.Public(err), "PGSERVICE") {
		t.Errorf("%v", err)
	}
	service := t.TempDir() + "/pg_service.conf"
	if err := os.WriteFile(service, []byte("[other]\nhost=elsewhere.example.com\nport=1\ndbname=other\nsslmode=disable\nuser=by_service\nrole=owner\nsession_authorization=owner\nssl_min_protocol_version=TLSv1\n"), 0o600); err != nil {
		t.Fatal(err)
	}
	t.Setenv("PGSERVICEFILE", service)
	os.Unsetenv("PGUSER")
	cfg, err = remote.config(false)
	if err != nil || cfg.Host != "db.example.com" || cfg.Port != 6432 || cfg.Database != "tfbraid" || cfg.TLSConfig == nil || cfg.TLSConfig.InsecureSkipVerify || cfg.User != "by_service" {
		t.Fatalf("%+v, %v", cfg, err)
	}
	// Nor does it set anything of the session, such as its role.
	delete(want, "default_transaction_read_only")
	if !reflect.DeepEqual(cfg.RuntimeParams, want) || cfg.TLSConfig.MinVersion < tls.VersionTLS12 {
		t.Errorf("with a service: the settings of the session %v, TLS from version %x", cfg.RuntimeParams, cfg.TLSConfig.MinVersion)
	}
}

// Nobody listens: the error has no password in it, in the log or in a
// report, and a report has no name either.
func TestAnErrorHasNoPassword(t *testing.T) {
	l, err := net.Listen("tcp", "127.0.0.1:0")
	if err != nil {
		t.Fatal(err)
	}
	where := l.Addr().String() + "/tfbraid/prod"
	l.Close()
	t.Setenv("PGUSER", "role_of_the_job")
	t.Setenv("PGPASSWORD", "HIDDEN-password")
	at, err := Parse(where)
	if err != nil {
		t.Fatal(err)
	}
	for name, open := range map[string]func() (coord.Coordinator, error){
		"to write": func() (coord.Coordinator, error) { return Open(ctx, at) },
		"to read":  func() (coord.Coordinator, error) { return OpenReadOnly(ctx, at) },
		"to plan":  func() (coord.Coordinator, error) { c, _, err := OpenForPlan(ctx, at); return c, err },
	} {
		c, err := open()
		if err == nil || c != nil {
			t.Fatalf("%s: opened", name)
		}
		if strings.Contains(err.Error(), "HIDDEN") || !strings.Contains(err.Error(), "open the log in Postgres") {
			t.Errorf("%s: the log: %v", name, err)
		}
		if public := errtext.Public(err); strings.Contains(public, "HIDDEN") || strings.Contains(public, "role_of_the_job") || strings.Contains(public, "127.0.0.1") || !strings.Contains(public, "the connection failed") {
			t.Errorf("%s: a report: %s", name, public)
		}
	}
}

// server is the database that TFBRAID_POSTGRES_TEST names, as
// host:port/database, with a role of the environment (PGUSER) that may create
// schemas and roles there. Without the variable, the test is skipped.
func server(t *testing.T) string {
	t.Helper()
	where := os.Getenv("TFBRAID_POSTGRES_TEST")
	if where == "" {
		t.Skip("TFBRAID_POSTGRES_TEST is not set")
	}
	return where
}

// place returns the address of a schema that is not there yet, and drops the
// schema when the test ends.
func place(t *testing.T, where string) Address {
	t.Helper()
	at, err := Parse(where + "/t_" + strings.ToLower(rand.Text()))
	if err != nil {
		t.Fatal(err)
	}
	// As the role that the environment names now, which is the one that may:
	// at the end of a test it can be another.
	cfg, err := at.config(false)
	if err != nil {
		t.Fatal(err)
	}
	t.Cleanup(func() {
		db := stdlib.OpenDB(*cfg)
		defer db.Close()
		if _, err := db.Exec("DROP SCHEMA IF EXISTS " + at.quoted() + " CASCADE"); err != nil {
			t.Errorf("the schema of the test stays: %v", err)
		}
	})
	return at
}

// owner is a connection for what a test does beside the coordinator, as the
// role of the environment, with the schema of the address as its search path.
func owner(t *testing.T, at Address) *sql.DB {
	t.Helper()
	cfg, err := at.config(false)
	if err != nil {
		t.Fatal(err)
	}
	db := stdlib.OpenDB(*cfg)
	t.Cleanup(func() { db.Close() })
	return db
}

func opened(t *testing.T, at Address) coord.Coordinator {
	t.Helper()
	c, err := Open(ctx, at)
	if err != nil {
		t.Fatal(err)
	}
	t.Cleanup(func() { c.Close() })
	return c
}

func must(t *testing.T, err error) {
	t.Helper()
	if err != nil {
		t.Fatal(err)
	}
}

// TestRealStore runs the checks that every coordinator passes against the
// server that TFBRAID_POSTGRES_TEST names.
func TestRealStore(t *testing.T) {
	where := server(t)
	coordtest.Run(t, func(t *testing.T) func() coord.Coordinator {
		at := place(t, where)
		return func() coord.Coordinator { return opened(t, at) }
	})
}

// roles makes the three roles of docs/usage/coordinator.md for a schema that
// its owner made with schema.sql, with the rights that are written there and
// no others, and returns their names.
func roles(t *testing.T, at Address) (audit, plan, apply string, as func(role string)) {
	t.Helper()
	doc, err := os.ReadFile("../../../docs/usage/coordinator.md")
	must(t, err)
	block := regexp.MustCompile("(?s)<!-- the rights in Postgres -->\n```sql\n(.*?)```").FindSubmatch(doc)
	if block == nil {
		t.Fatal("docs/usage/coordinator.md has no block with the rights in Postgres")
	}
	suffix := "_" + strings.ToLower(rand.Text())
	audit, plan, apply = "tfbraid_audit"+suffix, "tfbraid_plan"+suffix, "tfbraid_apply"+suffix
	db := owner(t, at)
	// Each with a password, for a server that asks for one. It is no secret:
	// the roles are gone with the test.
	password := rand.Text()
	login := fmt.Sprintf(" LOGIN PASSWORD '%s'; ", password)
	statements := "CREATE SCHEMA tfbraid_prod; SET search_path TO tfbraid_prod; " + Schema + "; CREATE ROLE tfbraid_audit" + login + "CREATE ROLE tfbraid_plan" + login + "CREATE ROLE tfbraid_apply" + login + string(block[1])
	if !strings.Contains(string(block[1]), "tfbraid_prod.") || strings.Count(string(block[1]), "GRANT") < 4 {
		t.Fatalf("the rights of the documentation:\n%s", block[1])
	}
	statements = strings.NewReplacer("tfbraid_prod", at.Schema, "tfbraid_audit", audit, "tfbraid_plan", plan, "tfbraid_apply", apply).Replace(statements)
	if _, err := db.Exec(statements); err != nil {
		t.Fatal(err)
	}
	t.Cleanup(func() {
		for _, role := range []string{audit, plan, apply} {
			if _, err := db.Exec(fmt.Sprintf("DROP OWNED BY %[1]s; DROP ROLE %[1]s", role)); err != nil {
				t.Error(err)
			}
		}
	})
	admin, adminPassword, hadPassword := os.Getenv("PGUSER"), os.Getenv("PGPASSWORD"), os.Getenv("PGPASSWORD") != ""
	as = func(role string) {
		t.Setenv("PGUSER", role)
		switch {
		case role != admin:
			t.Setenv("PGPASSWORD", password)
		case hadPassword:
			t.Setenv("PGPASSWORD", adminPassword)
		default:
			t.Setenv("PGPASSWORD", "")
			os.Unsetenv("PGPASSWORD") // its password is in a file, or it needs none
		}
	}
	return audit, plan, apply, as
}

// With the rights of the documentation and no others, the role that applies
// passes every check of a coordinator, in a schema that it did not make and
// could not make.
func TestTheLeastRights(t *testing.T) {
	where := server(t)
	admin, password, hadPassword := os.Getenv("PGUSER"), os.Getenv("PGPASSWORD"), os.Getenv("PGPASSWORD") != ""
	restore := func() {
		os.Setenv("PGUSER", admin)
		os.Setenv("PGPASSWORD", password)
		if !hadPassword {
			os.Unsetenv("PGPASSWORD")
		}
	}
	t.Cleanup(restore)
	coordtest.Run(t, func(t *testing.T) func() coord.Coordinator {
		restore()
		at := place(t, where)
		_, _, apply, as := roles(t, at)
		return func() coord.Coordinator {
			as(apply)
			return opened(t, at)
		}
	})

	restore()
	at := place(t, where)
	audit, plan, apply, as := roles(t, at)
	refused := func(what string, err error) {
		t.Helper()
		if state(err) != "42501" || !strings.Contains(errtext.Public(err), "the role lacks a right") {
			t.Errorf("%s: %v", what, err)
		}
	}

	// Before anything was applied: the tables are there, and nothing in them.
	as(audit)
	c, err := OpenReadOnly(ctx, at)
	if !errors.Is(err, coord.ErrNoLog) || c == nil {
		t.Fatalf("audit, before anything: %v", err)
	}
	if reg, v, err := c.Load(ctx); err != nil || v != "" || !reflect.DeepEqual(reg, registry.New()) {
		t.Errorf("%+v, %q, %v", reg, v, err)
	}
	if _, err := c.DigestKey(ctx); !errors.Is(err, coord.ErrReadOnly) {
		t.Errorf("a key before any: %v", err)
	}
	// An audit may not make the key, and goes on without.
	planned, made, err := OpenForPlan(ctx, at)
	if !errors.Is(err, coord.ErrNoLog) || planned == nil || made {
		t.Fatalf("a plan as audit: %v", err)
	}
	if _, err := planned.DigestKey(ctx); !errors.Is(err, coord.ErrReadOnly) {
		t.Errorf("an audit made a key: %v", err)
	}
	planned.Close()
	refused("audit makes a key", c.(*reader).log.makeKey(ctx))

	// A plan makes it, and nothing else.
	as(plan)
	planned, made, err = OpenForPlan(ctx, at)
	if !errors.Is(err, coord.ErrNoLog) || planned == nil || made {
		t.Fatalf("a plan: %v", err)
	}
	t.Cleanup(func() { planned.Close() })
	key, err := planned.DigestKey(ctx)
	if err != nil || len(key) != 32 {
		t.Fatalf("the key of a plan: %x, %v", key, err)
	}
	if got, err := c.DigestKey(ctx); err != nil || !reflect.DeepEqual(got, key) {
		t.Errorf("the audit reads another key: %v", err)
	}
	if err := planned.Swap(ctx, "1", registry.New()); !errors.Is(err, coord.ErrReadOnly) {
		t.Errorf("a plan swapped: %v", err)
	}
	// Not even past the coordinator, in a transaction that may write.
	inside := planned.(*reader).log
	body := `{"version":1}`
	for what, statement := range map[string]string{
		"a registry":            "INSERT INTO registry (id, version, body) VALUES (1, 1, '" + body + "')",
		"another key":           "UPDATE secrets SET value = 'x'",
		"no key":                "DELETE FROM secrets",
		"a transaction":         "INSERT INTO transactions (id, kind, status, actor_kind, actor, base_sha, head_sha, lineage, base_serial, snapshot_seq, plan_digest, engine, created_at, updated_at) VALUES ('A','change','RESERVED','agent','a','b','h','l',1,1,'d','e','t','t')",
		"a version":             "UPDATE meta SET value = 2",
		"a table":               "CREATE TABLE more (a INTEGER)",
		"a lock on the row":     "SELECT version FROM registry FOR UPDATE",
		"a verification":        "INSERT INTO verifications (seq, serial, commit_sha, drifted, repaired, at, checked, config_differences, skipped, by_transaction, by_outside, by_unknown, transactions) VALUES (1,1,'c',0,0,'t',0,0,0,0,0,0,'[]')",
		"a swap in the history": "INSERT INTO registry_swaps (version, id) VALUES (2, 'x')",
	} {
		refused("plan: "+what, inside.transaction(ctx, "try", func(tx session) error {
			if _, err := tx.exec("SET TRANSACTION READ WRITE"); err != nil {
				return err
			}
			_, err := tx.exec(statement)
			return err
		}))
	}

	// The role that applies makes the row of the registry, and keeps the key.
	as(apply)
	writer := opened(t, at)
	if got, err := writer.DigestKey(ctx); err != nil || !reflect.DeepEqual(got, key) {
		t.Errorf("the apply has another key: %v", err)
	}
	if out, err := coordtest.Reserve(ctx, writer, coordtest.Tx("A", "t.a"), time.Now()); err != nil || out != registry.Granted {
		t.Fatalf("%s, %v", out, err)
	}
	// What only read sees it without being opened again, and is refused
	// nothing that it reads.
	for _, r := range []coord.Coordinator{c, planned} {
		if reg, v, err := r.Load(ctx); err != nil || v != "2" || len(reg.Txs) != 1 {
			t.Errorf("%+v, %q, %v", reg, v, err)
		}
		if _, err := r.Transaction(ctx, "A"); err != nil {
			t.Error(err)
		}
		if _, err := r.Transactions(ctx, time.Time{}); err != nil {
			t.Error(err)
		}
		_, e1 := r.Journal(ctx, "A")
		_, e2 := r.Writes(ctx, "A")
		_, e3 := r.Verifications(ctx)
		_, e4 := r.Attempts(ctx, time.Time{})
		if err := errors.Join(e1, e2, e3, e4); err != nil {
			t.Error(err)
		}
	}
	c.Close()
	as(audit)
	if again, err := OpenReadOnly(ctx, at); err != nil {
		t.Errorf("audit, after an apply: %v", err)
	} else {
		again.Close()
	}
	// The role that applies cannot change what the schema is, drop a table,
	// take a key away, or rewrite the journal.
	as(apply)
	direct := writer.(*store)
	for what, statement := range map[string]string{
		"a version":            "UPDATE meta SET value = 2",
		"a table":              "CREATE TABLE more (a INTEGER)",
		"no table":             "DROP TABLE attempts",
		"no key":               "DELETE FROM secrets",
		"another key":          "UPDATE secrets SET value = 'x'",
		"no registry":          "DELETE FROM registry",
		"another event":        "UPDATE tx_events SET type = 'x'",
		"no events":            "DELETE FROM tx_events",
		"no transaction":       "DELETE FROM transactions",
		"no verification":      "DELETE FROM verifications",
		"another verification": "UPDATE verifications SET drifted = 0",
		"no attempt":           "DELETE FROM attempts",
		"a role":               "CREATE ROLE more",
	} {
		refused("apply: "+what, direct.write(ctx, "try", func(tx session) error {
			_, err := tx.exec(statement)
			return err
		}))
	}
	// In a schema without tables, it is told who makes them.
	as(admin)
	empty, none := place(t, where), place(t, where)
	if _, err := owner(t, empty).Exec("CREATE SCHEMA " + empty.quoted() + "; GRANT USAGE ON SCHEMA " + empty.quoted() + " TO " + apply + ", " + plan); err != nil {
		t.Fatal(err)
	}
	as(apply)
	for _, at := range []Address{empty, none} {
		if _, err := Open(ctx, at); state(err) != "42501" || !strings.Contains(errtext.Public(err), "its owner makes them once, with schema.sql") {
			t.Errorf("opened without tables: %v", err)
		}
		// A plan goes on there, without a key.
		c, made, err := OpenForPlan(ctx, at)
		if !errors.Is(err, coord.ErrNoLog) || c == nil || made {
			t.Fatalf("a plan without tables: %v", err)
		}
		if _, err := c.DigestKey(ctx); !errors.Is(err, coord.ErrReadOnly) {
			t.Errorf("a key without tables: %v", err)
		}
		c.Close()
	}

	// A plan whose role may create, in the schema and in the database, makes
	// nothing in a schema that it does not own, and makes no schema: the
	// tables would be its own, to rewrite, and nobody else's to read.
	as(admin)
	var database string
	must(t, owner(t, empty).QueryRow("SELECT current_database()").Scan(&database))
	if _, err := owner(t, empty).Exec(fmt.Sprintf(`GRANT CREATE ON SCHEMA %s TO %s; GRANT CREATE ON DATABASE "%s" TO %s`, empty.quoted(), plan, database, plan)); err != nil {
		t.Fatal(err)
	}
	t.Cleanup(func() {
		as(admin)
		if _, err := owner(t, empty).Exec(fmt.Sprintf(`REVOKE CREATE ON DATABASE "%s" FROM %s`, database, plan)); err != nil {
			t.Error(err)
		}
	})
	as(plan)
	for _, at := range []Address{empty, none} {
		c, made, err := OpenForPlan(ctx, at)
		if !errors.Is(err, coord.ErrNoLog) || c == nil || made {
			t.Fatalf("a plan that may create: made %v, %v", made, err)
		}
		if _, err := c.DigestKey(ctx); !errors.Is(err, coord.ErrReadOnly) {
			t.Errorf("a key where the plan made nothing: %v", err)
		}
		c.Close()
	}
	as(admin)
	var schemas, tables int
	must(t, owner(t, empty).QueryRow("SELECT (SELECT count(*) FROM pg_namespace WHERE nspname = $1), (SELECT count(*) FROM pg_tables WHERE schemaname IN ($1, $2))", none.Schema, empty.Schema).Scan(&schemas, &tables))
	if schemas != 0 || tables != 0 {
		t.Errorf("the plan made %d schemas and %d tables", schemas, tables)
	}
	// In a schema of its own it does, and owns what it made.
	if _, err := owner(t, empty).Exec("ALTER SCHEMA " + empty.quoted() + " OWNER TO " + plan); err != nil {
		t.Fatal(err)
	}
	as(plan)
	own, made, err := OpenForPlan(ctx, empty)
	if !errors.Is(err, coord.ErrNoLog) || own == nil || !made {
		t.Fatalf("a plan in its own schema: made %v, %v", made, err)
	}
	if key, err := own.DigestKey(ctx); err != nil || len(key) != 32 {
		t.Errorf("the key of that plan: %v", err)
	}
	own.Close()
	as(admin)
	// The schema and its tables go with the test, whoever owns them.
	if _, err := owner(t, empty).Exec("DROP SCHEMA " + empty.quoted() + " CASCADE"); err != nil {
		t.Fatal(err)
	}
}

// The version of the schema: a newer one is refused by every way to open,
// before anything is read or written; and so is a schema that has a table of
// that name and is none of tfbraid.
func TestSchemaVersion(t *testing.T) {
	at := place(t, server(t))
	opened(t, at).Close()
	db := owner(t, at)
	var v int64
	if err := db.QueryRow("SELECT value FROM meta WHERE name = 'schema_version'").Scan(&v); err != nil || v != schemaVersion {
		t.Fatalf("%d, %v", v, err)
	}
	opening := map[string]func() (coord.Coordinator, error){
		"to write": func() (coord.Coordinator, error) { return Open(ctx, at) },
		"to read":  func() (coord.Coordinator, error) { return OpenReadOnly(ctx, at) },
		"to plan":  func() (coord.Coordinator, error) { c, _, err := OpenForPlan(ctx, at); return c, err },
	}
	for value, want := range map[int64]string{
		schemaVersion + 1: "a newer tfbraid wrote it",
		0:                 "schema version 0 is not supported",
		-1:                "schema version -1 is not supported",
	} {
		if _, err := db.Exec("UPDATE meta SET value = $1", value); err != nil {
			t.Fatal(err)
		}
		for name, open := range opening {
			if c, err := open(); c != nil || err == nil || !strings.Contains(err.Error(), want) || errors.Is(err, coord.ErrNoLog) {
				t.Errorf("version %d, %s: %v", value, name, err)
			}
		}
	}
	if _, err := db.Exec("DELETE FROM meta"); err != nil {
		t.Fatal(err)
	}
	for name, open := range opening {
		if c, err := open(); c != nil || err == nil || !strings.Contains(err.Error(), "not of tfbraid") {
			t.Errorf("another table meta, %s: %v", name, err)
		}
	}
	// Nothing was written meanwhile: the registry is as it was made.
	var version int64
	if err := db.QueryRow("SELECT version FROM registry").Scan(&version); err != nil || version != 1 {
		t.Errorf("%d, %v", version, err)
	}
}

// Processes that start together on a schema that is not there make it once.
func TestTheTablesAreMadeOnce(t *testing.T) {
	at := place(t, server(t))
	const processes = 8
	keys := make([][]byte, processes)
	var wg sync.WaitGroup
	for i := range processes {
		wg.Go(func() {
			c, err := Open(ctx, at)
			if err != nil {
				t.Error(err)
				return
			}
			defer c.Close()
			if keys[i], err = c.DigestKey(ctx); err != nil {
				t.Error(err)
			}
		})
	}
	wg.Wait()
	for _, k := range keys {
		if len(k) != 32 || !reflect.DeepEqual(k, keys[0]) {
			t.Fatalf("keys differ: %x", keys)
		}
	}
	var registries, versions int
	if err := owner(t, at).QueryRow("SELECT (SELECT count(*) FROM registry), (SELECT count(*) FROM meta)").Scan(&registries, &versions); err != nil || registries != 1 || versions != 1 {
		t.Errorf("%d rows of the registry, %d of meta, %v", registries, versions, err)
	}
}

// Where there is no schema, a command that only reads makes none, reads as
// empty, and sees what another process records from then on. A plan whose
// role may makes the tables, to hold the key for its digest, and nothing else.
func TestReadingWhereNothingIs(t *testing.T) {
	at := place(t, server(t))
	there := func() (schema bool, rows int) {
		t.Helper()
		db := owner(t, at)
		must(t, db.QueryRow("SELECT EXISTS (SELECT 1 FROM pg_namespace WHERE nspname = $1)", at.Schema).Scan(&schema))
		if schema {
			must(t, db.QueryRow("SELECT (SELECT count(*) FROM registry) + (SELECT count(*) FROM transactions)").Scan(&rows))
		}
		return schema, rows
	}
	c, err := OpenReadOnly(ctx, at)
	if !errors.Is(err, coord.ErrNoLog) || c == nil || !strings.Contains(err.Error(), "postgres://"+at.String()) || strings.Contains(errtext.Public(err), at.Schema) {
		t.Fatalf("%v", err)
	}
	defer c.Close()
	if reg, v, err := c.Load(ctx); err != nil || v != "" || !reflect.DeepEqual(reg, registry.New()) {
		t.Errorf("%+v, %q, %v", reg, v, err)
	}
	if _, err := c.DigestKey(ctx); !errors.Is(err, coord.ErrReadOnly) {
		t.Errorf("%v", err)
	}
	if schema, _ := there(); schema {
		t.Fatal("reading made the schema")
	}
	for what, err := range map[string]error{
		"swap": c.Swap(ctx, "1", registry.New()), "heartbeat": c.Heartbeat(ctx, "A", 1, time.Now()),
		"event": c.AppendEvent(ctx, "A", coord.Event{}), "writes": c.RecordWrites(ctx, "A", 1, nil),
		"verification": c.RecordVerification(ctx, coord.Verification{}), "attempt": c.RecordAttempt(ctx, coord.Attempt{}),
	} {
		if !errors.Is(err, coord.ErrReadOnly) {
			t.Errorf("%s: %v", what, err)
		}
	}

	// A plan makes no schema either, whatever its role may, and has no key.
	if p, made, err := OpenForPlan(ctx, at); !errors.Is(err, coord.ErrNoLog) || p == nil || made {
		t.Fatalf("a plan without a schema: made %v, %v", made, err)
	} else {
		if _, err := p.DigestKey(ctx); !errors.Is(err, coord.ErrReadOnly) {
			t.Errorf("a key without a schema: %v", err)
		}
		p.Close()
	}
	if schema, _ := there(); schema {
		t.Fatal("a plan made the schema")
	}
	// In a schema that its role owns, a plan makes the tables. Two plans at
	// once: the tables are made once, and both have one key.
	if _, err := owner(t, at).Exec("CREATE SCHEMA " + at.quoted()); err != nil {
		t.Fatal(err)
	}
	var plans [2]coord.Coordinator
	var keys [2][]byte
	var makers atomic.Int32
	var wg sync.WaitGroup
	for i := range plans {
		wg.Go(func() {
			p, made, err := OpenForPlan(ctx, at)
			if !errors.Is(err, coord.ErrNoLog) || p == nil {
				t.Errorf("a plan: %v", err)
				return
			}
			if made {
				makers.Add(1)
			}
			plans[i] = p
			if keys[i], err = p.DigestKey(ctx); err != nil {
				t.Error(err)
			}
		})
	}
	wg.Wait()
	for _, p := range plans {
		if p == nil {
			t.FailNow()
		}
		defer p.Close()
	}
	if schema, rows := there(); !schema || rows != 0 || makers.Load() != 1 || len(keys[0]) != 32 || !reflect.DeepEqual(keys[0], keys[1]) {
		t.Errorf("schema %v with %d rows, made by %d plans; keys %x", schema, rows, makers.Load(), keys)
	}
	// What was open before sees the key, and still nothing was recorded.
	if key, err := c.DigestKey(ctx); err != nil || !reflect.DeepEqual(key, keys[0]) {
		t.Errorf("%v", err)
	}
	if again, made, err := OpenForPlan(ctx, at); !errors.Is(err, coord.ErrNoLog) || made {
		t.Errorf("a third plan: made %v, %v", made, err)
	} else {
		again.Close()
	}

	// Opened to write and nothing else: still nothing was recorded.
	w := opened(t, at)
	if key, err := w.DigestKey(ctx); err != nil || !reflect.DeepEqual(key, keys[0]) {
		t.Errorf("the key of an apply is another: %v", err)
	}
	if again, err := OpenReadOnly(ctx, at); !errors.Is(err, coord.ErrNoLog) || again == nil {
		t.Errorf("after an opening to write: %v", err)
	} else {
		again.Close()
	}
	if out, err := coordtest.Reserve(ctx, w, coordtest.Tx("A", "t.a"), time.Now()); err != nil || out != registry.Granted {
		t.Fatalf("%s, %v", out, err)
	}
	for _, r := range []coord.Coordinator{c, plans[0], plans[1]} {
		if reg, v, err := r.Load(ctx); err != nil || v != "2" || len(reg.Txs) != 1 {
			t.Errorf("after another process reserved: %+v, %q, %v", reg, v, err)
		}
	}
	again, err := OpenReadOnly(ctx, at)
	must(t, err)
	defer again.Close()
	if p, made, err := OpenForPlan(ctx, at); err != nil || made {
		t.Errorf("a plan after an apply: made %v, %v", made, err)
	} else {
		p.Close()
	}
	// The server refuses a write of a session that only reads, whoever asks.
	err = again.(*reader).log.transaction(ctx, "try", func(tx session) error {
		_, err := tx.exec("UPDATE registry SET version = 99")
		return err
	})
	if state(err) != "25006" {
		t.Errorf("a session that only reads wrote: %v", err)
	}
}

// Many goroutines swap from the same version at the same moment, each on its
// own connection: one is stored, and all others get a conflict and change
// nothing. Then many take turns, and no update is lost.
func TestConcurrentSwaps(t *testing.T) {
	at := place(t, server(t))
	const processes, rounds = 16, 10
	stores := make([]coord.Coordinator, processes)
	for i := range stores {
		stores[i] = opened(t, at)
	}
	for round := range rounds {
		reg, v, err := stores[0].Load(ctx)
		must(t, err)
		if reg.Seq != int64(round) {
			t.Fatalf("round %d begins at %d", round, reg.Seq)
		}
		var won, lost atomic.Int64
		start := make(chan struct{})
		var wg sync.WaitGroup
		for i, c := range stores {
			wg.Go(func() {
				next := reg
				next.Seq = reg.Seq + 1
				next.Floor = int64(i) // so that each stores another value
				<-start
				switch err := c.Swap(ctx, v, next); {
				case err == nil:
					won.Add(1)
				case errors.Is(err, coord.ErrConflict):
					lost.Add(1)
				default:
					t.Error(err)
				}
			})
		}
		close(start)
		wg.Wait()
		if won.Load() != 1 || lost.Load() != processes-1 {
			t.Fatalf("round %d: %d swaps were stored and %d refused", round, won.Load(), lost.Load())
		}
	}
	var wg sync.WaitGroup
	for _, c := range stores {
		wg.Go(func() {
			for range rounds {
				if _, err := coord.Update(ctx, c, func(reg registry.Registry) (registry.Registry, error) {
					reg.Seq++
					return reg, nil
				}); err != nil {
					t.Error(err)
				}
			}
		})
	}
	wg.Wait()
	reg, v, err := stores[0].Load(ctx)
	must(t, err)
	want := int64(rounds + processes*rounds)
	if reg.Seq != want || string(v) != fmt.Sprint(want+1) {
		t.Errorf("seq %d at version %s, want %d", reg.Seq, v, want)
	}
	// Every version was made by one swap.
	var swaps, distinct int64
	if err := owner(t, at).QueryRow("SELECT count(*), count(DISTINCT id) FROM registry_swaps").Scan(&swaps, &distinct); err != nil || swaps != want || distinct != want {
		t.Errorf("%d swaps by %d IDs, want %d: %v", swaps, distinct, want, err)
	}
}

// What is written for one transaction from many connections at once: every
// event gets a number of its own, in a row without a gap; the lease is the
// latest that was asked for; and the list of writes is one of those that were
// recorded, whole.
func TestConcurrentWritesOfOneTransaction(t *testing.T) {
	at := place(t, server(t))
	const processes, each = 8, 12
	stores := make([]coord.Coordinator, processes)
	for i := range stores {
		stores[i] = opened(t, at)
	}
	now := time.Date(2026, 12, 1, 0, 0, 0, 0, time.UTC)
	if out, err := coordtest.Reserve(ctx, stores[0], coordtest.Tx("A", "t.a"), now); err != nil || out != registry.Granted {
		t.Fatalf("%s, %v", out, err)
	}
	var wg sync.WaitGroup
	for i, c := range stores {
		wg.Go(func() {
			for j := range each {
				n := i*each + j
				if err := c.AppendEvent(ctx, "A", coord.Event{At: now, Type: "x", IDKey: "n", IDValue: fmt.Sprint(n)}); err != nil {
					t.Error(err)
				}
				if err := c.Heartbeat(ctx, "A", 1, now.Add(time.Duration(n+1)*time.Hour)); err != nil {
					t.Error(err)
				}
				var writes []coord.Write
				for k := range i + 1 {
					writes = append(writes, coord.Write{Address: fmt.Sprintf("t.a[%d]", k), Action: "create", RollbackClass: "reversible", Outcome: "applied"})
				}
				if err := c.RecordWrites(ctx, "A", 1, writes); err != nil {
					t.Error(err)
				}
				// And swaps go on meanwhile, which change the transaction too.
				if _, err := coord.Update(ctx, c, func(reg registry.Registry) (registry.Registry, error) {
					for k := range reg.Txs {
						reg.Txs[k].HeadSHA = fmt.Sprint(n)
					}
					reg.Seq++
					return reg, nil
				}); err != nil {
					t.Error(err)
				}
			}
		})
	}
	wg.Wait()
	journal, err := stores[0].Journal(ctx, "A")
	must(t, err)
	seen := map[string]bool{}
	for i, e := range journal {
		if e.N != int64(i+1) || seen[e.IDValue] {
			t.Fatalf("event %d has the number %d, of %s", i, e.N, e.IDValue)
		}
		seen[e.IDValue] = true
	}
	if len(journal) != processes*each {
		t.Errorf("%d events, want %d", len(journal), processes*each)
	}
	reg, _, err := stores[0].Load(ctx)
	must(t, err)
	if tx, _ := reg.Find("A"); !tx.LeaseUntil.Equal(now.Add(processes * each * time.Hour)) {
		t.Errorf("the lease ends at %s", tx.LeaseUntil)
	}
	writes, err := stores[0].Writes(ctx, "A")
	must(t, err)
	if len(writes) < 1 || len(writes) > processes {
		t.Errorf("%d writes", len(writes))
	}
	for k, w := range writes {
		if w.Address != fmt.Sprintf("t.a[%d]", k) {
			t.Errorf("write %d is %s", k, w.Address)
		}
	}
	if tx, err := stores[0].Transaction(ctx, "A"); err != nil || tx.Epoch != 1 || len(tx.Claims) != 2 {
		t.Errorf("%+v, %v", tx, err)
	}
}

// The server default of the isolation level is not what the transactions of
// the coordinator run at.
func TestIsolationLevelOfTheServer(t *testing.T) {
	at := place(t, server(t))
	c := opened(t, at)
	role := os.Getenv("PGUSER")
	db := owner(t, at)
	var name string
	must(t, db.QueryRow("SELECT current_user").Scan(&name))
	if role != "" && role != name {
		t.Fatalf("connected as %s", name)
	}
	suffix := strings.ToLower(rand.Text())
	other := "tfbraid_serializable_" + suffix
	password := rand.Text()
	if _, err := db.Exec(fmt.Sprintf(`CREATE ROLE %[1]s LOGIN PASSWORD '%[2]s'; ALTER ROLE %[1]s SET default_transaction_isolation = 'serializable'; GRANT ALL ON SCHEMA %[3]s TO %[1]s; GRANT ALL ON ALL TABLES IN SCHEMA %[3]s TO %[1]s`, other, password, at.quoted())); err != nil {
		t.Fatal(err)
	}
	t.Cleanup(func() {
		if _, err := db.Exec(fmt.Sprintf("DROP OWNED BY %[1]s; DROP ROLE %[1]s", other)); err != nil {
			t.Error(err)
		}
	})
	t.Setenv("PGUSER", other)
	t.Setenv("PGPASSWORD", password)
	s := opened(t, at).(*store)
	var byDefault, inside string
	must(t, s.db.QueryRow("SHOW default_transaction_isolation").Scan(&byDefault))
	must(t, s.write(ctx, "try", func(tx session) error { return tx.one([]any{&inside}, "SHOW transaction_isolation") }))
	if byDefault != "serializable" || inside != "read committed" {
		t.Errorf("the session has %q, and a transaction of the coordinator runs at %q", byDefault, inside)
	}
	// And so two of them that meet get a conflict to try again, and no error
	// of the server.
	const processes = 6
	var wg sync.WaitGroup
	for _, c := range []coord.Coordinator{c, s} {
		for range processes {
			wg.Go(func() {
				for range 10 {
					if _, err := coord.Update(ctx, c, func(reg registry.Registry) (registry.Registry, error) {
						reg.Seq++
						return reg, nil
					}); err != nil {
						t.Error(err)
					}
				}
			})
		}
	}
	wg.Wait()
	if reg, _, err := c.Load(ctx); err != nil || reg.Seq != 2*processes*10 {
		t.Errorf("seq %d, %v", reg.Seq, err)
	}
}

// A plan goes on without a digest where the server refuses its one write for
// what the server or the role is, and fails for anything else.
func TestWhatAPlanGoesOnWithout(t *testing.T) {
	for code, want := range map[string]bool{"42501": true, "25006": true, "0A000": true, "40001": false, "57014": false, "08006": false, "": false} {
		if got := mayNot(failed("try", &pgconn.PgError{Code: code})); got != want {
			t.Errorf("SQLSTATE %q: %v", code, got)
		}
	}
	if mayNot(nil) || mayNot(errors.New("0A000")) {
		t.Error("no error of the server")
	}
}

// A standby of the server, which TFBRAID_POSTGRES_TEST_STANDBY names as
// host:port/database: it takes no transaction that writes. A plan there goes
// on, without a key where the primary has none, and reads what the primary
// recorded; a command that writes is refused.
func TestAPlanAtAStandby(t *testing.T) {
	where := server(t)
	standby := os.Getenv("TFBRAID_POSTGRES_TEST_STANDBY")
	if standby == "" {
		t.Skip("TFBRAID_POSTGRES_TEST_STANDBY is not set")
	}
	at := place(t, where)
	there, err := Parse(standby + "/" + at.Schema)
	must(t, err)
	// arrived waits until the standby has what the primary has now.
	arrived := func() {
		t.Helper()
		var position string
		must(t, owner(t, at).QueryRow("SELECT pg_current_wal_lsn()::text").Scan(&position))
		db := owner(t, there)
		for range 100 {
			var has bool
			must(t, db.QueryRow("SELECT pg_last_wal_replay_lsn() >= $1::pg_lsn", position).Scan(&has))
			if has {
				return
			}
			time.Sleep(50 * time.Millisecond)
		}
		t.Fatal("the standby does not follow")
	}
	plan := func(what string, key bool, recorded bool) {
		t.Helper()
		c, made, err := OpenForPlan(ctx, there)
		if c == nil || made || errors.Is(err, coord.ErrNoLog) == recorded || err != nil && !errors.Is(err, coord.ErrNoLog) {
			t.Fatalf("%s: made %v, %v", what, made, err)
		}
		defer c.Close()
		if _, err := c.DigestKey(ctx); (err == nil) != key || err != nil && !errors.Is(err, coord.ErrReadOnly) {
			t.Errorf("%s: the key: %v", what, err)
		}
		if _, _, err := c.Load(ctx); err != nil {
			t.Errorf("%s: %v", what, err)
		}
	}
	arrived()
	plan("no schema", false, false)
	// A schema that the role owns, without tables: on the primary the plan
	// would make them.
	if _, err := owner(t, at).Exec("CREATE SCHEMA " + at.quoted()); err != nil {
		t.Fatal(err)
	}
	arrived()
	plan("a schema without tables", false, false)
	// Tables without a key, which the owner made by hand.
	if _, err := owner(t, at).Exec("SET search_path TO " + at.quoted() + "; " + Schema); err != nil {
		t.Fatal(err)
	}
	arrived()
	plan("tables without a key", false, false)
	// What the primary records is read there.
	w := opened(t, at)
	if out, err := coordtest.Reserve(ctx, w, coordtest.Tx("A", "t.a"), time.Now()); err != nil || out != registry.Granted {
		t.Fatalf("%s, %v", out, err)
	}
	arrived()
	plan("a log", true, true)
	// A command that writes is told that the server only reads.
	if c, err := Open(ctx, there); err == nil {
		c.Close()
		t.Error("opened a standby to write")
	} else if public := errtext.Public(err); !strings.Contains(public, "25006") && !strings.Contains(public, "0A000") {
		t.Errorf("%v\n%s", err, public)
	}
}
