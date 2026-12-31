// Command tunnel is a proxy for spikes/assumptions/backends.sh that leads to
// one server on this machine and nowhere else.
//
//	tunnel account1.blob.core.windows.net:443 127.0.0.1:10000
//
// The azurerm backend of Terraform and OpenTofu has no setting that we know for
// the address of the blob service: it asks
// https://<account>.blob.core.windows.net. With this program
// as HTTPS_PROXY, the engine asks for a connection to that name and gets one to
// the emulator, which must show a certificate for the name. A request for any
// other name is refused, so an engine behind it cannot reach Azure or anything
// else.
//
// It prints the address that it listens at, on one line, and runs until it is
// stopped.
package main

import (
	"bufio"
	"fmt"
	"io"
	"net"
	"net/http"
	"os"
	"time"
)

func main() {
	if len(os.Args) != 3 {
		fmt.Fprintln(os.Stderr, "usage: tunnel <name:port that is asked for> <address:port on this machine>")
		os.Exit(2)
	}
	l, err := listen(os.Args[1], os.Args[2])
	if err != nil {
		fmt.Fprintln(os.Stderr, "tunnel:", err)
		os.Exit(2)
	}
	fmt.Println(l.Addr())
	select {}
}

// listen starts a proxy on a free port of loopback. It answers CONNECT for
// name, with a connection to target, and refuses everything else.
func listen(name, target string) (net.Listener, error) {
	host, _, err := net.SplitHostPort(target)
	if err != nil {
		return nil, err
	}
	if ip := net.ParseIP(host); ip == nil || !ip.IsLoopback() {
		return nil, fmt.Errorf("%s is no address of this machine: write it as 127.0.0.1:<port>", target)
	}
	l, err := net.Listen("tcp", "127.0.0.1:0")
	if err != nil {
		return nil, err
	}
	go func() {
		for {
			c, err := l.Accept()
			if err != nil {
				return
			}
			go serve(c, name, target)
		}
	}()
	return l, nil
}

func serve(c net.Conn, name, target string) {
	defer c.Close()
	c.SetReadDeadline(time.Now().Add(time.Minute))
	in := bufio.NewReader(c)
	r, err := http.ReadRequest(in)
	if err != nil {
		return
	}
	c.SetReadDeadline(time.Time{})
	if r.Method != http.MethodConnect || r.Host != name {
		fmt.Fprintf(os.Stderr, "tunnel: refused %s %s\n", r.Method, r.Host)
		io.WriteString(c, "HTTP/1.1 403 Forbidden\r\nContent-Length: 0\r\nConnection: close\r\n\r\n")
		return
	}
	up, err := net.Dial("tcp", target)
	if err != nil {
		io.WriteString(c, "HTTP/1.1 502 Bad Gateway\r\nContent-Length: 0\r\nConnection: close\r\n\r\n")
		return
	}
	defer up.Close()
	io.WriteString(c, "HTTP/1.1 200 Connection Established\r\n\r\n")
	done := make(chan struct{}, 2)
	// What the client sent behind the request is in the reader already.
	go func() { io.Copy(up, in); done <- struct{}{} }()
	go func() { io.Copy(c, up); done <- struct{}{} }()
	<-done
}
