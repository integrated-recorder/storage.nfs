package nfs4

import (
	"context"
	"errors"
	"net/netip"
	"strings"
	"sync"
	"sync/atomic"
	"syscall"
	"time"

	v4 "github.com/PlakarKorp/go-nfs/nfs4"
	"github.com/PlakarKorp/go-nfs/rpc"
	"github.com/PlakarKorp/go-nfs/rpc/gss"
	"github.com/go-krb5/krb5/client"

	"github.com/integrated-recorder/storage.nfs/internal/nfs3"
)

const rpcTimeout = 10 * time.Second

type Client struct {
	Root                nfs3.Handle
	ReadSize, WriteSize int

	endpoint netip.Addr
	rootAttr nfs3.Attr
	stale    atomic.Bool
	gate     sync.RWMutex
	wire     *v4.Client
	kerberos *client.Client
	auth     *gss.ClientAuth
	openMu   sync.Mutex
	writers  map[nfs3.Handle]writer
}

func Connect(ctx context.Context, cfg Config) (*Client, error) {
	return connect(ctx, cfg, 2049)
}

func connect(parent context.Context, cfg Config, port int) (*Client, error) {
	if !cfg.Valid() || cfg.Version == "3" {
		return nil, nfs3.ErrUnsafe
	}
	ctx, cancel := context.WithTimeout(parent, rpcTimeout)
	defer cancel()
	if err := ctx.Err(); err != nil {
		return nil, err
	}
	ip, err := nfs3.Resolve(ctx, cfg.Server)
	if err != nil {
		return nil, err
	}
	c := &Client{endpoint: ip, writers: make(map[nfs3.Handle]writer)}
	ok := false
	defer func() {
		if !ok {
			c.Close()
		}
	}()
	minor := uint32(cfg.Version[2] - '0')
	// Do not retransmit an ambiguous mutation. No referrals, callbacks
	// requiring a listener, or pNFS data-server redirection.
	opts := v4.Options{Port: port, Minor: minor, ReservedPort: true, Reconnect: -1, NoLayouts: true,
		Conn: rpc.ConnOptions{MaxRecord: 2 << 20}}
	if minor == 0 {
		opts.Minor = v4.MinorV40
	}
	if cfg.Security != "sys" {
		c.kerberos, c.auth, err = credentials(ctx, cfg)
		if err != nil {
			return nil, err
		}
		opts.Auth = c.auth
	}
	c.wire, err = v4.Dial(ctx, ip.String(), &opts)
	if errors.Is(err, syscall.EACCES) || errors.Is(err, syscall.EPERM) {
		// Unprivileged installations may not bind a reserved source port.
		// This retry changes no security flavor or destination.
		opts.ReservedPort = false
		c.wire, err = v4.Dial(ctx, ip.String(), &opts)
	}
	if err != nil {
		return nil, c.failure(ctx, err)
	}
	if c.wire.Minor() != minor {
		return nil, nfs3.ErrUnavailable
	}
	// PutRootFH is the server's NFSv4 pseudoroot. The export path is in
	// that namespace, which can differ from the server's NFSv3 MOUNT path.
	res, err := c.call(ctx, v4.NfsArgop4{Argop: v4.OP_PUTROOTFH}, getFH())
	if err != nil {
		return nil, err
	}
	c.Root, err = handle(res[1])
	if err != nil {
		return nil, err
	}
	for _, path := range []string{strings.TrimPrefix(cfg.Export, "/"), cfg.Directory} {
		if path == "" {
			continue
		}
		for _, name := range strings.Split(path, "/") {
			h, a, e := c.Lookup(ctx, c.Root, name)
			if e != nil {
				return nil, e
			}
			if a.Type != nfs3.Directory {
				return nil, nfs3.ErrUnsafe
			}
			c.Root = h
		}
	}
	res, err = c.call(ctx, putFH(c.Root), getAttr(append(append([]uint32(nil), statBits...), v4.FATTR4_MAXREAD, v4.FATTR4_MAXWRITE)...))
	if err != nil {
		return nil, err
	}
	raw := &res[1].Opgetattr.Resok4.ObjAttributes
	c.rootAttr, err = attributes(raw)
	if err != nil {
		return nil, err
	}
	if c.rootAttr.Type != nfs3.Directory {
		return nil, nfs3.ErrUnsafe
	}
	attrs, err := v4.DecodeAttrs(raw)
	if err != nil {
		return nil, nfs3.ErrInvalid
	}
	rd, rok := v4.Get[v4.Fattr4Maxread](attrs, v4.FATTR4_MAXREAD)
	wr, wok := v4.Get[v4.Fattr4Maxwrite](attrs, v4.FATTR4_MAXWRITE)
	if !rok || !wok || rd == 0 || wr == 0 {
		return nil, nfs3.ErrInvalid
	}
	c.ReadSize = int(min(rd, nfs3.MaxChunk))
	c.WriteSize = int(min(wr, nfs3.MaxChunk))
	ok = true
	return c, nil
}

