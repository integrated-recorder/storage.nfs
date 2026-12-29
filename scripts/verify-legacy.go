//go:build ignore

// Integration fixture built inside the pinned Core module. Run as UID/GID 10001.
package main

import (
	"bytes"
	"context"
	"crypto/rand"
	"crypto/sha256"
	"encoding/hex"
	"encoding/json"
	"fmt"
	"io"
	"os"
	"path/filepath"
	"strings"
	"time"

	"github.com/integrated-recorder/core/internal/storageproto"
)

func check(err error) {
	if err != nil {
		panic(err)
	}
}
func require(ok bool, message string) {
	if !ok {
		panic(message)
	}
}
func digest(b []byte) string {
	d := sha256.Sum256(b)
	return hex.EncodeToString(d[:])
}
func main() {
	require(os.Getuid() == 10001 && os.Getgid() == 10001, "fixture requires UID/GID 10001")
	require(len(os.Args) == 4 || len(os.Args) == 5, "usage: fixture binary export mounted-path [legacy-binary]")
	binary, export, mounted := os.Args[1], os.Args[2], os.Args[3]
	ctx, cancel := context.WithTimeout(context.Background(), 3*time.Minute)
	defer cancel()
	temp, err := os.MkdirTemp("", "ir-nfs-client-")
	check(err)
	defer os.RemoveAll(temp)
	token := make([]byte, 32)
	_, err = rand.Read(token)
	check(err)
	tokenPath := filepath.Join(temp, "token")
	check(os.WriteFile(tokenPath, []byte(hex.EncodeToString(token)), 0600))
	config, err := json.Marshal(export)
	check(err)
	legacy := storageproto.Config{Values: map[string]json.RawMessage{"server": json.RawMessage(`"127.0.0.1"`), "export": config}}
	source := binary
	if len(os.Args) == 5 {
		source = os.Args[4]
	}
	start := func(executable string, cfg storageproto.Config) *storageproto.Client {
		c, err := storageproto.Start(ctx, storageproto.StartOptions{Binary: executable, SocketPath: filepath.Join(temp, "provider.sock"), TokenFile: tokenPath})
		check(err)
		check(c.Configure(ctx, cfg))
		check(c.Probe(ctx))
		return c
	}
	c := start(source, legacy)
	defer func() { check(c.Close()) }()
	put := func(key string, b []byte) {
		info, err := c.Put(ctx, key, bytes.NewReader(b), int64(len(b)))
		check(err)
		require(info.Size == int64(len(b)) && info.SHA256 == digest(b), "put digest or size")
	}
	read := func(key string, expected []byte) {
		stream, info, err := c.Open(ctx, key)
		check(err)
		b, err := io.ReadAll(stream)
		check(err)
		check(stream.Close())
		require(bytes.Equal(b, expected) && info.SHA256 == digest(expected) && info.Size == int64(len(expected)), "read digest or size: "+key)
		stat, err := c.Stat(ctx, key)
		check(err)
		require(stat == info, "stat mismatch: "+key)
	}
	kernelRead := func(path string, expected []byte) {
		b, err := os.ReadFile(filepath.Join(mounted, path))
		check(err)
		require(digest(b) == digest(expected), "kernel digest mismatch: "+path)
	}
	const id = "abcdef0123456789abcdef0123456789"
	const prefix = "recordings/" + id + "/"
	objects := []struct {
		key, physical string
		body          []byte
	}{
		{prefix + "recording.json", id + "/recording.json", []byte(`{"id":"abcdef0123456789abcdef0123456789","title":"legacy"}`)},
		{prefix + "tracks/main/00000007.m4s", id + "/tracks/main/00000007.m4s", bytes.Repeat([]byte("legacy-segment-0123456789/"), 131072)},
		{prefix + "tracks/main/00000007.m4s.json", id + "/tracks/main/00000007.m4s.json", []byte(`{"sequence":7}`)},
		{prefix + "archive/v2/manifests/00000007.json", id + "/archive/v2/manifests/00000007.json", []byte(`{"sequence":7,"segments":[7]}`)},
	}
	for _, o := range objects {
		put(o.key, o.body)
		kernelRead(o.physical, o.body)
		read(o.key, o.body)
	}
	// Independently create a legacy file using the kernel NFS client.
	kernelKey := prefix + "tracks/main/00000008.m4s"
	kernelBody := bytes.Repeat([]byte("kernel-nfs/"), 8192)
	check(os.WriteFile(filepath.Join(mounted, id, "tracks/main/00000008.m4s"), kernelBody, 0600))
	read(kernelKey, kernelBody)
	privateKey := "recording-deletions/recording-42.json"
	privateBody := []byte("private deletion key fixture")
	put(privateKey, privateBody)
	kernelRead("\x1f.ir-storage-local/other/"+privateKey, privateBody)
	// Range read and complete atomic replacement.
	stream, info, err := c.OpenRange(ctx, objects[1].key, 123, 4096)
	check(err)
	chunk, err := io.ReadAll(stream)
	check(err)
	check(stream.Close())
	require(bytes.Equal(chunk, objects[1].body[123:123+4096]) && info.Size == int64(len(objects[1].body)) && info.SHA256 == digest(objects[1].body), "range mismatch")
	replacement := bytes.Repeat([]byte("replacement/"), 65536)
	put(objects[1].key, replacement)
	objects[1].body = replacement
	kernelRead(objects[1].physical, replacement)
	// A symlink in the private tree must never be followed for reads or writes.
	privateDir := filepath.Join(mounted, "\x1f.ir-storage-local", "other", "recording-deletions")
	check(os.Symlink("recording-42.json", filepath.Join(privateDir, "unsafe.json")))
	_, _, err = c.Open(ctx, "recording-deletions/unsafe.json")
	require(err != nil, "private symlink read accepted")
	_, err = c.Put(ctx, "recording-deletions/unsafe.json", bytes.NewReader([]byte("bad")), 3)
	require(err != nil, "private symlink write accepted")
	check(os.Remove(filepath.Join(privateDir, "unsafe.json")))
	// Small pages force continuation across multiple directory entries.
	seen := map[string]bool{}
	cursor := ""
	for {
		page, err := c.List(ctx, "recordings/", cursor, 2)
		check(err)
		for _, item := range page.Items {
			require(!seen[item.Key], "duplicate list entry")
			seen[item.Key] = true
		}
		if page.NextCursor == "" {
			break
		}
		require(page.NextCursor != cursor, "repeated cursor")
		cursor = page.NextCursor
	}
	require(len(seen) == len(objects)+1 && seen[kernelKey], "pagination count")
	for _, o := range objects {
		require(seen[o.key], "missing list entry")
	}
	roots, err := c.List(storageproto.WithRecordingRoots(ctx), "recordings/", "", 100)
	check(err)
	require(len(roots.Items) == 1 && roots.Items[0].Key == objects[0].key, "header projection included nested objects")
	deep := prefix + strings.Repeat("d/", 129) + "deep"
	put(deep, []byte("deep key"))
	page, err := c.List(ctx, prefix+"d/", "", 1)
	check(err)
	require(len(page.Items) == 1 && page.Items[0].Key == deep && page.NextCursor == "", "deep key listing")
	check(c.Delete(ctx, deep))
	check(c.Close())
	if source != binary {
		// Open the exact same bytes with the new encrypted transport. Never
		// relocate or rewrite files to adopt the existing v3 archive.
		password, e := os.ReadFile(os.Getenv("IR_NFS_PASSWORD_FILE"))
		check(e)
		settings := map[string]string{
			"version": "4.1", "security": "krb5p", "server": os.Getenv("IR_NFS_SERVER"),
			"export": os.Getenv("IR_NFS_EXPORT"), "username": os.Getenv("IR_NFS_PRINCIPAL"),
			"kdc": os.Getenv("IR_NFS_KDC"),
		}
		cfg := storageproto.Config{Values: map[string]json.RawMessage{}, Secrets: map[string]string{
			"password": strings.TrimSuffix(string(password), "\n"),
		}}
		for k, v := range settings {
			cfg.Values[k], err = json.Marshal(v)
			check(err)
		}
		c = start(binary, cfg)
		for _, o := range objects {
			read(o.key, o.body)
			kernelRead(o.physical, o.body)
		}
		read(privateKey, privateBody)
		read(kernelKey, kernelBody)
		newKey := prefix + "tracks/main/00000009.m4s"
		newBody := bytes.Repeat([]byte("NFSv4.1 Kerberos privacy/"), 65536)
		put(newKey, newBody)
		kernelRead(id+"/tracks/main/00000009.m4s", newBody)
		check(c.Close())
		c = start(binary, legacy)
		read(newKey, newBody)
		read(kernelKey, kernelBody)
		fmt.Println("Legacy v0.1.0 NFSv3 to krb5p to default NFSv3 round trip preserved archive bytes and new writes")
	} else {
		c = start(binary, legacy)
	}
	for _, o := range objects {
		read(o.key, o.body)
	}
	read(privateKey, privateBody)
	check(c.Delete(ctx, privateKey))
	_, err = os.Stat(filepath.Join(mounted, "\x1f.ir-storage-local", "other", privateKey))
	require(os.IsNotExist(err), "private deletion not visible to kernel")
	fmt.Println("NFSv3 legacy layout, UID/GID, digests, range, replace, private symlinks, pagination and restart passed")
}
