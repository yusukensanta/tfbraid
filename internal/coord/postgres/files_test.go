package postgres

import (
	"encoding/binary"
	"io"
	"net"
	"os"
	"path/filepath"
	"reflect"
	"runtime"
	"strings"
	"testing"
	"time"

	"github.com/yusukensanta/tfbraid/internal/errtext"
)

// plain takes the variables of Postgres out of the environment, and gives the
// test a home directory of its own.
func plain(t *testing.T) (home string) {
	t.Helper()
	for _, name := range []string{"PGHOST", "PGPORT", "PGDATABASE", "PGUSER", "PGPASSWORD", "PGPASSFILE", "PGSERVICE", "PGSERVICEFILE",
		"PGSSLMODE", "PGSSLROOTCERT", "PGSSLCERT", "PGSSLKEY", "PGREQUIREAUTH", "PGOPTIONS"} {
		t.Setenv(name, "")
		os.Unsetenv(name)
	}
	home = t.TempDir()
	t.Setenv("HOME", home)
	t.Setenv("USERPROFILE", home)
	t.Setenv("APPDATA", filepath.Join(home, "AppData"))
	return home
}

// The files that a connection reads are found as the driver finds them, also
// by a path that is not whole, and the driver is told which they are: what
// is compared with the repository is what is read.
func TestTheFilesOfAConnection(t *testing.T) {
	if runtime.GOOS == "windows" {
		t.Skip("the places of Windows have a test of their own")
	}
	home := plain(t)
	files := func() []string {
		t.Helper()
		got, err := Files()
		if err != nil {
			t.Fatal(err)
		}
		return got
	}
	write := func(name, content string) string {
		t.Helper()
		must(t, os.MkdirAll(filepath.Dir(name), 0o700))
		must(t, os.WriteFile(name, []byte(content), 0o600))
		return name
	}
	at, err := Parse("db.example.com/tfbraid/prod")
	must(t, err)

	// Nothing is there: the two files that may come, and no file for TLS.
	if got, want := files(), []string{home + "/.pgpass", home + "/.pg_service.conf"}; !reflect.DeepEqual(got, want) {
		t.Errorf("got %v, want %v", got, want)
	}
	// A certificate of the client counts with its key only.
	root := write(home+"/.postgresql/root.crt", "")
	cert := write(home+"/.postgresql/postgresql.crt", "")
	if got, want := files(), []string{home + "/.pgpass", home + "/.pg_service.conf", root}; !reflect.DeepEqual(got, want) {
		t.Errorf("got %v, want %v", got, want)
	}
	key := write(home+"/.postgresql/postgresql.key", "")
	if got, want := files(), []string{home + "/.pgpass", home + "/.pg_service.conf", root, cert, key}; !reflect.DeepEqual(got, want) {
		t.Errorf("got %v, want %v", got, want)
	}
	must(t, os.RemoveAll(home+"/.postgresql"))

	// A path that is not whole is in the directory of the process, for the
	// driver and for the list.
	dir := t.TempDir()
	t.Chdir(dir)
	dir, err = os.Getwd()
	must(t, err)
	write(dir+"/pgpass", "db.example.com:5432:tfbraid:apply:from-the-directory\n")
	write(home+"/.pgpass", "db.example.com:5432:tfbraid:apply:from-home\n")
	t.Setenv("PGUSER", "apply")
	t.Setenv("PGPASSFILE", "pgpass")
	t.Setenv("PGSERVICEFILE", "sub/../services")
	t.Setenv("PGSSLROOTCERT", "./root.crt")
	if got, want := files(), []string{dir + "/pgpass", dir + "/services", dir + "/root.crt"}; !reflect.DeepEqual(got, want) {
		t.Errorf("got %v, want %v", got, want)
	}
	if _, err := at.config(false); err == nil || !strings.Contains(err.Error(), "root.crt") || strings.Contains(errtext.Public(err), "root.crt") {
		t.Errorf("a root that is not there: %v", err)
	}
	os.Unsetenv("PGSSLROOTCERT")
	cfg, err := at.config(false)
	if err != nil || cfg.Password != "from-the-directory" {
		t.Fatalf("the password of the file in the directory: %v", err)
	}
	// The roots of the system, by their word, are no file.
	t.Setenv("PGSSLROOTCERT", "system")
	if got, want := files(), []string{dir + "/pgpass", dir + "/services"}; !reflect.DeepEqual(got, want) {
		t.Errorf("got %v, want %v", got, want)
	}
	if cfg, err := at.config(false); err != nil || cfg.TLSConfig == nil || cfg.TLSConfig.InsecureSkipVerify || cfg.TLSConfig.ServerName != "db.example.com" {
		t.Errorf("with the roots of the system: %v", err)
	}
	os.Unsetenv("PGSSLROOTCERT")

	// A file with passwords that others can read is refused, as libpq
	// leaves it out.
	for _, mode := range []os.FileMode{0o640, 0o604, 0o660, 0o620} {
		must(t, os.Chmod(dir+"/pgpass", mode))
		_, err1 := Files()
		_, err2 := at.config(false)
		for _, err := range []error{err1, err2} {
			if err == nil || !strings.Contains(errtext.Public(err), "give it the mode 600") {
				t.Errorf("mode %o: %v", mode, err)
			}
		}
	}
	must(t, os.Chmod(dir+"/pgpass", 0o600))

	// A service gives the role and its password, and no file.
	t.Setenv("PGSERVICE", "prod")
	os.Unsetenv("PGUSER")
	os.Unsetenv("PGPASSFILE")
	write(dir+"/services", "[other]\npassfile=pgpass\n[prod]\nuser=by_service\npassword=of-the-service\nhost=elsewhere.example.com\nsslmode=disable\n")
	cfg, err = at.config(false)
	if err != nil || cfg.User != "by_service" || cfg.Password != "of-the-service" || cfg.Host != "db.example.com" || cfg.TLSConfig == nil {
		t.Fatalf("%v", err)
	}
	for _, line := range []string{"passfile=pgpass", "passfile = " + dir + "/pgpass", "sslrootcert=root.crt", "sslcert=c", "sslkey=k", "SSLKEY=k", "servicefile=other", "service=other", "sslcrl=x"} {
		write(dir+"/services", "[prod]\nuser=apply\n"+line+"\n")
		_, err1 := Files()
		_, err2 := at.config(false)
		for _, err := range []error{err1, err2} {
			if err == nil || !strings.Contains(errtext.Public(err), "takes the role and its password from a service and no file") {
				t.Errorf("%s: %v", line, err)
			}
		}
	}
	// With the default file of the home directory, too.
	os.Unsetenv("PGSERVICEFILE")
	write(home+"/.pg_service.conf", "[prod]\nuser=apply\npassfile="+dir+"/pgpass\n")
	if _, err := at.config(false); err == nil {
		t.Error("a service of the home directory named a file")
	}
	// A service that is not there is the driver's to say.
	write(home+"/.pg_service.conf", "[other]\nuser=apply\n")
	if _, err := Files(); err != nil {
		t.Error(err)
	}
	if _, err := at.config(false); err == nil || !strings.Contains(errtext.Public(err), "PGSERVICE") {
		t.Errorf("%v", err)
	}
}

