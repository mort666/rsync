// Package rsynccmd provides a command-like interface to gokrazy/rsync, which
// contains a native Go rsync implementation that supports sending and receiving
// files as client or server, compatible with the original tridge rsync (from
// the samba project) or openrsync (used on OpenBSD and macOS 15+).
//
// This interface allows you to replace calls to an external rsync program, like:
//
//	rsync -a rsync://share01/dataset /tmp/dataset
//
// …with calls into Go code running in the same process (no dependency on an
// external rsync program!):
//
//	cmd := rsynccmd.Command("rsync", "-a", "rsync://share01/dataset", "/tmp/dataset")
//	cmd.Stdout = os.Stdout
//	cmd.Stderr = os.Stderr
//	if _, err := cmd.Run(context.Background()); err != nil {
//	  return fmt.Errorf("%v: %v", cmd.Args, err)
//	}
package rsynccmd

import (
	"context"
	"io"
	"net"

	"github.com/gokrazy/rsync/internal/maincmd"
	"github.com/gokrazy/rsync/internal/rsyncos"
	"github.com/gokrazy/rsync/internal/rsyncstats"
)

// Cmd represents an rsync invocation being prepared or run.
type Cmd struct {
	Args         []string
	Stdin        io.ReadCloser
	Stdout       io.WriteCloser
	Stderr       io.WriteCloser
	DontRestrict bool

	// DialContext, when set, replaces the default TCP dialer used to reach an
	// rsync:// daemon. Lets callers meter or route the connection.
	DialContext func(ctx context.Context, network, addr string) (net.Conn, error)
}

// Command returns the [Cmd] struct to execute rsync with the given arguments.
//
// The name parameter is ignored and only specified for symmetry with
// os/exec.Command.
func Command(name string, arg ...string) *Cmd {
	return &Cmd{
		Args: append([]string{name}, arg...),
	}
}

// Result contains information about the transfer.
type Result struct {
	Stats *rsyncstats.TransferStats
	// XferErrors is the number of per-file errors the peer reported (rsync
	// exits with code 23 when it is non-zero).
	XferErrors int
	// IOErrors is the run's io_error flag, as in rsyncclient.Result: for a
	// run that sends, also every file the sender left out because it could
	// not read it (rsync exits with code 23 or 24 when it is non-zero).
	IOErrors int
}

// ExitCode is the exit code rsync gives for a run that reached its end
// (rsync/cleanup.c): 23 when some files were not transferred, 24 when the only
// ones missing vanished from the source, 25 when --max-delete stopped
// deletions, otherwise 0.
func (r *Result) ExitCode() int {
	const general, vanished, delLimit = 1, 2, 4 // rsync.h IOERR_*
	switch {
	case r.XferErrors > 0 || r.IOErrors&general != 0:
		return 23
	case r.IOErrors&vanished != 0:
		return 24
	case r.IOErrors&delLimit != 0:
		return 25
	}
	return 0
}

// Run starts the specified rsync invocation.
func (c *Cmd) Run(ctx context.Context) (*Result, error) {
	osenv := &rsyncos.Env{
		Stdin:        c.Stdin,
		Stdout:       c.Stdout,
		Stderr:       c.Stderr,
		DontRestrict: c.DontRestrict,
		DialContext:  c.DialContext,
	}
	stats, err := maincmd.Main(ctx, osenv, c.Args, nil)
	if err != nil {
		return nil, err
	}
	return &Result{Stats: stats, XferErrors: int(osenv.XferErrors.Load()), IOErrors: int(osenv.IOErrors.Load())}, nil
}
