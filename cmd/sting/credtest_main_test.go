// SPDX-License-Identifier: MIT

package main

import (
	"os"
	"testing"

	"github.com/skaphos/sting/internal/credtest"
)

// TestMain confines the command to a throwaway home/config directory and the
// in-memory mock keyring, so no test reads a real stored credential.
func TestMain(m *testing.M) { os.Exit(credtest.Main(m)) }
