// Package replicas_test runs several real vibemon serve processes on one PostgreSQL, each behind a
// proxy of its own that can cut it off, against a stand-in provider. The processes come from a binary
// built here with the tag replicatest, which closes the keychain and makes the stand-in the only
// provider; each starts with an environment made from nothing, a temporary home and made-up accounts.
package replicas_test

import (
	"fmt"
	"os"
	"os/exec"
	"path/filepath"
	"strconv"
	"testing"

	"github.com/mxcd/vibemon/internal/testdatabase"
)

// program is the vibemon every replica runs, built with the tag replicatest.
var program string

// together bounds the scenarios that run side by side, each with its own processes. A machine that is
// busy takes fewer: VIBEMON_REPLICAS_PARALLEL sets the number.
var together = make(chan struct{}, sideBySide())

func sideBySide() int {
	if n, err := strconv.Atoi(os.Getenv("VIBEMON_REPLICAS_PARALLEL")); err == nil && n > 0 {
		return n
	}
	return 6
}

func TestMain(m *testing.M) { os.Exit(run(m)) }

func run(m *testing.M) int {
	dir, err := os.MkdirTemp("", "vibemon-replicas-")
	if err != nil {
		fmt.Fprintln(os.Stderr, err)
		return 1
	}
	defer func() { _ = os.RemoveAll(dir) }()
	program = filepath.Join(dir, "vibemon")
	build := exec.Command("go", "build", "-p", "2", "-tags", "replicatest", "-o", program, "./cmd/vibemon")
	build.Dir = filepath.Join("..", "..")
	if out, err := build.CombinedOutput(); err != nil {
		fmt.Fprintf(os.Stderr, "build vibemon: %v\n%s", err, out)
		return 1
	}
	return testdatabase.Main(m).Run()
}

// scenario runs the test beside the others, as far as together allows.
func scenario(t *testing.T) {
	t.Helper()
	t.Parallel()
	together <- struct{}{}
	t.Cleanup(func() { <-together })
}
