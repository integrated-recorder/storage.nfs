package nfs4

import (
	"bytes"
	"context"
	"net"
	"os"
	"testing"
	"time"

	"github.com/PlakarKorp/go-nfs/export"
	server4 "github.com/PlakarKorp/go-nfs/nfs4"
	"github.com/PlakarKorp/go-nfs/rpc"
	"github.com/PlakarKorp/go-nfs/vfs/memfs"
	"github.com/integrated-recorder/storage.nfs/internal/nfs3"
)

// serveMemoryExport runs a real NFS server on an ephemeral loopback port.
func serveMemoryExport(t *testing.T) (int, *memfs.FS) {
	t.Helper()
	fs := memfs.New(uint32(os.Getuid()), uint32(os.Getgid()))
	exports := &export.Table{}
	if err := exports.Add(&export.Export{Path: "/archive", FS: fs, Squash: export.SquashNone, Flavors: []export.Flavor{export.FlavorSys}}); err != nil {
		t.Fatal(err)
	}
	server := &server4.Server{Exports: exports}
	rpcServer := rpc.NewServer()
	server.Register(rpcServer)
	listener, err := net.Listen("tcp", "127.0.0.1:0")
	if err != nil {
		t.Fatal(err)
	}
	done := make(chan error, 1)
	go func() { done <- rpcServer.Serve(listener) }()
	t.Cleanup(func() {
		_ = rpcServer.Close()
		<-done
	})
	return listener.Addr().(*net.TCPAddr).Port, fs
}

func TestLoopbackArchiveLifecycle(t *testing.T) {
	for _, version := range []string{"4.0", "4.1", "4.2"} {
		t.Run(version, func(t *testing.T) {
			port, fs := serveMemoryExport(t)
			ctx, cancel := context.WithTimeout(context.Background(), 15*time.Second)
			defer cancel()
			c, err := connect(ctx, Config{Server: "127.0.0.1", Export: "/archive", Version: version, Security: "sys"}, port)
			if err != nil {
				t.Fatal(err)
			}
			defer c.Close()
			root, err := c.Attr(ctx, c.Root)
			if err != nil || root.Type != nfs3.Directory {
				t.Fatalf("root attributes: %+v, %v", root, err)
			}
			dir, err := c.Create(ctx, c.Root, "recordings", true)
			if err != nil {
				t.Fatal(err)
			}
			tmp, err := c.Create(ctx, dir, ".upload", false)
			if err != nil {
				t.Fatal(err)
			}
			if _, _, err := c.Lookup(ctx, dir, "recording"); err == nil {
				t.Fatal("published name exists before rename")
			}
			data := bytes.Repeat([]byte("archive data "), 20000)
			if err := c.Write(ctx, tmp, 0, data); err != nil {
				t.Fatal(err)
			}
			if err := c.Finish(ctx, tmp); err != nil {
				t.Fatal(err)
			}
			if err := c.Rename(ctx, dir, ".upload", "recording"); err != nil {
				t.Fatal(err)
			}
			h, attr, err := c.Lookup(ctx, dir, "recording")
			if err != nil || attr.Type != nfs3.Regular || attr.Size != uint64(len(data)) {
				t.Fatalf("published file: %+v, %v", attr, err)
			}
			var got []byte
			for {
				part, eof, err := c.Read(ctx, h, uint64(len(got)), nfs3.MaxChunk)
				if err != nil {
					t.Fatal(err)
				}
				got = append(got, part...)
				if eof {
					break
				}
				if len(got) >= len(data) || len(part) == 0 {
					t.Fatal("read did not reach EOF")
				}
			}
			if !bytes.Equal(got, data) {
				t.Fatalf("read %d bytes, want %d", len(got), len(data))
			}
			var names []string
			if err := c.ReadDir(ctx, dir, func(e nfs3.Entry) error {
				names = append(names, e.Name)
				return nil
			}); err != nil {
				t.Fatal(err)
			}
			if len(names) != 1 || names[0] != "recording" {
				t.Fatalf("directory entries: %v", names)
			}
			// A symlink is visible as a link; lookup must never traverse it.
			if _, _, err := fs.Symlink(ctx, fs.Root(), "link", "recordings", nil); err != nil {
				t.Fatal(err)
			}
			link, linkAttr, err := c.Lookup(ctx, c.Root, "link")
			if err != nil || linkAttr.Type == nfs3.Directory {
				t.Fatalf("symlink attributes: %+v, %v", linkAttr, err)
			}
			if _, _, err := c.Lookup(ctx, link, "recording"); err == nil {
				t.Fatal("lookup traversed a symlink")
			}
			if err := c.Remove(ctx, dir, "recording"); err != nil {
				t.Fatal(err)
			}
		})
	}
}
