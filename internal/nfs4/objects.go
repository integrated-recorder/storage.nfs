package nfs4

import (
	"context"
	"crypto/rand"

	v4 "github.com/PlakarKorp/go-nfs/nfs4"
	"github.com/integrated-recorder/storage.nfs/internal/nfs3"
)

// The object layer has a single writer per randomly named temporary object.
// Hold an OPEN until all stable writes and CLOSE have succeeded. Only then
// may the provider publish that file by atomic same-directory RENAME.
type writer struct {
	id  v4.Stateid4
	seq v4.Seqid4
}

func (c *Client) Create(ctx context.Context, parent nfs3.Handle, name string, dir bool) (nfs3.Handle, error) {
	if !nfs3.ValidName(name) {
		return "", nfs3.ErrUnsafe
	}
	mode := v4.Fattr4Mode(0600)
	if dir {
		mode = 0700
	}
	attrs := v4.Attrs{}
	v4.Set(attrs, v4.FATTR4_MODE, mode)
	fields, err := attrs.Encode()
	if err != nil {
		return "", nfs3.ErrInvalid
	}
	if dir {
		op := v4.NfsArgop4{Argop: v4.OP_CREATE, Opcreate: &v4.CREATE4args{
			Objname: v4.Component4(name), Objtype: v4.Createtype4{Type: v4.NF4DIR}, Createattrs: fields}}
		res, e := c.call(ctx, putFH(parent), op, getFH())
		if e != nil {
			return "", e
		}
		return handle(res[2])
	}
	var owner [16]byte
	if _, err = rand.Read(owner[:]); err != nil {
		return "", nfs3.ErrUnavailable
	}
	c.gate.RLock()
	wire := c.wire
	c.gate.RUnlock()
	if wire == nil {
		return "", nfs3.ErrUnavailable
	}
	args := &v4.OPEN4args{
		ShareAccess: v4.OPEN4_SHARE_ACCESS_WRITE, ShareDeny: v4.OPEN4_SHARE_DENY_NONE,
		Owner:   v4.OpenOwner4{Clientid: wire.ClientID(), Owner: owner[:]},
		Openhow: v4.Openflag4{Opentype: v4.OPEN4_CREATE, How: &v4.Createhow4{Mode: v4.GUARDED4, Createattrs: &fields}},
		Claim:   v4.OpenClaim4{Claim: v4.CLAIM_NULL, File: v4.Component4(name)},
	}
	if wire.Minor() > 0 {
		args.ShareAccess |= v4.OPEN4_SHARE_ACCESS_WANT_NO_DELEG
	}
	res, err := c.call(ctx, putFH(parent), v4.NfsArgop4{Argop: v4.OP_OPEN, Opopen: args}, getFH())
	if err != nil {
		return "", err
	}
	h, err := handle(res[2])
	if err != nil {
		return "", err
	}
	opened := res[1].Opopen.Resok4
	w := writer{id: opened.Stateid, seq: 1}
	if opened.Rflags&v4.OPEN4_RESULT_CONFIRM != 0 {
		conf := v4.NfsArgop4{Argop: v4.OP_OPEN_CONFIRM, OpopenConfirm: &v4.OPENCONFIRM4args{OpenStateid: w.id, Seqid: w.seq}}
		r, e := c.call(ctx, putFH(h), conf)
		if e != nil {
			return "", e
		}
		w.id = r[1].OpopenConfirm.Resok4.OpenStateid
		w.seq++
	}
	c.openMu.Lock()
	defer c.openMu.Unlock()
	if _, exists := c.writers[h]; exists {
		return "", nfs3.ErrChanged
	}
	c.writers[h] = w
	return h, nil
}

func (c *Client) Finish(ctx context.Context, h nfs3.Handle) error {
	c.openMu.Lock()
	w, found := c.writers[h]
	delete(c.writers, h)
	c.openMu.Unlock()
	if !found {
		return nil
	}
	closeOp := v4.NfsArgop4{Argop: v4.OP_CLOSE, Opclose: &v4.CLOSE4args{Seqid: w.seq, OpenStateid: w.id}}
	_, err := c.call(ctx, putFH(h), closeOp)
	return err
}

