package postgres

import (
	"cmp"
	"crypto/tls"
	"errors"
	"fmt"
	"net"
	"os"
	"path/filepath"
	"regexp"
	"strconv"
	"strings"
	"time"

	"github.com/jackc/pgx/v5"
)

// Address is where a coordinator in Postgres is: a server, a database, and a
// schema of that database. A coordinator is for one state, so each state has
// a schema of its own. There is no user, no password, and no option in it
// (ADR 0016): an address is in settings, logs, and reports.
type Address struct {
	Host     string // a name, or an address without brackets
	Port     int
	Database string
	Schema   string
}

// Form is how the address of a coordinator in Postgres is written.
const Form = "postgres://host:port/database/schema"

// ErrAddress is the one error of Parse. It does not repeat what was given:
// that can be a connection string with a password in it.
var ErrAddress = errors.New("a coordinator in Postgres is written " + Form + ", with or without the port, and with nothing else: " +
	"no user, no password, and no option. The role comes from PGUSER, and its password from PGPASSFILE, ~/.pgpass, a service file, or PGPASSWORD. " +
	"The host is a name in lower case or an address, the database has letters, digits, '_', '-', and '.', " +
	"and the schema begins with a lower-case letter, has lower-case letters, digits, and '_', at most 63 of them, and does not begin with pg_")

var (
	hostName = regexp.MustCompile(`^[a-z0-9]([a-z0-9-]{0,61}[a-z0-9])?(\.[a-z0-9]([a-z0-9-]{0,61}[a-z0-9])?)*$`)
	database = regexp.MustCompile(`^[A-Za-z0-9_][A-Za-z0-9_.-]{0,62}$`)
	schema   = regexp.MustCompile(`^[a-z][a-z0-9_]{0,62}$`)
)

// Parse reads what follows "postgres://" in the address of a coordinator.
func Parse(where string) (Address, error) {
	parts := strings.Split(where, "/")
	if len(parts) != 3 {
		return Address{}, ErrAddress
	}
	at := Address{Host: parts[0], Port: 5432, Database: parts[1], Schema: parts[2]}
	// A port follows the last colon, unless that is one of an address in
	// brackets without a port.
	if i := strings.LastIndexByte(at.Host, ':'); i >= 0 && !strings.HasSuffix(at.Host, "]") {
		port, err := strconv.Atoi(at.Host[i+1:])
		if err != nil || port < 1 || port > 65535 || strconv.Itoa(port) != at.Host[i+1:] {
			return Address{}, ErrAddress
		}
		at.Host, at.Port = at.Host[:i], port
	}
	if inner, ok := strings.CutPrefix(at.Host, "["); ok {
		inner, ok = strings.CutSuffix(inner, "]")
		ip := net.ParseIP(inner)
		if !ok || ip == nil || ip.To4() != nil || ip.String() != inner {
			return Address{}, ErrAddress
		}
		at.Host = inner
	} else if ip := net.ParseIP(at.Host); ip != nil {
		if ip.To4() == nil || ip.String() != at.Host {
			return Address{}, ErrAddress // one without brackets, or not as it is written
		}
	} else if !hostName.MatchString(at.Host) || len(at.Host) > 253 || strings.Trim(at.Host, "0123456789.") == "" {
		return Address{}, ErrAddress
	}
	if !database.MatchString(at.Database) || !schema.MatchString(at.Schema) || strings.HasPrefix(at.Schema, "pg_") {
		return Address{}, ErrAddress
	}
	return at, nil
}

// String is the address as Parse takes it behind "postgres://". Its form is
// known, and nothing in it is a secret.
func (a Address) String() string {
	return net.JoinHostPort(a.Host, strconv.Itoa(a.Port)) + "/" + a.Database + "/" + a.Schema
}

// local reports whether the server is on this machine by its address: by no
// name, which somebody else can answer for.
func (a Address) local() bool {
	ip := net.ParseIP(a.Host)
	return ip != nil && ip.IsLoopback()
}

// quoted is the name of the schema as an identifier in a statement. Parse
// allows nothing in it that would need more than the quotes.
func (a Address) quoted() string { return `"` + a.Schema + `"` }

// The settings of a session, which the server keeps for every statement
// (ADR 0016, "Timeouts"). A test shortens them.
var (
	connectTimeout   = 10 * time.Second
	statementTimeout = 30 * time.Second
	lockTimeout      = 30 * time.Second
	// How long the server lets a transaction wait for its next statement. A
	// process that is stopped in the middle of a swap holds the row of the
	// registry, and nobody else can reserve until the server ends its session.
	idleInTransaction = 30 * time.Second
)

