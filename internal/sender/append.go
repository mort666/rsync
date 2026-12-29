package sender

import (
	"io"

	"github.com/gokrazy/rsync"
	"github.com/gokrazy/rsync/internal/rsyncopts"
)

// sendFileAppend handles --append (and --append-verify) by streaming only the
// trailing bytes from the local source. The receiver's sum head describes the
// existing prefix as ChecksumCount blocks (the last possibly of RemainderLength
// bytes); the prefix size is the sum of those. The receiver, paired with
// --inplace, appends the literals after its existing data.
//
// Per rsync/match.c:match_sums, the sender emits NO block-reference tokens in
// append mode — only literal tokens. The receiver places them at the end of
// its existing file. Block-ref tokens would cause the receiver to duplicate
// the prefix.
//
// The trailing file sum covers the existing prefix as well as the tail, as
// rsync does for --append-verify, which below protocol 30 is what --append
// means too; a receiver whose prefix differs fails the file.
func (st *Transfer) sendFileAppend(head rsync.SumHead, fileIndex int32, fl file) error {
	f, fi, err := openToSend(fl)
	if err != nil {
		return err
	}
	defer f.Close()

	prefixSize := int64(head.ChecksumCount) * int64(head.BlockLength)
	if head.RemainderLength != 0 {
		prefixSize -= int64(head.BlockLength) - int64(head.RemainderLength)
	}

	if fi.Size() < max(fl.Length, prefixSize) {
		return &diminishedError{fl.path}
	}

	if err := st.writeNdxAndAttrs(fileIndex, fl, st.attrs); err != nil {
		return err
	}
	if err := head.WriteTo(st.Conn); err != nil {
		return err
	}

	st.begin(fl)

	h := st.strong().NewTransferHash()

	// The trailing sum covers the whole file, prefix included
	// (rsync/match.c:match_sums with append_mode 2, which is what every
	// append is below protocol 30), so the receiver can check the bytes it
	// already holds. Reading the prefix through the hash positions f at the
	// tail. A receiver whose prefix differs fails the file and asks for it
	// again in the redo pass, where SendFiles sends it whole.
	r := &zeroReader{r: f, left: fi.Size()}
	if _, err := io.CopyN(h, r, prefixSize); err != nil {
		if err != io.EOF {
			return err
		}
		r.err = errShrunk
	}
	buf := readBufs.Get().(*[readBufSize]byte)
	defer readBufs.Put(buf)
	offset := prefixSize
	for {
		if st.Opts.InfoGTE(rsyncopts.INFO_PROGRESS, 1) {
			st.Progress.MaybeShow(uint64(offset), false)
		}
		n, err := r.Read(buf[:])
		if n == 0 && err == io.EOF {
			break
		}
		h.Write(buf[:n])
		// Only literal data: see above.
		if err := st.sendLiteral(buf[:n]); err != nil {
			return err
		}
		offset += int64(n)
	}
	if st.Opts.InfoGTE(rsyncopts.INFO_PROGRESS, 1) {
		st.Progress.Show(uint64(offset), true)
	}

	if err := st.endFile(); err != nil {
		return err
	}

	sum := h.Sum(nil)
	if r.err != nil {
		sum = st.wrongSum()
		defer st.noteReadError(fl, r.err)
	}
	if _, err := st.Conn.Writer.Write(sum); err != nil {
		return err
	}
	return nil
}
