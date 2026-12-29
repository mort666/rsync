//go:build linux

package flist_test

import (
	"bytes"
	"fmt"
	"io"
	"io/fs"
	"math/rand"
	"os"
	"os/exec"
	"path/filepath"
	"strings"
	"syscall"
	"testing"
	"testing/fstest"
	"time"

	"github.com/gokrazy/rsync/internal/rsynctest"
	"github.com/gokrazy/rsync/rsyncclient"
	"github.com/gokrazy/rsync/rsyncd"
)

// hangLimit is how long a transfer that takes well under a second may take.
const hangLimit = 20 * time.Second

// badFS is a module whose file b goes wrong once it is opened: reads fail
// from offset failAt on, or, with isDir, it has become a folder since the
// file list went out, or, with vanished, it has gone. With truncated it ends at failAt instead.
type badFS struct {
	fstest.MapFS
	failAt    int64
	isDir     bool
	vanished  bool
	truncated bool
	shrinks   bool // reads end at failAt, though Stat gives the old size
}

func (f badFS) Open(name string) (fs.File, error) {
	if name == "b" && f.vanished {
		return nil, &fs.PathError{Op: "open", Path: name, Err: fs.ErrNotExist}
	}
	if name == "b" && f.isDir {
		dir, err := f.MapFS.Open(".")
		return &badFile{File: dir, fs: f}, err
	}
	file, err := f.MapFS.Open(name)
	if err != nil || name != "b" {
		return file, err
	}
	return &badFile{File: file, fs: f}, nil
}

type badFile struct {
	fs.File
	fs  badFS
	off int64
}

type badInfo struct {
	fs.FileInfo
	size int64
}

func (i badInfo) Size() int64 { return i.size }

func (f *badFile) Stat() (fs.FileInfo, error) {
	fi, err := f.File.Stat()
	if err == nil && f.fs.truncated {
		fi = badInfo{fi, f.fs.failAt}
	}
	return fi, err
}

func (f *badFile) Seek(offset int64, whence int) (int64, error) {
	n, err := f.File.(io.Seeker).Seek(offset, whence)
	f.off = n
	return n, err
}

func (f *badFile) Read(p []byte) (int, error) {
	left := f.fs.failAt - f.off
	if left <= 0 {
		if f.fs.truncated || f.fs.shrinks {
			return 0, io.EOF
		}
		return 0, &fs.PathError{Op: "read", Path: "b", Err: syscall.EIO}
	}
	n, err := f.File.Read(p[:min(int64(len(p)), left)])
	f.off += int64(n)
	return n, err
}

// A file that cannot be read once the sender has announced it fails alone:
// the run ends with exit 23, every other file arrives, and what the
// destination had of the bad one stays as it was.
func TestSourceReadError(t *testing.T) {
	const size = 300_000
	content := make([]byte, size)
	rand.New(rand.NewSource(1)).Read(content)
	when := time.Date(2020, 1, 1, 0, 0, 0, 0, time.UTC)
	files := fstest.MapFS{}
	for _, name := range []string{"a", "b", "c", "d/e"} {
		files[name] = &fstest.MapFile{Data: content, Mode: 0o644, ModTime: when}
	}
	files["."] = &fstest.MapFile{Mode: fs.ModeDir | 0o755, ModTime: when}
	files["d"] = &fstest.MapFile{Mode: fs.ModeDir | 0o755, ModTime: when}
	// An old copy that shares most blocks, so that a delta is sent.
	old := bytes.Clone(content)
	copy(old[150_000:], "changed")

	for _, tt := range []struct {
		name  string
		fs    badFS
		basis []byte
		args  []string
		warn  bool // b is left out with a warning alone, as in rsync
	}{
		{name: "at once", fs: badFS{failAt: 0}},
		{name: "midway", fs: badFS{failAt: 100_000}},
		{name: "at once, delta", fs: badFS{failAt: 0}, basis: old},
		{name: "midway, delta", fs: badFS{failAt: 280_000}, basis: old},
		{name: "folder", fs: badFS{isDir: true}},
		{name: "vanished", fs: badFS{vanished: true}},
		{name: "folder, delta", fs: badFS{isDir: true}, basis: old},
		{name: "compressed", fs: badFS{failAt: 100_000}, args: []string{"-z"}},
		{name: "compressed delta", fs: badFS{failAt: 280_000}, basis: old, args: []string{"-z"}},
		{name: "checksum", fs: badFS{failAt: 100_000}, args: []string{"-c"}},
		{name: "checksum, delta", fs: badFS{failAt: 280_000}, basis: old, args: []string{"-c"}},
		{name: "append", fs: badFS{failAt: 100_000}, basis: content[:50_000], args: []string{"--append"}},
		{name: "append, prefix", fs: badFS{failAt: 10_000}, basis: content[:50_000], args: []string{"--append"}},
		{name: "append, diminished", fs: badFS{failAt: 100_000, truncated: true}, basis: content[:50_000], args: []string{"--append"}, warn: true},
		{name: "append, diminished below prefix", fs: badFS{failAt: 10_000, truncated: true}, basis: content[:50_000], args: []string{"--append"}, warn: true},
		{name: "shrinks, delta", fs: badFS{failAt: 280_000, shrinks: true}, basis: old},
	} {
		t.Run(tt.name, func(t *testing.T) {
			tt.fs.MapFS = files
			ts := rsynctest.New(t, []rsyncd.Module{{Name: "mod", FS: tt.fs}})
			protocols(t, func(t *testing.T, proto int) {
				args := append([]string{fmt.Sprintf("--protocol=%d", proto), "-rt"}, tt.args...)
				for _, client := range []string{"stock", "gokrazy"} {
					t.Run(client, func(t *testing.T) {
						dest := t.TempDir()
						if tt.basis != nil {
							if err := os.WriteFile(filepath.Join(dest, "b"), tt.basis, 0o644); err != nil {
								t.Fatal(err)
							}
						}
						var out string
						var err error
						var res *rsyncclient.Result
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
						if tt.warn {
							if err != nil || !strings.Contains(out, "skipped diminished file") {
								t.Errorf("%v, want a warning:\n%s", err, out)
							}
						} else if client == "stock" {
							if ee, ok := err.(*exec.ExitError); !ok || ee.ExitCode() != 23 && !(tt.fs.vanished && ee.ExitCode() == 24) {
								t.Errorf("%v, want exit 23:\n%s", err, out)
							}
						} else if err != nil || res.IOErrors == 0 && res.XferErrors == 0 {
							// gorsync exits 23 for either count.
							t.Errorf("%v, %+v, want a failed file:\n%s", err, res, out)
						}
						for _, name := range []string{"a", "c", "d/e"} {
							if got, err := os.ReadFile(filepath.Join(dest, name)); err != nil || !bytes.Equal(got, content) {
								t.Errorf("%s: %d bytes, %v, want it whole", name, len(got), err)
							}
						}
						// An append writes to the file itself.
						if !strings.HasPrefix(tt.name, "append") {
							got, err := os.ReadFile(filepath.Join(dest, "b"))
							if tt.basis == nil && err == nil {
								t.Errorf("b: %d bytes arrived, want no file", len(got))
							}
							if tt.basis != nil && !bytes.Equal(got, tt.basis) {
								t.Errorf("b: %d bytes, %v, want the old copy", len(got), err)
							}
						}
						left, err := filepath.Glob(filepath.Join(dest, ".b*"))
						if err != nil || len(left) > 0 {
							t.Errorf("temporary files left: %v %v", left, err)
						}
					})
				}
			})
		})
	}
}
