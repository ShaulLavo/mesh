package main

import (
	"crypto/ed25519"
	"crypto/rand"
	"encoding/base64"
	"fmt"
	"io"
	"os"
)

func main() {
	if err := signManifest(); err != nil {
		fmt.Fprintln(os.Stderr, err)
		os.Exit(1)
	}
}

func signManifest() error {
	manifest, err := io.ReadAll(os.Stdin)
	if err != nil {
		return fmt.Errorf("read fixture manifest: %w", err)
	}
	public, private, err := ed25519.GenerateKey(rand.Reader)
	if err != nil {
		return fmt.Errorf("generate fixture key: %w", err)
	}
	_, err = fmt.Fprintln(os.Stdout, base64.StdEncoding.EncodeToString(public),
		base64.StdEncoding.EncodeToString(ed25519.Sign(private, manifest)))
	if err != nil {
		return fmt.Errorf("write fixture signature: %w", err)
	}
	return nil
}
