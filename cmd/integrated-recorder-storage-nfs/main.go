package main

import (
	"context"
	_ "embed"
	"encoding/json"
	"flag"
	"fmt"
	"io"
	"os"
	"os/signal"
	"syscall"
	"time"

	"github.com/integrated-recorder/storage.nfs/internal/provider"
	"github.com/integrated-recorder/storage.nfs/internal/storageproto"
)

//go:embed THIRD_PARTY_NOTICES.txt
var thirdPartyNotices string

func main() { os.Exit(run()) }
func run() int {
	socket := flag.String("socket", "", "private provider Unix socket")
	token := flag.String("token-file", "", "private provider token file")
	capacity := flag.Bool("capacity", false, "read NFS filesystem counters from configuration on stdin")
	licenses := flag.Bool("licenses", false, "show third-party license notices")
	showVersion := flag.Bool("version", false, "print provider version")
	flag.Parse()
	if flag.NArg() != 0 {
		return 2
	}
	if *licenses {
		if *capacity || *showVersion || *socket != "" || *token != "" {
			return 2
		}
		fmt.Print(thirdPartyNotices)
		return 0
	}
	if *showVersion && !*capacity && *socket == "" && *token == "" {
		fmt.Println(provider.Version)
		return 0
	}
	if *showVersion {
		return 2
	}
	ctx, stop := signal.NotifyContext(context.Background(), os.Interrupt, syscall.SIGTERM)
	defer stop()
	var pr provider.Provider
	defer pr.Close()
	if *capacity && *socket == "" && *token == "" {
		raw, err := io.ReadAll(io.LimitReader(os.Stdin, storageproto.MaxConfigBytes+1))
		var c storageproto.Config
		if err != nil || len(raw) > storageproto.MaxConfigBytes || json.Unmarshal(raw, &c) != nil || pr.Configure(ctx, c) != nil {
			return 2
		}
		probe, cancel := context.WithTimeout(ctx, 10*time.Second)
		defer cancel()
		result, err := pr.Capacity(probe)
		if err != nil || json.NewEncoder(os.Stdout).Encode(result) != nil {
			return 1
		}
		return 0
	}
	if *capacity || *socket == "" || *token == "" {
		return 2
	}
	err := storageproto.Serve(ctx, &pr, storageproto.ServeOptions{SocketPath: *socket, TokenFile: *token, MaxConcurrentReads: 4, ParentLiveness: os.Stdin})
	if err != nil && ctx.Err() == nil {
		fmt.Fprintln(os.Stderr, "NFS provider unavailable")
		return 1
	}
	return 0
}
