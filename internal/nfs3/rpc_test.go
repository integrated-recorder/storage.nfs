package nfs3

import (
	"bytes"
	"context"
	"encoding/binary"
	"errors"
	"io"
	"net"
	"net/netip"
	"os"
	"strings"
	"syscall"
	"testing"
	"time"
)

// A second NFS client (e.g. v4 during adoption) can occupy a contiguous
// block of reserved ports. Exercise real TCP and the end-of-range wrap.
func TestReservedPortUnderContention(t *testing.T) {
	listener, err := net.Listen("tcp4", "127.0.0.1:0")
	if err != nil {
		t.Fatal(err)
	}
	defer listener.Close()
	for port := 1004; port < 1020; port++ {
		l, err := net.ListenTCP("tcp4", &net.TCPAddr{IP: net.IPv4(127, 0, 0, 1), Port: port})
		if errors.Is(err, syscall.EADDRINUSE) {
			continue
		}
		if (errors.Is(err, syscall.EPERM) || errors.Is(err, syscall.EACCES)) && os.Getenv("IR_NFS_LAB_ROOT") == "" {
			t.Skip("requires a namespace that allows unprivileged reserved ports")
		}
		if err != nil {
			t.Fatal(err)
		}
		defer l.Close()
	}
	r := newRPC(netip.MustParseAddr("127.0.0.1"), uint16(listener.Addr().(*net.TCPAddr).Port))
	r.xid.Store(1004 - 700)
	ctx, cancel := context.WithTimeout(t.Context(), 3*time.Second)
	defer cancel()
	conn, err := r.dial(ctx)
	if err != nil {
		t.Fatal(err)
	}
	defer conn.Close()
	if port := conn.LocalAddr().(*net.TCPAddr).Port; port < 700 || port >= 1004 {
		t.Fatalf("failed to use an available reserved port, got %d", port)
	}
}

func TestOnlyPrivateEndpointsAndExactPaths(t *testing.T) {
	for _, host := range []string{"192.168.1.3", "nas.lan", "127.0.0.1", "100.70.60.5", "172.19.0.3"} {
		if !ValidServer(host) {
			t.Errorf("rejected %q", host)
		}
	}
	for _, host := range []string{"", "8.8.8.8", "169.254.169.254", "0.0.0.0", "nfs://nas", "host:111", "x@y", "../x", "localhost.", "[::1]", "010.1.2.3", "metadata host"} {
		if ValidServer(host) {
			t.Errorf("accepted %q", host)
		}
	}
	if !ValidPath("/", true) || !ValidPath("/한글/기록", true) || !ValidPath("sub/dir", false) || !ValidPath("", false) {
		t.Fatal("invalid path handling")
	}
	for _, s := range []string{"/../rec", "/rec//foo", "/rec/", "/a/./b", "/a/..", "/tmp/\n", "/foo\\bar", "/" + strings.Repeat("a", 256)} {
		if ValidPath(s, true) || ValidPath(s[1:], false) {
			t.Errorf("accepted %q", s)
		}
	}
}

