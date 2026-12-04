// Copyright (C) 2026 Julien Chavanton <jchavanton@gmail.com>
// SPDX-License-Identifier: Apache-2.0

package models

import (
	"encoding/json"
	"errors"
	"fmt"
	"os"
	"path/filepath"
	"sort"
	"strings"
	"sync"
	"time"
)

// BotsMu serialises read-modify-write of bot files between the
// scheduler (ticks every second) and the UI / API handlers, so a tick
// cannot save a stale copy over an edit, replace or delete.
var BotsMu sync.Mutex

// Bot is a scheduled recurring execution of a scenario. Bots are
// persisted as JSON files under $BotsDir/<name>.json. When a scheduled
// run finishes with any FAIL call or a non-done status, the scheduler
// appends an Alert record so the operator sees a red badge in /bots.
type Bot struct {
	// Name is the URL slug + JSON filename basename. Constrained to
	// letters, digits, '_' and '-' by the handler.
	Name string `json:"name"`

	// Scenario is the scenario file (without .xml) this bot runs.
	Scenario string `json:"scenario"`

	// IntervalMinutes is how often the bot triggers. Must be >= 1 unless
	// IntervalSeconds is set.
	IntervalMinutes int `json:"interval_minutes"`

	// IntervalSeconds, when > 0, overrides IntervalMinutes for
	// sub-minute precision (API callers). Must be >= MinIntervalSeconds.
	IntervalSeconds int `json:"interval_seconds,omitempty"`

	// Enabled = false pauses the schedule without deleting the bot.
	Enabled bool `json:"enabled"`

	// StartAt anchors the schedule: runs land on StartAt + k*interval
	// instead of "interval after the previous fire", so they don't
	// drift. Zero = legacy behaviour (first run on the next tick).
	StartAt time.Time `json:"start_at,omitempty"`

	// EndAt, when set, is the last instant a run may be scheduled. Once
	// the next slot is past EndAt the bot is finished: it is disabled,
	// or deleted when DeleteAfterEnd is set.
	EndAt          time.Time `json:"end_at,omitempty"`
	DeleteAfterEnd bool      `json:"delete_after_end,omitempty"`

	// AllowOverlap lets a run start while the previous run of the same
	// scenario is still going (needs auto-allocated ports). Default
	// false = hold the slot until the scenario is free.
	AllowOverlap bool `json:"allow_overlap,omitempty"`

	// NoAlerts skips the alert state machine (alerts.json + email) for
	// this bot — for bots driven by an external system that does its
	// own result handling.
	NoAlerts bool `json:"no_alerts,omitempty"`

	// PublicAddress / Transport override the scenario's saved values
	// for this bot's runs. Empty = use the scenario's.
	PublicAddress string `json:"public_address,omitempty"`
	Transport     string `json:"transport,omitempty"`

	// LastRunID / LastStatus reflect the most recent triggered run, so
	// the list view can show status without reloading every run.json.
	LastRunID  string    `json:"last_run_id,omitempty"`
	LastStatus string    `json:"last_status,omitempty"` // done | error | stopped | fail
	LastRunAt  time.Time `json:"last_run_at,omitempty"`

	// NextRunAt is the wall-clock time the scheduler will next consider
	// this bot for firing. Advanced after each trigger.
	NextRunAt time.Time `json:"next_run_at,omitempty"`
}

// MinIntervalSeconds is the shortest allowed bot interval.
const MinIntervalSeconds = 10

// MaxLateness is how late an anchored (StartAt) slot may still fire,
// e.g. after an ace restart or a bot created just after its StartAt.
// Older slots are skipped rather than run in a burst.
const MaxLateness = 2 * time.Minute

// Interval returns the effective interval (0 = invalid / unset).
func (b *Bot) Interval() time.Duration {
	if b.IntervalSeconds > 0 {
		return time.Duration(b.IntervalSeconds) * time.Second
	}
	return time.Duration(b.IntervalMinutes) * time.Minute
}

// IntervalLabel renders the interval for the UI ("90s", "5 min").
func (b *Bot) IntervalLabel() string {
	if b.IntervalSeconds > 0 {
		if b.IntervalSeconds%60 == 0 {
			return fmt.Sprintf("%d min", b.IntervalSeconds/60)
		}
		return fmt.Sprintf("%ds", b.IntervalSeconds)
	}
	return fmt.Sprintf("%d min", b.IntervalMinutes)
}

// Anchored reports whether runs are pinned to StartAt + k*interval.
func (b *Bot) Anchored() bool { return !b.StartAt.IsZero() }

// SlotAtOrAfter returns the first anchored slot >= t (StartAt if t is
// before it). Only meaningful when Anchored and Interval > 0.
func (b *Bot) SlotAtOrAfter(t time.Time) time.Time {
	iv := b.Interval()
	if !t.After(b.StartAt) || iv <= 0 {
		return b.StartAt
	}
	k := (t.Sub(b.StartAt) + iv - 1) / iv
	return b.StartAt.Add(k * iv)
}

