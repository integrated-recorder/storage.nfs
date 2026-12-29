// Package nfs4 implements the archive file-handle operations over NFSv4.
// It never mounts the export or follows server-directed referrals or layouts.
package nfs4

import (
	"context"
	"net"
	"net/netip"
	"strings"
	"sync"
	"time"
	"unicode"

	v4 "github.com/PlakarKorp/go-nfs/nfs4"
	"github.com/PlakarKorp/go-nfs/rpc"
	"github.com/PlakarKorp/go-nfs/rpc/gss"
	"github.com/go-krb5/krb5/client"
	"github.com/go-krb5/krb5/config"
	"github.com/go-krb5/krb5/iana/etypeID"

	"github.com/integrated-recorder/storage.nfs/internal/nfs3"
)

// Password comes only from the provider's secret map. Never format Config
// or propagate KDC, network or GSS error text across the provider boundary.
type Config struct {
	Server, Export, Directory string
	Version, Security         string
	Username, KDC, Password   string
}

func (c Config) Valid() bool {
	if !nfs3.ValidServer(c.Server) || !nfs3.ValidPath(c.Export, true) || !nfs3.ValidPath(c.Directory, false) {
		return false
	}
	switch c.Version {
	case "3", "4.0", "4.1", "4.2":
	default:
		return false
	}
	if c.Security == "sys" {
		// Prevent a missing selection from silently discarding credentials.
		return c.Username == "" && c.Password == "" && c.KDC == ""
	}
	if c.Version == "3" || (c.Security != "krb5" && c.Security != "krb5i" && c.Security != "krb5p") || c.Password == "" || !nfs3.ValidServer(c.KDC) {
		return false
	}
	// The authenticated name is nfs/<server>, never a reverse DNS guess.
	if _, err := netip.ParseAddr(c.Server); err == nil || !strings.Contains(c.Server, ".") {
		return false
	}
	user, realm, ok := strings.Cut(c.Username, "@")
	return ok && user != "" && !strings.ContainsAny(user, "/\\:") &&
		strings.IndexFunc(user, func(r rune) bool { return unicode.IsControl(r) || unicode.IsSpace(r) }) < 0 &&
		nfs3.ValidServer(realm) && strings.Trim(realm, ".0123456789") != ""
}

// KDC transport is pinned independently of the server address. No DNS SRV
// discovery, alternate realms, process-wide krb5.conf or credential cache.
type kdcDialer struct {
	endpoint string
	mu       sync.Mutex
	initial  context.Context
}

// Ticket renewals outlive the request that opened the archive. Stop retaining
// that request once both the TGT and the NFS service ticket are in memory.
func (d *kdcDialer) established() {
	d.mu.Lock()
	d.initial = nil
	d.mu.Unlock()
}

func (d *kdcDialer) Dial(network, addr string) (net.Conn, error) {
	if network != "tcp" || addr != d.endpoint {
		return nil, nfs3.ErrUnsafe
	}
	d.mu.Lock()
	ctx := d.initial
	d.mu.Unlock()
	if ctx == nil {
		ctx = context.Background()
	}
	dialer := net.Dialer{Timeout: 4 * time.Second}
	conn, err := dialer.DialContext(ctx, "tcp4", d.endpoint)
	if err != nil {
		return nil, err
	}
	// The library requires a concrete TCP connection and sets its own I/O
	// deadline. Cancellation must still interrupt an in-flight KDC exchange.
	context.AfterFunc(ctx, func() { _ = conn.Close() })
	return conn, nil
}

func credentials(ctx context.Context, c Config) (*client.Client, *gss.ClientAuth, error) {
	ip, err := nfs3.Resolve(ctx, c.KDC)
	if err != nil {
		return nil, nil, err
	}
	user, realm, _ := strings.Cut(c.Username, "@")
	addr := netip.AddrPortFrom(ip, 88).String()
	cfg := config.New()
	cfg.LibDefaults.DefaultRealm = realm
	cfg.LibDefaults.DNSCanonicalizeHostname = false
	cfg.LibDefaults.RDNS = false
	cfg.LibDefaults.UDPPreferenceLimit = 1
	types := []int32{etypeID.AES256_CTS_HMAC_SHA1_96, etypeID.AES128_CTS_HMAC_SHA1_96}
	cfg.LibDefaults.DefaultTktEnctypeIDs = types
	cfg.LibDefaults.DefaultTGSEnctypeIDs = types
	cfg.LibDefaults.PermittedEnctypeIDs = types
	cfg.Realms = []config.Realm{{Realm: realm, KDC: []string{addr}}}
	host := strings.ToLower(c.Server)
	cfg.DomainRealm[host] = realm
	dialer := &kdcDialer{endpoint: addr, initial: ctx}
	k := client.NewWithPassword(user, realm, c.Password, cfg, client.UseDialer(dialer))
	service := "nfs/" + host
	err = k.Login()
	if err == nil {
		_, _, err = k.GetServiceTicket(service)
	}
	dialer.established()
	if err != nil {
		k.Destroy()
		if ctx.Err() != nil {
			return nil, nil, ctx.Err()
		}
		return nil, nil, nfs3.ErrAccess
	}
	if err := ctx.Err(); err != nil {
		k.Destroy()
		return nil, nil, err
	}
	protection := map[string]rpc.RpcGssServiceT{
		"krb5":  rpc.RpcGssSvcNone,
		"krb5i": rpc.RpcGssSvcIntegrity,
		"krb5p": rpc.RpcGssSvcPrivacy,
	}
	auth, err := gss.NewClientAuth(gss.ClientConfig{
		Krb5: k, Service: service, Protection: protection[c.Security],
		Prog: v4.NFS4_PROGRAM, Vers: v4.NFS_V4, Timeout: rpcTimeout,
	})
	if err != nil {
		k.Destroy()
		return nil, nil, nfs3.ErrAccess
	}
	return k, auth, nil
}
