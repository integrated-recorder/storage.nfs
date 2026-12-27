package provider

import (
	"context"
	"crypto/sha256"
	"encoding/hex"
	"io"

	"github.com/integrated-recorder/storage.nfs/internal/nfs3"
	p "github.com/integrated-recorder/storage.nfs/internal/storageproto"
)

// The object version is a file handle and its attributes, never just a path.
// A replacement cannot silently redirect an in-flight stream to the new file.
type stream struct {
	ctx      context.Context
	s        *session
	v        version
	off, end int64
	pending  []byte
}

func (r *stream) Close() error { r.pending = nil; r.s = nil; return nil }

func (r *stream) Read(buf []byte) (int, error) {
	if r.s == nil {
		return 0, p.ErrClosed
	}
	if err := r.ctx.Err(); err != nil {
		return 0, err
	}
	if len(buf) == 0 {
		return 0, nil
	}
	if len(r.pending) == 0 {
		if r.off == r.end {
			return 0, io.EOF
		}
		n := min(r.end-r.off, int64(r.s.ReadSize))
		b, eof, err := r.s.Read(r.ctx, r.v.handle, uint64(r.off), int(n))
		if err != nil {
			return 0, err
		}
		next := r.off + int64(len(b))
		if len(b) == 0 || next > r.end || eof && uint64(next) != r.v.attr.Size {
			return 0, nfs3.ErrChanged
		}
		if next == r.end {
			// Verify before releasing the final block: an HTTP client may stop
			// reading at Content-Length without checking a trailing error.
			a, e := r.s.Attr(r.ctx, r.v.handle)
			if e != nil {
				return 0, e
			}
			if a != r.v.attr {
				return 0, nfs3.ErrChanged
			}
		}
		r.pending = b
		r.off = next
	}
	n := copy(buf, r.pending)
	r.pending = r.pending[n:]
	return n, nil
}

func (s *session) remember(v version, digest string) {
	s.mu.Lock()
	defer s.mu.Unlock()
	if len(s.digests) >= 4096 {
		clear(s.digests)
	}
	s.digests[v] = digest
}
func (pr *Provider) describe(ctx context.Context, key string) (*stream, p.ObjectInfo, error) {
	if err := p.ValidateKey(key); err != nil {
		return nil, p.ObjectInfo{}, err
	}
	s, err := pr.sessionFor(ctx)
	if err != nil {
		return nil, p.ObjectInfo{}, err
	}
	parent, name, err := s.parent(ctx, key, false)
	if err != nil {
		return nil, p.ObjectInfo{}, err
	}
	v, err := s.file(ctx, parent, name)
	if err != nil {
		return nil, p.ObjectInfo{}, err
	}
	r := &stream{ctx: ctx, s: s, v: v, end: int64(v.attr.Size)}
	s.mu.Lock()
	digest, ok := s.digests[v]
	s.mu.Unlock()
	if !ok {
		sum := sha256.New()
		if _, err := io.Copy(sum, r); err != nil {
			return nil, p.ObjectInfo{}, err
		}
		digest = hex.EncodeToString(sum.Sum(nil))
		s.remember(v, digest)
		r.off = 0
	}
	return r, p.ObjectInfo{Size: r.end, SHA256: digest}, nil
}
func (pr *Provider) Stat(ctx context.Context, key string) (p.ObjectInfo, error) {
	_, info, err := pr.describe(ctx, key)
	return info, err
}
func (pr *Provider) Open(ctx context.Context, key string) (io.ReadCloser, p.ObjectInfo, error) {
	r, i, err := pr.describe(ctx, key)
	if err != nil {
		return nil, p.ObjectInfo{}, err
	}
	return r, i, nil
}
func (pr *Provider) OpenRange(ctx context.Context, key string, off, length int64) (io.ReadCloser, p.ObjectInfo, error) {
	if off < 0 || length <= 0 || off > p.MaxObjectBytes-length {
		return nil, p.ObjectInfo{}, p.ErrInvalidRange
	}
	r, i, err := pr.describe(ctx, key)
	if err != nil {
		return nil, p.ObjectInfo{}, err
	}
	if off > i.Size || length > i.Size-off {
		return nil, p.ObjectInfo{}, p.ErrInvalidRange
	}
	r.off, r.end = off, off+length
	return r, i, nil
}
