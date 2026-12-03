package main

import (
	"context"
	"errors"
	"flag"
	"fmt"
	"os"
	"strings"

	"github.com/useteploy/teploy-observe/internal/upgrade"
)

func run(args []string) error {
	if len(args) == 0 {
		return errors.New("usage: observe-verify preflight|init|pin-root|install")
	}
	if args[0] == "protocol" && len(args) == 1 {
		fmt.Println(upgrade.ManifestSchema)
		return nil
	}
	fs := flag.NewFlagSet(args[0], flag.ContinueOnError)
	version := fs.String("version", "latest", "staging release version")
	installer := fs.String("installer", "", "path to the executing installer")
	if err := fs.Parse(args[1:]); err != nil {
		return err
	}
	if fs.NArg() != 0 {
		return errors.New("unexpected arguments")
	}
	pilot, err := upgrade.OpenPilot()
	if err != nil {
		return err
	}
	switch args[0] {
	case "preflight":
		return pilot.Preflight()
	case "pin-root":
		return pilot.PinRoot()
	case "init":
		return pilot.Init()
	case "install":
		if *installer == "" || strings.HasPrefix(*installer, "-") {
			return errors.New("staging requires a saved installer file")
		}
		return pilot.Install(context.Background(), *version, *installer)
	default:
		return errors.New("usage: observe-verify preflight|init|pin-root|install")
	}
}

func main() {
	if err := run(os.Args[1:]); err != nil {
		fmt.Fprintln(os.Stderr, "observe-verify:", err)
		os.Exit(1)
	}
}
