package nfs4

import (
	"context"
	"errors"
	"net"
	"net/netip"
	"testing"
	"time"

	v4 "github.com/PlakarKorp/go-nfs/nfs4"
	"github.com/integrated-recorder/storage.nfs/internal/nfs3"
)

func TestKDCTransportPinnedAndCancellable(t *testing.T) {
	l, err := net.Listen("tcp4", "127.0.0.1:0")
	if err != nil {
		t.Fatal(err)
	}
	defer l.Close()
	ctx, cancel := context.WithCancel(t.Context())
	defer cancel()
	addr := l.Addr().String()
	d := &kdcDialer{endpoint: addr, initial: ctx}
	for _, p := range [][2]string{{"udp", addr}, {"tcp", "other.invalid:88"}, {"tcp", "127.0.0.1:0"}} {
		if _, e := d.Dial(p[0], p[1]); !errors.Is(e, nfs3.ErrUnsafe) {
			t.Fatal("unexpected KDC transport allowed")
		}
	}
	c, err := d.Dial("tcp", addr)
	if err != nil {
		t.Fatal(err)
	}
	defer c.Close()
	other, err := l.Accept()
	if err != nil {
		t.Fatal(err)
	}
	defer other.Close()
	cancel()
	_ = c.SetDeadline(time.Now().Add(2 * time.Second))
	if _, err = c.Read(make([]byte, 1)); !errors.Is(err, net.ErrClosed) {
		t.Fatal("initial cancellation failed to close KDC connection")
	}
	d.established()
	// A later ticket renewal uses the pinned address and a fresh deadline.
	next, err := d.Dial("tcp", addr)
	if err != nil {
		t.Fatal(err)
	}
	next.Close()
}

func TestLostWriteStateInvalidatesSession(t *testing.T) {
	for _, status := range []v4.Nfsstat4{v4.NFS4ERR_STALE_STATEID, v4.NFS4ERR_BAD_STATEID, v4.NFS4ERR_OLD_STATEID, v4.NFS4ERR_ADMIN_REVOKED, v4.NFS4ERR_EXPIRED, v4.NFS4ERR_BADSESSION} {
		c := new(Client)
		if !errors.Is(c.failure(t.Context(), &v4.Error{Op: v4.OP_WRITE, Status: status}), nfs3.ErrStale) || !c.Stale() {
			t.Fatalf("lost state %v not invalidated", status)
		}
	}
	c := new(Client)
	if !errors.Is(c.failure(t.Context(), &v4.Error{Op: v4.OP_LOOKUP, Status: v4.NFS4ERR_WRONGSEC}), nfs3.ErrAccess) || c.Stale() {
		t.Fatal("wrong security flavor must fail without automatic reconnect")
	}
}

func TestReconnectMustPreserveRoot(t *testing.T) {
	makeClient := func() *Client {
		return &Client{endpoint: netip.MustParseAddr("192.168.1.2"), Root: "archive", rootAttr: nfs3.Attr{FS: 1, FSMinor: 2, ID: 3}}
	}
	c := makeClient()
	next := makeClient()
	next.rootAttr.Change++
	if !c.SameRoot(next) {
		t.Fatal("normal directory change rejected")
	}
	for _, mutate := range []func(*Client){
		func(n *Client) { n.endpoint = netip.MustParseAddr("192.168.1.3") }, func(n *Client) { n.Root = "other" },
		func(n *Client) { n.rootAttr.FS++ }, func(n *Client) { n.rootAttr.FSMinor++ }, func(n *Client) { n.rootAttr.ID++ },
	} {
		n := makeClient()
		mutate(n)
		if c.SameRoot(n) {
			t.Fatal("changed endpoint or root accepted")
		}
	}
}
