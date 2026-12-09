package main

import (
	"errors"
	"os"
	"path/filepath"
	"sync"
	"testing"
	"time"
)

func TestCapsInMemory(t *testing.T) {
	c, err := LoadCaps(2, 3, "")
	if err != nil {
		t.Fatal(err)
	}
	day1 := time.Date(2026, 10, 31, 23, 0, 0, 0, time.UTC)
	for range 2 {
		if err := c.Reserve(day1); err != nil {
			t.Fatal(err)
		}
	}
	if err := c.Reserve(day1); !errors.Is(err, ErrCapReached) {
		t.Errorf("third request of the day: %v, want ErrCapReached", err)
	}
	// 2026-11-01 is a new day and a new month.
	day2 := day1.Add(2 * time.Hour)
	for range 2 {
		if err := c.Reserve(day2); err != nil {
			t.Fatal(err)
		}
	}
	// A time zone of the caller does not move the UTC day.
	if err := c.Reserve(day2.In(time.FixedZone("JST", 9*3600))); !errors.Is(err, ErrCapReached) {
		t.Errorf("third request of 2026-11-01 (UTC): %v, want ErrCapReached", err)
	}
	day3 := day2.Add(24 * time.Hour)
	if err := c.Reserve(day3); err != nil {
		t.Fatal(err)
	}
	if err := c.Reserve(day3); !errors.Is(err, ErrCapReached) {
		t.Errorf("fourth request of the month: %v, want ErrCapReached", err)
	}
}

func TestCapsZeroForbids(t *testing.T) {
	c, _ := LoadCaps(0, 120, "")
	if err := c.Reserve(time.Now()); !errors.Is(err, ErrCapReached) {
		t.Errorf("Reserve: %v, want ErrCapReached", err)
	}
	if _, err := LoadCaps(-1, 1, ""); err == nil {
		t.Error("a negative cap is accepted")
	}
}

func TestCapsConcurrent(t *testing.T) {
	c, _ := LoadCaps(10, 120, filepath.Join(t.TempDir(), "state.json"))
	now := time.Date(2026, 10, 21, 0, 0, 0, 0, time.UTC)
	var wg sync.WaitGroup
	var mu sync.Mutex
	ok := 0
	for range 50 {
		wg.Go(func() {
			if c.Reserve(now) == nil {
				mu.Lock()
				ok++
				mu.Unlock()
			}
		})
	}
	wg.Wait()
	if ok != 10 {
		t.Errorf("%d requests set aside, want 10", ok)
	}
}

func TestCapsStateFile(t *testing.T) {
	dir := t.TempDir()
	path := filepath.Join(dir, "state.json")
	now := time.Date(2026, 10, 21, 9, 0, 0, 0, time.UTC)
	c, err := LoadCaps(4, 120, path)
	if err != nil {
		t.Fatal(err)
	}
	c.Reserve(now)
	c.Reserve(now)
	b, err := os.ReadFile(path)
	if err != nil {
		t.Fatal(err)
	}
	if want := `{"day":"2026-10-21","day_requests":2,"month":"2026-10","month_requests":2}` + "\n"; string(b) != want {
		t.Errorf("state file %s, want %s", b, want)
	}
	if fi, _ := os.Stat(path); fi.Mode().Perm() != 0o600 {
		t.Errorf("mode %v, want 0600", fi.Mode().Perm())
	}
	entries, _ := os.ReadDir(dir)
	if len(entries) != 1 {
		t.Errorf("%d files in the directory, want the state file alone", len(entries))
	}

	c, err = LoadCaps(3, 120, path)
	if err != nil {
		t.Fatal(err)
	}
	if err := c.Reserve(now); err != nil {
		t.Fatal(err)
	}
	if err := c.Reserve(now); !errors.Is(err, ErrCapReached) {
		t.Errorf("after a restart: %v, want ErrCapReached", err)
	}
}

func TestCapsStateFileErrors(t *testing.T) {
	dir := t.TempDir()
	for name, content := range map[string]string{
		"not JSON":    "{",
		"unknown key": `{"day":"2026-10-21","requests":1}`,
		"bad day":     `{"day":"21/10/2026"}`,
		"negative":    `{"day":"2026-10-21","day_requests":-1}`,
	} {
		path := filepath.Join(dir, "bad.json")
		os.WriteFile(path, []byte(content), 0o600)
		if _, err := LoadCaps(4, 120, path); err == nil {
			t.Errorf("%s: accepted", name)
		}
	}
	// A state file that cannot be written sets nothing aside.
	c, err := LoadCaps(4, 120, filepath.Join(dir, "missing-dir", "state.json"))
	if err != nil {
		t.Fatal(err)
	}
	now := time.Now()
	if err := c.Reserve(now); err == nil || errors.Is(err, ErrCapReached) {
		t.Errorf("Reserve: %v, want an error of the file", err)
	}
	if c.state.DayRequests != 0 {
		t.Errorf("%d requests counted, want none", c.state.DayRequests)
	}
}
