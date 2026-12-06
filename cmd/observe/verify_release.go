package main

import (
	"context"
	"fmt"
	"os"
	"strings"
	"time"

	"github.com/useteploy/teploy-observe/internal/upgrade"
)

const verifyReleaseUsage = "usage: observe verify-release [--root ROOT_JSON] DIR VERSION\n" +
	"       observe verify-release --print-root"

// runVerifyRelease authenticates a downloaded release directory with the same
// code path `observe upgrade` uses, for this binary's own platform archive.
// It only verifies; it never installs. --root substitutes a stable-channel
// root (used by the release gate with temporary keys); without it the
// embedded production root is used.
func runVerifyRelease(args []string) int {
	rootPath := ""
	var positional []string
	for i := 0; i < len(args); i++ {
		switch args[i] {
		case "--print-root":
			root, err := upgrade.StableRoot()
			if err != nil {
				fmt.Fprintln(os.Stderr, "verify-release:", err)
				return 1
			}
			fmt.Printf("root=%s channel=%s\n", root.Fingerprint(), root.Channel())
			return 0
		case "--root":
			if i+1 >= len(args) {
				fmt.Fprintln(os.Stderr, verifyReleaseUsage)
				return 2
			}
			rootPath = args[i+1]
			i++
		case "-h", "--help":
			fmt.Println(verifyReleaseUsage)
			return 0
		default:
			if strings.HasPrefix(args[i], "-") {
				fmt.Fprintln(os.Stderr, verifyReleaseUsage)
				return 2
			}
			positional = append(positional, args[i])
		}
	}
	if len(positional) != 2 {
		fmt.Fprintln(os.Stderr, verifyReleaseUsage)
		return 2
	}
	root, err := upgrade.StableRoot()
	if rootPath != "" {
		var data []byte
		data, err = os.ReadFile(rootPath)
		if err == nil {
			root, err = upgrade.ParseStableRoot(data)
		}
	}
	if err != nil {
		fmt.Fprintln(os.Stderr, "verify-release:", err)
		return 1
	}
	v, err := upgrade.ParseVersion(strings.TrimPrefix(positional[1], "v"))
	if err != nil {
		fmt.Fprintln(os.Stderr, "verify-release:", err)
		return 1
	}
	asset, err := upgrade.ArchiveName(v)
	if err != nil {
		fmt.Fprintln(os.Stderr, "verify-release:", err)
		return 1
	}
	sum, mode, err := upgrade.AuthenticateRelease(context.Background(), upgrade.DirSource(positional[0]), root, v, asset, time.Now())
	if err != nil {
		fmt.Fprintln(os.Stderr, "verify-release:", err)
		return 1
	}
	fmt.Printf("mode=%s root=%s asset=%s sha256=%x\n", mode, root.Fingerprint(), asset, sum)
	return 0
}