// FirstRunAt is the NextRunAt a freshly created / re-enabled bot gets:
// "now" for legacy bots, else the first slot that is not older than
// MaxLateness (so a bot created a few seconds after StartAt still runs
// its first slot).
func (b *Bot) FirstRunAt(now time.Time) time.Time {
	if !b.Anchored() {
		return now
	}
	return b.SlotAtOrAfter(now.Add(-MaxLateness))
}

// NextRunAfter is the NextRunAt after a fire at now: now+interval for
// legacy bots, else the first anchored slot strictly after now.
func (b *Bot) NextRunAfter(now time.Time) time.Time {
	if !b.Anchored() {
		return now.Add(b.Interval())
	}
	return b.SlotAtOrAfter(now.Add(time.Nanosecond))
}

// PastEnd reports whether slot t lies after the bot's EndAt.
func (b *Bot) PastEnd(t time.Time) bool { return !b.EndAt.IsZero() && t.After(b.EndAt) }

// Validate checks the schedule fields. Name / scenario existence are
// checked by the caller.
func (b *Bot) Validate() error {
	if b.IntervalSeconds < 0 || b.IntervalMinutes < 0 {
		return errors.New("interval must not be negative")
	}
	if b.IntervalSeconds > 0 && b.IntervalSeconds < MinIntervalSeconds {
		return fmt.Errorf("interval_seconds must be >= %d", MinIntervalSeconds)
	}
	if b.IntervalSeconds == 0 && b.IntervalMinutes < 1 {
		return errors.New("interval_minutes (>= 1) or interval_seconds is required")
	}
	if !b.EndAt.IsZero() && b.StartAt.IsZero() {
		return errors.New("end_at requires start_at")
	}
	if !b.EndAt.IsZero() && b.EndAt.Before(b.StartAt) {
		return errors.New("end_at is before start_at")
	}
	switch b.Transport {
	case "", "udp", "tcp", "tls":
	default:
		return fmt.Errorf("transport %q must be udp, tcp or tls", b.Transport)
	}
	return nil
}

// Alert is one failure record. Kept as a single append-only file
// ($BotsDir/alerts.json, JSON-per-line) rather than per-bot files so
// the "recent alerts" view is a single read.
type Alert struct {
	ID       string    `json:"id"` // sortable: RFC3339Nano-<bot>
	Bot      string    `json:"bot"`
	Scenario string    `json:"scenario"`
	RunID    string    `json:"run_id"`
	At       time.Time `json:"at"`
	Reason   string    `json:"reason"` // "FAIL: 2/5", "error: voip_patrol crashed", ...
	Acked    bool      `json:"acked,omitempty"`
}

// SaveBot writes the bot to $dir/<name>.json atomically.
func SaveBot(dir string, b *Bot) error {
	if err := os.MkdirAll(dir, 0o755); err != nil {
		return err
	}
	path := filepath.Join(dir, b.Name+".json")
	tmp, err := os.CreateTemp(dir, "."+b.Name+".*.tmp")
	if err != nil {
		return err
	}
	defer os.Remove(tmp.Name())
	enc := json.NewEncoder(tmp)
	enc.SetIndent("", "  ")
	if err := enc.Encode(b); err != nil {
		tmp.Close()
		return err
	}
	if err := tmp.Close(); err != nil {
		return err
	}
	return os.Rename(tmp.Name(), path)
}

// LoadBot reads one bot by name.
func LoadBot(dir, name string) (*Bot, error) {
	f, err := os.Open(filepath.Join(dir, name+".json"))
	if err != nil {
		return nil, err
	}
	defer f.Close()
	var b Bot
	if err := json.NewDecoder(f).Decode(&b); err != nil {
		return nil, err
	}
	return &b, nil
}

// ListBots returns every bot in dir, sorted by name. Missing dir =
// empty slice (fresh install has no bots).
func ListBots(dir string) ([]Bot, error) {
	entries, err := os.ReadDir(dir)
	if err != nil {
		if errors.Is(err, os.ErrNotExist) {
			return nil, nil
		}
		return nil, err
	}
	var out []Bot
	for _, e := range entries {
		if e.IsDir() || !strings.HasSuffix(e.Name(), ".json") {
			continue
		}
		name := strings.TrimSuffix(e.Name(), ".json")
		b, err := LoadBot(dir, name)
		if err != nil {
			continue
		}
		// Sibling files in this dir (alerts.json, alert_config.json,
		// alert_state.json) parse as a Bot with a zero Name. Positive
		// filter: a real bot has Name matching the filename.
		if b.Name == "" || b.Name != name {
			continue
		}
		out = append(out, *b)
	}
	sort.Slice(out, func(i, j int) bool { return out[i].Name < out[j].Name })
	return out, nil
}

// DeleteBot removes a bot file. ENOENT is not an error.
func DeleteBot(dir, name string) error {
	path := filepath.Join(dir, name+".json")
	if err := os.Remove(path); err != nil && !errors.Is(err, os.ErrNotExist) {
		return err
	}
	return nil
}

