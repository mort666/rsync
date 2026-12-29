package receiver

import (
	"fmt"
	"io/fs"
	"os"
	"sync"

	"github.com/gokrazy/rsync"
	"github.com/gokrazy/rsync/internal/rsyncwire"
)

// Hard links (-H) on the receiving side (hlink.c). One member of a group
// leads it: it is checked and transferred as any file, and once the transfer
// is done the members after it are linked to it. The first in the sorted list
// leads, unless an option leaves it alone (--ignore-existing, -u) or it does
// not arrive; then the next one takes over, so that nothing is linked to what
// the destination happened to have. rsync links each member as soon as the
// lead is in place, which needs a message from its receiver process back to
// its generator; linking at the end leaves the same files.

// hlinkState is what became of a member that led its group.
type hlinkState uint8

const (
	hlinkUntried   hlinkState = iota
	hlinkRequested            // asked for in the first phase
	hlinkRedoing              // asked for, or to be asked for, in the redo pass
	hlinkCurrent              // in place, transferred or not
	hlinkFailed               // did not arrive
	hlinkSkipped              // an option leaves it alone
)

type hlinkGroup struct {
	members []int // file list indexes, in order
	lead    int   // position in members of the one that leads
}

// hlinks tracks the groups. The generator asks for leads and the receiver
// says what became of them.
type hlinks struct {
	groups []*hlinkGroup
	byIdx  map[int]*hlinkGroup

	mu    sync.Mutex
	cond  *sync.Cond
	state map[int]hlinkState
	ended bool // the receiver is done, nothing more will arrive
}

// matchHardLinks finds the groups (hlink.c:match_hard_links).
func matchHardLinks(fileList []*File) *hlinks {
	h := &hlinks{byIdx: make(map[int]*hlinkGroup), state: make(map[int]hlinkState)}
	h.cond = sync.NewCond(&h.mu)
	groups := make(map[int64]*hlinkGroup)
	for idx, f := range fileList {
		if !f.hlinked {
			continue
		}
		g, ok := groups[f.hlinkGroup]
		if !ok {
			g = &hlinkGroup{}
			groups[f.hlinkGroup] = g
			h.groups = append(h.groups, g)
		}
		g.members = append(g.members, idx)
		h.byIdx[idx] = g
	}
	return h
}

// set records the state of idx, if it is in a group.
func (h *hlinks) set(idx int, s hlinkState) {
	if h == nil || h.byIdx[idx] == nil {
		return
	}
	h.mu.Lock()
	defer h.mu.Unlock()
	h.state[idx] = s
	h.cond.Broadcast()
}

func (h *hlinks) get(idx int) hlinkState {
	h.mu.Lock()
	defer h.mu.Unlock()
	return h.state[idx]
}

// noSend is told of a file the sender will not send (MSG_NO_SEND).
func (h *hlinks) noSend(idx int) {
	if h == nil {
		return
	}
	h.mu.Lock()
	defer h.mu.Unlock()
	if s := h.state[idx]; s == hlinkRequested || s == hlinkRedoing {
		h.state[idx] = hlinkFailed
		h.cond.Broadcast()
	}
}

// firstPhaseDone fails what was asked for in the first phase and has not come:
// below protocol 30 a sender does not say so itself.
func (h *hlinks) firstPhaseDone() {
	if h == nil {
		return
	}
	h.mu.Lock()
	defer h.mu.Unlock()
	for idx, s := range h.state {
		if s == hlinkRequested {
			h.state[idx] = hlinkFailed
		}
	}
}

func (h *hlinks) end() {
	if h == nil {
		return
	}
	h.mu.Lock()
	defer h.mu.Unlock()
	h.ended = true
	h.cond.Broadcast()
}

// wait returns the state of idx once the redo pass has settled it.
func (h *hlinks) wait(idx int) hlinkState {
	h.mu.Lock()
	defer h.mu.Unlock()
	for h.state[idx] == hlinkRedoing && !h.ended {
		h.cond.Wait()
	}
	return h.state[idx]
}

// waits reports whether idx is left for later: another member leads its group.
func (h *hlinks) waits(idx int) bool {
	if h == nil || h.byIdx[idx] == nil {
		return false
	}
	g := h.byIdx[idx]
	return g.members[g.lead] != idx
}

// checked is called once the generator has been through idx. One it neither
// asked for nor skipped is in place. If it was skipped, the next leads.
func (h *hlinks) checked(idx int) {
	if h == nil || h.byIdx[idx] == nil {
		return
	}
	switch h.get(idx) {
	case hlinkUntried:
		h.set(idx, hlinkCurrent)
	case hlinkSkipped:
		if g := h.byIdx[idx]; g.lead+1 < len(g.members) {
			g.lead++
		}
	}
}