// On Windows the files are under %APPDATA%\postgresql, and the file with
// services can be in the home directory instead.
func TestTheFilesOfAConnectionOnWindows(t *testing.T) {
	if runtime.GOOS != "windows" {
		t.Skip("for Windows")
	}
	home := plain(t)
	dir := filepath.Join(home, "AppData", "postgresql")
	got, err := Files()
	want := []string{filepath.Join(dir, "pgpass.conf"), filepath.Join(dir, ".pg_service.conf"), filepath.Join(home, ".pg_service.conf")}
	if err != nil || !reflect.DeepEqual(got, want) {
		t.Errorf("got %v, %v; want %v", got, err, want)
	}
	must(t, os.WriteFile(filepath.Join(home, ".pg_service.conf"), nil, 0o600))
	got, err = Files()
	want = []string{filepath.Join(dir, "pgpass.conf"), filepath.Join(home, ".pg_service.conf"), filepath.Join(dir, ".pg_service.conf")}
	if err != nil || !reflect.DeepEqual(got, want) {
		t.Errorf("got %v, %v; want %v", got, err, want)
	}
}

// Without TLS nothing says who listens. A server on this machine that asks
// for the password itself, or for its MD5 hash, gets neither: the role proves
// itself with SCRAM or not at all, whatever the environment asks for.
func TestNoPasswordForAServerThatAsksForIt(t *testing.T) {
	plain(t)
	t.Setenv("PGUSER", "apply")
	t.Setenv("PGPASSWORD", "HIDDEN-password")
	for name, request := range map[string][]byte{
		"the password itself": {'R', 0, 0, 0, 8, 0, 0, 0, 3},
		"its MD5 hash":        {'R', 0, 0, 0, 12, 0, 0, 0, 5, 1, 2, 3, 4},
		"nothing":             {'R', 0, 0, 0, 8, 0, 0, 0, 0},
	} {
		for _, asked := range []string{"", "password", "md5", "none", "!scram-sha-256"} {
			t.Setenv("PGREQUIREAUTH", asked)
			l, err := net.Listen("tcp", "127.0.0.1:0")
			must(t, err)
			answered := make(chan []byte, 1)
			go func() {
				defer close(answered)
				conn, err := l.Accept()
				if err != nil {
					return
				}
				defer conn.Close()
				conn.SetDeadline(time.Now().Add(5 * time.Second))
				// The startup message: its length, and the rest.
				var size [4]byte
				if _, err := io.ReadFull(conn, size[:]); err != nil {
					return
				}
				if _, err := io.CopyN(io.Discard, conn, int64(binary.BigEndian.Uint32(size[:]))-4); err != nil {
					return
				}
				conn.Write(request)
				got, _ := io.ReadAll(conn) // what the client sends before it gives up
				answered <- got
			}()
			at, err := Parse(l.Addr().String() + "/tfbraid/prod")
			must(t, err)
			c, err := Open(ctx, at)
			if err == nil {
				c.Close()
				t.Errorf("%s, PGREQUIREAUTH=%q: opened", name, asked)
			} else if strings.Contains(err.Error(), "HIDDEN") {
				t.Errorf("%s: the error has the password: %v", name, err)
			}
			l.Close()
			if got := <-answered; strings.Contains(string(got), "HIDDEN") || strings.Contains(string(got), "md5") || len(got) > 5 && got[0] == 'p' {
				t.Errorf("%s, PGREQUIREAUTH=%q: the client answered %q", name, asked, got)
			}
		}
	}
}