func (c *Client) Close() {
	c.gate.Lock()
	defer c.gate.Unlock()
	c.stale.Store(true)
	ctx, cancel := context.WithTimeout(context.Background(), 2*time.Second)
	defer cancel()
	// V4.0 has no session to destroy. For later minor versions, the
	// client needs the live GSS context for authenticated session teardown
	// and closes the transport itself. A server can expire the context.
	if c.auth != nil && c.wire != nil && c.wire.Minor() == 0 {
		_ = c.auth.Close(ctx)
		c.auth = nil
	}
	if c.wire != nil {
		_ = c.wire.Close(ctx)
		c.wire = nil
	}
	if c.auth != nil {
		_ = c.auth.Close(ctx)
		c.auth = nil
	}
	if c.kerberos != nil {
		c.kerberos.Destroy()
		c.kerberos = nil
	}
}

func (c *Client) Stale() bool { return c.stale.Load() }
func (c *Client) SameRoot(other *Client) bool {
	a, b := c.rootAttr, other.rootAttr
	return c.endpoint == other.endpoint && c.Root == other.Root && a.FS == b.FS && a.FSMinor == b.FSMinor && a.ID == b.ID
}

func (c *Client) failure(ctx context.Context, err error) error {
	if ctx.Err() != nil {
		// On cancellation we cannot tell whether a session slot advanced.
		c.stale.Store(true)
		return ctx.Err()
	}
	var e *v4.Error
	if errors.As(err, &e) {
		switch e.Status {
		case v4.NFS4ERR_NOENT:
			return nfs3.ErrMissing
		case v4.NFS4ERR_EXIST:
			return nfs3.ErrExists
		case v4.NFS4ERR_ACCESS, v4.NFS4ERR_PERM, v4.NFS4ERR_ROFS, v4.NFS4ERR_WRONGSEC:
			return nfs3.ErrAccess
		case v4.NFS4ERR_MOVED, v4.NFS4ERR_SYMLINK, v4.NFS4ERR_NOTDIR:
			return nfs3.ErrUnsafe
		case v4.NFS4ERR_BAD_COOKIE:
			return nfs3.ErrChanged
		case v4.NFS4ERR_STALE, v4.NFS4ERR_FHEXPIRED, v4.NFS4ERR_BADHANDLE, v4.NFS4ERR_EXPIRED, v4.NFS4ERR_STALE_CLIENTID, v4.NFS4ERR_BADSESSION, v4.NFS4ERR_DEADSESSION, v4.NFS4ERR_SEQ_MISORDERED,
			v4.NFS4ERR_BAD_STATEID, v4.NFS4ERR_STALE_STATEID, v4.NFS4ERR_OLD_STATEID, v4.NFS4ERR_ADMIN_REVOKED:
			c.stale.Store(true)
			return nfs3.ErrStale
		}
	} else {
		// A later request re-establishes GSS and rechecks the root. Never
		// repeat a failed rename/write here or downgrade to AUTH_SYS.
		c.stale.Store(true)
	}
	return nfs3.ErrUnavailable
}

func (c *Client) call(parent context.Context, ops ...v4.NfsArgop4) ([]v4.NfsResop4, error) {
	ctx, cancel := context.WithTimeout(parent, rpcTimeout)
	defer cancel()
	c.gate.RLock()
	defer c.gate.RUnlock()
	if c.wire == nil {
		return nil, nfs3.ErrUnavailable
	}
	if err := ctx.Err(); err != nil {
		return nil, err
	}
	res, err := c.wire.Compound(ctx, ops)
	if err != nil {
		return nil, c.failure(ctx, err)
	}
	if res == nil || len(res.Resarray) != len(ops) {
		return nil, nfs3.ErrInvalid
	}
	for i := range ops {
		if res.Resarray[i].Resop != ops[i].Argop {
			return nil, nfs3.ErrInvalid
		}
	}
	return res.Resarray, nil
}

