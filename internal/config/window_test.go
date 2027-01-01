package config

import (
	"testing"
	"time"
)

func at(h, m int) time.Time { return time.Date(2026, 9, 24, h, m, 0, 0, time.UTC) }

func TestWindows(t *testing.T) {
	ws, err := ParseWindows("12:00-13:00Z, 22:00-02:00Z")
	if err != nil || len(ws) != 2 {
		t.Fatalf("parse: %v %v", ws, err)
	}
	for _, c := range []struct {
		t    time.Time
		want bool
	}{
		{at(12, 0), true}, {at(12, 59), true}, {at(13, 0), false}, {at(11, 59), false},
		{at(23, 30), true}, {at(0, 0), true}, {at(1, 59), true}, {at(2, 0), false},
	} {
		if got := InWindows(ws, c.t); got != c.want {
			t.Errorf("InWindows(%s) = %v", c.t.Format("15:04"), got)
		}
	}
	if got := NextWindowStart(ws, at(13, 30)); !got.Equal(at(22, 0)) {
		t.Errorf("next from 13:30 = %s", got)
	}
	if got := NextWindowStart(ws, at(2, 30)); !got.Equal(at(12, 0)) {
		t.Errorf("next from 02:30 = %s", got)
	}
	if got := NextWindowStart([]Window{{Start: 60, End: 120}}, at(3, 0)); !got.Equal(at(1, 0).Add(24 * time.Hour)) {
		t.Errorf("next day = %s", got)
	}
	if !InWindows(nil, at(3, 0)) || !NextWindowStart(nil, at(3, 0)).Equal(at(3, 0)) {
		t.Error("no windows means always")
	}
	for _, bad := range []string{"12:00-13:00", "25:00-26:00Z", "12:00-12:00Z", "noon-1pmZ", "12:00Z"} {
		if _, err := ParseWindows(bad); err == nil {
			t.Errorf("%q accepted", bad)
		}
	}
}
