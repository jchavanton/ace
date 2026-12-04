package handlers

import (
	"encoding/json"
	"net/http"
	"net/http/httptest"
	"strings"
	"testing"
	"time"

	"github.com/gin-gonic/gin"

	"github.com/jchavanton/ace/models"
)

func botReq(t *testing.T, r *gin.Engine, method, path, body string) (int, map[string]any) {
	t.Helper()
	w := httptest.NewRecorder()
	req := httptest.NewRequest(method, path, strings.NewReader(body))
	req.Header.Set("Content-Type", "application/json")
	r.ServeHTTP(w, req)
	var out map[string]any
	if w.Body.Len() > 0 && w.Body.String()[0] == '{' {
		_ = json.Unmarshal(w.Body.Bytes(), &out)
	}
	return w.Code, out
}

func TestAPIBotLifecycle(t *testing.T) {
	r, cfg := apiServer(t)
	start := time.Now().UTC().Add(time.Hour).Truncate(time.Second)
	spec := `{"scenario":"probe","interval_seconds":120,"start_at":"` + start.Format(time.RFC3339) +
		`","end_at":"` + start.Add(346*time.Second).Format(time.RFC3339) +
		`","delete_after_end":true,"allow_overlap":true,"no_alerts":true,"public_address":"192.0.2.7","transport":"UDP"}`

	code, body := botReq(t, r, http.MethodPut, "/api/bots/hct-abc", spec)
	if code != http.StatusCreated {
		t.Fatalf("create: %d %v", code, body)
	}
	b, err := models.LoadBot(cfg.BotsDir, "hct-abc")
	if err != nil {
		t.Fatal(err)
	}
	if !b.Enabled || b.IntervalSeconds != 120 || !b.StartAt.Equal(start) || !b.DeleteAfterEnd ||
		!b.AllowOverlap || !b.NoAlerts || b.PublicAddress != "192.0.2.7" || b.Transport != "udp" {
		t.Fatalf("stored bot: %+v", b)
	}

	if code, _ := botReq(t, r, http.MethodPut, "/api/bots/hct-abc", spec); code != http.StatusOK {
		t.Fatalf("replace: %d", code)
	}
	if code, body := botReq(t, r, http.MethodGet, "/api/bots/hct-abc", ""); code != http.StatusOK || body["scenario"] != "probe" {
		t.Fatalf("get: %d %v", code, body)
	}
	w := httptest.NewRecorder()
	r.ServeHTTP(w, httptest.NewRequest(http.MethodGet, "/api/bots", nil))
	var list []models.Bot
	if err := json.Unmarshal(w.Body.Bytes(), &list); err != nil || len(list) != 1 {
		t.Fatalf("list: %s", w.Body.String())
	}
	if code, _ := botReq(t, r, http.MethodDelete, "/api/bots/hct-abc", ""); code != http.StatusNoContent {
		t.Fatalf("delete: %d", code)
	}
	if code, _ := botReq(t, r, http.MethodDelete, "/api/bots/hct-abc", ""); code != http.StatusNotFound {
		t.Fatalf("second delete: %d", code)
	}
}

func TestAPIBotRejects(t *testing.T) {
	r, _ := apiServer(t)
	past := time.Now().UTC().Add(-time.Hour)
	cases := map[string]string{
		"bad json":       `{`,
		"no scenario":    `{"interval_seconds":60}`,
		"unknown scen":   `{"scenario":"nope","interval_seconds":60}`,
		"short interval": `{"scenario":"probe","interval_seconds":5}`,
		"no interval":    `{"scenario":"probe"}`,
		"end before":     `{"scenario":"probe","interval_seconds":60,"start_at":"2026-12-04T12:00:00Z","end_at":"2026-12-04T11:00:00Z"}`,
		"window over": `{"scenario":"probe","interval_seconds":60,"start_at":"` + past.Format(time.RFC3339) +
			`","end_at":"` + past.Add(time.Minute).Format(time.RFC3339) + `"}`,
	}
	for name, body := range cases {
		if code, out := botReq(t, r, http.MethodPut, "/api/bots/x", body); code != http.StatusBadRequest {
			t.Errorf("%s: got %d %v, want 400", name, code, out)
		}
	}
	if code, _ := botReq(t, r, http.MethodPut, "/api/bots/bad.name", `{"scenario":"probe","interval_minutes":1}`); code != http.StatusBadRequest {
		t.Errorf("bad name: got %d", code)
	}
}
