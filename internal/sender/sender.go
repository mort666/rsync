package sender

import (
	"cmp"
	"errors"
	"fmt"
	"io"
	"io/fs"
	"sort"
	"sync/atomic"

	"github.com/gokrazy/rsync"
	"github.com/gokrazy/rsync/internal/outformat"
	"github.com/gokrazy/rsync/internal/panicerr"
	"github.com/gokrazy/rsync/internal/rsyncchecksum"
	"github.com/gokrazy/rsync/internal/rsyncopts"
	"github.com/gokrazy/rsync/internal/rsyncwire"
	"golang.org/x/sync/errgroup"
)

// rsync/sender.c:send_files()
func (st *Transfer) SendFiles(fileList *fileList) error {
	// Phases end with NDX_DONE from the generator, which the sender echoes:
	// the files, then the redo pass, and from protocol 29 the
	// --delay-updates pass.
	maxPhase := 1
	if st.Conn.Session.Protocol >= 29 {
		maxPhase = 2
	}
	phase := 0
	ioErrorsBefore := st.ioErrors()
	for {
		// receive data about receiver’s copy of the file list contents (not
		// ordered)
		// see (*rsync.Receiver).Generator()
		fileIndex, attrs, err := st.Conn.ReadNdxAndAttrs(len(fileList.Files))
		if err != nil {
			return err
		}
		if fileIndex == rsyncwire.NdxDone {
			phase++
			if phase > maxPhase {
				break
			}
			if phase == 1 {
				st.redo = true
			}
			// acknowledge phase change
			if err := st.Conn.WriteNdx(rsyncwire.NdxDone); err != nil {
				return err
			}
			continue
		}

		fl := fileList.Files[fileIndex]
		if err := st.readXattrRequest(fl, attrs); err != nil {
			return err
		}

		// From protocol 29 the generator also names files it only wants
		// to report on (rsync's itemize). There is nothing to send but the
		// attributes back, and any xattr values it asked for.
		if !attrs.Transfer() {
			st.Out.MaybeLogItem(st.item(fl, attrs))
			if err := st.writeNdxAndAttrs(fileIndex, fl, attrs); err != nil {
				return err
			}
			continue
		}
		if !fl.regular {
			return fmt.Errorf("received request to transfer non-regular file: %d", fileIndex)
		}
		if phase == 2 {
			return fmt.Errorf("got transfer request in phase 2")
		}
		st.attrs = attrs

		if st.Opts.DryRun() {
			st.Out.LogItem(outformat.Client, st.item(fl, attrs))
			if err := st.writeNdxAndAttrs(fileIndex, fl, attrs); err != nil {
				return err
			}
			continue
		}

		st.Progress.Reset(uint64(fl.Length))

		// In phase 0 with --append, the receiver sends only the sum head; in
		// phase 1 (the redo pass) the receiver reverts to the normal protocol
		// and sends real per-block sums. receiveSums needs to know which.
		appendShortcut := phase == 0 && st.Opts.AppendMode() > 0
		head, err := st.receiveSumsForPhase(appendShortcut)
		if err != nil {
			return err
		}

		// The following quotes are citations from
		// https://www.samba.org/~tridge/phd_thesis.pdf, section 3.2.6 The
		// signature search algorithm (PDF page 64).

		// rsync/match.c:build_hash_table
		targets := make([]target, len(head.Sums))
		tagTable := make(map[uint16]int) // TODO: or int32 more specifically?
		{
			// “The first step in the algorithm is to sort the received
			// signatures by a 16 bit hash of the fast signature.”
			for idx, sum := range head.Sums {
				targets[idx] = target{
					index: int32(idx),
					tag:   rsyncchecksum.Tag(sum.Sum1),
				}
			}
			sort.Slice(targets, func(i, j int) bool {
				return targets[i].tag < targets[j].tag
			})

			// “A 16 bit index table is then formed which takes a 16 bit hash
			// value and gives an index into the sorted signature table which
			// points to the first entry in the table which has a matching
			// hash.”
			for idx := len(head.Sums) - 1; idx >= 0; idx-- {
				tagTable[targets[idx].tag] = idx
			}
		}

		st.lastMatch = 0
		switch {
		case appendShortcut && head.ChecksumCount > 0:
			// receiver has a partial prefix; stream only the trailing bytes
			err = st.sendFileAppend(head, fileIndex, fl)
		case len(head.Sums) == 0:
			// fast path: send the whole file
			err = st.sendFile(head, fileIndex, fl)
		case phase > 0 && st.Opts.AppendMode() > 0:
			// The redo pass of an --append transfer only holds files whose
			// checksum the receiver failed in phase 0: the prefix it kept
			// differs from ours. rsync turns append off for the redo
			// (rsync/sender.c:send_files) and resends; send the whole file
			// rather than trust any of the receiver's blocks.
			err = st.sendFile(head, fileIndex, fl)
		default:
			err = st.hashSearch(targets, tagTable, head, fileIndex, fl)
		}
		if err == nil {
			it := st.item(fl, attrs)
			it.Bytes = st.bytesWritten() - st.itemStart
			st.Out.After(it)
		}
		if err != nil {
			var notOpened *openError
			var diminished *diminishedError
			if errors.As(err, &notOpened) || errors.As(err, &diminished) {
				// From protocol 30 the generator hears that this file
				// will not come (MSG_NO_SEND), so it does not wait for it.
				if st.Conn.Session.Protocol >= 30 {
					if err := st.Conn.WriteMsgInt(rsyncwire.MsgNoSend, fileIndex); err != nil {
						return err
					}
				}
				// OpenFile() failed. Like rsync, leave the file out, count
				// it in the run's io_error and go on; a server tells the
				// client, which fails the run (rsync/sender.c send_files).
				// Only starting with protocol 30, an I/O error flag is
				// sent after the file transfer phase.
				if diminished != nil {
					// A warning alone, as in rsync.
					st.Logger.Printf("%v", err)
					st.tellClient(rsyncwire.MsgWarning, fmt.Sprintf("skipped diminished file: \"%s\"\n", fl.Wpath))
				} else if errors.Is(err, fs.ErrNotExist) {
					st.Logger.Printf("file has vanished: %s", fl.path)
					st.noteIOError(ioErrVanished)
					// A warning, as in rsync: the client learns of it by
					// MSG_IO_ERROR and exits 24. Below protocol 30 there
					// is none, and only an error makes it fail.
					tag := rsyncwire.MsgWarning
					if st.Conn.Session.Protocol < 30 {
						tag = rsyncwire.MsgErrorXfer
					}
					st.tellClient(tag, fmt.Sprintf("file has vanished: \"%s\"\n", fl.Wpath))
				} else {
					st.Logger.Printf("sendFiles: %v", err)
					st.noteIOError(ioErrGeneral)
					st.tellClient(rsyncwire.MsgErrorXfer, fmt.Sprintf("rsync: send_files failed to open \"%s\": %v\n", fl.Wpath, reason(err)))
				}
				continue
			} else {
				return err
			}
		}
	}

	// From protocol 30, I/O errors that came up while sending are reported
	// before the last NDX_DONE (sender.c:send_files).
	if io := st.ioErrors(); io != ioErrorsBefore && st.Conn.Session.Protocol >= 30 {
		if err := st.Conn.WriteMsgInt(rsyncwire.MsgIOError, io); err != nil {
			return err
		}
	}

	// phase done
	if err := st.Conn.WriteNdx(rsyncwire.NdxDone); err != nil {
		return err
	}

	return nil
}

