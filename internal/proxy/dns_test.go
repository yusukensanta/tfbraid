package proxy

import (
	"context"
	"errors"
	"fmt"
	"net"
	"net/netip"
	"os"
	"sync/atomic"
	"testing"
)

// lookups counts the questions that the resolver of the system was about to
// send. No test may ask it: nothing leaves the test, DNS included.
var lookups atomic.Int32

func TestMain(m *testing.M) {
	net.DefaultResolver = &net.Resolver{PreferGo: true, Dial: func(context.Context, string, string) (net.Conn, error) {
		lookups.Add(1)
		return nil, errors.New("a test asks the resolver of the system")
	}}
	code := m.Run()
	if n := lookups.Load(); n > 0 {
		fmt.Fprintf(os.Stderr, "FAIL: the tests asked the resolver of the system %d times\n", n)
		code = 1
	}
	os.Exit(code)
}

// outside is a Resolve for the tests: every name is somewhere else.
func outside(context.Context, string) ([]netip.Addr, error) {
	return []netip.Addr{netip.MustParseAddr("192.0.2.1")}, nil
}