// Files are the files by which libpq, and the driver as it, finds a role and
// what the role and the server prove themselves with: those that the
// variables name, and else those of the home directory. None of them may be
// of the repository: a change could have made it. One that is not there is
// in the list all the same.
func Files() []string {
	home, _ := os.UserHomeDir()
	inHome := func(name ...string) string {
		if home == "" {
			return ""
		}
		return filepath.Join(append([]string{home}, name...)...)
	}
	var files []string
	for _, f := range []struct{ variable, byDefault string }{
		{"PGPASSFILE", inHome(".pgpass")},
		{"PGSERVICEFILE", inHome(".pg_service.conf")},
		{"PGSSLROOTCERT", inHome(".postgresql", "root.crt")},
		{"PGSSLCERT", inHome(".postgresql", "postgresql.crt")},
		{"PGSSLKEY", inHome(".postgresql", "postgresql.key")},
	} {
		if file := cmp.Or(os.Getenv(f.variable), f.byDefault); file != "" {
			files = append(files, file)
		}
	}
	return files
}

// config returns how to connect. The address decides the server, the
// database, and whether the connection is encrypted; the environment decides
// who connects and with what, as libpq reads it: PGUSER, PGPASSWORD,
// PGPASSFILE, PGSERVICE, PGSSLROOTCERT, PGSSLCERT, and PGSSLKEY.
//
// The connection is encrypted and the certificate of the server is checked
// with its name (sslmode verify-full), whatever PGSSLMODE or a service file
// say. The one exception is a server at a loopback address, where nothing
// leaves the machine: that connection is not encrypted.
func (a Address) config(readOnly bool) (*pgx.ConnConfig, error) {
	mode := "verify-full"
	if a.local() {
		mode = "disable"
	}
	// What is written here goes before the environment and before a service
	// file. Parse allows no character that would need to be escaped.
	cfg, err := pgx.ParseConfig("postgres://" + net.JoinHostPort(a.Host, strconv.Itoa(a.Port)) + "/" + a.Database + "?sslmode=" + mode)
	if err != nil {
		return nil, &failure{what: "read the settings of Postgres in the environment, such as PGSERVICE, PGPASSFILE, and PGSSLROOTCERT", err: err}
	}
	switch {
	case cfg.Host != a.Host || int(cfg.Port) != a.Port || cfg.Database != a.Database || len(cfg.Fallbacks) != 0:
		return nil, errors.New("the settings of Postgres in the environment lead to another server or database than the address of the coordinator")
	case (cfg.TLSConfig == nil) != a.local() || cfg.TLSConfig != nil && (cfg.TLSConfig.InsecureSkipVerify || cfg.TLSConfig.ServerName != a.Host):
		return nil, errors.New("the connection to Postgres would not check the certificate of the server with its name")
	}
	if cfg.ConnectTimeout <= 0 || cfg.ConnectTimeout > connectTimeout {
		cfg.ConnectTimeout = connectTimeout
	}
	if cfg.TLSConfig != nil && cfg.TLSConfig.MinVersion < tls.VersionTLS12 {
		cfg.TLSConfig.MinVersion = tls.VersionTLS12
	}
	ms := func(d time.Duration) string { return strconv.FormatInt(d.Milliseconds(), 10) }
	// The settings of the session are these and no other: what PGOPTIONS,
	// PGTZ, PGAPPNAME, or a line of a service file adds could change every
	// one of them, or the role of the session.
	cfg.RuntimeParams = map[string]string{
		"application_name": "tfbraid",
		// The tables are named without their schema, and nothing else is
		// looked up there: pg_catalog goes first by itself.
		"search_path":                         a.quoted(),
		"statement_timeout":                   ms(statementTimeout),
		"lock_timeout":                        ms(lockTimeout),
		"idle_in_transaction_session_timeout": ms(idleInTransaction),
		// A commit is answered when it is on disk, and on the standbys that
		// the server waits for: a role or a database can have this off.
		"synchronous_commit": "on",
		// Texts come as they were stored, whatever the settings of the role.
		"client_encoding":             "UTF8",
		"standard_conforming_strings": "on",
	}
	if readOnly {
		// The server refuses every write of this session.
		cfg.RuntimeParams["default_transaction_read_only"] = "on"
	}
	// Every statement has its arguments apart from its text (the extended
	// protocol), with the types that the server names for them.
	cfg.DefaultQueryExecMode = pgx.QueryExecModeCacheStatement
	return cfg, nil
}

// lockKey is the key of the advisory lock under which the tables of a schema
// are made: the same for every process that opens this schema, and another
// one for another schema of the database, but for chance.
func (a Address) lockKey() int64 {
	h := int64(0x7466627261696400) // "tfbraid" and a zero
	for _, c := range []byte(a.Schema) {
		h = h*1099511628211 ^ int64(c)
	}
	return h
}

func (a Address) fmt(format string) string { return fmt.Sprintf(format, a.quoted()) }