// rsync/sender.c:receive_sums()
func (st *Transfer) receiveSums() (rsync.SumHead, error) {
	return st.receiveSumsForPhase(false)
}

// receiveSumsForPhase reads the receiver's sum head and (unless appendShortcut
// is set) the per-block sums. In --append phase 0, rsync's generator emits
// only the sum head and skips the per-block sums (see rsync/generator.c —
// `if (append_mode > 0 && f_copy < 0) return 0;`). Phase 1 (the redo pass)
// reverts to full sums even when --append is in effect.
func (st *Transfer) receiveSumsForPhase(appendShortcut bool) (rsync.SumHead, error) {
	var head rsync.SumHead
	if err := head.ReadFromMax(st.Conn, st.strong().BlockLen()); err != nil {
		return head, err
	}
	if appendShortcut {
		// Only the head arrives. sendFileAppend needs the prefix length it
		// encodes, not one entry per block the peer claims to hold.
		return head, nil
	}
	var offset int64
	// Grow head.Sums as checksums arrive instead of trusting ChecksumCount
	// up front: a peer has to actually send the data it claims.
	for i := int32(0); i < head.ChecksumCount; i++ {
		shortChecksum, err := st.Conn.ReadInt32()
		if err != nil {
			return head, err
		}
		sb := rsync.SumBuf{
			Index:  i,
			Offset: offset,
			Sum1:   uint32(shortChecksum),
		}
		if i == head.ChecksumCount-1 && head.RemainderLength != 0 {
			sb.Len = int64(head.RemainderLength)
		} else {
			sb.Len = int64(head.BlockLength)
		}
		offset += sb.Len
		n, err := io.ReadFull(st.Conn.Reader, sb.Sum2[:head.ChecksumLength])
		if err != nil {
			return head, err
		}
		_ = n
		// st.logger.Printf("chunk[%d] len=%d offset=%.0f sum1=%08x, sum2=%x",
		// 	i, sb.len, float64(sb.offset), sb.sum1, sb.sum2[:n])
		head.Sums = append(head.Sums, sb)
	}
	return head, nil
}

