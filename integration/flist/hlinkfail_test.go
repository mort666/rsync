//go:build linux

package flist_test

import (
	"fmt"
	"io/fs"
	"maps"
	"os"
	"os/exec"
	"path/filepath"
	"slices"
	"strings"
	"syscall"
	"testing"
	"time"

	"github.com/gokrazy/rsync/internal/rsynctest"
	"github.com/gokrazy/rsync/rsyncclient"
	"github.com/gokrazy/rsync/rsynccmd"
	"github.com/gokrazy/rsync/rsyncd"
)

// failFS is a folder in which some files cannot be opened, or read.
type failFS struct {
	fs.FS
	open, read []string
}

func (f failFS) Open(name string) (fs.File, error) {
	if slices.Contains(f.open, name) {
		return nil, &fs.PathError{Op: "open", Path: name, Err: fs.ErrNotExist}
	}
	file, err := f.FS.Open(name)
	if err != nil || !slices.Contains(f.read, name) {
		return file, err
	}
	return failRead{file.(*os.File)}, nil
}

type failRead struct{ *os.File }

func (f failRead) Read([]byte) (int, error) { return 0, syscall.EIO }

// The members of a hard-link group must never be linked to a file that was
// not brought up to date: one the sender could not send, or one an option
// leaves alone. The next member is asked for, and the rest linked to it.
func TestHardLinkLeadMissing(t *testing.T) {
	when := time.Date(2020, 1, 1, 0, 0, 0, 0, time.UTC)
	src := t.TempDir()
	const content = "new content"
	b := filepath.Join(src, "b")
	if err := os.WriteFile(b, []byte(content), 0o644); err != nil {
		t.Fatal(err)
	}
	if err := os.Chtimes(b, when, when); err != nil {
		t.Fatal(err)
	}
	for _, name := range []string{"b2", "b3"} {
		if err := os.Link(b, filepath.Join(src, name)); err != nil {
			t.Fatal(err)
		}
	}
	const old, newer, longer = "old", "newer", "longer than the source"
	for _, tt := range []struct {
		name string
		fs   failFS
		dest map[string]string // what the destination has
		args []string
		want string // members with the source's content / with their own
		code int    // exit code from protocol 30
		// Below protocol 30 a second member that fails is noticed too late
		// to ask for a third.
		want29 string
	}{
		{name: "vanished", fs: failFS{open: []string{"b"}}, dest: map[string]string{"b": old}, want: "b2 b3/b", code: 24},
		{name: "vanished, nothing there", fs: failFS{open: []string{"b"}}, want: "b2 b3/", code: 24},
		{name: "two vanished", fs: failFS{open: []string{"b", "b2"}}, dest: map[string]string{"b": old}, want: "b3/b", code: 24, want29: "/b"},
		{name: "all vanished", fs: failFS{open: []string{"b", "b2", "b3"}}, dest: map[string]string{"b": old, "b3": old}, want: "/b b3", code: 24},
		{name: "unreadable", fs: failFS{read: []string{"b"}}, dest: map[string]string{"b": old}, want: "b2 b3/b", code: 23, want29: "/b"},
		{name: "two unreadable", fs: failFS{read: []string{"b", "b2"}}, dest: map[string]string{"b": old}, want: "b3/b", code: 23, want29: "/b"},
		{name: "all unreadable", fs: failFS{read: []string{"b", "b2", "b3"}}, dest: map[string]string{"b": old}, want: "/b", code: 23},
		{name: "vanished, ignore-existing", fs: failFS{open: []string{"b"}}, dest: map[string]string{"b2": old}, args: []string{"--ignore-existing"}, want: "b3/b2", code: 24},
		{name: "ignore-existing first", dest: map[string]string{"b": old}, args: []string{"--ignore-existing"}, want: "b2 b3/b"},
		{name: "ignore-existing second", dest: map[string]string{"b2": old}, args: []string{"--ignore-existing"}, want: "b b3/b2"},
		{name: "ignore-existing two", dest: map[string]string{"b": old, "b3": old}, args: []string{"--ignore-existing"}, want: "b2/b b3"},
		{name: "existing first", dest: map[string]string{"b": old}, args: []string{"--existing"}, want: "b/"},
		{name: "existing second", dest: map[string]string{"b2": old}, args: []string{"--existing"}, want: "b2/"},
		{name: "update", dest: map[string]string{"b": newer}, args: []string{"-u"}, want: "b2 b3/b"},
		{name: "append", dest: map[string]string{"b": longer}, args: []string{"--append"}, want: "b2 b3/b"},
	} {
		t.Run(tt.name, func(t *testing.T) {
			tt.fs.FS = os.DirFS(src)
			ts := rsynctest.New(t, []rsyncd.Module{{Name: "mod", FS: tt.fs}})
			protocols(t, func(t *testing.T, proto int) {
				args := append([]string{fmt.Sprintf("--protocol=%d", proto), "-rtH"}, tt.args...)
				for _, client := range []string{"stock", "gokrazy"} {
					if client == "stock" && (tt.code != 0 || !rsynctest.RsyncVersionAtLeast(t, "3.0")) {
						// Stock without incremental recursion leaves out the
						// members after one that failed, and before 3.0 also
						// after one that an option skips.
						continue
					}
					t.Run(client, func(t *testing.T) {
						dest := t.TempDir()
						for name, content := range tt.dest {
							p := filepath.Join(dest, name)
							if err := os.WriteFile(p, []byte(content), 0o644); err != nil {
								t.Fatal(err)
							}
							at := when.Add(-time.Hour)
							if content == newer {
								at = when.Add(time.Hour)
							}
							if err := os.Chtimes(p, at, at); err != nil {
								t.Fatal(err)
							}
						}
						var res *rsyncclient.Result
						var out string
						var err error
						done := make(chan struct{})
						go func() {
							defer close(done)
							if client == "stock" {
								out, err = stock(t, append(args, "rsync://localhost:"+ts.Port+"/mod/", dest+"/")...)
							} else {
								res, out, err = gokrazyRunResult(t, "localhost:"+ts.Port, "mod/", []string{dest}, nil, args...)
							}
						}()
						select {
						case <-done:
						case <-time.After(hangLimit):
							t.Fatal("the client hangs")
						}
						code := 0
						if ee, ok := err.(*exec.ExitError); ok {
							code = ee.ExitCode()
						} else if err != nil {
							t.Fatalf("%v\n%s", err, out)
						} else if res != nil {
							code = (&rsynccmd.Result{XferErrors: res.XferErrors, IOErrors: res.IOErrors}).ExitCode()
						}
						want, wantCode := tt.want, tt.code
						if proto < 30 {
							if tt.want29 != "" {
								want = tt.want29
							}
							if wantCode == 24 {
								wantCode = 23 // no MSG_IO_ERROR to tell them apart
							}
						}
						if code != wantCode {
							t.Errorf("exit %d, want %d:\n%s", code, wantCode, out)
						}

						groups := linkGroups(t, dest)
						var fresh, kept []string
						for _, name := range slices.Sorted(maps.Keys(groups)) {
							b, err := os.ReadFile(filepath.Join(dest, name))
							if err != nil {
								t.Fatal(err)
							}
							if string(b) == content {
								fresh = append(fresh, name)
							} else {
								kept = append(kept, name)
								if string(b) != tt.dest[name] || groups[name] != name {
									t.Errorf("%s: %q, linked with %q, want it left alone", name, b, groups[name])
								}
							}
						}
						for _, name := range fresh {
							if groups[name] != strings.Join(fresh, " ") {
								t.Errorf("%s: linked with %q, want %q", name, groups[name], fresh)
							}
						}
						if got := strings.Join(fresh, " ") + "/" + strings.Join(kept, " "); got != want {
							t.Errorf("up to date/left alone: %q, want %q", got, want)
						}
					})
				}
			})
		})
	}
}
