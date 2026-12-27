// Package provider maps opaque Storage Provider Protocol v1 keys to NFSv3.
// It deliberately has no recording, user, lease, or timeline model.
package provider

import (
	"context"
	"crypto/rand"
	"crypto/sha256"
	"encoding/hex"
	"encoding/json"
	"errors"
	"io"
	"strings"
	"sync"
	"time"

	"github.com/integrated-recorder/storage.nfs/internal/nfs3"
	p "github.com/integrated-recorder/storage.nfs/internal/storageproto"
)

const (
	Version = "0.1.0"
	// Same physical mapping as the bundled storage.local executable. These
	// control bytes are forbidden in logical keys, so aliases are impossible.
	private    = "\x1f.ir-storage-local"
	tempPrefix = "\x1f.ir-storage-local-tmp-"
)

type Config struct{ Server, Export, Directory string }

func (*Provider) Descriptor() p.Descriptor {
	field := func(name, label, description string, required bool, max int) p.Field {
		return p.Field{Key: name, Label: label, Description: description, Control: "text", Required: required, Constraints: &p.Constraints{MaxLength: &max}}
	}
	return p.Descriptor{ProtocolVersion: p.Version, ID: "nfs", Name: "NFSv3", Version: Version,
		ConfigurationSchema: p.Schema{Fields: []p.Field{
			field("server", "NFS server", "Private IPv4 address or hostname on a trusted network. Use the server address without a scheme or port.", true, 253),
			field("export", "Export path", "Absolute path exported by the server, for example /volume1/recordings. Do not use the Docker mount path.", true, 1024),
			field("directory", "Archive subdirectory", "Optional existing directory relative to the export. Leave empty to use the export root.", false, 1024),
		}},
		Capabilities: []string{p.CapabilityRead, p.CapabilityWrite, p.CapabilityStat, p.CapabilityList, p.CapabilityDelete, p.CapabilityRangeRead, p.CapabilityAtomicReplace}}
}

type Provider struct {
	mu      sync.Mutex
	config  Config
	session *session
}

type session struct {
	*nfs3.Client
	mu      sync.Mutex
	digests map[version]string
	listing *continuation
}

type version struct {
	handle nfs3.Handle
	attr   nfs3.Attr
}

func (pr *Provider) Configure(ctx context.Context, c p.Config) error {
	if err := ctx.Err(); err != nil {
		return err
	}
	if p.ValidateConfigForSchema(pr.Descriptor().ConfigurationSchema, c) != nil || len(c.Secrets) != 0 {
		return p.ErrProtocol
	}
	var config Config
	for k, v := range c.Values {
		var value string
		if json.Unmarshal(v, &value) != nil || strings.TrimSpace(value) != value {
			return p.ErrProtocol
		}
		switch k {
		case "server":
			config.Server = value
		case "export":
			config.Export = value
		case "directory":
			config.Directory = value
		default:
			return p.ErrProtocol
		}
	}
	if !nfs3.ValidServer(config.Server) || !nfs3.ValidPath(config.Export, true) || !nfs3.ValidPath(config.Directory, false) {
		return p.ErrProtocol
	}
	pr.mu.Lock()
	defer pr.mu.Unlock()
	if pr.session != nil {
		pr.session.Close()
		pr.session = nil
	}
	pr.config = config
	return nil
}
func (pr *Provider) sessionFor(ctx context.Context) (*session, error) {
	if err := ctx.Err(); err != nil {
		return nil, err
	}
	pr.mu.Lock()
	defer pr.mu.Unlock()
	if pr.session != nil && !pr.session.Stale() {
		return pr.session, nil
	}
	conf := pr.config
	if conf.Server == "" {
		return nil, p.ErrProtocol
	}
	c, err := nfs3.Connect(ctx, conf.Server, conf.Export, conf.Directory)
	if err != nil {
		return nil, err
	}
	if old := pr.session; old != nil {
		if !old.SameRoot(c) {
			c.Close()
			return nil, nfs3.ErrChanged
		}
		old.Close()
	}
	pr.session = &session{Client: c, digests: make(map[version]string)}
	return pr.session, nil
}
func (pr *Provider) Close() {
	pr.mu.Lock()
	defer pr.mu.Unlock()
	if pr.session != nil {
		pr.session.Close()
		pr.session = nil
	}
}
func (pr *Provider) Probe(ctx context.Context) error {
	s, err := pr.sessionFor(ctx)
	if err != nil {
		return err
	}
	a, err := s.Attr(ctx, s.Root)
	if err != nil {
		return err
	}
	if a.Type != nfs3.Directory {
		return nfs3.ErrUnsafe
	}
	return nil
}
func (pr *Provider) Capacity(ctx context.Context) (p.Capacity, error) {
	s, err := pr.sessionFor(ctx)
	if err != nil {
		return p.Capacity{}, err
	}
	t, f, a, err := s.Space(ctx)
	if err != nil {
		return p.Capacity{}, err
	}
	return p.Capacity{Blocks: t, Free: f, Available: a, BlockSize: 1}, nil
}

