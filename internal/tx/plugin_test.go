//go:build unix

package tx

import (
	"encoding/binary"
	"encoding/json"
	"errors"
	"fmt"
	"io"
	"net"
	"net/http"
	"os"
	"os/signal"
	"path/filepath"
	"runtime"
	"strings"
	"sync"
	"sync/atomic"
	"syscall"
	"testing"
	"time"
)

// This file is a provider for the tests: a plugin that an engine starts as a
// process of its own, which can be killed. The built-in resource that the
// other tests use has no process. The registry of providers is not asked:
// the engine finds the plugin in a directory (a filesystem mirror).
//
// The plugin is this test binary, started again with pluginEnv set. It
// speaks protocol 5 of the engines, which is gRPC, as far as the engines
// need it for one type:
//
//	resource "stub_object" "x" { name = "..." }
//
// A creation makes a file in the directory "objects", which stands for the
// real object, and its ID is the name of that file. An update changes the
// name in place, and a delete removes the file. How a change goes is up to
// files with the name of the resource, the new one for an update, in the
// directory "how":
//
//	<name>.fails    nothing is done, and the provider says so with an error
//	<name>.killed   it is done, and then the process of the plugin is killed,
//	                once
//	<name>.waits    it is done, and the answer waits until that file is gone,
//	                or until the engine takes the request back
//	<name>.stops    it is done, and the answer waits until the engine tells the
//	                provider to stop: it is then an error like any other, as of
//	                a provider that gives up a request which it has sent
//
// The answer to a delete does not wait.
//
// The provider takes one setting, region. With a file "settings.needed" in
// that directory it refuses to work without it. What it reads is up to files
// with the name of the region:
//
//	<region>.empty  it finds no object that was not made in that region
//	<region>.other  it finds another object of the same name, whose ID ends
//	                in "-other"
//	<region>.own    it does not find an object by such an ID
//	<region>.named  the object that it finds has the name "somebody"
//
// With a file "ids.names" there the ID of a new object is its name with "-1"
// behind it, so that one name has one ID.
const pluginEnv = "TFBRAID_TEST_PLUGIN"

const pluginTF = `terraform {
  required_providers {
    stub = { source = "example.invalid/test/stub" }
  }
}
`

// plugin is the directory in which the plugin of a test keeps its objects.
type plugin struct {
	t   *testing.T
	dir string
}

// newPlugin makes the plugin known to every engine that the test starts.
func newPlugin(t *testing.T) plugin {
	t.Helper()
	dir := t.TempDir()
	for _, d := range []string{filepath.Join(dir, "objects"), filepath.Join(dir, "how")} {
		if err := os.MkdirAll(d, 0o700); err != nil {
			t.Fatal(err)
		}
	}
	rc := "provider_installation {\n  filesystem_mirror {\n    path = \"" + dir + "/mirror\"\n  }\n}\n"
	if err := os.WriteFile(filepath.Join(dir, "rc"), []byte(rc), 0o600); err != nil {
		t.Fatal(err)
	}
	p := plugin{t, dir}
	p.install("example.invalid/test", "1.0.0")
	t.Setenv("TF_CLI_CONFIG_FILE", filepath.Join(dir, "rc"))
	t.Setenv("TF_DISABLE_PLUGIN_TLS", "1")
	// Each test has a plugin of its own under the same name, which a cache that
	// the tests share would mix up.
	t.Setenv("TF_PLUGIN_CACHE_DIR", "")
	return p
}

// install puts a version of the plugin where the engines find it, under
// "<host>/<namespace>/stub". All versions do the same.
func (p plugin) install(source, version string) {
	p.t.Helper()
	at := filepath.Join(p.dir, "mirror", filepath.FromSlash(source), "stub", version, runtime.GOOS+"_"+runtime.GOARCH)
	if err := os.MkdirAll(at, 0o700); err != nil {
		p.t.Fatal(err)
	}
	self, err := filepath.Abs(os.Args[0])
	if err != nil {
		p.t.Fatal(err)
	}
	script := "#!/bin/sh\n" + pluginEnv + "='" + p.dir + "' exec '" + self + "'\n"
	if err := os.WriteFile(filepath.Join(at, "terraform-provider-stub_v"+version), []byte(script), 0o700); err != nil {
		p.t.Fatal(err)
	}
}

// will makes the changes of the object end in one of the ways above,
// and wont takes that back.
func (p plugin) will(name, how string) {
	p.t.Helper()
	if err := os.WriteFile(filepath.Join(p.dir, "how", name+"."+how), nil, 0o600); err != nil {
		p.t.Fatal(err)
	}
}

func (p plugin) wont(name, how string) { os.Remove(filepath.Join(p.dir, "how", name+"."+how)) }

