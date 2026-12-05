// Command signed-successor-signer holds a throwaway release key for the
// installed update proof: keygen writes a private seed and prints the public
// key that fixture builds embed, and sign signs a manifest with that seed.
package main

import (
	"crypto/ed25519"
	"crypto/rand"
	"encoding/base64"
	"errors"
	"fmt"
	"io"
	"os"
	"strings"
)

func main() {
	if err := run(os.Args[1:]); err != nil {
		fmt.Fprintln(os.Stderr, err)
		os.Exit(1)
	}
}

func run(args []string) error {
	if len(args) != 2 {
		return errors.New("usage: signed-successor-signer keygen|sign KEYFILE")
	}
	switch args[0] {
	case "keygen":
		return keygen(args[1])
	case "sign":
		return sign(args[1])
	default:
		return fmt.Errorf("unknown action %q", args[0])
	}
}

func keygen(path string) error {
	public, private, err := ed25519.GenerateKey(rand.Reader)
	if err != nil {
		return fmt.Errorf("generate fixture key: %w", err)
	}
	seed := base64.StdEncoding.EncodeToString(private.Seed())
	if err := os.WriteFile(path, []byte(seed+"\n"), 0o600); err != nil { //nolint:gosec // the proof passes its own private fixture key path
		return fmt.Errorf("write fixture key: %w", err)
	}
	return printFixtureValue(public)
}

func sign(path string) error {
	encoded, err := os.ReadFile(path) //nolint:gosec // the proof passes its own private fixture key
	if err != nil {
		return fmt.Errorf("read fixture key: %w", err)
	}
	seed, err := base64.StdEncoding.DecodeString(strings.TrimSpace(string(encoded)))
	if err != nil || len(seed) != ed25519.SeedSize {
		return errors.New("fixture key must hold one base64 Ed25519 seed")
	}
	manifest, err := io.ReadAll(os.Stdin)
	if err != nil {
		return fmt.Errorf("read fixture manifest: %w", err)
	}
	return printFixtureValue(ed25519.Sign(ed25519.NewKeyFromSeed(seed), manifest))
}

func printFixtureValue(data []byte) error {
	if _, err := fmt.Fprintln(os.Stdout, base64.StdEncoding.EncodeToString(data)); err != nil {
		return fmt.Errorf("write fixture output: %w", err)
	}
	return nil
}
