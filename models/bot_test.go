package models

import (
	"testing"
	"time"
)

func ts(s string) time.Time {
	t, err := time.Parse(time.RFC3339, s)
	if err != nil {
		panic(err)
	}
	return t
}

// 12:28:00 → 12:33:46 every 120 s: slots 12:28, 12:30, 12:32.
func windowBot() *Bot {
	return &Bot{Name: "w", Scenario: "s", IntervalSeconds: 120, Enabled: true,
		StartAt: ts("2026-12-04T17:28:00Z"), EndAt: ts("2026-12-04T17:33:46Z")}
}

func TestBotSlots(t *testing.T) {
	b := windowBot()
	cases := []struct{ now, first, next string }{
		{"2026-12-04T17:00:00Z", "17:28:00", "17:28:00"},
		{"2026-12-04T17:28:00Z", "17:28:00", "17:30:00"},
		{"2026-12-04T17:28:34Z", "17:28:00", "17:30:00"}, // 34 s late: first slot still runs
		{"2026-12-04T17:31:10Z", "17:30:00", "17:32:00"},
		{"2026-12-04T17:40:00Z", "17:38:00", "17:42:00"},
	}
	for _, c := range cases {
		now := ts(c.now)
		if got := b.FirstRunAt(now).Format("15:04:05"); got != c.first {
			t.Errorf("FirstRunAt(%s) = %s, want %s", c.now, got, c.first)
		}
		if got := b.NextRunAfter(now).Format("15:04:05"); got != c.next {
			t.Errorf("NextRunAfter(%s) = %s, want %s", c.now, got, c.next)
		}
	}
	if b.PastEnd(ts("2026-12-04T17:32:00Z")) || !b.PastEnd(ts("2026-12-04T17:34:00Z")) {
		t.Error("PastEnd wrong around end_at 17:33:46")
	}
}

func TestBotLegacyInterval(t *testing.T) {
	b := &Bot{IntervalMinutes: 5}
	now := ts("2026-12-04T17:00:07Z")
	if b.FirstRunAt(now) != now || b.NextRunAfter(now) != now.Add(5*time.Minute) {
		t.Fatal("legacy bot must keep now / now+interval behaviour")
	}
	if b.IntervalLabel() != "5 min" || (&Bot{IntervalSeconds: 90}).IntervalLabel() != "90s" {
		t.Fatal("IntervalLabel")
	}
}

func TestBotValidate(t *testing.T) {
	if err := windowBot().Validate(); err != nil {
		t.Fatal(err)
	}
	bad := []func(*Bot){
		func(b *Bot) { b.IntervalSeconds = 5 },
		func(b *Bot) { b.IntervalSeconds, b.IntervalMinutes = 0, 0 },
		func(b *Bot) { b.StartAt = time.Time{} },              // end without start
		func(b *Bot) { b.EndAt = ts("2026-12-04T17:00:00Z") }, // end before start
		func(b *Bot) { b.Transport = "sctp" },
	}
	for i, mut := range bad {
		b := windowBot()
		mut(b)
		if b.Validate() == nil {
			t.Errorf("case %d: expected error", i)
		}
	}
}

// Old bot files (no new fields) must still load and behave as before.
func TestLegacyBotFileLoads(t *testing.T) {
	dir := t.TempDir()
	if err := SaveBot(dir, &Bot{Name: "old", Scenario: "s", IntervalMinutes: 60, Enabled: true}); err != nil {
		t.Fatal(err)
	}
	b, err := LoadBot(dir, "old")
	if err != nil || b.Anchored() || b.Interval() != time.Hour {
		t.Fatalf("legacy load: %+v %v", b, err)
	}
}
