package postgres

import (
	"cmp"
	"crypto/tls"
	"errors"
	"fmt"
	"net"
	"net/url"
	"os"
	"path/filepath"
	"regexp"
	"runtime"
	"slices"
	"strconv"
	"strings"
	"time"

	"github.com/jackc/pgservicefile"
	"github.com/jackc/pgx/v5"

	"github.com/yusukensanta/tfbraid/internal/errtext"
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

// sources are the files by which libpq, and the driver as it, finds a role
// and what the role and the server prove themselves with. Each is a whole
// path, or empty where there is none. tfbraid finds them as the driver does,
// and then tells the driver which they are: so the file that is compared with
// the repository is the file that is read.
type sources struct {
	pass    string // host:port:database:role:password
	service string // the file with services; read only where PGSERVICE names one
	root    string // the authorities for the certificate of the server, or "system"
	cert    string // the certificate of the client, with key
	key     string

	// others are places where a file with services can be instead.
	others []string
}

// inService are the settings of a service that name a file, or another
// service. A service gives the role and its password and nothing that is
// read from a disk: whoever writes the service file would otherwise choose
// files that nobody compared with the repository.
var inService = []string{"passfile", "sslrootcert", "sslcert", "sslkey", "sslcrl", "sslcrldir", "servicefile", "service"}

// found finds the files: what the variables name, and else what is at the
// usual place, which on Windows is %APPDATA%\postgresql and elsewhere the
// home directory. A path that is not whole is in the directory of this
// process, as the driver takes it.
func found() (sources, error) {
	var dir string // where the usual places are
	names := map[string]string{"pass": ".pgpass", "service": ".pg_service.conf", "root": filepath.Join(".postgresql", "root.crt"),
		"cert": filepath.Join(".postgresql", "postgresql.crt"), "key": filepath.Join(".postgresql", "postgresql.key")}
	home, _ := os.UserHomeDir()
	if runtime.GOOS == "windows" {
		names = map[string]string{"pass": "pgpass.conf", "service": ".pg_service.conf", "root": "root.crt", "cert": "postgresql.crt", "key": "postgresql.key"}
		if appData := os.Getenv("APPDATA"); appData != "" {
			dir = filepath.Join(appData, "postgresql")
		}
	} else {
		dir = home
	}
	usual := func(what string) string {
		if dir == "" {
			return ""
		}
		return filepath.Join(dir, names[what])
	}
	exists := func(file string) bool {
		_, err := os.Stat(file)
		return file != "" && err == nil
	}
	var failed error
	named := func(variable string) string {
		value := os.Getenv(variable)
		if value == "" {
			return "" // as the driver: an empty variable is none
		}
		whole, err := filepath.Abs(value)
		if err != nil && failed == nil {
			failed = fmt.Errorf("the path in %s: %w", variable, err)
		}
		return whole
	}

	var f sources
	f.pass = cmp.Or(named("PGPASSFILE"), usual("pass"))
	f.service = cmp.Or(named("PGSERVICEFILE"), usual("service"))
	if runtime.GOOS == "windows" && os.Getenv("PGSERVICEFILE") == "" && home != "" {
		// The driver takes the file of the home directory where the usual
		// place has none.
		inHome := filepath.Join(home, ".pg_service.conf")
		if f.service == "" || !exists(f.service) && exists(inHome) {
			f.others, f.service = append(f.others, f.service), inHome
		} else {
			f.others = append(f.others, inHome)
		}
	}
	// The files for TLS at the usual place count only where they are there,
	// and the two of the client only together.
	if os.Getenv("PGSSLROOTCERT") == "system" {
		f.root = "system" // the roots of the system, and no file
	} else if f.root = named("PGSSLROOTCERT"); f.root == "" && exists(usual("root")) {
		f.root = usual("root")
	}
	f.cert, f.key = named("PGSSLCERT"), named("PGSSLKEY")
	if exists(usual("cert")) && exists(usual("key")) {
		f.cert, f.key = cmp.Or(f.cert, usual("cert")), cmp.Or(f.key, usual("key"))
	}
	if failed != nil {
		return sources{}, failed
	}

	// libpq does not take a file with passwords that others can read. The
	// driver would.
	if info, err := os.Stat(f.pass); err == nil && runtime.GOOS != "windows" && info.Mode().IsRegular() && info.Mode().Perm()&0o077 != 0 {
		return sources{}, errtext.Errorf("the file with the password for Postgres, %s, can be read or written by others than its owner: "+
			"give it the mode 600 (chmod 600), as libpq asks", errtext.Name(f.pass))
	}
	if service := os.Getenv("PGSERVICE"); service != "" && f.service != "" {
		// Where the file or the service cannot be read, the driver says so.
		if file, err := pgservicefile.ReadServicefile(f.service); err == nil {
			if entry, err := file.GetService(service); err == nil {
				for name := range entry.Settings {
					if slices.Contains(inService, strings.ToLower(strings.TrimSpace(name))) {
						return sources{}, errors.New("the service that PGSERVICE names has a setting that names a file or another service (" + strings.Join(inService, ", ") + "). " +
							"tfbraid takes the role and its password from a service and no file: name files with PGPASSFILE, PGSSLROOTCERT, PGSSLCERT, and PGSSLKEY")
					}
				}
			}
		}
	}
	return f, nil
}

// Files are the files that a connection would read, and the places of a file
// with services, as whole paths. None of them may be of the repository: a
// change could have made it. One that is not there is in the list all the
// same. The error is that of a file that tfbraid refuses for what it is: a
// file with passwords that others can read, or a service that names files.
func Files() ([]string, error) {
	f, err := found()
	if err != nil {
		return nil, err
	}
	var files []string
	for _, file := range append([]string{f.pass, f.service, f.root, f.cert, f.key}, f.others...) {
		if file != "" && file != "system" {
			files = append(files, file)
		}
	}
	return files, nil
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
	files, err := found()
	if err != nil {
		return nil, err
	}
	// What is written here goes before the environment and before a service
	// file: where the server is, how the connection is protected, and every
	// file, also where there is none.
	settings := url.Values{
		"sslmode":     {"verify-full"},
		"passfile":    {files.pass},
		"servicefile": {files.service},
		"sslrootcert": {files.root},
		"sslcert":     {files.cert},
		"sslkey":      {files.key},
	}
	if a.local() {
		settings.Set("sslmode", "disable")
		// Without TLS nothing says who listens at the port, and the server
		// chooses how the role proves itself: one that asks for the password
		// itself, or for a hash that can be replayed, would get it. With
		// SCRAM the password stays here, and the server has to know it too.
		settings.Set("require_auth", "scram-sha-256")
	}
	where := url.URL{Scheme: "postgres", Host: net.JoinHostPort(a.Host, strconv.Itoa(a.Port)), Path: "/" + a.Database, RawQuery: settings.Encode()}
	cfg, err := pgx.ParseConfig(where.String())
	if err != nil {
		return nil, &failure{what: "read the settings of Postgres in the environment, such as PGSERVICE, PGPASSFILE, and PGSSLROOTCERT", err: err}
	}
	switch {
	case cfg.Host != a.Host || int(cfg.Port) != a.Port || cfg.Database != a.Database || len(cfg.Fallbacks) != 0:
		return nil, errors.New("the settings of Postgres in the environment lead to another server or database than the address of the coordinator")
	case a.local() && cfg.RequireAuth != "scram-sha-256":
		return nil, errors.New("the connection to Postgres on this machine would give the password to a server that does not prove to know it")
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
