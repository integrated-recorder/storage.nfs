package provider

import (
	"bytes"
	"encoding/json"
	"errors"
	"testing"

	p "github.com/integrated-recorder/storage.nfs/internal/storageproto"
)

func TestKerberosFormAndLegacyDefaults(t *testing.T) {
	var pr Provider
	cfg := p.Config{Values: map[string]json.RawMessage{"server": json.RawMessage(`"nas.example.org"`), "export": json.RawMessage(`"/recordings"`)}}
	if pr.Configure(t.Context(), cfg) != nil || pr.config.Version != "3" || pr.config.Security != "sys" {
		t.Fatal("old two-field configuration must still open as NFSv3 AUTH_SYS")
	}
	schema := pr.Descriptor().ConfigurationSchema
	controls := map[string]p.Field{}
	for _, f := range schema.Fields {
		controls[f.Key] = f
	}
	if string(controls["version"].Default) != `"3"` || string(controls["security"].Default) != `"sys"` || controls["username"].Control != "text" || controls["password"].Control != "secret" || len(controls["password"].Default) != 0 {
		t.Fatal("unexpected form contract")
	}
	cfg.Values["version"] = json.RawMessage(`"4.1"`)
	cfg.Values["security"] = json.RawMessage(`"krb5p"`)
	cfg.Values["username"] = json.RawMessage(`"recorder@EXAMPLE.ORG"`)
	cfg.Values["kdc"] = json.RawMessage(`"kdc.example.org"`)
	if pr.Configure(t.Context(), cfg) == nil {
		t.Fatal("missing secret accepted")
	}
	const sentinel = " temporary test input with spaces "
	cfg.Secrets = map[string]string{"password": sentinel}
	if pr.Configure(t.Context(), cfg) != nil || pr.config.Password != sentinel {
		t.Fatal("valid configuration rejected or password trimmed")
	}
	previous := pr.config
	for _, v := range []struct{ key, value string }{
		{"version", `"3"`}, {"version", `"4.3"`}, {"security", `"sys"`}, {"security", `"auto"`},
		{"username", `"recorder"`}, {"username", `"name@A@B"`}, {"username", `"../x@EXAMPLE.ORG"`},
		{"kdc", `"169.254.169.254"`}, {"kdc", `"1.1.1.1"`}, {"kdc", `"host:88"`},
		{"server", `"192.168.0.1"`}, {"server", `"shortname"`}, {"password", `"copy-in-values"`},
	} {
		old, ok := cfg.Values[v.key]
		cfg.Values[v.key] = json.RawMessage(v.value)
		err := pr.Configure(t.Context(), cfg)
		if !errors.Is(err, p.ErrProtocol) || pr.config != previous {
			t.Fatalf("incorrectly accepted %s override", v.key)
		}
		if ok {
			cfg.Values[v.key] = old
		} else {
			delete(cfg.Values, v.key)
		}
	}
	b, err := json.Marshal(pr.Descriptor())
	if err != nil || bytes.Contains(b, []byte(sentinel)) {
		t.Fatal("descriptor leaked credentials")
	}
	pr.Close()
	if pr.config != (Config{}) {
		t.Fatal("closed provider retained credentials")
	}
}
