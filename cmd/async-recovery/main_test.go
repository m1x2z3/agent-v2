package main

import (
	"bytes"
	"context"
	"strings"
	"testing"
)

func TestParseArgumentsRejectsInvalidTargets(t *testing.T) {
	for _, args := range [][]string{
		{"reconcile"},
		{"inspect", "--tenant-id", "tenant-a"},
		{"scan", "--tenant-id", "tenant-a", "--run-id", "run-a"},
		{"scan", "--idle-threshold", "0s"},
		{"unknown"},
	} {
		if _, err := parseArguments(args); err == nil {
			t.Fatalf("parseArguments(%v) accepted invalid arguments", args)
		}
	}
}

func TestHelpAndArgumentErrorsHappenBeforeDependencies(t *testing.T) {
	var output bytes.Buffer
	if err := run(context.Background(), []string{"--help"}, &output); err != nil ||
		!strings.Contains(output.String(), "async-recovery scan") {
		t.Fatalf("help output = %q, err = %v", output.String(), err)
	}
	if err := run(context.Background(), []string{"reconcile"}, &output); err == nil {
		t.Fatal("missing target unexpectedly reached dependency setup")
	}
}
