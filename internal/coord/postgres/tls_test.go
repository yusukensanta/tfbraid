package postgres

import (
	"crypto/ecdsa"
	"crypto/elliptic"
	"crypto/rand"
	"crypto/x509"
	"crypto/x509/pkix"
	"encoding/pem"
	"math/big"
	"os"
	"path/filepath"
	"strings"
	"testing"
	"time"

	"github.com/yusukensanta/tfbraid/internal/errtext"
)

// TestTLS connects to a server by its name, which TFBRAID_POSTGRES_TEST_TLS
// gives as name:port/database. The server has a certificate for that name,
// and PGSSLROOTCERT, or the roots of the system, vouch for it.
//
// The connection is encrypted without being asked to. With other roots it
// fails, and so it does with a server that offers no TLS: nothing falls back
// to a connection that is not encrypted or not checked.
func TestTLS(t *testing.T) {
	where := os.Getenv("TFBRAID_POSTGRES_TEST_TLS")
	if where == "" {
		t.Skip("TFBRAID_POSTGRES_TEST_TLS is not set")
	}
	at := place(t, where)
	if at.local() {
		t.Fatal("TFBRAID_POSTGRES_TEST_TLS has an address of loopback, which is reached without TLS: give the name of the server")
	}
	// The variable that weakens libpq changes nothing.
	t.Setenv("PGSSLMODE", "disable")
	c := opened(t, at)
	var encrypted bool
	var version string
	must(t, c.(*store).db.QueryRow("SELECT ssl, version FROM pg_stat_ssl WHERE pid = pg_backend_pid()").Scan(&encrypted, &version))
	if !encrypted || !strings.HasPrefix(version, "TLSv1.") || version < "TLSv1.2" {
		t.Errorf("encrypted: %v, with %q", encrypted, version)
	}

	// Somebody else's root: a certificate that this test makes.
	key, err := ecdsa.GenerateKey(elliptic.P256(), rand.Reader)
	must(t, err)
	template := &x509.Certificate{
		SerialNumber: big.NewInt(1), Subject: pkix.Name{CommonName: "another root"}, NotBefore: time.Now().Add(-time.Hour), NotAfter: time.Now().Add(time.Hour),
		IsCA: true, KeyUsage: x509.KeyUsageCertSign, BasicConstraintsValid: true,
	}
	der, err := x509.CreateCertificate(rand.Reader, template, template, &key.PublicKey, key)
	must(t, err)
	other := filepath.Join(t.TempDir(), "HIDDEN-root.crt")
	must(t, os.WriteFile(other, pem.EncodeToMemory(&pem.Block{Type: "CERTIFICATE", Bytes: der}), 0o600))
	trusted := os.Getenv("PGSSLROOTCERT")
	t.Setenv("PGSSLROOTCERT", other)
	for _, mode := range []string{"disable", "allow", "prefer", "require", ""} {
		t.Setenv("PGSSLMODE", mode)
		if c, err := Open(ctx, at); err == nil {
			c.Close()
			t.Errorf("PGSSLMODE=%s: opened a server whose certificate nobody vouches for", mode)
		} else if public := errtext.Public(err); !strings.Contains(err.Error(), "certificate") || !strings.Contains(public, "the connection failed") || strings.Contains(public, "HIDDEN") || strings.Contains(public, at.Host) {
			t.Errorf("PGSSLMODE=%s: %v\n%s", mode, err, public)
		}
	}
	t.Setenv("PGSSLROOTCERT", trusted)

	// The same server under a name that its certificate does not have.
	if plain := os.Getenv("TFBRAID_POSTGRES_TEST_TLS_OTHER_NAME"); plain != "" {
		wrong, err := Parse(plain + "/" + at.Schema)
		must(t, err)
		if c, err := Open(ctx, wrong); err == nil {
			c.Close()
			t.Error("opened a server by a name that its certificate does not have")
		} else if !strings.Contains(err.Error(), "certificate") {
			t.Errorf("%v", err)
		}
	}
}

// A server that offers no TLS is not reached by its name.
func TestNoTLSNoConnection(t *testing.T) {
	where := os.Getenv("TFBRAID_POSTGRES_TEST_NO_TLS")
	if where == "" {
		t.Skip("TFBRAID_POSTGRES_TEST_NO_TLS is not set: name:port/database of a server without TLS")
	}
	at, err := Parse(where + "/t_none")
	must(t, err)
	if at.local() {
		t.Fatal("TFBRAID_POSTGRES_TEST_NO_TLS has an address of loopback: give a name")
	}
	for _, mode := range []string{"disable", "prefer", ""} {
		t.Setenv("PGSSLMODE", mode)
		if c, err := Open(ctx, at); err == nil {
			c.Close()
			t.Errorf("PGSSLMODE=%s: opened without TLS", mode)
		} else if !strings.Contains(err.Error(), "server refused TLS connection") {
			t.Errorf("PGSSLMODE=%s: %v", mode, err)
		}
	}
}
