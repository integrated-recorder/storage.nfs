// Package nfs3 implements the limited NFSv3 client needed by the archive
// provider. It speaks ONC RPC over TCP (RFC 5531), never mounts a filesystem,
// and never follows referrals or symlinks.
package nfs3

import (
	"context"
	"crypto/rand"
	"encoding/binary"
	"errors"
	"io"
	"net"
	"net/netip"
	"os"
	"strings"
	"sync/atomic"
	"syscall"
	"time"
)

var (
	ErrInvalid     = errors.New("invalid NFS response")
	ErrUnavailable = errors.New("NFS service unavailable")
	ErrAccess      = errors.New("NFS access denied")
	ErrMissing     = errors.New("NFS entry not found")
	ErrExists      = errors.New("NFS entry already exists")
	ErrUnsafe      = errors.New("unsafe NFS entry")
	ErrChanged     = errors.New("NFS entry changed")
	ErrStale       = errors.New("stale NFS handle")
)

const (
	maxRecord  = 2 << 20
	rpcTimeout = 10 * time.Second
)

type xdr []byte

func (x *xdr) u(n uint32) { *x = binary.BigEndian.AppendUint32(*x, n) }
func (x *xdr) q(n uint64) { *x = binary.BigEndian.AppendUint64(*x, n) }
func (x *xdr) opaque(b []byte) {
	x.u(uint32(len(b)))
	*x = append(*x, b...)
	for len(*x)%4 != 0 {
		*x = append(*x, 0)
	}
}
func (x *xdr) str(s string) { x.opaque([]byte(s)) }

// Bounds errors are sticky. Decoders must check err before using any result.
type decoder struct {
	b   []byte
	err error
}

func (d *decoder) take(n int) []byte {
	if d.err != nil || n < 0 || n > len(d.b) {
		d.err = ErrInvalid
		return nil
	}
	p := d.b[:n]
	d.b = d.b[n:]
	return p
}
func (d *decoder) u() uint32 {
	p := d.take(4)
	if p == nil {
		return 0
	}
	return binary.BigEndian.Uint32(p)
}
func (d *decoder) q() uint64 {
	p := d.take(8)
	if p == nil {
		return 0
	}
	return binary.BigEndian.Uint64(p)
}
func (d *decoder) flag() bool {
	v := d.u()
	if v > 1 {
		d.err = ErrInvalid
	}
	return v == 1
}
func (d *decoder) opaque(maxLen uint32) []byte {
	n := d.u()
	if n > maxLen {
		d.err = ErrInvalid
		return nil
	}
	b := d.take(int(n))
	d.take(int(-n & 3))
	return b
}
func (d *decoder) end() error {
	if d.err != nil || len(d.b) > 0 {
		return ErrInvalid
	}
	return nil
}

var sharedCGNAT = netip.MustParsePrefix("100.64.0.0/10")

// AUTH_SYS provides no transport privacy. Do not turn the configuration
// surface into an arbitrary public, metadata-service or URL dialer.
func privateIP(ip netip.Addr) bool {
	return ip.Is4() && (ip.IsPrivate() || ip.IsLoopback() || sharedCGNAT.Contains(ip))
}
func ValidServer(s string) bool {
	if ip, err := netip.ParseAddr(s); err == nil {
		return privateIP(ip)
	}
	if len(s) > 253 || s == "" || strings.Trim(s, ".0123456789") == "" {
		return false
	}
	for _, label := range strings.Split(s, ".") {
		if len(label) == 0 || len(label) > 63 || label[0] == '-' || label[len(label)-1] == '-' {
			return false
		}
		for _, r := range label {
			if !(r >= 'a' && r <= 'z' || r >= 'A' && r <= 'Z' || r >= '0' && r <= '9' || r == '-') {
				return false
			}
		}
	}
	return true
}

// Resolve requires every answer to identify one allowed private IPv4 endpoint.
func Resolve(ctx context.Context, host string) (netip.Addr, error) {
	if !ValidServer(host) {
		return netip.Addr{}, ErrUnsafe
	}
	if ip, err := netip.ParseAddr(host); err == nil {
		return ip, nil
	}
	addrs, err := net.DefaultResolver.LookupNetIP(ctx, "ip4", host)
	if err != nil || len(addrs) == 0 {
		return netip.Addr{}, ErrUnavailable
	}
	addr := addrs[0].Unmap()
	for _, a := range addrs {
		if !privateIP(a.Unmap()) || addr != a.Unmap() {
			return netip.Addr{}, ErrUnsafe
		}
	}
	return addr, nil
}

type rpc struct {
	addr   netip.AddrPort
	idle   chan net.Conn
	xid    atomic.Uint32
	groups []uint32
}

// AUTH_SYS permits at most sixteen auxiliary groups. Never accept UID or
// group overrides from plugin configuration.
func auxiliaryGroups(gid int, groups []int) []uint32 {
	var out []uint32
	for _, g := range groups {
		if g != gid {
			out = append(out, uint32(g))
			if len(out) == 16 {
				break
			}
		}
	}
	return out
}

