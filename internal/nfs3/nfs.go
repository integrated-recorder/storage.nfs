// RFC 1813: NFS version 3 over TCP, AUTH_SYS. All paths below the MNT
// handle are resolved one component at a time with LOOKUP (never READLINK).
package nfs3

import (
	"context"
	"errors"
	"strings"
	"sync/atomic"
	"time"
	"unicode/utf8"
)

type Handle string

const (
	Regular   = 1
	Directory = 2
	MaxChunk  = 128 * 1024
)

type Attr struct {
	Type, Links                uint32
	Size, FS, ID, MTime, CTime uint64
	// NFSv4 also supplies a two-part filesystem ID and a change attribute.
	FSMinor, Change uint64
}

func status(d *decoder) error {
	code := d.u()
	if d.err != nil {
		return d.err
	}
	switch code {
	case 0:
		return nil
	case 1, 13, 30:
		return ErrAccess
	case 2:
		return ErrMissing
	case 17:
		return ErrExists
	case 70, 10001:
		return ErrStale
	case 10003:
		return ErrChanged
	default:
		return ErrUnavailable
	}
}
func (d *decoder) handle() Handle {
	b := d.opaque(64)
	if len(b) == 0 {
		d.err = ErrInvalid
	}
	return Handle(b)
}
func (d *decoder) attr() Attr {
	a := Attr{Type: d.u()}
	d.u()
	a.Links = d.u()
	d.take(8)
	a.Size = d.q()
	d.take(16)
	a.FS = d.q()
	a.ID = d.q()
	d.take(8)
	a.MTime = d.q()
	a.CTime = d.q()
	if a.Type < 1 || a.Type > 7 {
		d.err = ErrInvalid
	}
	return a
}
func (d *decoder) optAttr() (a Attr) {
	if d.flag() {
		a = d.attr()
	}
	return
}
func (d *decoder) wcc() {
	if d.flag() {
		d.take(24)
	}
	d.optAttr()
}
func ValidName(s string) bool {
	return len(s) > 0 && len(s) <= 255 && s != "." && s != ".." && !strings.ContainsAny(s, "/\\\x00") && utf8.ValidString(s)
}
func ValidPath(s string, absolute bool) bool {
	if len(s) > 1024 || (absolute != strings.HasPrefix(s, "/")) {
		return false
	}
	if s == "/" || s == "" {
		return true
	}
	for _, name := range strings.Split(strings.TrimPrefix(s, "/"), "/") {
		if !ValidName(name) {
			return false
		}
		for _, c := range name {
			if c < 32 || c == 127 {
				return false
			}
		}
	}
	return true
}

type Client struct {
	rpc                 *rpc
	Root                Handle
	ReadSize, WriteSize int
	rootFS, rootID      uint64
	stale               atomic.Bool
}

func Connect(ctx context.Context, host, export, directory string) (*Client, error) {
	if !ValidServer(host) || !ValidPath(export, true) || !ValidPath(directory, false) {
		return nil, ErrUnsafe
	}
	ctx, cancel := context.WithTimeout(ctx, 10*time.Second)
	defer cancel()
	ip, err := Resolve(ctx, host)
	if err != nil {
		return nil, err
	}
	h, err := mount(ctx, ip, export)
	if err != nil {
		return nil, err
	}
	c := &Client{rpc: newRPC(ip, 2049), Root: h}
	ok := false
	defer func() {
		if !ok {
			c.Close()
		}
	}()
	if directory != "" {
		for _, name := range strings.Split(directory, "/") {
			next, a, err := c.Lookup(ctx, c.Root, name)
			if err != nil {
				return nil, err
			}
			if a.Type != Directory {
				return nil, ErrUnsafe
			}
			c.Root = next
		}
	}
	a, err := c.Attr(ctx, c.Root)
	if err != nil {
		return nil, err
	}
	if a.Type != Directory {
		return nil, ErrUnsafe
	}
	c.rootFS, c.rootID = a.FS, a.ID
	var x xdr
	x.str(string(c.Root))
	d, err := c.invoke(ctx, 19, x)
	if err != nil {
		return nil, err
	}
	d.optAttr()
	read := d.u()
	d.take(8)
	write := d.u()
	d.take(8)
	d.take(24)
	if d.end() != nil || read == 0 || write == 0 {
		return nil, ErrInvalid
	}
	c.ReadSize = int(min(read, MaxChunk))
	c.WriteSize = int(min(write, MaxChunk))
	ok = true
	return c, nil
}

