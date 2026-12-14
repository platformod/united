// SPDX-License-Identifier: MPL-2.0

package main

import (
	"bytes"
	"context"
	"strings"
	"testing"
)

// TestDevSeedRefusesWithoutDev proves the fixture cannot run in a normal
// process, even when the rest of the serve environment is present.
func TestDevSeedRefusesWithoutDev(t *testing.T) {
	t.Setenv(devSeedEnv, "")

	err := runDevSeed(context.Background(), &bytes.Buffer{}, nil, devSeedGroup)
	if err == nil {
		t.Fatal("runDevSeed() error = nil, want a DEV guard failure")
	}

	if !strings.Contains(err.Error(), "DEV=true") {
		t.Fatalf("runDevSeed() error = %q, want it to name DEV=true", err)
	}
}

// TestDevSeedIsHidden proves the development fixture stays out of help output.
func TestDevSeedIsHidden(t *testing.T) {
	if !newDevSeedCommand(nil).Hidden {
		t.Fatal("newDevSeedCommand().Hidden = false, want true")
	}
}
