package config

import (
	"fmt"
	"strings"
	"time"
)

// Window is a daily UTC time range [Start, End) in minutes after midnight.
// End < Start crosses midnight.
type Window struct{ Start, End int }

func (w Window) contains(m int) bool {
	if w.Start < w.End {
		return m >= w.Start && m < w.End
	}
	return m >= w.Start || m < w.End
}

// ParseWindows parses "HH:MM-HH:MMZ[,...]". The Z suffix is required so a
// local-time reading is impossible.
func ParseWindows(s string) ([]Window, error) {
	if strings.TrimSpace(s) == "" {
		return nil, nil
	}
	var out []Window
	for _, part := range strings.Split(s, ",") {
		part = strings.TrimSpace(part)
		body, ok := strings.CutSuffix(part, "Z")
		a, b, ok2 := strings.Cut(body, "-")
		if !ok || !ok2 {
			return nil, fmt.Errorf("window %q: want HH:MM-HH:MMZ (UTC)", part)
		}
		start, err1 := parseHM(a)
		end, err2 := parseHM(b)
		if err1 != nil || err2 != nil || start == end {
			return nil, fmt.Errorf("window %q: want HH:MM-HH:MMZ (UTC) with distinct ends", part)
		}
		out = append(out, Window{Start: start, End: end})
	}
	return out, nil
}

func parseHM(s string) (int, error) {
	t, err := time.Parse("15:04", s)
	if err != nil {
		return 0, err
	}
	return t.Hour()*60 + t.Minute(), nil
}

// InWindows reports whether t falls in any window (always true without windows).
func InWindows(ws []Window, t time.Time) bool {
	if len(ws) == 0 {
		return true
	}
	u := t.UTC()
	m := u.Hour()*60 + u.Minute()
	for _, w := range ws {
		if w.contains(m) {
			return true
		}
	}
	return false
}

// NextWindowStart returns t when inside a window, else the next window start.
func NextWindowStart(ws []Window, t time.Time) time.Time {
	if InWindows(ws, t) {
		return t
	}
	u := t.UTC()
	day := time.Date(u.Year(), u.Month(), u.Day(), 0, 0, 0, 0, time.UTC)
	var best time.Time
	for _, w := range ws {
		for _, d := range []time.Time{day, day.Add(24 * time.Hour)} {
			s := d.Add(time.Duration(w.Start) * time.Minute)
			if s.After(u) && (best.IsZero() || s.Before(best)) {
				best = s
			}
		}
	}
	return best
}
