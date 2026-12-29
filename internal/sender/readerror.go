package sender

import (
	"errors"
	"fmt"
	"io"
	"io/fs"
	"syscall"

	"github.com/gokrazy/rsync/internal/rsyncwire"
)

// openError is a file that could not be opened to be sent. Nothing of it has
// gone out yet, so SendFiles leaves it out and goes on. Any other error ends
// the run: once a file's index and sum head are out, the receiver waits for
// the rest of it.
type openError struct{ err error }

func (e *openError) Error() string { return e.err.Error() }
func (e *openError) Unwrap() error { return e.err }

// diminishedError is a file that has shrunk since the file list was built,
// which --append leaves out (rsync/sender.c:send_files).
type diminishedError struct{ path string }

func (e *diminishedError) Error() string { return "skipped diminished file: " + e.path }

// openToSend opens fl. A file that has become a folder since the file list
// was built counts as one that does not open. All errors are *openError.
func openToSend(fl file) (File, fs.FileInfo, error) {
	f, err := fl.source.Open(fl.path)
	if err != nil {
		return nil, nil, &openError{err}
	}
	fi, err := f.Stat()
	if err == nil && fi.IsDir() {
		err = &fs.PathError{Op: "open", Path: fl.path, Err: syscall.EISDIR}
	}
	if err != nil {
		f.Close()
		return nil, nil, &openError{err}
	}
	return f, fi, nil
}

// errShrunk is the read error of a file that ends before the size it had when
// it was opened.
var errShrunk = errors.New("the file has shrunk")

// zeroReader reads the first size bytes of r, and all that follows them. Where
// r fails it gives zeros up to size instead and keeps the error, as rsync's
// map_ptr does, so that a file whose header is out can be finished.
type zeroReader struct {
	r    io.Reader
	left int64 // bytes of size still to come
	err  error // first read error
}

func (z *zeroReader) Read(p []byte) (int, error) {
	if z.err == nil {
		n, err := z.r.Read(p)
		z.left -= int64(n)
		if err == nil || err == io.EOF {
			return n, err
		}
		z.err = err
		if n > 0 {
			return n, nil
		}
	}
	if z.left <= 0 {
		return 0, io.EOF
	}
	n := int(min(int64(len(p)), z.left))
	clear(p[:n])
	z.left -= int64(n)
	return n, nil
}

// wrongSum is a whole-file checksum that no receiver accepts, for a file sent
// with zeros in it: all zeros, or for "none", whose sum is a zero byte, a one
// (rsync/match.c:match_sums). The receiver throws the file away.
func (st *Transfer) wrongSum() []byte {
	sum := st.strong().NewTransferHash().Sum(nil)
	none := true
	for _, b := range sum {
		none = none && b == 0
	}
	clear(sum)
	if none && len(sum) > 0 {
		sum[len(sum)-1] = 1
	}
	return sum
}

// noteReadError reports a file that was sent with zeros in place of what could
// not be read.
func (st *Transfer) noteReadError(fl file, err error) {
	st.Logger.Printf("read errors mapping %s: %v", fl.path, err)
	st.noteIOError(ioErrGeneral)
	st.tellClient(rsyncwire.MsgErrorXfer, fmt.Sprintf("rsync: read errors mapping \"%s\": %v\n", fl.Wpath, reason(err)))
}

// reason is err without the operation and path of an *fs.PathError.
func reason(err error) error {
	if pe, ok := errors.AsType[*fs.PathError](err); ok {
		return pe.Err
	}
	return err
}
