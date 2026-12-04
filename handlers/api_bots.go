// Copyright (C) 2026 Julien Chavanton <jchavanton@gmail.com>
// SPDX-License-Identifier: Apache-2.0

package handlers

import (
	"errors"
	"net/http"
	"os"
	"strings"
	"time"

	"github.com/gin-gonic/gin"

	"github.com/jchavanton/ace/models"
)

// JSON API for bots, so an external system can create time-boxed
// recurring runs without the HTML forms:
//
//	GET    /api/bots         list
//	GET    /api/bots/:name   one bot
//	PUT    /api/bots/:name   create or replace (body: apiBotSpec)
//	DELETE /api/bots/:name   remove
//
// Runs fired by a bot carry started_by="bot:<name>" in run.json and in
// webhook events, which is how a caller matches results to its bot.

// apiBotSpec is the writable part of a bot. Runtime fields (last run,
// next run) are owned by the scheduler.
type apiBotSpec struct {
	Scenario        string    `json:"scenario"`
	IntervalMinutes int       `json:"interval_minutes"`
	IntervalSeconds int       `json:"interval_seconds"`
	Enabled         *bool     `json:"enabled"` // omitted = true
	StartAt         time.Time `json:"start_at"`
	EndAt           time.Time `json:"end_at"`
	DeleteAfterEnd  bool      `json:"delete_after_end"`
	AllowOverlap    bool      `json:"allow_overlap"`
	NoAlerts        bool      `json:"no_alerts"`
	PublicAddress   string    `json:"public_address"`
	Transport       string    `json:"transport"`
}

// lockBots serialises the bot-writing routes with the scheduler tick.
func lockBots(c *gin.Context) {
	models.BotsMu.Lock()
	defer models.BotsMu.Unlock()
	c.Next()
}

func apiBotName(c *gin.Context) (string, bool) {
	raw := c.Param("name")
	name := sanitizeScenarioName(raw)
	if name == "" || name != raw {
		c.JSON(http.StatusBadRequest, gin.H{"error": "name must be 1-64 letters, digits, _ or -"})
		return "", false
	}
	return name, true
}

func (s *Server) handleAPIBotList(c *gin.Context) {
	bots, err := models.ListBots(s.Cfg.BotsDir)
	if err != nil {
		c.JSON(http.StatusInternalServerError, gin.H{"error": err.Error()})
		return
	}
	if bots == nil {
		bots = []models.Bot{}
	}
	c.JSON(http.StatusOK, bots)
}

func (s *Server) handleAPIBotGet(c *gin.Context) {
	name, ok := apiBotName(c)
	if !ok {
		return
	}
	b, err := models.LoadBot(s.Cfg.BotsDir, name)
	if err != nil {
		c.JSON(http.StatusNotFound, gin.H{"error": "bot not found"})
		return
	}
	c.JSON(http.StatusOK, b)
}

// handleAPIBotPut creates or replaces a bot. Replacing keeps the last
// run fields but resets the schedule, so a changed start_at / interval
// takes effect on the next tick. 201 = created, 200 = replaced.
func (s *Server) handleAPIBotPut(c *gin.Context) {
	name, ok := apiBotName(c)
	if !ok {
		return
	}
	var spec apiBotSpec
	if err := c.ShouldBindJSON(&spec); err != nil {
		c.JSON(http.StatusBadRequest, gin.H{"error": "invalid JSON: " + err.Error()})
		return
	}
	scn := sanitizeScenarioName(spec.Scenario)
	if scn == "" {
		c.JSON(http.StatusBadRequest, gin.H{"error": "scenario required"})
		return
	}
	if _, err := models.LoadScenario(s.Cfg.ScenariosDir, scn); err != nil {
		c.JSON(http.StatusBadRequest, gin.H{"error": "scenario " + scn + " does not exist"})
		return
	}
	if strings.ContainsAny(spec.PublicAddress, " \t\r\n/") {
		c.JSON(http.StatusBadRequest, gin.H{"error": "invalid public_address"})
		return
	}
	b := &models.Bot{Name: name}
	status := http.StatusCreated
	if old, err := models.LoadBot(s.Cfg.BotsDir, name); err == nil {
		status = http.StatusOK
		b.LastRunID, b.LastStatus, b.LastRunAt = old.LastRunID, old.LastStatus, old.LastRunAt
	}
	b.Scenario = scn
	b.IntervalMinutes = spec.IntervalMinutes
	b.IntervalSeconds = spec.IntervalSeconds
	b.Enabled = spec.Enabled == nil || *spec.Enabled
	b.StartAt = spec.StartAt.UTC()
	b.EndAt = spec.EndAt.UTC()
	if spec.StartAt.IsZero() {
		b.StartAt = time.Time{}
	}
	if spec.EndAt.IsZero() {
		b.EndAt = time.Time{}
	}
	b.DeleteAfterEnd = spec.DeleteAfterEnd
	b.AllowOverlap = spec.AllowOverlap
	b.NoAlerts = spec.NoAlerts
	b.PublicAddress = spec.PublicAddress
	b.Transport = strings.ToLower(spec.Transport)
	if err := b.Validate(); err != nil {
		c.JSON(http.StatusBadRequest, gin.H{"error": err.Error()})
		return
	}
	if b.PastEnd(b.FirstRunAt(time.Now().UTC())) {
		c.JSON(http.StatusBadRequest, gin.H{"error": "end_at has already passed"})
		return
	}
	if err := models.SaveBot(s.Cfg.BotsDir, b); err != nil {
		c.JSON(http.StatusInternalServerError, gin.H{"error": err.Error()})
		return
	}
	c.Header("Location", "/api/bots/"+name)
	c.JSON(status, b)
}

func (s *Server) handleAPIBotDelete(c *gin.Context) {
	name, ok := apiBotName(c)
	if !ok {
		return
	}
	if _, err := models.LoadBot(s.Cfg.BotsDir, name); err != nil {
		if errors.Is(err, os.ErrNotExist) {
			c.JSON(http.StatusNotFound, gin.H{"error": "bot not found"})
			return
		}
		c.JSON(http.StatusInternalServerError, gin.H{"error": err.Error()})
		return
	}
	if err := models.DeleteBot(s.Cfg.BotsDir, name); err != nil {
		c.JSON(http.StatusInternalServerError, gin.H{"error": err.Error()})
		return
	}
	c.Status(http.StatusNoContent)
}