func components(key string) []string {
	if tail, ok := strings.CutPrefix(key, "recordings/"); ok {
		return strings.Split(tail, "/")
	}
	return append([]string{private, "other"}, strings.Split(key, "/")...)
}
func (s *session) walk(ctx context.Context, parts []string, create bool) (nfs3.Handle, error) {
	h := s.Root
	for _, name := range parts {
		child, a, err := s.Lookup(ctx, h, name)
		if create && errors.Is(err, nfs3.ErrMissing) {
			_, err = s.Create(ctx, h, name, true)
			if err != nil && !errors.Is(err, nfs3.ErrExists) {
				return "", err
			}
			child, a, err = s.Lookup(ctx, h, name)
		}
		if errors.Is(err, nfs3.ErrMissing) {
			return "", p.ErrNotFound
		}
		if err != nil {
			return "", err
		}
		if a.Type != nfs3.Directory {
			return "", nfs3.ErrUnsafe
		}
		h = child
	}
	return h, nil
}
func (s *session) parent(ctx context.Context, key string, create bool) (nfs3.Handle, string, error) {
	parts := components(key)
	h, err := s.walk(ctx, parts[:len(parts)-1], create)
	return h, parts[len(parts)-1], err
}
func regular(a nfs3.Attr) bool {
	return a.Type == nfs3.Regular && a.Links == 1 && a.Size <= uint64(p.MaxObjectBytes)
}
func (s *session) file(ctx context.Context, h nfs3.Handle, name string) (version, error) {
	f, a, err := s.Lookup(ctx, h, name)
	if errors.Is(err, nfs3.ErrMissing) {
		return version{}, p.ErrNotFound
	}
	if err != nil {
		return version{}, err
	}
	if !regular(a) {
		return version{}, nfs3.ErrUnsafe
	}
	return version{f, a}, nil
}

func (s *session) invalidate() {
	s.mu.Lock()
	defer s.mu.Unlock()
	s.listing = nil
}
func (pr *Provider) Put(ctx context.Context, key string, in io.Reader, size int64) (p.ObjectInfo, error) {
	if err := p.ValidateKey(key); err != nil {
		return p.ObjectInfo{}, err
	}
	if in == nil || size < 0 || size > p.MaxObjectBytes {
		return p.ObjectInfo{}, p.ErrProtocol
	}
	s, err := pr.sessionFor(ctx)
	if err != nil {
		return p.ObjectInfo{}, err
	}
	defer s.invalidate()
	parent, leaf, err := s.parent(ctx, key, true)
	if err != nil {
		return p.ObjectInfo{}, err
	}
	if _, err = s.file(ctx, parent, leaf); err != nil && !errors.Is(err, p.ErrNotFound) {
		return p.ObjectInfo{}, err
	}
	var nonce [16]byte
	if _, err = rand.Read(nonce[:]); err != nil {
		return p.ObjectInfo{}, err
	}
	name := tempPrefix + hex.EncodeToString(nonce[:])
	h, err := s.Create(ctx, parent, name, false)
	if err != nil {
		return p.ObjectInfo{}, err
	}
	published := false
	defer func() {
		if !published {
			cleanup, cancel := context.WithTimeout(context.Background(), 2*time.Second)
			defer cancel()
			// A lost rename response is ambiguous. Never delete the canonical key.
			if tmp, _, e := s.Lookup(cleanup, parent, name); e == nil && tmp == h {
				_ = s.Remove(cleanup, parent, name)
			}
		}
	}()
	sum := sha256.New()
	buf := make([]byte, s.WriteSize)
	for off := int64(0); off < size; {
		if err = ctx.Err(); err != nil {
			return p.ObjectInfo{}, err
		}
		next := buf[:min(int64(len(buf)), size-off)]
		if _, err = io.ReadFull(in, next); err != nil {
			return p.ObjectInfo{}, p.ErrProtocol
		}
		if err = s.Write(ctx, h, uint64(off), next); err != nil {
			return p.ObjectInfo{}, err
		}
		sum.Write(next)
		off += int64(len(next))
	}
	var end [1]byte
	if n, e := in.Read(end[:]); n != 0 || e != io.EOF {
		return p.ObjectInfo{}, p.ErrProtocol
	}
	tmp, err := s.file(ctx, parent, name)
	if err != nil {
		return p.ObjectInfo{}, err
	}
	if tmp.handle != h || int64(tmp.attr.Size) != size {
		return p.ObjectInfo{}, nfs3.ErrChanged
	}
	if err = ctx.Err(); err != nil {
		return p.ObjectInfo{}, err
	}
	if err = s.Rename(ctx, parent, name, leaf); err != nil {
		return p.ObjectInfo{}, err
	}
	published = true
	return p.ObjectInfo{Size: size, SHA256: hex.EncodeToString(sum.Sum(nil))}, nil
}

func (pr *Provider) Delete(ctx context.Context, key string) error {
	if err := p.ValidateKey(key); err != nil {
		return err
	}
	s, err := pr.sessionFor(ctx)
	if err != nil {
		return err
	}
	defer s.invalidate()
	h, leaf, err := s.parent(ctx, key, false)
	if err == nil {
		_, err = s.file(ctx, h, leaf)
	}
	if errors.Is(err, p.ErrNotFound) {
		return nil
	}
	if err != nil {
		return err
	}
	if err = s.Remove(ctx, h, leaf); errors.Is(err, nfs3.ErrMissing) {
		return nil
	}
	return err
}