// promoteHardLinks asks for the next member of each group whose lead did not
// arrive, in the redo pass (hlink.c:skip_hard_link). With settle it waits for
// what is still on its way, and goes on until a member arrived or none is
// left. Below protocol 30 it cannot wait: only the end of the pass tells that
// a file did not come, and nothing can be asked for after it.
func (rt *Transfer) promoteHardLinks(fileList []*File, settle bool) error {
	if rt.hlinks == nil || rt.Opts.DryRun {
		return nil
	}
	settle = settle && rt.Conn.Session.Protocol >= 30
	for _, g := range rt.hlinks.groups {
		for g.lead+1 < len(g.members) {
			state := rt.hlinks.get(g.members[g.lead])
			if settle {
				state = rt.hlinks.wait(g.members[g.lead])
			}
			if state != hlinkFailed && state != hlinkSkipped {
				break
			}
			g.lead++
			idx := g.members[g.lead]
			f := fileList[idx]
			// The redo pass turns these options off, but it has not
			// looked at this member before.
			if st, err := rt.lstat(f.Name); rt.skipExisting(f, st, err) {
				rt.hlinks.set(idx, hlinkSkipped)
				continue
			}
			rt.genXattr = rt.checkXattrs(f)
			if err := rt.recvGenerator(idx, f); err != nil {
				return err
			}
			if err := rt.reportXattrs(idx); err != nil {
				return err
			}
			if rt.hlinks.get(idx) == hlinkUntried {
				rt.hlinks.set(idx, hlinkCurrent)
			}
		}
	}
	return nil
}

// linkHardLinks links the members after each group's lead to it, unless they
// are already (hlink.c:hard_link_one, finish_hard_link).
func (rt *Transfer) linkHardLinks(fileList []*File) {
	if rt.hlinks == nil || rt.Opts.DryRun {
		return
	}
	for _, g := range rt.hlinks.groups {
		lead := fileList[g.members[g.lead]]
		state := rt.hlinks.get(g.members[g.lead])
		for _, idx := range g.members[g.lead+1:] {
			f := fileList[idx]
			st, err := rt.DestRoot.Lstat(f.Name)
			if rt.skipExisting(f, st, err) {
				continue
			}
			if state != hlinkCurrent {
				rt.hlinkNoLead(f, lead)
				continue
			}
			rt.linkHardLink(f, lead, st, err)
		}
	}
}

// linkHardLink links f, whose Lstat gave st and err, to lead.
func (rt *Transfer) linkHardLink(f, lead *File, st fs.FileInfo, err error) {
	lst, lerr := rt.DestRoot.Lstat(lead.Name)
	if lerr != nil {
		rt.hlinkFailed(f, lead, lerr)
		return
	}
	if err == nil {
		if os.SameFile(st, lst) {
			return
		}
		if st.IsDir() {
			rt.hlinkFailed(f, lead, fmt.Errorf("a folder is in the way"))
			return
		}
		if err := rt.DestRoot.Remove(f.Name); err != nil {
			rt.hlinkFailed(f, lead, err)
			return
		}
	}
	if err := rt.DestRoot.Link(lead.Name, f.Name); err != nil {
		rt.hlinkFailed(f, lead, err)
		return
	}
	if rt.Opts.Verbose {
		rt.info(fmt.Sprintf("%s => %s\n", f.Name, lead.Name))
	}
}

func (rt *Transfer) hlinkFailed(f, lead *File, err error) {
	rt.hlinkError(fmt.Sprintf("rsync: link %s => %s failed: %v\n", f.Name, lead.Name, err))
}

// hlinkNoLead reports f, which has nothing to be linked to. From protocol 30
// the sender has said why, and that decides the exit code (24 for a file that
// vanished). Below, it may not have: count an error.
func (rt *Transfer) hlinkNoLead(f, lead *File) {
	msg := fmt.Sprintf("rsync: %s is left out: %s, which it is a hard link to, did not arrive\n", f.Name, lead.Name)
	if rt.Conn.Session.Protocol < 30 {
		rt.hlinkError(msg)
		return
	}
	rt.Logger.Printf("%s", msg)
	if rt.TellClient != nil {
		rt.TellClient(rsyncwire.MsgWarning, msg)
	}
}

func (rt *Transfer) hlinkError(msg string) {
	rt.Logger.Printf("%s", msg)
	if rt.TellClient != nil {
		rt.TellClient(rsyncwire.MsgErrorXfer, msg)
		return
	}
	if rt.Env != nil {
		rt.Env.XferErrors.Add(1)
	}
}

// skipExisting is whether --existing or --ignore-existing leaves f alone,
// given what Lstat said of it (generator.c:recv_generator). A folder the
// destination has is gone into either way.
func (rt *Transfer) skipExisting(f *File, st fs.FileInfo, err error) bool {
	isDir := f.Mode&rsync.S_IFMT == rsync.S_IFDIR
	if rt.Opts.IgnoreNonExisting && os.IsNotExist(err) {
		kind := "file"
		if isDir {
			kind = "directory"
		}
		rt.skipInfo(fmt.Sprintf("not creating new %s \"%s\"", kind, f.Name))
		return true
	}
	if rt.Opts.IgnoreExisting && err == nil && !(isDir && st.IsDir()) {
		rt.skipInfo(f.Name + " exists")
		return true
	}
	return false
}
