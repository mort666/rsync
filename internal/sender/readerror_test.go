package sender

import (
	"bytes"
	"errors"
	"io"
	"testing"
	"testing/iotest"
)

// The checksum of a file sent with zeros in it must never match: not even
// with "none", where every file's sum is a zero byte.
func TestWrongSum(t *testing.T) {
	for _, name := range []string{"none", "md4", "md5", "xxh64", "xxh128"} {
		st := fuzzTransfer(t, nil)
		st.Conn.Session.Checksum = name
		h := st.strong().NewTransferHash()
		h.Write(make([]byte, 1000))
		right, wrong := h.Sum(nil), st.wrongSum()
		if len(wrong) != len(right) || bytes.Equal(wrong, right) {
			t.Errorf("%s: wrongSum %x, the right one is %x", name, wrong, right)
		}
	}
}

func TestZeroReader(t *testing.T) {
	bad := errors.New("bad disk")
	r := &zeroReader{r: io.MultiReader(bytes.NewReader([]byte("data")), iotest.ErrReader(bad)), left: 10}
	got, err := io.ReadAll(r)
	if want := "data\x00\x00\x00\x00\x00\x00"; err != nil || string(got) != want {
		t.Errorf("got %q, %v, want %q", got, err, want)
	}
	if r.err != bad {
		t.Errorf("err = %v, want %v", r.err, bad)
	}
}
