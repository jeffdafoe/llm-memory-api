package main

import (
	"slices"
	"strings"
	"testing"
)

// The passphrase must not reach the child's command line, which other
// local users can read; it goes through the environment instead.
func TestBuildChildArgsOmitsPassphrase(t *testing.T) {
	opts := &options{configPath: "a.json", topic: "t", others: []string{"work"}, passphrase: "s3cret"}
	args := buildChildArgs("create", opts)
	for _, a := range args {
		if a == "--passphrase" || strings.Contains(a, "s3cret") {
			t.Fatalf("passphrase on child command line: %v", args)
		}
	}
}

func TestChildEnvCarriesPassphrase(t *testing.T) {
	parent := []string{"PATH=/bin", passphraseEnv + "=inherited"}

	env := childEnv(parent, "s3cret")
	if !slices.Contains(env, passphraseEnv+"=s3cret") || slices.Contains(env, passphraseEnv+"=inherited") {
		t.Fatalf("env = %v", env)
	}

	// No --passphrase: an inherited value must not reach the child, where
	// it would override the passphrase from --config.
	env = childEnv(parent, "")
	for _, kv := range env {
		if strings.HasPrefix(kv, passphraseEnv+"=") {
			t.Fatalf("inherited passphrase passed on: %v", env)
		}
	}
	if !slices.Contains(env, "PATH=/bin") {
		t.Fatalf("other variables dropped: %v", env)
	}
}