// AppendAlert appends one alert record to $dir/alerts.json (JSON per
// line — same shape as voip_patrol's results.json, so the reader is
// symmetrical).
func AppendAlert(dir string, a Alert) error {
	if err := os.MkdirAll(dir, 0o755); err != nil {
		return err
	}
	path := filepath.Join(dir, "alerts.json")
	f, err := os.OpenFile(path, os.O_APPEND|os.O_CREATE|os.O_WRONLY, 0o644)
	if err != nil {
		return err
	}
	defer f.Close()
	b, err := json.Marshal(a)
	if err != nil {
		return err
	}
	if _, err := f.Write(append(b, '\n')); err != nil {
		return err
	}
	return nil
}

// ListAlerts reads alerts.json. Returns newest first. Missing file =
// empty slice. Malformed lines are skipped rather than failing the
// load, matching the voip_patrol results.json parser.
func ListAlerts(dir string) ([]Alert, error) {
	path := filepath.Join(dir, "alerts.json")
	f, err := os.Open(path)
	if err != nil {
		if errors.Is(err, os.ErrNotExist) {
			return nil, nil
		}
		return nil, err
	}
	defer f.Close()
	dec := json.NewDecoder(f)
	var out []Alert
	for {
		var a Alert
		if err := dec.Decode(&a); err != nil {
			break
		}
		out = append(out, a)
	}
	sort.Slice(out, func(i, j int) bool { return out[i].At.After(out[j].At) })
	return out, nil
}

// TrimAlerts keeps the newest `keep` rows in alerts.json and rewrites
// the file atomically. keep <= 0 is a no-op (0 = "disabled" per config
// semantics). Missing file is also a no-op — nothing to trim. Returns
// the number of rows removed.
func TrimAlerts(dir string, keep int) (int, error) {
	if keep <= 0 {
		return 0, nil
	}
	alerts, err := ListAlerts(dir)
	if err != nil {
		return 0, err
	}
	if len(alerts) <= keep {
		return 0, nil
	}
	// ListAlerts returns newest-first. Keep the head; drop the tail.
	kept := alerts[:keep]
	removed := len(alerts) - keep
	// Preserve chronological order in the file so future appends stay
	// cheap; ListAlerts sorts on read.
	sort.Slice(kept, func(i, j int) bool { return kept[i].At.Before(kept[j].At) })
	path := filepath.Join(dir, "alerts.json")
	tmp, err := os.CreateTemp(dir, ".alerts.*.tmp")
	if err != nil {
		return 0, err
	}
	defer os.Remove(tmp.Name())
	enc := json.NewEncoder(tmp)
	for _, a := range kept {
		if err := enc.Encode(a); err != nil {
			tmp.Close()
			return 0, err
		}
	}
	if err := tmp.Close(); err != nil {
		return 0, err
	}
	if err := os.Rename(tmp.Name(), path); err != nil {
		return 0, err
	}
	return removed, nil
}

// AckAlert flips the Acked flag on the alert with the matching ID and
// rewrites alerts.json. Not found = no-op (idempotent from the UI's
// perspective).
func AckAlert(dir, id string) error {
	alerts, err := ListAlerts(dir)
	if err != nil {
		return err
	}
	changed := false
	for i := range alerts {
		if alerts[i].ID == id && !alerts[i].Acked {
			alerts[i].Acked = true
			changed = true
		}
	}
	if !changed {
		return nil
	}
	// Preserve original (chronological) order in the file so appending
	// stays cheap; ListAlerts sorts on read.
	sort.Slice(alerts, func(i, j int) bool { return alerts[i].At.Before(alerts[j].At) })
	path := filepath.Join(dir, "alerts.json")
	tmp, err := os.CreateTemp(dir, ".alerts.*.tmp")
	if err != nil {
		return err
	}
	defer os.Remove(tmp.Name())
	enc := json.NewEncoder(tmp)
	for _, a := range alerts {
		if err := enc.Encode(a); err != nil {
			tmp.Close()
			return err
		}
	}
	if err := tmp.Close(); err != nil {
		return err
	}
	return os.Rename(tmp.Name(), path)
}

// UnackedAlertCount returns the number of alerts with Acked=false. Used
// by the navbar badge; a full ListAlerts + count is fine (alerts.json
// is bounded — an operator will ack or the file will be pruned).
func UnackedAlertCount(dir string) int {
	alerts, _ := ListAlerts(dir)
	n := 0
	for _, a := range alerts {
		if !a.Acked {
			n++
		}
	}
	return n
}

// NewAlertID mints a sortable alert ID. Two alerts at the same instant
// for the same bot are indistinguishable — acceptable, alerts aren't
// keyed by anything downstream.
func NewAlertID(at time.Time, bot string) string {
	return fmt.Sprintf("%s-%s", at.UTC().Format("20060102T150405.000000000Z"), bot)
}