func (c *Client) Close()      { c.rpc.close() }
func (c *Client) Stale() bool { return c.stale.Load() }

// Do not silently bind to a different export after a server restart.
func (c *Client) SameRoot(next *Client) bool {
	return c.rpc.addr == next.rpc.addr && c.Root == next.Root && c.rootFS == next.rootFS && c.rootID == next.rootID
}

func (c *Client) invoke(ctx context.Context, proc uint32, x xdr) (*decoder, error) {
	d, err := c.rpc.call(ctx, 100003, 3, proc, x)
	// Servers can close unused pooled connections between recordings.
	// Retry only explicit read-only procedures. Never replay a mutation.
	if errors.Is(err, ErrUnavailable) && ctx.Err() == nil {
		switch proc {
		case 1, 3, 6, 17, 18, 19:
			c.rpc.close()
			d, err = c.rpc.call(ctx, 100003, 3, proc, x)
		}
	}
	if err != nil {
		return nil, err
	}
	if err := status(d); err != nil {
		if errors.Is(err, ErrStale) {
			c.stale.Store(true)
		}
		return nil, err
	}
	return d, nil
}
func (c *Client) Attr(ctx context.Context, h Handle) (Attr, error) {
	var x xdr
	x.str(string(h))
	d, err := c.invoke(ctx, 1, x)
	if err != nil {
		return Attr{}, err
	}
	a := d.attr()
	return a, d.end()
}
func (c *Client) Lookup(ctx context.Context, h Handle, name string) (Handle, Attr, error) {
	if !ValidName(name) {
		return "", Attr{}, ErrUnsafe
	}
	var x xdr
	x.str(string(h))
	x.str(name)
	d, err := c.invoke(ctx, 3, x)
	if err != nil {
		return "", Attr{}, err
	}
	child := d.handle()
	a := d.optAttr()
	d.optAttr()
	if d.end() != nil {
		return "", Attr{}, ErrInvalid
	}
	if a.Type == 0 {
		a, err = c.Attr(ctx, child)
	}
	return child, a, err
}

