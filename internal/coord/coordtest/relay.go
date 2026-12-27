package coordtest

import (
	"net"
	"sync"
	"sync/atomic"
	"testing"
)

// Relay passes connections on until it goes silent. Then the ones that it has
// stay open and nothing goes through them, as when a machine on the way forgets
// them. New ones work.
type Relay struct {
	net.Listener
	mu          sync.Mutex
	silent      []*atomic.Bool
	connections int
}

// NewRelay starts one that leads to an address, until the test ends.
func NewRelay(t *testing.T, to string) *Relay {
	t.Helper()
	l, err := net.Listen("tcp", "127.0.0.1:0")
	if err != nil {
		t.Fatal(err)
	}
	r := &Relay{Listener: l}
	t.Cleanup(func() { l.Close() })
	go func() {
		for {
			in, err := l.Accept()
			if err != nil {
				return
			}
			out, err := net.Dial("tcp", to)
			if err != nil {
				in.Close()
				return
			}
			t.Cleanup(func() { in.Close(); out.Close() })
			quiet := new(atomic.Bool)
			r.mu.Lock()
			r.silent = append(r.silent, quiet)
			r.connections++
			r.mu.Unlock()
			pass := func(to, from net.Conn) {
				buffer := make([]byte, 32<<10)
				for {
					n, err := from.Read(buffer)
					if err != nil {
						to.Close()
						return
					}
					if !quiet.Load() {
						to.Write(buffer[:n])
					}
				}
			}
			go pass(out, in)
			go pass(in, out)
		}
	}()
	return r
}

// GoSilent silences the connections that there are, and says how many there
// were so far.
func (r *Relay) GoSilent() (had int) {
	r.mu.Lock()
	defer r.mu.Unlock()
	for _, q := range r.silent {
		q.Store(true)
	}
	return r.connections
}
