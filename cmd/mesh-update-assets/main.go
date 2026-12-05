package main

import (
	"context"
	"errors"
	"fmt"
	"os"

	"github.com/shaul/mesh/internal/release"
	"github.com/shaul/mesh/internal/update/local"
)

func main() {
	if err := run(context.Background(), os.Args[1:]); err != nil {
		_, _ = fmt.Fprintln(os.Stderr, err)
		os.Exit(1)
	}
}

func run(ctx context.Context, args []string) error {
	if len(args) != 4 {
		return errors.New("usage: mesh-update-assets prepare|verify TAG ARCHIVES_DIR ASSETS_DIR")
	}
	switch args[0] {
	case "prepare":
		if err := local.PrepareAssets(ctx, args[1], args[2], args[3]); err != nil {
			return fmt.Errorf("prepare signed release inputs: %w", err)
		}
	case "verify":
		key, err := release.ParseUpdatePublicKey(os.Getenv("MESH_UPDATE_PUBLIC_KEY"))
		if err != nil {
			return fmt.Errorf("read MESH_UPDATE_PUBLIC_KEY: %w", err)
		}
		if err := local.VerifyAssets(ctx, key, args[1], args[2], args[3]); err != nil {
			return fmt.Errorf("verify signed release assets: %w", err)
		}
	default:
		return fmt.Errorf("unknown update asset action %q", args[0])
	}
	return nil
}