// begin tells of a file the sender opened to send: its path on stdout, with
// --progress, and its name to OnSend.
func (st *Transfer) begin(fl file) {
	st.itemStart = st.bytesWritten()
	st.Out.Before(st.item(fl, st.attrs), fl.Wpath)
	if st.OnSend != nil && !st.redo {
		st.OnSend(fl.Wpath)
	}
}

// sendFile sends fl whole. head is what the receiver sent for it and goes back
// as it came, as in rsync (sender.c:send_files): with --append the receiver
// takes the block count for what it already has of the file.
func (st *Transfer) sendFile(head rsync.SumHead, fileIndex int32, fl file) error {
	f, fi, err := openToSend(fl)
	if err != nil {
		return err
	}
	defer f.Close()

	if err := st.writeNdxAndAttrs(fileIndex, fl, st.attrs); err != nil {
		return err
	}

	if err := head.WriteTo(st.Conn); err != nil {
		return err
	}

	st.begin(fl)

	h := st.strong().NewTransferHash()

	// Calculate the md4 hash in a goroutine.
	//
	// This allows an rsync connection to benefit from more than 1 core!
	//
	// We calculate the hash by opening the same file again and reading
	// independently. This keeps the hot loop below focused on shoveling data
	// into the network socket as quickly as possible.
	//
	// A send that fails stops the hash at its next read. It would read the
	// rest of the file for nothing: each try of a send over a link that
	// keeps dying read the whole source once more, beside the next try.
	var stop atomic.Bool
	defer stop.Store(true)
	var eg errgroup.Group
	eg.Go(func() (err error) {
		defer panicerr.Recover(&err) // Wait passes on no panic
		f, err := fl.source.Open(fl.path)
		if err != nil {
			return err
		}
		defer f.Close()
		buf := readBufs.Get().(*[readBufSize]byte)
		defer readBufs.Put(buf)
		// stopReader also hides WriteTo: *os.File has one, so CopyBuffer
		// would ignore buf and allocate a 32 KiB buffer of its own for
		// every file.
		if _, err := io.CopyBuffer(h, stopReader{f, &stop}, buf[:]); err != nil {
			return err
		}
		return nil
	})

	var offset int64
	r := &zeroReader{r: f, left: fi.Size()}
	buf := readBufs.Get().(*[readBufSize]byte)
	defer readBufs.Put(buf)
	for {
		if st.Opts.InfoGTE(rsyncopts.INFO_PROGRESS, 1) {
			st.Progress.MaybeShow(uint64(offset), false)
		}
		n, readErr := r.Read(buf[:])
		if r.err != nil {
			stop.Store(true) // the hash is of no use now
		}
		if err := st.sendLiteral(buf[:n]); err != nil {
			return err
		}
		offset += int64(n)
		if readErr == io.EOF {
			break
		}
	}
	if st.Opts.InfoGTE(rsyncopts.INFO_PROGRESS, 1) {
		st.Progress.Show(uint64(offset), true)
	}
	// transfer finished:
	if err := st.endFile(); err != nil {
		return err
	}

	// whole file long checksum (16 bytes)
	hashErr := eg.Wait()
	sum := h.Sum(nil)
	if err := cmp.Or(r.err, hashErr); err != nil {
		sum = st.wrongSum()
		defer st.noteReadError(fl, err)
	}
	// st.logger.Printf("sum: %x (len = %d)", sum, len(sum))
	if _, err := st.Conn.Writer.Write(sum); err != nil {
		return err
	}
	return nil
}

// errSendStopped ends the hash of a file whose send failed.
var errSendStopped = errors.New("the send of this file stopped")

// stopReader reads r until stop is set, then fails.
type stopReader struct {
	r    io.Reader
	stop *atomic.Bool
}

func (s stopReader) Read(p []byte) (int, error) {
	if s.stop.Load() {
		return 0, errSendStopped
	}
	return s.r.Read(p)
}

func (st *Transfer) tellClient(tag uint8, msg string) {
	if st.TellClient != nil {
		st.TellClient(tag, msg)
	}
}
