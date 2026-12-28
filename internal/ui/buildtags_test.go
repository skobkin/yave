package ui

import (
	"os"
	"os/exec"
	"slices"
	"strings"
	"testing"
)

// Package-manager builds must not contain the self-update code, even though
// they use the update dialog. An import in the wrong file fails here.
func TestNoSelfUpdateKeepsPackageOutOfBuildGraph(t *testing.T) {
	const selfUpdatePackage = "github.com/skobkin/go4updates/selfupdate"

	graph := func(tags string) []string {
		cmd := exec.Command("go", "list", "-deps", "-tags", tags, ".") // #nosec G204 -- constant arguments
		// As in CI: listing needs no C toolchain.
		cmd.Env = append(os.Environ(), "CGO_ENABLED=0")
		out, err := cmd.Output()
		if err != nil {
			t.Fatalf("list the build graph for tags %q: %v", tags, err)
		}
		return strings.Fields(string(out))
	}

	if slices.Contains(graph("no_selfupdate"), selfUpdatePackage) {
		t.Fatalf("the no_selfupdate build contains %s", selfUpdatePackage)
	}
	// Proves the check above can fail.
	if !slices.Contains(graph(""), selfUpdatePackage) {
		t.Fatalf("the default build lost %s", selfUpdatePackage)
	}
}
