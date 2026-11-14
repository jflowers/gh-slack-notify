package config

import (
	"errors"
	"fmt"
	"time"
	_ "time/tzdata" // a minimal server may lack /usr/share/zoneinfo
)

// QuietHours is a daily window in which notifications are held for a
// digest or dropped. The zero value (an empty TOML table) means "none".
type QuietHours struct {
	Start string `toml:"start"` // "22:00"
	End   string `toml:"end"`   // "07:00"; before Start means overnight
	TZ    string `toml:"tz"`    // IANA zone, e.g. "America/New_York"
	Mode  string `toml:"mode"`  // "digest" (default) or "drop"

	loc        *time.Location
	start, end int // minutes after midnight
}

// Quiet hours modes.
const (
	QuietDigest = "digest"
	QuietDrop   = "drop"
)

// Off reports whether q disables quiet hours (nil or an empty table).
func (q *QuietHours) Off() bool { return q == nil || q.Start == "" && q.End == "" }

func (q *QuietHours) validate() error {
	if q.Off() {
		if q.TZ != "" || q.Mode != "" {
			return errors.New("set start and end, or leave the table empty to turn quiet hours off")
		}
		return nil
	}
	var err error
	if q.start, err = clock(q.Start); err != nil {
		return fmt.Errorf("start: %w", err)
	}
	if q.end, err = clock(q.End); err != nil {
		return fmt.Errorf("end: %w", err)
	}
	if q.start == q.end {
		return errors.New("start and end are the same")
	}
	if q.TZ == "" {
		return errors.New(`tz is required (e.g. "America/New_York")`)
	}
	if q.loc, err = time.LoadLocation(q.TZ); err != nil {
		return fmt.Errorf("tz: %w", err)
	}
	switch q.Mode {
	case "":
		q.Mode = QuietDigest
	case QuietDigest, QuietDrop:
	default:
		return fmt.Errorf(`mode %q must be "digest" or "drop"`, q.Mode)
	}
	return nil
}

func clock(s string) (int, error) {
	t, err := time.Parse("15:04", s)
	if err != nil {
		return 0, fmt.Errorf("%q is not HH:MM", s)
	}
	return t.Hour()*60 + t.Minute(), nil
}

// Window reports whether t falls in quiet hours and, if so, when they end.
func (q *QuietHours) Window(t time.Time) (quiet bool, end time.Time) {
	if q.Off() || q.loc == nil {
		return false, time.Time{}
	}
	lt := t.In(q.loc)
	y, m, d := lt.Date()
	at := func(day, minutes int) time.Time {
		return time.Date(y, m, d+day, minutes/60, minutes%60, 0, 0, q.loc)
	}
	now := lt.Hour()*60 + lt.Minute()
	if q.start < q.end { // same-day window, e.g. 12:00–13:00
		if now >= q.start && now < q.end {
			return true, at(0, q.end)
		}
		return false, time.Time{}
	}
	switch { // overnight, e.g. 22:00–07:00
	case now >= q.start:
		return true, at(1, q.end)
	case now < q.end:
		return true, at(0, q.end)
	}
	return false, time.Time{}
}

// String is "22:00–07:00 America/New_York (digest)", or "off".
func (q *QuietHours) String() string {
	if q.Off() {
		return "off"
	}
	return fmt.Sprintf("%s–%s %s (%s)", q.Start, q.End, q.TZ, q.Mode)
}