func putFH(h nfs3.Handle) v4.NfsArgop4 {
	return v4.NfsArgop4{Argop: v4.OP_PUTFH, Opputfh: &v4.PUTFH4args{Object: []byte(h)}}
}
func getFH() v4.NfsArgop4 { return v4.NfsArgop4{Argop: v4.OP_GETFH} }
func getAttr(bits ...uint32) v4.NfsArgop4 {
	return v4.NfsArgop4{Argop: v4.OP_GETATTR, Opgetattr: &v4.GETATTR4args{AttrRequest: v4.Bitmap(bits...)}}
}
func handle(res v4.NfsResop4) (nfs3.Handle, error) {
	h := res.Opgetfh.Resok4.Object
	if len(h) == 0 || len(h) > 128 {
		return "", nfs3.ErrInvalid
	}
	return nfs3.Handle(h), nil
}

var statBits = []uint32{v4.FATTR4_TYPE, v4.FATTR4_FILEID, v4.FATTR4_FSID, v4.FATTR4_CHANGE, v4.FATTR4_SIZE, v4.FATTR4_NUMLINKS}

func attributes(raw *v4.Fattr4) (nfs3.Attr, error) {
	for _, bit := range statBits {
		if !raw.Attrmask.Has(bit) {
			return nfs3.Attr{}, nfs3.ErrInvalid
		}
	}
	a, err := v4.AttrOf(raw)
	if err != nil || a.Type < v4.NF4REG || a.Type > v4.NF4NAMEDATTR {
		return nfs3.Attr{}, nfs3.ErrInvalid
	}
	return nfs3.Attr{Type: uint32(a.Type), Links: a.Nlink, Size: a.Size, ID: a.Fileid, FS: uint64(a.Fsid.Major), FSMinor: uint64(a.Fsid.Minor), Change: a.Change}, nil
}
func (c *Client) Attr(ctx context.Context, h nfs3.Handle) (nfs3.Attr, error) {
	res, err := c.call(ctx, putFH(h), getAttr(statBits...))
	if err != nil {
		return nfs3.Attr{}, err
	}
	return attributes(&res[1].Opgetattr.Resok4.ObjAttributes)
}
func (c *Client) Lookup(ctx context.Context, h nfs3.Handle, name string) (nfs3.Handle, nfs3.Attr, error) {
	if !nfs3.ValidName(name) {
		return "", nfs3.Attr{}, nfs3.ErrUnsafe
	}
	res, err := c.call(ctx, putFH(h), v4.NfsArgop4{Argop: v4.OP_LOOKUP, Oplookup: &v4.LOOKUP4args{Objname: v4.Component4(name)}}, getFH(), getAttr(statBits...))
	if err != nil {
		return "", nfs3.Attr{}, err
	}
	next, err := handle(res[2])
	if err != nil {
		return "", nfs3.Attr{}, err
	}
	a, err := attributes(&res[3].Opgetattr.Resok4.ObjAttributes)
	return next, a, err
}
func (c *Client) Space(ctx context.Context) (uint64, uint64, uint64, error) {
	res, err := c.call(ctx, putFH(c.Root), getAttr(v4.FATTR4_SPACE_TOTAL, v4.FATTR4_SPACE_FREE, v4.FATTR4_SPACE_AVAIL))
	if err != nil {
		return 0, 0, 0, err
	}
	a, err := v4.DecodeAttrs(&res[1].Opgetattr.Resok4.ObjAttributes)
	if err != nil {
		return 0, 0, 0, nfs3.ErrInvalid
	}
	total, t := v4.Get[v4.Fattr4SpaceTotal](a, v4.FATTR4_SPACE_TOTAL)
	free, f := v4.Get[v4.Fattr4SpaceFree](a, v4.FATTR4_SPACE_FREE)
	avail, v := v4.Get[v4.Fattr4SpaceAvail](a, v4.FATTR4_SPACE_AVAIL)
	if !t || !f || !v || total == 0 || uint64(free) > uint64(total) || uint64(avail) > uint64(free) {
		return 0, 0, 0, nfs3.ErrInvalid
	}
	return uint64(total), uint64(free), uint64(avail), nil
}