func (c *Client) Write(ctx context.Context, h nfs3.Handle, offset uint64, b []byte) error {
	c.openMu.Lock()
	w, ok := c.writers[h]
	c.openMu.Unlock()
	if !ok {
		return nfs3.ErrChanged
	}
	for len(b) > 0 {
		part := b[:min(len(b), c.WriteSize)]
		op := v4.NfsArgop4{Argop: v4.OP_WRITE, Opwrite: &v4.WRITE4args{
			Stateid: w.id, Offset: v4.Offset4(offset), Stable: v4.FILE_SYNC4, Data: part}}
		res, err := c.call(ctx, putFH(h), op)
		if err != nil {
			return err
		}
		written := res[1].Opwrite.Resok4
		n := int(written.Count)
		if n < 1 || n > len(part) || written.Committed != v4.FILE_SYNC4 {
			return nfs3.ErrInvalid
		}
		offset += uint64(n)
		b = b[n:]
	}
	return nil
}

func (c *Client) Rename(ctx context.Context, parent nfs3.Handle, from, to string) error {
	if !nfs3.ValidName(from) || !nfs3.ValidName(to) {
		return nfs3.ErrUnsafe
	}
	op := v4.NfsArgop4{Argop: v4.OP_RENAME, Oprename: &v4.RENAME4args{Oldname: v4.Component4(from), Newname: v4.Component4(to)}}
	_, err := c.call(ctx, putFH(parent), v4.NfsArgop4{Argop: v4.OP_SAVEFH}, op)
	return err
}

func (c *Client) Remove(ctx context.Context, parent nfs3.Handle, name string) error {
	if !nfs3.ValidName(name) {
		return nfs3.ErrUnsafe
	}
	op := v4.NfsArgop4{Argop: v4.OP_REMOVE, Opremove: &v4.REMOVE4args{Target: v4.Component4(name)}}
	_, err := c.call(ctx, putFH(parent), op)
	return err
}

func (c *Client) Read(ctx context.Context, h nfs3.Handle, offset uint64, count int) ([]byte, bool, error) {
	if count <= 0 || count > c.ReadSize {
		return nil, false, nfs3.ErrInvalid
	}
	// Anonymous stateid requests no open/lock state. Access is still checked
	// with the selected RPC credential; the handle pins this exact object.
	op := v4.NfsArgop4{Argop: v4.OP_READ, Opread: &v4.READ4args{Offset: v4.Offset4(offset), Count: v4.Count4(count)}}
	res, err := c.call(ctx, putFH(h), op)
	if err != nil {
		return nil, false, err
	}
	r := res[1].Opread.Resok4
	if len(r.Data) > count || len(r.Data) == 0 && !r.Eof {
		return nil, false, nfs3.ErrInvalid
	}
	return r.Data, r.Eof, nil
}

func (c *Client) ReadDir(ctx context.Context, h nfs3.Handle, visit func(nfs3.Entry) error) error {
	args := &v4.READDIR4args{Dircount: 32 << 10, Maxcount: 128 << 10, AttrRequest: v4.Bitmap(statBits...)}
	for page := 0; page < 65536; page++ {
		prior := args.Cookie
		res, err := c.call(ctx, putFH(h), v4.NfsArgop4{Argop: v4.OP_READDIR, Opreaddir: args})
		if err != nil {
			return err
		}
		dir := res[1].Opreaddir.Resok4
		if page > 0 && dir.Cookieverf != args.Cookieverf {
			return nfs3.ErrChanged
		}
		args.Cookieverf = dir.Cookieverf
		for e := dir.Reply.Entries; e != nil; e = e.Nextentry {
			name := string(e.Name)
			if !nfs3.ValidName(name) {
				return nfs3.ErrUnsafe
			}
			args.Cookie = e.Cookie
			a, err := attributes(&e.Attrs)
			if err != nil {
				return err
			}
			if err = visit(nfs3.Entry{Name: name, Attr: a}); err != nil {
				return err
			}
		}
		if dir.Reply.Eof {
			return nil
		}
		if args.Cookie == 0 || args.Cookie == prior {
			return nfs3.ErrInvalid
		}
	}
	return nfs3.ErrInvalid
}