// objects returns the IDs of the real objects that were made with the name.
func (p plugin) objects(name string) (ids []string) {
	p.t.Helper()
	entries, err := os.ReadDir(filepath.Join(p.dir, "objects"))
	if err != nil {
		p.t.Fatal(err)
	}
	for _, e := range entries {
		if strings.HasPrefix(e.Name(), name+"-") {
			ids = append(ids, e.Name())
		}
	}
	return ids
}

// servePlugin is the process of the plugin.
func servePlugin(dir string) {
	sockets, err := os.MkdirTemp("", "stub") // the path of a socket is short
	if err != nil {
		panic(err)
	}
	socket := filepath.Join(sockets, "s")
	listener, err := net.Listen("unix", socket)
	if err != nil {
		panic(err)
	}
	// As plugins made with go-plugin do: the engine is who stops them.
	signal.Ignore(os.Interrupt)
	server := &http.Server{Protocols: new(http.Protocols)}
	server.Protocols.SetUnencryptedHTTP2(true)
	server.Handler = http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		w.Header().Set("Content-Type", "application/grpc")
		w.Header().Set("Trailer", "Grpc-Status, Grpc-Message")
		_, method, ok := strings.Cut(strings.TrimPrefix(r.URL.Path, "/"), "/")
		if method == "Shutdown" {
			os.RemoveAll(sockets)
			os.Exit(0)
		}
		if !ok || !strings.HasPrefix(r.URL.Path, "/tfplugin5.Provider/") {
			w.Header().Set("Grpc-Status", "12") // not implemented: the streams of go-plugin
			return
		}
		frame, err := io.ReadAll(r.Body)
		if err != nil || len(frame) < 5 {
			w.Header().Set("Grpc-Status", "13")
			return
		}
		answer := pluginAnswer(dir, method, fields(frame[5:]), r.Context().Done())
		w.Write(append(binary.BigEndian.AppendUint32([]byte{0}, uint32(len(answer))), answer...))
		w.Header().Set("Grpc-Status", "0")
	})
	fmt.Printf("1|5|unix|%s|grpc|\n", socket)
	panic(server.Serve(listener))
}

// pluginStopped is closed when the engine tells the plugin to stop.
var (
	pluginStopped = make(chan struct{})
	stopPlugin    = sync.OnceFunc(func() { close(pluginStopped) })
)

// pluginRegion is the region that the engine gave this process.
var pluginRegion atomic.Value