func TestGroupLimitAndStableRoot(t *testing.T) {
	g := auxiliaryGroups(10001, []int{10001, 500, 600, 700, 800, 900, 1000, 1100, 1200, 1300, 1400, 1500, 1600, 1700, 1800, 1900, 2000, 2100})
	if len(g) != 16 || g[0] != 500 || g[15] != 2000 {
		t.Fatal("invalid AUTH_SYS groups")
	}
	makeClient := func(ip string) *Client {
		return &Client{rpc: newRPC(netip.MustParseAddr(ip), 2049), Root: "root", rootFS: 1, rootID: 2}
	}
	a, b := makeClient("127.0.0.1"), makeClient("127.0.0.1")
	if !a.SameRoot(b) || a.SameRoot(makeClient("127.0.0.2")) {
		t.Fatal("server rebind")
	}
	b.Root = "replacement"
	if a.SameRoot(b) {
		t.Fatal("handle rebind")
	}
	b.Root = a.Root
	b.rootID++
	if a.SameRoot(b) {
		t.Fatal("file identity rebind")
	}
}
func TestXDRFramingAndRejection(t *testing.T) {
	r := []byte{0, 0, 0, 2, 1, 2, 128, 0, 0, 2, 3, 4}
	got, err := readRecord(bytes.NewReader(r))
	if err != nil || !bytes.Equal(got, []byte{1, 2, 3, 4}) {
		t.Fatal("invalid fragments")
	}
	for _, b := range [][]byte{r[:10], {0xff, 0xff, 0xff, 0xff}, make([]byte, 4*128)} {
		if _, err = readRecord(bytes.NewReader(b)); err == nil {
			t.Fatal("accepted bad frame")
		}
	}
	for _, b := range [][]byte{{0, 0, 0, 4, 1}, {0, 0, 0, 5, 1, 2, 3, 4, 5, 0, 0, 0}, {0, 0, 0, 1, 1}} {
		d := decoder{b: b}
		d.opaque(4)
		if d.end() == nil {
			t.Fatal("unbounded or incomplete value")
		}
	}
}
func TestIOResponses(t *testing.T) {
	for _, tc := range []struct {
		name     string
		mutation bool
		value    uint32
		ok       bool
	}{
		{"file-sync", true, 2, true}, {"unstable", true, 0, false}, {"short-read", false, 3, false}, {"read", false, 1, true},
	} {
		t.Run(tc.name, func(t *testing.T) {
			c := &Client{rpc: newRPC(netip.MustParseAddr("127.0.0.1"), 2049), ReadSize: 32, WriteSize: 32}
			t.Cleanup(c.Close)
			local, peer := net.Pipe()
			c.rpc.idle <- local
			go func() {
				defer peer.Close()
				b, err := readRecord(peer)
				if err != nil {
					return
				}
				var out xdr
				out.u(binary.BigEndian.Uint32(b))
				out.u(1)
				out.u(0)
				out.u(0)
				out.u(0)
				out.u(0)
				out.u(0)
				out.u(0)
				if tc.mutation {
					out.u(0)
					out.u(1)
					out.u(tc.value)
					out.q(0)
				} else {
					out.u(tc.value)
					out.u(1)
					out.opaque([]byte{42})
				}
				_ = binary.Write(peer, binary.BigEndian, uint32(len(out))|0x80000000)
				_, _ = peer.Write(out)
			}()
			var err error
			if tc.mutation {
				err = c.Write(t.Context(), "x", 0, []byte{42})
			} else {
				_, _, err = c.Read(t.Context(), "x", 0, 8)
			}
			if (err == nil) != tc.ok {
				t.Fatalf("%v", err)
			}
		})
	}
}
func TestCancelDropsConnection(t *testing.T) {
	r := newRPC(netip.MustParseAddr("127.0.0.1"), 2049)
	local, peer := net.Pipe()
	defer peer.Close()
	r.idle <- local
	ctx, cancel := context.WithCancel(t.Context())
	defer cancel()
	result := make(chan error, 1)
	go func() { _, err := r.call(ctx, 100003, 3, 7, nil); result <- err }()
	if _, err := readRecord(peer); err != nil {
		t.Fatal(err)
	}
	cancel()
	select {
	case err := <-result:
		if err == nil || len(r.idle) != 0 {
			t.Fatal("reused interrupted RPC")
		}
	case <-time.After(time.Second):
		t.Fatal("RPC ignored cancellation")
	}
	if _, err := peer.Read(make([]byte, 1)); !errors.Is(err, io.EOF) {
		t.Fatal("peer connection still open")
	}
}
func FuzzBoundedDecoding(f *testing.F) {
	f.Add([]byte{0, 0, 0, 1, 0, 0, 0, 1})
	f.Fuzz(func(t *testing.T, b []byte) {
		d := decoder{b: b}
		d.flag()
		d.optAttr()
		d.handle()
		d.opaque(32)
		_ = d.end()
	})
}
