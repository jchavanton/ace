package controller

import (
	"encoding/json"
	"net/http"
	"net/http/httptest"
	"os"
	"path/filepath"
	"testing"
	"time"

	"github.com/jchavanton/ace/config"
	"github.com/jchavanton/ace/models"
)

func schedFixture(t *testing.T) *Scheduler {
	t.Helper()
	dir := t.TempDir()
	cfg := &config.Config{
		ScenariosDir:   filepath.Join(dir, "scenarios"),
		RunsDir:        filepath.Join(dir, "runs"),
		BotsDir:        filepath.Join(dir, "bots"),
		VoipPatrolBin:  filepath.Join(dir, "voip_patrol"),
		VoipPatrolPort: 5060,
		RTPPortStart:   10000,
		RTPPortEnd:     10100,
	}
	for _, d := range []string{cfg.ScenariosDir, cfg.RunsDir, cfg.BotsDir} {
		if err := os.MkdirAll(d, 0o755); err != nil {
			t.Fatal(err)
		}
	}
	if err := os.WriteFile(cfg.VoipPatrolBin, []byte("#!/bin/sh\ntouch results.json\n"), 0o755); err != nil {
		t.Fatal(err)
	}
	if err := os.WriteFile(filepath.Join(cfg.ScenariosDir, "probe.xml"), []byte("<config><actions/></config>"), 0o644); err != nil {
		t.Fatal(err)
	}
	return &Scheduler{Cfg: cfg, Runner: &Runner{Cfg: cfg}}
}

func saveBot(t *testing.T, s *Scheduler, b *models.Bot) {
	t.Helper()
	if err := models.SaveBot(s.Cfg.BotsDir, b); err != nil {
		t.Fatal(err)
	}
}

func loadBot(t *testing.T, s *Scheduler, name string) *models.Bot {
	t.Helper()
	b, err := models.LoadBot(s.Cfg.BotsDir, name)
	if err != nil {
		t.Fatal(err)
	}
	return b
}

// An anchored bot whose first slot passed 30 s ago fires it, then moves
// to the next anchored slot (not now+interval).
func TestTickFiresAnchoredSlot(t *testing.T) {
	s := schedFixture(t)
	start := time.Now().UTC().Add(-30 * time.Second).Truncate(time.Second)
	saveBot(t, s, &models.Bot{Name: "w", Scenario: "probe", IntervalSeconds: 60, Enabled: true,
		StartAt: start, EndAt: start.Add(10 * time.Minute), PublicAddress: "192.0.2.7"})
	s.tick() // computes FirstRunAt = start, fires
	b := loadBot(t, s, "w")
	if b.LastRunID == "" {
		t.Fatalf("expected a run, got %+v", b)
	}
	if !b.NextRunAt.Equal(start.Add(60 * time.Second)) {
		t.Fatalf("NextRunAt = %s, want %s", b.NextRunAt, start.Add(60*time.Second))
	}
	run, err := models.LoadRun(s.Cfg.RunsDir, b.LastRunID)
	if err != nil {
		t.Fatal(err)
	}
	if run.StartedBy != "bot:w" {
		t.Fatalf("started_by = %q", run.StartedBy)
	}
}

func TestTickSkipsStaleSlot(t *testing.T) {
	s := schedFixture(t)
	start := time.Now().UTC().Add(-time.Hour)
	saveBot(t, s, &models.Bot{Name: "w", Scenario: "probe", IntervalSeconds: 600, Enabled: true,
		StartAt: start, EndAt: start.Add(3 * time.Hour), NextRunAt: start.Add(50 * time.Minute)})
	s.tick()
	b := loadBot(t, s, "w")
	if b.LastRunID != "" {
		t.Fatal("a slot 10 min old must be skipped, not fired")
	}
	if !b.NextRunAt.After(time.Now()) {
		t.Fatalf("NextRunAt not advanced: %s", b.NextRunAt)
	}
}

func TestTickFinishesWindow(t *testing.T) {
	s := schedFixture(t)
	start := time.Now().UTC().Add(-time.Hour)
	saveBot(t, s, &models.Bot{Name: "keep", Scenario: "probe", IntervalSeconds: 60, Enabled: true,
		StartAt: start, EndAt: start.Add(5 * time.Minute), NextRunAt: start.Add(6 * time.Minute)})
	saveBot(t, s, &models.Bot{Name: "gone", Scenario: "probe", IntervalSeconds: 60, Enabled: true,
		StartAt: start, EndAt: start.Add(5 * time.Minute), NextRunAt: start.Add(6 * time.Minute), DeleteAfterEnd: true})
	s.tick()
	if b := loadBot(t, s, "keep"); b.Enabled || b.LastRunID != "" {
		t.Fatalf("finished bot should be disabled without running: %+v", b)
	}
	if _, err := models.LoadBot(s.Cfg.BotsDir, "gone"); err == nil {
		t.Fatal("DeleteAfterEnd bot should be removed")
	}
}