// pluginAnswer answers one request with the message of its answer.
func pluginAnswer(dir, method string, request map[int][]byte, cancelled <-chan struct{}) []byte {
	const typ = `"string"`
	str := func(name string, flag int) []byte { // an attribute; the flag is required (4), optional (5), or computed (6)
		return field(2, field(1, []byte(name)), field(2, []byte(typ)), []byte{byte(flag << 3), 1})
	}
	failed := func(at int, summary string) []byte { return field(at, []byte{1 << 3, 1}, field(2, []byte(summary))) }
	value := func(n int) []byte { return fields(request[n])[1] } // a DynamicValue as msgpack
	switch method {
	case "Stop":
		stopPlugin()
	case "GetSchema":
		object := field(2, field(1, []byte("stub_object")), field(2, field(2, str("id", 6), str("name", 4))))
		return append(field(1, field(2, str("region", 5))), object...)
	case "Configure":
		region, _ := objectOf(fields(request[2])[1])
		if _, err := os.Stat(filepath.Join(dir, "how", "settings.needed")); err == nil && region == "" {
			return failed(1, "the provider needs a region")
		}
		pluginRegion.Store(region)
		if os.Getenv("ONLY_THE_JOB") != "" { // TestIsolateCoversTheEarlierConfigurations
			os.WriteFile(filepath.Join(dir, "beside"), nil, 0o600)
		}
	case "PrepareProviderConfig":
		return field(1, request[1])
	case "UpgradeResourceState":
		var state struct{ ID, Name string }
		if err := json.Unmarshal(fields(request[3])[1], &state); err != nil {
			return failed(2, err.Error())
		}
		return field(1, field(1, object(&state.ID, state.Name)))
	case "ReadResource":
		id, name := objectOf(value(2))
		region, _ := pluginRegion.Load().(string)
		made, err := os.ReadFile(filepath.Join(dir, "objects", strings.TrimSuffix(id, "-other")))
		_, empty := os.Stat(filepath.Join(dir, "how", region+".empty"))
		_, own := os.Stat(filepath.Join(dir, "how", region+".own"))
		if errors.Is(err, os.ErrNotExist) || own == nil && strings.HasSuffix(id, "-other") || empty == nil && string(made) != region {
			return field(1, field(1, []byte{0xc0}))
		}
		if _, err := os.Stat(filepath.Join(dir, "how", region+".other")); err == nil && !strings.HasSuffix(id, "-other") {
			id += "-other"
			return field(1, field(1, object(&id, name)))
		}
		if _, err := os.Stat(filepath.Join(dir, "how", region+".named")); err == nil {
			return field(1, field(1, object(&id, "somebody")))
		}
		return field(1, request[2])
	case "ImportResourceState":
		// By its name, in the region of the provider. Reading an object that is
		// not there finds none, and the engine says so.
		name, id := string(request[2]), string(request[2])+"-gone"
		found, _ := filepath.Glob(filepath.Join(dir, "objects", name+"-*"))
		region, _ := pluginRegion.Load().(string)
		for _, file := range found {
			if made, _ := os.ReadFile(file); string(made) == region {
				id = filepath.Base(file)
			}
		}
		return field(1, field(1, []byte("stub_object")), field(2, field(1, object(&id, name))))
	case "PlanResourceChange":
		prior, next := value(2), value(3)
		if next[0] == 0xc0 { // a destroy
			return field(1, request[3])
		}
		_, name := objectOf(next)
		if prior[0] == 0xc0 {
			return field(1, field(1, object(nil, name))) // the ID is not known yet
		}
		return field(1, request[3])
	case "ApplyResourceChange":
		id, name := objectOf(value(2)) // from before, for an update or a delete
		destroy, create := value(3)[0] == 0xc0, value(2)[0] == 0xc0
		if !destroy {
			_, name = objectOf(value(3))
		}
		how := func(what string) string { return filepath.Join(dir, "how", name+"."+what) }
		if _, err := os.Stat(how("fails")); err == nil {
			return append(field(1, request[2]), failed(3, "the provider says no")...)
		}
		var err error
		switch {
		case destroy:
			err = os.Remove(filepath.Join(dir, "objects", strings.TrimSuffix(id, "-other")))
		case create:
			id = fmt.Sprintf("%s-%d", name, time.Now().UnixNano())
			if _, err := os.Stat(filepath.Join(dir, "how", "ids.names")); err == nil {
				id = name + "-1"
			}
			region, _ := pluginRegion.Load().(string)
			err = os.WriteFile(filepath.Join(dir, "objects", id), []byte(region), 0o600)
		}
		if err != nil {
			return failed(3, err.Error())
		}
		if os.Remove(how("killed")) == nil {
			syscall.Kill(os.Getpid(), syscall.SIGKILL)
			select {}
		}
		for {
			_, waits := os.Stat(how("waits"))
			_, stops := os.Stat(how("stops"))
			if waits != nil && stops != nil || destroy {
				if destroy {
					return field(1, request[3])
				}
				return field(1, field(1, object(&id, name)))
			}
			select {
			case <-pluginStopped:
				if stops == nil {
					return failed(3, "sending the request: context canceled")
				}
				time.Sleep(20 * time.Millisecond)
			case <-cancelled:
				return failed(3, "the request was taken back")
			case <-time.After(20 * time.Millisecond):
			}
		}
	}
	return nil // no diagnostics
}

// field is a field of a message that holds the parts, one after the other.
func field(number int, parts ...[]byte) []byte {
	var content []byte
	for _, p := range parts {
		content = append(content, p...)
	}
	return append(binary.AppendUvarint([]byte{byte(number<<3 | 2)}, uint64(len(content))), content...)
}

// fields returns the fields of a message that have a length, by number.
func fields(message []byte) map[int][]byte {
	out := map[int][]byte{}
	for len(message) > 0 {
		tag, n := binary.Uvarint(message)
		size, m := binary.Uvarint(message[n:])
		message = message[n+m:]
		if tag&7 == 2 {
			out[int(tag>>3)] = message[:size]
			message = message[size:]
		}
	}
	return out
}

// object is an object of the type as the engines write a value (msgpack);
// without an ID, the ID is not known.
func object(id *string, name string) []byte {
	text := func(s string) []byte { return append([]byte{0xd9, byte(len(s))}, s...) }
	out := append([]byte{0x82}, text("id")...)
	if id == nil {
		out = append(out, 0xd4, 0, 0)
	} else {
		out = append(out, text(*id)...)
	}
	return append(append(out, text("name")...), text(name)...)
}

// objectOf reads such a value. An ID that is null or not known is empty.
func objectOf(value []byte) (id, name string) {
	got, key := [2]string{}, 0
	for rest := value[1:]; len(rest) > 0; key++ {
		text := ""
		switch b := rest[0]; {
		case b>>5 == 0b101: // a short string
			text, rest = string(rest[1:1+b&31]), rest[1+b&31:]
		case b == 0xd9:
			text, rest = string(rest[2:2+int(rest[1])]), rest[2+int(rest[1]):]
		case b == 0xd4:
			rest = rest[3:]
		default: // null
			rest = rest[1:]
		}
		if key%2 == 1 {
			got[key/2] = text
		}
	}
	return got[0], got[1] // the engines sort the attributes
}