// Create uses GUARDED, so a temporary file cannot replace an existing entry.
func (c *Client) Create(ctx context.Context, parent Handle, name string, dir bool) (Handle, error) {
	if !ValidName(name) {
		return "", ErrUnsafe
	}
	var x xdr
	x.str(string(parent))
	x.str(name)
	proc, mode := uint32(8), uint32(0600)
	if dir {
		proc, mode = 9, 0700
	} else {
		x.u(1)
	}
	x.u(1)
	x.u(mode)
	x.u(0)
	x.u(0)
	x.u(0)
	x.u(0)
	x.u(0)
	d, err := c.invoke(ctx, proc, x)
	if err != nil {
		return "", err
	}
	var child Handle
	if d.flag() {
		child = d.handle()
	}
	a := d.optAttr()
	d.wcc()
	if d.end() != nil {
		return "", ErrInvalid
	}
	if child == "" {
		child, a, err = c.Lookup(ctx, parent, name)
	} else if a.Type == 0 {
		a, err = c.Attr(ctx, child)
	}
	if err != nil {
		return "", err
	}
	if (dir && a.Type != Directory) || (!dir && (a.Type != Regular || a.Links != 1 || a.Size != 0)) {
		return "", ErrUnsafe
	}
	return child, nil
}
func (c *Client) Rename(ctx context.Context, parent Handle, from, to string) error {
	if !ValidName(from) || !ValidName(to) {
		return ErrUnsafe
	}
	var x xdr
	x.str(string(parent))
	x.str(from)
	x.str(string(parent))
	x.str(to)
	d, err := c.invoke(ctx, 14, x)
	if err != nil {
		return err
	}
	d.wcc()
	d.wcc()
	return d.end()
}
func (c *Client) Remove(ctx context.Context, parent Handle, name string) error {
	if !ValidName(name) {
		return ErrUnsafe
	}
	var x xdr
	x.str(string(parent))
	x.str(name)
	d, err := c.invoke(ctx, 12, x)
	if err != nil {
		return err
	}
	d.wcc()
	return d.end()
}
func (c *Client) Read(ctx context.Context, h Handle, offset uint64, count int) ([]byte, bool, error) {
	if count < 1 || count > c.ReadSize {
		return nil, false, ErrInvalid
	}
	var x xdr
	x.str(string(h))
	x.q(offset)
	x.u(uint32(count))
	d, err := c.invoke(ctx, 6, x)
	if err != nil {
		return nil, false, err
	}
	d.optAttr()
	n := d.u()
	eof := d.flag()
	data := d.opaque(uint32(count))
	if d.end() != nil || n != uint32(len(data)) || n == 0 && !eof {
		return nil, false, ErrInvalid
	}
	return data, eof, nil
}
func (c *Client) Write(ctx context.Context, h Handle, off uint64, b []byte) error {
	for len(b) > 0 {
		part := b[:min(len(b), c.WriteSize)]
		var x xdr
		x.str(string(h))
		x.q(off)
		x.u(uint32(len(part)))
		x.u(2)
		x.opaque(part)
		d, err := c.invoke(ctx, 7, x)
		if err != nil {
			return err
		}
		d.wcc()
		n := d.u()
		committed := d.u()
		d.take(8)
		if d.end() != nil || n < 1 || int(n) > len(part) || committed != 2 {
			return ErrInvalid
		}
		off += uint64(n)
		b = b[n:]
	}
	return nil
}

// Space returns byte counts for the actual selected directory, not a
// potentially unrelated filesystem containing the Recorder installation.
func (c *Client) Space(ctx context.Context) (total, free, avail uint64, err error) {
	var x xdr
	x.str(string(c.Root))
	d, err := c.invoke(ctx, 18, x)
	if err != nil {
		return 0, 0, 0, err
	}
	d.optAttr()
	total = d.q()
	free = d.q()
	avail = d.q()
	d.take(28)
	if d.end() != nil || total == 0 || free > total || avail > free {
		return 0, 0, 0, ErrInvalid
	}
	return
}

type Entry struct {
	Name   string
	Handle Handle
	Attr   Attr
}

func (c *Client) ReadDir(ctx context.Context, h Handle, visit func(Entry) error) error {
	var cookie, verifier uint64
	for page := 0; page < 65536; page++ {
		var x xdr
		x.str(string(h))
		x.q(cookie)
		x.q(verifier)
		x.u(32768)
		x.u(131072)
		d, err := c.invoke(ctx, 17, x)
		if err != nil {
			return err
		}
		d.optAttr()
		nextVerifier := d.q()
		if page > 0 && verifier != nextVerifier {
			return ErrChanged
		}
		verifier = nextVerifier
		prior := cookie
		for d.flag() {
			d.q()
			name := string(d.opaque(255))
			cookie = d.q()
			a := d.optAttr()
			var fh Handle
			if d.flag() {
				fh = d.handle()
			}
			if d.err != nil {
				return d.err
			}
			if name == "." || name == ".." {
				continue
			}
			if !ValidName(name) {
				return ErrUnsafe
			}
			if a.Type == 0 {
				fh, a, err = c.Lookup(ctx, h, name)
				if errors.Is(err, ErrMissing) {
					return ErrChanged
				}
				if err != nil {
					return err
				}
			}
			if err := visit(Entry{name, fh, a}); err != nil {
				return err
			}
		}
		eof := d.flag()
		if d.end() != nil {
			return ErrInvalid
		}
		if eof {
			return nil
		}
		if prior == cookie || cookie == 0 {
			return ErrInvalid
		}
	}
	return ErrInvalid
}

// Finish is a no-op on stateless NFSv3. Write already requires FILE_SYNC.
func (*Client) Finish(context.Context, Handle) error { return nil }
