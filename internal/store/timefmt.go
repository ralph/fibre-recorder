package store

import "time"

// timeLayout is how times are stored: UTC, fixed width, so that text
// comparison in SQL is time order.
const timeLayout = "2006-01-02T15:04:05.000Z"

// Time formats t for a TEXT column.
func Time(t time.Time) string { return t.UTC().Format(timeLayout) }

// Round returns t as it comes back from the database.
func Round(t time.Time) time.Time { return t.UTC().Truncate(time.Millisecond) }

// ParseTime reads a time written by Time.
func ParseTime(s string) (time.Time, error) { return time.Parse(timeLayout, s) }
