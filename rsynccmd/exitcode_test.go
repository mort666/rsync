package rsynccmd

import "testing"

func TestExitCode(t *testing.T) {
	for _, tt := range []struct{ xfer, io, want int }{
		{0, 0, 0},
		{1, 0, 23},
		{0, 1, 23},
		{0, 2, 24},
		{0, 3, 23},
		{1, 2, 23},
		{0, 4, 25},
		{0, 6, 24},
	} {
		if got := (&Result{XferErrors: tt.xfer, IOErrors: tt.io}).ExitCode(); got != tt.want {
			t.Errorf("XferErrors %d, IOErrors %d: exit %d, want %d", tt.xfer, tt.io, got, tt.want)
		}
	}
}
