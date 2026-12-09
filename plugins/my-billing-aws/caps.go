package main

import (
	"bytes"
	"encoding/json"
	"errors"
	"fmt"
	"os"
	"path/filepath"
	"sync"
	"time"
)

// ErrCapReached says that a daily or monthly cap of the plugin leaves no request.
var ErrCapReached = errors.New("cap reached")

// Caps counts the requests made to Cost Explorer per UTC day and month, against caps of the plugin's own: Cost
// Explorer bills each request, and the server sends max_requests with no cap. A request is set aside before it is
// sent, so that fetches at the same time cannot exceed the caps together, and it counts even when it fails.
//
// With a state file, the counts outlive the process: the file is rewritten, atomically, before each request. One
// file belongs to one process.
type Caps struct {
	PerDay, PerMonth int
	// Path is the state file, or empty to count in memory.
	Path string

	mu    sync.Mutex
	state capState
}

// capState is the JSON of the state file.
type capState struct {
	Day           string `json:"day"` // YYYY-MM-DD, UTC
	DayRequests   int    `json:"day_requests"`
	Month         string `json:"month"` // YYYY-MM, UTC
	MonthRequests int    `json:"month_requests"`
}

// LoadCaps returns the caps, with the counts of the state file at path if it exists.
func LoadCaps(perDay, perMonth int, path string) (*Caps, error) {
	if perDay < 0 || perMonth < 0 {
		return nil, errors.New("a request cap is negative")
	}
	c := &Caps{PerDay: perDay, PerMonth: perMonth, Path: path}
	if path == "" {
		return c, nil
	}
	b, err := os.ReadFile(path)
	if errors.Is(err, os.ErrNotExist) {
		return c, nil
	}
	if err != nil {
		return nil, err
	}
	dec := json.NewDecoder(bytes.NewReader(b))
	dec.DisallowUnknownFields()
	if err := dec.Decode(&c.state); err != nil {
		return nil, fmt.Errorf("%s: %w", path, err)
	}
	s := c.state
	if _, err := time.Parse(time.DateOnly, s.Day); err != nil && s.Day != "" {
		return nil, fmt.Errorf("%s: day %q is not YYYY-MM-DD", path, s.Day)
	}
	if _, err := time.Parse("2006-01", s.Month); err != nil && s.Month != "" {
		return nil, fmt.Errorf("%s: month %q is not YYYY-MM", path, s.Month)
	}
	if s.DayRequests < 0 || s.MonthRequests < 0 {
		return nil, fmt.Errorf("%s: a negative count", path)
	}
	return c, nil
}

// Reserve sets one request aside at now, or fails with ErrCapReached, or with the error of writing the state file;
// either way it sets nothing aside.
func (c *Caps) Reserve(now time.Time) error {
	c.mu.Lock()
	defer c.mu.Unlock()
	now = now.UTC()
	next := c.state
	if day := now.Format(time.DateOnly); next.Day != day {
		next.Day, next.DayRequests = day, 0
	}
	if month := now.Format("2006-01"); next.Month != month {
		next.Month, next.MonthRequests = month, 0
	}
	if next.DayRequests >= c.PerDay {
		return fmt.Errorf("%w: %d requests on %s (UTC), the daily cap (-max-requests-per-day)", ErrCapReached, next.DayRequests, next.Day)
	}
	if next.MonthRequests >= c.PerMonth {
		return fmt.Errorf("%w: %d requests in %s (UTC), the monthly cap (-max-requests-per-month)", ErrCapReached, next.MonthRequests, next.Month)
	}
	next.DayRequests++
	next.MonthRequests++
	if c.Path != "" {
		if err := writeState(c.Path, next); err != nil {
			return fmt.Errorf("state file: %w", err)
		}
	}
	c.state = next
	return nil
}

// writeState replaces the file at path with s: a temporary file in the same directory, synced, then renamed over it.
func writeState(path string, s capState) error {
	b, err := json.Marshal(s)
	if err != nil {
		return err
	}
	f, err := os.CreateTemp(filepath.Dir(path), "."+filepath.Base(path)+".*")
	if err != nil {
		return err
	}
	tmp := f.Name()
	ok := false
	defer func() {
		if !ok {
			f.Close()
			os.Remove(tmp)
		}
	}()
	if _, err := f.Write(append(b, '\n')); err != nil {
		return err
	}
	if err := f.Sync(); err != nil {
		return err
	}
	if err := f.Close(); err != nil {
		return err
	}
	if err := os.Rename(tmp, path); err != nil {
		return err
	}
	ok = true
	// The rename is durable once the directory is synced; a failure here leaves the new state in place.
	if d, err := os.Open(filepath.Dir(path)); err == nil {
		d.Sync()
		d.Close()
	}
	return nil
}
