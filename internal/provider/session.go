package provider

import (
	"context"

	"github.com/integrated-recorder/storage.nfs/internal/nfs3"
	"github.com/integrated-recorder/storage.nfs/internal/nfs4"
)

// Keep all archive key mapping, listing and atomic publish logic shared.
// Only the wire protocol and the v4 open state differ.
type filesystem interface {
	Attr(context.Context, nfs3.Handle) (nfs3.Attr, error)
	Lookup(context.Context, nfs3.Handle, string) (nfs3.Handle, nfs3.Attr, error)
	Create(context.Context, nfs3.Handle, string, bool) (nfs3.Handle, error)
	Write(context.Context, nfs3.Handle, uint64, []byte) error
	Finish(context.Context, nfs3.Handle) error
	Rename(context.Context, nfs3.Handle, string, string) error
	Remove(context.Context, nfs3.Handle, string) error
	Read(context.Context, nfs3.Handle, uint64, int) ([]byte, bool, error)
	ReadDir(context.Context, nfs3.Handle, func(nfs3.Entry) error) error
	Space(context.Context) (uint64, uint64, uint64, error)
	Close()
	Stale() bool
}

func openSession(ctx context.Context, cfg Config) (*session, error) {
	s := &session{digests: make(map[version]string)}
	if cfg.Version == "3" {
		c, err := nfs3.Connect(ctx, cfg.Server, cfg.Export, cfg.Directory)
		if err != nil {
			return nil, err
		}
		s.filesystem, s.Root, s.ReadSize, s.WriteSize = c, c.Root, c.ReadSize, c.WriteSize
	} else {
		c, err := nfs4.Connect(ctx, cfg)
		if err != nil {
			return nil, err
		}
		s.filesystem, s.Root, s.ReadSize, s.WriteSize = c, c.Root, c.ReadSize, c.WriteSize
	}
	return s, nil
}

func (s *session) sameRoot(next *session) bool {
	switch c := s.filesystem.(type) {
	case *nfs3.Client:
		other, ok := next.filesystem.(*nfs3.Client)
		return ok && c.SameRoot(other)
	case *nfs4.Client:
		other, ok := next.filesystem.(*nfs4.Client)
		return ok && c.SameRoot(other)
	}
	return false
}