func newRPC(ip netip.Addr, port uint16) *rpc {
	r := &rpc{addr: netip.AddrPortFrom(ip, port), idle: make(chan net.Conn, 4)}
	groups, _ := os.Getgroups()
	r.groups = auxiliaryGroups(os.Getegid(), groups)
	var b [4]byte
	_, _ = rand.Read(b[:])
	r.xid.Store(binary.BigEndian.Uint32(b[:]))
	return r
}
func (r *rpc) close() {
	for {
		select {
		case c := <-r.idle:
			c.Close()
		default:
			return
		}
	}
}
func (r *rpc) dial(ctx context.Context) (net.Conn, error) {
	select {
	case c := <-r.idle:
		return c, nil
	default:
	}
	// Some exports require a reserved source port. Try one only when the OS
	// permits the current user to bind it. Never request added privileges.
	// Concurrent v4 connections can hold a contiguous run of ports. Check
	// each candidate at most once before falling back to an ephemeral port.
	const reservedPorts = 320
	port := int(r.xid.Load() % reservedPorts)
	for i := 0; i < reservedPorts; i++ {
		dialer := net.Dialer{LocalAddr: &net.TCPAddr{Port: 700 + (port+i)%reservedPorts}}
		conn, err := dialer.DialContext(ctx, "tcp4", r.addr.String())
		if err == nil {
			return conn, nil
		}
		if errors.Is(err, syscall.EADDRINUSE) || errors.Is(err, syscall.EADDRNOTAVAIL) {
			continue
		}
		if errors.Is(err, syscall.EACCES) || errors.Is(err, syscall.EPERM) {
			break
		}
		return nil, ErrUnavailable
	}
	var dialer net.Dialer
	c, err := dialer.DialContext(ctx, "tcp4", r.addr.String())
	if err != nil {
		return nil, ErrUnavailable
	}
	return c, nil
}

func readRecord(rd io.Reader) ([]byte, error) {
	var data []byte
	var header [4]byte
	for i := 0; i < 128; i++ {
		if _, err := io.ReadFull(rd, header[:]); err != nil {
			return nil, ErrUnavailable
		}
		m := binary.BigEndian.Uint32(header[:])
		n := int(m & 0x7fffffff)
		if n > maxRecord-len(data) {
			return nil, ErrInvalid
		}
		off := len(data)
		data = append(data, make([]byte, n)...)
		if _, err := io.ReadFull(rd, data[off:]); err != nil {
			return nil, ErrUnavailable
		}
		if m>>31 != 0 {
			return data, nil
		}
	}
	return nil, ErrInvalid
}

// One in-flight request per connection. On cancel, partial reads or lost
// replies discard the connection. Never replay ambiguous mutating requests.
func (r *rpc) call(parent context.Context, prog, vers, proc uint32, args xdr) (*decoder, error) {
	ctx, cancel := context.WithTimeout(parent, rpcTimeout)
	defer cancel()
	if err := ctx.Err(); err != nil {
		return nil, err
	}
	xid := r.xid.Add(1)
	var cred xdr
	cred.u(xid)
	cred.str("integrated-recorder")
	cred.u(uint32(os.Geteuid()))
	cred.u(uint32(os.Getegid()))
	cred.u(uint32(len(r.groups)))
	for _, g := range r.groups {
		cred.u(g)
	}
	if len(args) > maxRecord-256 {
		return nil, ErrInvalid
	}
	b := make(xdr, 4, len(args)+104)
	b.u(xid)
	b.u(0)
	b.u(2)
	b.u(prog)
	b.u(vers)
	b.u(proc)
	b.u(1)
	b.opaque(cred)
	b.u(0)
	b.u(0)
	b = append(b, args...)
	binary.BigEndian.PutUint32(b, uint32(len(b)-4)|0x80000000)
	c, err := r.dial(ctx)
	if err != nil {
		return nil, err
	}
	done := false
	stop := context.AfterFunc(ctx, func() { c.Close() })
	defer func() {
		if !stop() || !done || ctx.Err() != nil {
			c.Close()
			return
		}
		select {
		case r.idle <- c:
		default:
			c.Close()
		}
	}()
	deadline, _ := ctx.Deadline()
	if c.SetDeadline(deadline) != nil {
		return nil, ErrUnavailable
	}
	if n, e := c.Write(b); e != nil || n != len(b) {
		return nil, ErrUnavailable
	}
	resp, err := readRecord(c)
	if err != nil {
		return nil, err
	}
	d := &decoder{b: resp}
	if d.u() != xid || d.u() != 1 || d.u() != 0 {
		return nil, ErrInvalid
	}
	d.u()
	d.opaque(400)
	if d.u() != 0 || d.err != nil {
		return nil, ErrInvalid
	}
	done = true
	return d, nil
}

func port(ctx context.Context, pm *rpc, program uint32) (uint16, error) {
	var x xdr
	x.u(program)
	x.u(3)
	x.u(6)
	x.u(0)
	d, err := pm.call(ctx, 100000, 2, 3, x)
	if err != nil {
		return 0, err
	}
	p := d.u()
	if d.end() != nil || p < 1024 || p > 65535 {
		return 0, ErrInvalid
	}
	return uint16(p), nil
}

// Mountd returns a file handle, never a path to open on the local machine.
func mount(ctx context.Context, ip netip.Addr, export string) (Handle, error) {
	pm := newRPC(ip, 111)
	defer pm.close()
	p, err := port(ctx, pm, 100005)
	if err != nil {
		return "", err
	}
	m := newRPC(ip, p)
	defer m.close()
	var x xdr
	x.str(export)
	d, err := m.call(ctx, 100005, 3, 1, x)
	if err != nil {
		return "", err
	}
	if err := status(d); err != nil {
		return "", err
	}
	h := d.handle()
	n := d.u()
	if n > 64 {
		return "", ErrInvalid
	}
	allowed := n == 0
	for i := uint32(0); i < n; i++ {
		if d.u() == 1 {
			allowed = true
		}
	}
	if d.end() != nil {
		return "", ErrInvalid
	}
	if !allowed {
		return "", ErrAccess
	}
	return h, nil
}
