package provider

import (
	"context"
	"encoding/json"
	"errors"
	"github.com/integrated-recorder/storage.nfs/internal/nfs3"
	p "github.com/integrated-recorder/storage.nfs/internal/storageproto"
	"slices"
	"testing"
)

var _ p.Provider = (*Provider)(nil)

func TestDescriptorAndConfigure(t *testing.T) {
	var pr Provider
	if err := p.ValidateDescriptor(pr.Descriptor()); err != nil {
		t.Fatal(err)
	}
	cfg := p.Config{Values: map[string]json.RawMessage{"server": json.RawMessage(`"nas.lan"`), "export": json.RawMessage(`"/exports/녹화"`), "directory": json.RawMessage(`"existing"`)}}
	if err := pr.Configure(t.Context(), cfg); err != nil {
		t.Fatal(err)
	}
	original := pr.config
	for k, v := range map[string]string{"server": `"169.254.169.254"`, "export": `"/foo/../bar"`, "mount": `"/tmp"`, "directory": `"/foo"`} {
		val, had := cfg.Values[k]
		cfg.Values[k] = json.RawMessage(v)
		if pr.Configure(t.Context(), cfg) == nil || pr.config != original {
			t.Fatalf("invalid %s changed configuration", k)
		}
		if had {
			cfg.Values[k] = val
		} else {
			delete(cfg.Values, k)
		}
	}
	cfg.Secrets = map[string]string{"token": "invalid"}
	if pr.Configure(t.Context(), cfg) == nil {
		t.Fatal("unexpected credentials accepted")
	}
}
func TestLegacyNamespacesAndSafety(t *testing.T) {
	for k, want := range map[string][]string{
		"recordings/id/recording.json": {"id", "recording.json"},
		"recordings/id/a/b/c":          {"id", "a", "b", "c"},
		"recording-deletions/id.json":  {"\x1f.ir-storage-local", "other", "recording-deletions", "id.json"},
		"recordings":                   {"\x1f.ir-storage-local", "other", "recordings"},
	} {
		if !slices.Equal(components(k), want) {
			t.Fatalf("mapping changed for %s", k)
		}
	}
	var pr Provider
	for _, k := range []string{"recordings/../k", "recordings/" + private + "/other/x", "/file", "recordings//k", "recordings/" + tempPrefix + "temp"} {
		if _, err := pr.Stat(t.Context(), k); !errors.Is(err, p.ErrInvalidKey) {
			t.Fatalf("invalid key passed validation %q", k)
		}
	}
	if _, _, err := pr.OpenRange(t.Context(), "k", 1, 1<<62); !errors.Is(err, p.ErrInvalidRange) {
		t.Error("range overflow")
	}
	if _, err := pr.List(t.Context(), "", "", 1001); err == nil {
		t.Error("oversized list")
	}
	if _, err := pr.List(t.Context(), "recordings/", "../a", 1); err == nil {
		t.Error("unsafe cursor")
	}
	for _, a := range []nfs3.Attr{{Type: 5, Links: 1}, {Type: 1, Links: 2}, {Type: 1, Links: 1, Size: uint64(p.MaxObjectBytes) + 1}} {
		if regular(a) {
			t.Error("unsafe entry accepted")
		}
	}
	ctx, cancel := context.WithCancel(t.Context())
	cancel()
	if _, err := pr.List(ctx, "", "", 2); !errors.Is(err, context.Canceled) {
		t.Fatal(err)
	}
}
