//go:build linux

package flist_test

import (
	"bytes"
	"fmt"
	"math/rand"
	"os"
	"path/filepath"
	"testing"

	"github.com/gokrazy/rsync/internal/rsynctest"
)

// A file the destination does not have goes across whole with --append. The
// gokrazy sender used to announce a block count of its own, which the receiver
// took for data it had: stock rsync wrote the file at twice its size and
// exited 0.
func TestAppendNewFile(t *testing.T) {
	content := make([]byte, 300_000)
	rand.New(rand.NewSource(1)).Read(content)
	src := t.TempDir()
	if err := os.WriteFile(filepath.Join(src, "f"), content, 0o644); err != nil {
		t.Fatal(err)
	}
	ts := rsynctest.New(t, rsynctest.InteropModule(src))
	protocols(t, func(t *testing.T, proto int) {
		p := fmt.Sprintf("--protocol=%d", proto)
		for name, pull := range map[string]func(t *testing.T, dest string) (string, error){
			"stock": func(t *testing.T, dest string) (string, error) {
				return stock(t, p, "-rt", "--append", "rsync://localhost:"+ts.Port+"/interop/", dest+"/")
			},
			"gokrazy": func(t *testing.T, dest string) (string, error) {
				return gokrazyRun(t, "localhost:"+ts.Port, "interop/", []string{dest}, nil, p, "-rt", "--append")
			},
		} {
			t.Run(name, func(t *testing.T) {
				dest := t.TempDir()
				if out, err := pull(t, dest); err != nil {
					t.Errorf("%v\n%s", err, out)
				}
				if got, err := os.ReadFile(filepath.Join(dest, "f")); err != nil || !bytes.Equal(got, content) {
					t.Errorf("f: %d bytes, %v, want the source's %d", len(got), err, len(content))
				}
			})
		}
	})
}
