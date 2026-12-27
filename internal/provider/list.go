package provider

import (
	"context"
	"errors"
	"sort"
	"strings"

	"github.com/integrated-recorder/storage.nfs/internal/nfs3"
	p "github.com/integrated-recorder/storage.nfs/internal/storageproto"
)

const (
	recordings        = "recordings/"
	maxDirectoryBytes = 48 << 20
	// The longest v1 key has 512 one-byte components plus two private parents.
	maxDepth = 514
)

var errListLimit = errors.New("NFS directory listing exceeds resource limit")

type directory struct {
	version version
	// A trailing slash makes directories sort after "a-" and before "a0".
	names []string
	bytes int
}
type continuation struct {
	prefix, cursor string
	roots          bool
	dirs           map[string]directory
}

type listing struct {
	*session
	*continuation
	budget int
}

func (l *listing) names(ctx context.Context, h nfs3.Handle, base string) (directory, error) {
	if d, ok := l.dirs[base]; ok {
		delete(l.dirs, base)
		if h == d.version.handle {
			a, err := l.Attr(ctx, h)
			if err != nil {
				return directory{}, err
			}
			if a == d.version.attr {
				return d, nil
			}
		}
	}
	a, err := l.Attr(ctx, h)
	if err != nil {
		return directory{}, err
	}
	d := directory{version: version{h, a}}
	err = l.ReadDir(ctx, h, func(e nfs3.Entry) error {
		if err := ctx.Err(); err != nil {
			return err
		}
		if strings.HasPrefix(e.Name, tempPrefix) || base == recordings && e.Name == private {
			return nil
		}
		name := e.Name
		if e.Attr.Type == nfs3.Directory {
			name += "/"
		} else if !regular(e.Attr) || l.roots {
			return nil
		}
		d.bytes += len(name) + 32
		if d.bytes > l.budget {
			return errListLimit
		}
		d.names = append(d.names, name)
		return nil
	})
	if err != nil {
		return directory{}, err
	}
	sort.Strings(d.names)
	return d, nil
}

func (l *listing) walkTree(ctx context.Context, h nfs3.Handle, base string, depth, retain int, out *[]p.ObjectEntry) error {
	if err := ctx.Err(); err != nil {
		return err
	}
	if depth > maxDepth {
		return errListLimit
	}
	var d directory
	if l.roots && base != recordings {
		// The header projection never enumerates payload or sidecar trees.
		d.names = []string{"recording.json"}
	} else {
		var err error
		d, err = l.names(ctx, h, base)
		if err != nil {
			return err
		}
	}
	l.budget -= d.bytes
	if l.budget < 0 {
		return errListLimit
	}
	defer func() { l.budget += d.bytes }()
	start := 0
	if tail, ok := strings.CutPrefix(l.cursor, base); ok {
		if i := strings.IndexByte(tail, '/'); i >= 0 {
			tail = tail[:i+1]
		}
		start = sort.SearchStrings(d.names, tail)
	}
	for _, entry := range d.names[start:] {
		if err := ctx.Err(); err != nil {
			return err
		}
		path := base + entry
		if base == "" && path == recordings {
			continue
		}
		isDir := strings.HasSuffix(entry, "/")
		if p.ValidateKey(strings.TrimSuffix(path, "/")) != nil {
			continue
		}
		if isDir {
			if !(strings.HasPrefix(path, l.prefix) || strings.HasPrefix(l.prefix, path)) || path < l.cursor && !strings.HasPrefix(l.cursor, path) {
				continue
			}
		} else if path <= l.cursor || !strings.HasPrefix(path, l.prefix) {
			continue
		}
		child, a, err := l.Lookup(ctx, h, strings.TrimSuffix(entry, "/"))
		if errors.Is(err, nfs3.ErrMissing) {
			continue
		}
		if err != nil {
			return err
		}
		if isDir && a.Type == nfs3.Directory {
			if err = l.walkTree(ctx, child, path, depth+1, retain, out); err != nil {
				return err
			}
		} else if !isDir && regular(a) {
			*out = append(*out, p.ObjectEntry{Key: path, Size: int64(a.Size)})
		}
		if len(*out) >= retain {
			if d.bytes > 0 {
				l.dirs[base] = d
			}
			return nil
		}
	}
	return nil
}

func (l *listing) subtree(ctx context.Context, source bool, limit int, items *[]p.ObjectEntry) error {
	base, rest := "", l.prefix
	var parts []string
	if source {
		base = recordings
		rest = strings.TrimPrefix(rest, base)
	} else {
		parts = []string{private, "other"}
	}
	if i := strings.LastIndexByte(rest, '/'); i >= 0 {
		base += rest[:i+1]
		parts = append(parts, strings.Split(rest[:i], "/")...)
	}
	if len(parts) > maxDepth {
		return errListLimit
	}
	h, err := l.session.walk(ctx, parts, false)
	if errors.Is(err, p.ErrNotFound) {
		return nil
	}
	if err != nil {
		return err
	}
	return l.walkTree(ctx, h, base, len(parts), len(*items)+limit+1, items)
}

func (pr *Provider) List(ctx context.Context, prefix, cursor string, limit int) (p.ListPage, error) {
	if p.ValidatePrefix(prefix) != nil || cursor != "" && p.ValidateKey(cursor) != nil {
		return p.ListPage{}, p.ErrInvalidKey
	}
	if limit < 1 || limit > p.MaxListLimit {
		return p.ListPage{}, p.ErrProtocol
	}
	s, err := pr.sessionFor(ctx)
	if err != nil {
		return p.ListPage{}, err
	}
	roots := prefix == recordings && p.RecordingRootsOnly(ctx)
	s.mu.Lock()
	c := s.listing
	s.listing = nil
	s.mu.Unlock()
	if cursor == "" || c == nil || c.prefix != prefix || c.cursor != cursor || c.roots != roots {
		c = &continuation{prefix: prefix, cursor: cursor, roots: roots, dirs: make(map[string]directory)}
	}
	l := listing{session: s, continuation: c, budget: maxDirectoryBytes}
	items := make([]p.ObjectEntry, 0, limit+1)
	if strings.HasPrefix(prefix, recordings) || strings.HasPrefix(recordings, prefix) {
		if err = l.subtree(ctx, true, limit, &items); err != nil {
			return p.ListPage{}, err
		}
	}
	if !strings.HasPrefix(prefix, recordings) {
		if err = l.subtree(ctx, false, limit, &items); err != nil {
			return p.ListPage{}, err
		}
	}
	sort.Slice(items, func(i, j int) bool { return items[i].Key < items[j].Key })
	page := p.ListPage{Items: items[:min(limit, len(items))]}
	if len(items) > limit {
		page.NextCursor = items[limit-1].Key
		c.cursor = page.NextCursor
		for _, dir := range c.dirs {
			l.budget -= dir.bytes
		}
		if l.budget >= 0 {
			s.mu.Lock()
			s.listing = c
			s.mu.Unlock()
		}
	}
	return page, nil
}
