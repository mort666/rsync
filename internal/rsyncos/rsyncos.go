package rsyncos

import (
	"context"
	"io"
	"net"
	"sync/atomic"

	"github.com/gokrazy/rsync/internal/log"
)

type Env struct {
	Stdin  io.ReadCloser
	Stdout io.WriteCloser
	Stderr io.WriteCloser

	DontRestrict bool

	// LogFile is the --log-file, opened before any sandboxing; nil for
	// none.
	LogFile io.Writer

	// DialContext, when set, replaces the default TCP dialer used to reach an
	// rsync:// daemon. Lets callers meter or route the connection.
	DialContext func(ctx context.Context, network, addr string) (net.Conn, error)

	// XferErrors counts the MSG_ERROR_XFER and MSG_ERROR messages the peer
	// sent, and the paths this side's receiver could not delete; rsync
	// itself turns any of them into exit code 23.
	XferErrors atomic.Int32

	// IOErrors is the io_error flag the sender sends after the file list
	// (protocol < 30): bit 1 (IOERR_GENERAL) when it could not read
	// something and left it out of the list, bit 2 (IOERR_VANISHED) when a
	// file vanished while it listed. rsync skips deletes on bit 1. A sender
	// may set the flag without sending any error message (gorsync's own
	// sender does), so XferErrors alone can miss a short file list. When
	// this side sends, its sender adds the bits for what it leaves out.
	IOErrors atomic.Int32

	// BlockStats is how many 4 KiB blocks a server receiver says it wrote
	// (MSG_BLOCK_STATS, protocol 33+), for a sending client's stats.
	BlockStats atomic.Int64

	// SourceDone, when set, is told each file-list index the receiver
	// reports done (MSG_SUCCESS), for --remove-source-files.
	SourceDone func(ndx int32)

	// NoSend, when set, is told each file-list index the sender says it will
	// not send (MSG_NO_SEND).
	NoSend func(ndx int32)

	// Deleted, when set, is told each name a server receiver deleted
	// (MSG_DELETED); otherwise it is logged.
	Deleted func(name string, dir bool)

	logger log.Logger
}

func (s *Env) initLogger() {
	if s.logger == nil {
		s.logger = log.New(s.Stderr)
	}
}

func (s *Env) Logger() log.Logger {
	s.initLogger()
	return s.logger
}

func (s *Env) Logf(format string, v ...any) {
	s.initLogger()
	s.logger.Printf(format, v...)
}

func (s *Env) Restrict() bool { return !s.DontRestrict }