func TestNoAlertsBotFilesNoAlert(t *testing.T) {
	s := schedFixture(t)
	saveBot(t, s, &models.Bot{Name: "quiet", Scenario: "probe", IntervalMinutes: 1, NoAlerts: true})
	saveBot(t, s, &models.Bot{Name: "loud", Scenario: "probe", IntervalMinutes: 1})
	s.onRunFinish(&models.Run{ID: "r1", Scenario: "probe", TriggeredBy: "bot:quiet", Status: "error"})
	if alerts, _ := models.ListAlerts(s.Cfg.BotsDir); len(alerts) != 0 {
		t.Fatalf("no_alerts bot filed %d alert(s)", len(alerts))
	}
	if b := loadBot(t, s, "quiet"); b.LastStatus != "fail" {
		t.Fatalf("LastStatus = %q, want fail", b.LastStatus)
	}
	s.onRunFinish(&models.Run{ID: "r2", Scenario: "probe", TriggeredBy: "bot:loud", Status: "error"})
	if alerts, _ := models.ListAlerts(s.Cfg.BotsDir); len(alerts) != 1 {
		t.Fatalf("regular bot filed %d alert(s), want 1", len(alerts))
	}
}

// A paused delete_after_end bot is removed once its window is over;
// one still inside its window, or without delete_after_end, is kept.
func TestTickDeletesPausedBotAfterWindow(t *testing.T) {
	s := schedFixture(t)
	start := time.Now().UTC().Add(-time.Hour)
	saveBot(t, s, &models.Bot{Name: "over", Scenario: "probe", IntervalSeconds: 60,
		StartAt: start, EndAt: start.Add(5 * time.Minute), DeleteAfterEnd: true})
	saveBot(t, s, &models.Bot{Name: "inside", Scenario: "probe", IntervalSeconds: 60,
		StartAt: start, EndAt: time.Now().UTC().Add(time.Hour), DeleteAfterEnd: true})
	saveBot(t, s, &models.Bot{Name: "keep", Scenario: "probe", IntervalSeconds: 60,
		StartAt: start, EndAt: start.Add(5 * time.Minute)})
	s.tick()
	if _, err := models.LoadBot(s.Cfg.BotsDir, "over"); err == nil {
		t.Fatal("paused bot past its window should be deleted")
	}
	for _, name := range []string{"inside", "keep"} {
		if b := loadBot(t, s, name); b.Enabled || b.LastRunID != "" {
			t.Fatalf("%s must stay paused and unrun: %+v", name, b)
		}
	}
}

// Finishing a bot's window posts one "bot.finished" event.
func TestFinishPostsBotFinished(t *testing.T) {
	got := make(chan map[string]any, 4)
	srv := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		var ev map[string]any
		_ = json.NewDecoder(r.Body).Decode(&ev)
		got <- ev
		w.WriteHeader(http.StatusNoContent)
	}))
	defer srv.Close()
	s := schedFixture(t)
	s.Webhook = NewWebhookPoster(srv.URL, "", 5*time.Second)
	start := time.Now().UTC().Add(-time.Hour)
	saveBot(t, s, &models.Bot{Name: "hct-u-0", Scenario: "probe", IntervalSeconds: 60, Enabled: true,
		StartAt: start, EndAt: start.Add(5 * time.Minute), NextRunAt: start.Add(6 * time.Minute),
		DeleteAfterEnd: true, LastRunID: "r9"})
	s.tick()
	select {
	case ev := <-got:
		if ev["event"] != "bot.finished" || ev["bot"] != "hct-u-0" || ev["deleted"] != true || ev["last_run_id"] != "r9" {
			t.Fatalf("event: %v", ev)
		}
	case <-time.After(3 * time.Second):
		t.Fatal("no bot.finished event")
	}
	s.tick() // bot is gone: no second event
	select {
	case ev := <-got:
		t.Fatalf("unexpected second event: %v", ev)
	case <-time.After(200 * time.Millisecond):
	}
}
