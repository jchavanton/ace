// Copyright (C) 2026 Julien Chavanton <jchavanton@gmail.com>
// SPDX-License-Identifier: Apache-2.0

// Package handlers wires the gin routes for the ace admin UI.
package handlers

import (
	"encoding/xml"
	"fmt"
	"io"
	"net"
	"net/http"
	"net/url"
	"os"
	"path/filepath"
	"sort"
	"strconv"
	"strings"

	"github.com/gin-gonic/gin"

	"github.com/jchavanton/ace/config"
	"github.com/jchavanton/ace/controller"
	"github.com/jchavanton/ace/models"
)

// Server holds shared state for the handlers.
type Server struct {
	Cfg      *config.Config
	Runner   *controller.Runner
	Firewall *controller.Firewall // nil = firewall page disabled
	Cleanup  *controller.Cleanup  // nil = /alerts "run now" disabled
	APILog   *APILog              // ring buffer surfaced on /api-docs
}

// Register installs the routes on r. When Cfg.BasicAuthHtpasswd is set,
// a Basic-Auth middleware runs on every route; empty = no auth (matches
// the LAN-only default).
func (s *Server) Register(r *gin.Engine) {
	r.Use(basicAuth(s.Cfg.BasicAuthHtpasswd))
	if s.APILog == nil {
		s.APILog = NewAPILog(500)
	}
	apiLog := apiLogMiddleware(s.APILog)
	r.GET("/", s.handleIndex)
	r.GET("/scenarios", s.handleScenarios)
	r.POST("/scenarios", s.handleScenarioCreate)
	r.GET("/scenarios/:name", s.handleScenarioDetail)
	r.POST("/scenarios/:name", s.handleScenarioSave)
	r.POST("/scenarios/:name/delete", s.handleScenarioDelete)
	r.GET("/scenarios/:name/rename", s.handleScenarioRenameForm)
	r.POST("/scenarios/:name/rename", s.handleScenarioRename)
	r.GET("/scenarios/:name/copy", s.handleScenarioCopyForm)
	r.POST("/scenarios/:name/copy", s.handleScenarioCopy)
	r.POST("/scenarios/:name/run", s.handleRun)
	r.POST("/api/scenarios/:name/run", apiLog, s.handleAPIRun)
	r.GET("/api/runs/:id", apiLog, s.handleAPIRunStatus)
	r.GET("/api/bots", apiLog, s.handleAPIBotList)
	r.GET("/api/bots/:name", apiLog, s.handleAPIBotGet)
	r.PUT("/api/bots/:name", apiLog, lockBots, s.handleAPIBotPut)
	r.DELETE("/api/bots/:name", apiLog, lockBots, s.handleAPIBotDelete)
	r.POST("/runs/:id/stop", s.handleRunStop)
	r.GET("/runs", s.handleRuns)
	r.GET("/runs/:id", s.handleRunDetail)
	r.GET("/runs/:id/log", s.handleRunLog)
	r.GET("/runs/:id/pjsua-log", s.handleRunPJSUALog)
	r.GET("/runs/:id/wav/:file", s.handleRunWAV)
	r.POST("/runs/:id/delete", s.handleRunDelete)
	r.GET("/firewall", s.handleFirewall)
	r.POST("/firewall", s.handleFirewallSave)
	r.GET("/bots", s.handleBots)
	r.POST("/bots", lockBots, s.handleBotCreate)
	r.POST("/bots/:name", lockBots, s.handleBotUpdate)
	r.GET("/bots/:name/rename", s.handleBotRenameForm)
	r.POST("/bots/:name/rename", lockBots, s.handleBotRename)
	r.POST("/bots/:name/toggle", lockBots, s.handleBotToggle)
	r.POST("/bots/:name/delete", lockBots, s.handleBotDelete)
	r.POST("/bots/:name/run", lockBots, s.handleBotRun)
	r.GET("/bots/:name/report", s.handleBotReport)
	r.GET("/api/metrics/range", apiLog, s.handleMetricsRange)
	r.POST("/alerts/:id/ack", s.handleAlertAck)
	r.GET("/alerts", s.handleAlerts)
	r.POST("/alerts/config", s.handleAlertConfigSave)
	r.POST("/alerts/test", s.handleAlertTest)
	r.POST("/alerts/retention", s.handleAlertsRetentionSave)
	r.POST("/alerts/host-thresholds", s.handleAlertHostThresholdsSave)
	r.POST("/alerts/clear/:name", s.handleAlertClear)
	r.POST("/runs/retention", s.handleRunsRetentionSave)
	r.POST("/runs/cleanup", s.handleRunsCleanupNow)
	r.GET("/api-docs", s.handleAPIDocs)
	r.GET("/monitoring", s.handleMonitoring)
}

// handleMonitoring renders /monitoring. The template loads host CPU /
// mem / disk / load / net panels from /api/metrics/range (no
// started_by filter — these are global per-prometheus).
func (s *Server) handleMonitoring(c *gin.Context) {
	s.render(c, http.StatusOK, gin.H{
		"Title":           "Monitoring",
		"Page":            "monitoring",
		"ContentTemplate": "content_monitoring",
		"MetricsEnabled":  s.Cfg.PrometheusURL != "",
	})
}

func (s *Server) handleAPIDocs(c *gin.Context) {
	var entries []APILogEntry
	if s.APILog != nil {
		entries = s.APILog.Snapshot()
	}
	s.render(c, http.StatusOK, gin.H{
		"Title":           "API",
		"Page":            "api-docs",
		"ContentTemplate": "content_api_docs",
		"APILogEntries":   entries,
	})
}

func (s *Server) handleIndex(c *gin.Context) {
	c.Redirect(http.StatusSeeOther, "/scenarios")
}

// render wraps c.HTML with the shared layout data (the navbar's
// unacked-alert badge). Every page-rendering handler goes through here
// so the count stays consistent across tabs.
func (s *Server) render(c *gin.Context, status int, data gin.H) {
	if _, ok := data["UnackedAlerts"]; !ok {
		data["UnackedAlerts"] = models.UnackedAlertCount(s.Cfg.BotsDir)
	}
	if _, ok := data["FiringCount"]; !ok {
		firing, _ := models.FiringBots(s.Cfg.BotsDir)
		data["FiringCount"] = len(firing)
	}
	if _, ok := data["VoipPatrolVersion"]; !ok {
		data["VoipPatrolVersion"] = s.Cfg.VoipPatrolVersion
	}
	c.HTML(status, "layout", data)
}

func (s *Server) handleScenarios(c *gin.Context) {
	scenarios, err := models.LoadScenarios(s.Cfg.ScenariosDir)
	if err != nil {
		c.String(http.StatusInternalServerError, "load scenarios: %v", err)
		return
	}
	runs, _ := models.ListRuns(s.Cfg.RunsDir)
	if len(runs) > 5 {
		runs = runs[:5]
	}
	s.render(c, http.StatusOK, gin.H{
		"Title":           "Scenarios",
		"Page":            "scenarios",
		"ContentTemplate": "content_scenarios",
		"Scenarios":       scenarios,
		"RecentRuns":      runs,
		"ActiveRuns":      s.Runner.ActiveRuns(),
		"ScenariosDir":    s.Cfg.ScenariosDir,
		// Global defaults, shown greyed-out in the Ports column for
		// scenarios without saved overrides so users see what the
		// list-view "Run" button would actually use.
		"DefaultSIPPort":  s.Cfg.VoipPatrolPort,
		"DefaultRTPStart": s.Cfg.RTPPortStart,
		"DefaultRTPEnd":   s.Cfg.RTPPortEnd,
		"DefaultTimeout":  s.Cfg.DefaultTimeoutSeconds,
	})
}

func (s *Server) handleScenarioDetail(c *gin.Context) {
	name := c.Param("name")
	scn, err := models.LoadScenario(s.Cfg.ScenariosDir, name)
	if err != nil {
		c.String(http.StatusNotFound, "scenario %q: %v", name, err)
		return
	}
	xml, err := scn.ReadXML()
	if err != nil {
		c.String(http.StatusInternalServerError, "read xml: %v", err)
		return
	}
	// Prefill: scenario-saved ports override the runner defaults on a
	// per-field basis. That way a scenario can save only SIP, leaving
	// RTP to the runner's default, and the form reflects that mix.
	sipDefault := s.Cfg.VoipPatrolPort
	rtpStartDefault := s.Cfg.RTPPortStart
	rtpEndDefault := s.Cfg.RTPPortEnd
	if scn.Ports.SIP != 0 {
		sipDefault = scn.Ports.SIP
	}
	if scn.Ports.RTPPortStart != 0 {
		rtpStartDefault = scn.Ports.RTPPortStart
	}
	if scn.Ports.RTPPortEnd != 0 {
		rtpEndDefault = scn.Ports.RTPPortEnd
	}
	// Timeout prefill: scenario override wins over the global default.
	// The template distinguishes "unset" (empty field, will fall back)
	// from the -1 sentinel ("unlimited" — the input shows 0). Positive
	// = seconds. When neither scenario nor config sets a value, the
	// field starts empty so the operator sees "no cap in effect".
	timeoutDefault := scn.Ports.TimeoutSeconds
	if timeoutDefault == 0 && s.Cfg.DefaultTimeoutSeconds > 0 {
		timeoutDefault = s.Cfg.DefaultTimeoutSeconds
	}
	// Effective public IP for the dropdown's initial selection: the
	// scenario's saved value wins over the global default. Empty means
	// "no --ip-addr passed" (voip_patrol picks its own).
	selectedIP := scn.Ports.PublicAddress
	if selectedIP == "" {
		selectedIP = s.Cfg.PublicAddress
	}
	// Available IPs shown in the dropdown: detected locals + detected
	// public, de-duped, plus the currently-selected value if it isn't
	// in either list (e.g. an operator hand-edited the sidecar with a
	// third-party address).
	ipOptions := make([]string, 0, len(s.Cfg.LocalIPs)+2)
	seen := map[string]struct{}{}
	add := func(ip string) {
		if ip == "" {
			return
		}
		if _, ok := seen[ip]; ok {
			return
		}
		seen[ip] = struct{}{}
		ipOptions = append(ipOptions, ip)
	}
	for _, ip := range s.Cfg.LocalIPs {
		add(ip)
	}
	add(s.Cfg.DetectedPublicIP)
	add(selectedIP)
	s.render(c, http.StatusOK, gin.H{
		"Title":           scn.Name,
		"Page":            "scenarios",
		"ContentTemplate": "content_scenario_detail",
		"Scenario":        scn,
		"XML":             xml,
		// ScenarioRunning gates the Delete button — same scenario file
		// being read by a live run shouldn't be removed. Run is now
		// always enabled since users can pick different ports.
		"ScenarioRunning":  s.Runner.IsScenarioRunning(scn.Name),
		"ActiveRuns":       s.Runner.ActiveRuns(),
		"DefaultSIPPort":   sipDefault,
		"DefaultRTPStart":  rtpStartDefault,
		"DefaultRTPEnd":    rtpEndDefault,
		"DefaultTimeout":   timeoutDefault,
		"PublicIPOptions":  ipOptions,
		"SelectedPublicIP": selectedIP,
		"LocalIPs":         s.Cfg.LocalIPs,
		"DetectedPublicIP": s.Cfg.DetectedPublicIP,
		// Empty = "no override" (mixed mode — voip_patrol listens on
		// all transports; scenario XML picks per-action). "udp"/"tcp"
		// pass --udp/--tcp; "tls" is a saved marker only.
		"SelectedTransport":   scn.Ports.Transport,
		"SelectedNameservers": scn.Ports.Nameservers,
		// HasSavedPorts controls whether the "Reset saved ports" hint
		// shows next to the Save button.
		"HasSavedPorts": scn.Ports != (models.ScenarioPorts{}),
		// AutoPorts drives the "pick free ports automatically" checkbox.
		// Default-on when the sidecar has no SIP/RTP pins — the runner
		// will walk free SIP (+2) and RTP (+100) windows at Start time.
		// Off when the sidecar has pinned values, so the operator sees
		// their saved choice applied verbatim.
		"AutoPorts": scn.Ports.SIP == 0 && scn.Ports.RTPPortStart == 0 && scn.Ports.RTPPortEnd == 0,
		// Verdict thresholds and the "XML missing energy_stats" warning
		// flag. The flag is a cheap substring check — operators can
		// easily beat it with comments or attribute quoting variants,
		// but it's good enough as a nudge (we deliberately picked the
		// non-invasive route and don't block saves on it).
		"VerdictMinRxMs":         scn.Verdict.MinRxVoiceMs,
		"VerdictMinTxMs":         scn.Verdict.MinTxVoiceMs,
		"VerdictMinRxLevelAvg":   scn.Verdict.MinRxLevelAvg,
		"VerdictMinTxLevelAvg":   scn.Verdict.MinTxLevelAvg,
		"VerdictMinRxLevelPeak":  scn.Verdict.MinRxLevelPeak,
		"VerdictMinTxLevelPeak":  scn.Verdict.MinTxLevelPeak,
		"VerdictMaxRxLevelPeak":    scn.Verdict.MaxRxLevelPeak,
		"VerdictMaxTxLevelPeak":    scn.Verdict.MaxTxLevelPeak,
		"VerdictMaxToneDetectedMs": scn.Verdict.MaxToneDetectedMs,
		// Whether this scenario declares a non-empty detect_tone — the
		// UI surfaces this so operators can see that the "tone required"
		// check will run. voip_patrol takes detect_tone as a
		// "freq[,duration_ms]" string, not a boolean, so any non-empty
		// value enables the detector.
		"ScenarioHasDetectTone":  models.XMLHasDetectTone(xml),
		"VerdictEnergyStatsMiss": scn.Verdict.NeedsEnergyStats() && !strings.Contains(xml, "energy_stats=\"true\""),
	})
}

func (s *Server) handleRun(c *gin.Context) {
	run, status, err := s.startScenarioRun(c)
	if err != nil {
		c.String(status, "%v", err)
		return
	}
	c.Redirect(http.StatusSeeOther, "/runs/"+run.ID)
}

// startScenarioRun starts the scenario named in the route, shared by the
// Run form and POST /api/scenarios/:name/run. On error it returns the
// HTTP status to answer with.
func (s *Server) startScenarioRun(c *gin.Context) (*models.Run, int, error) {
	name := c.Param("name")
	scn, err := models.LoadScenario(s.Cfg.ScenariosDir, name)
	if err != nil {
		return nil, http.StatusNotFound, fmt.Errorf("scenario %q: %v", name, err)
	}
	// Start launches voip_patrol in a background goroutine and returns
	// immediately with the run record (status=running). The goroutine
	// outlives this HTTP request, so navigating away or closing the tab
	// doesn't kill voip_patrol.
	// Prefer the authenticated user from the basic-auth middleware; fall
	// back to X-Forwarded-Email so the field stays populated if an
	// oauth2-proxy is later put in front. Empty when auth is disabled —
	// StartedBy just stays blank in run.json.
	user := c.GetString(ctxUserKey)
	if user == "" {
		user = c.GetHeader("X-Forwarded-Email")
	}
	// Port overrides from the Run form. Empty strings → 0. Precedence
	// is: form value → scenario's saved ports → runner config
	// defaults (the runner does the last step itself). We apply the
	// middle step here so a bare "Run" from the list submits the
	// scenario's saved ports without needing the detail page.
	ports, err := parsePorts(c)
	if err != nil {
		return nil, http.StatusBadRequest, err
	}
	// Auto-ports resolution:
	//   - Detail-page Run always posts auto_ports_present=1 plus either
	//     auto_ports=1 (checked) or no auto_ports field (unchecked). The
	//     marker lets us distinguish "unchecked" from the list view's
	//     empty POST — HTML checkboxes submit nothing when off.
	//   - List-view Run has no auto_ports_present. Infer auto mode from
	//     the sidecar: no SIP/RTP pin → auto, pinned → honor the pin.
	// Any typed form value (sip_port / rtp_start / rtp_end non-zero)
	// still overrides — explicit user input wins over the mode.
	var autoPorts bool
	if c.PostForm("auto_ports_present") != "" {
		autoPorts = c.PostForm("auto_ports") != ""
	} else {
		autoPorts = scn.Ports.SIP == 0 && scn.Ports.RTPPortStart == 0 && scn.Ports.RTPPortEnd == 0
	}
	if autoPorts {
		ports.SIP = 0
		ports.RTPPortStart = 0
		ports.RTPPortEnd = 0
	} else {
		if ports.SIP == 0 {
			ports.SIP = scn.Ports.SIP
		}
		if ports.RTPPortStart == 0 {
			ports.RTPPortStart = scn.Ports.RTPPortStart
		}
		if ports.RTPPortEnd == 0 {
			ports.RTPPortEnd = scn.Ports.RTPPortEnd
		}
	}
	if ports.PublicAddress == "" {
		ports.PublicAddress = scn.Ports.PublicAddress
	}
	if ports.TimeoutSeconds == 0 {
		ports.TimeoutSeconds = scn.Ports.TimeoutSeconds
	}
	if ports.Transport == "" {
		ports.Transport = scn.Ports.Transport
	}
	if ports.Nameservers == "" {
		ports.Nameservers = scn.Ports.Nameservers
	}
	run, err := s.Runner.Start(scn, user, ports)
	if err != nil {
		return nil, http.StatusConflict, fmt.Errorf("run failed to start: %v", err)
	}
	return run, 0, nil
}

func (s *Server) handleRuns(c *gin.Context) {
	runs, err := models.ListRuns(s.Cfg.RunsDir)
	if err != nil {
		c.String(http.StatusInternalServerError, "list runs: %v", err)
		return
	}
	// Scenario filter dropdown is populated from the names actually
	// present in the runs list — not /scenarios — so renamed/deleted
	// scenarios still show up as long as a historical run references
	// them. Build the set before filtering so the dropdown stays stable
	// as the user picks different values.
	scenarioSet := map[string]struct{}{}
	for _, r := range runs {
		scenarioSet[r.Scenario] = struct{}{}
	}
	scenarioOptions := make([]string, 0, len(scenarioSet))
	for name := range scenarioSet {
		scenarioOptions = append(scenarioOptions, name)
	}
	sort.Strings(scenarioOptions)
	filter := c.Query("scenario")
	if filter != "" {
		filtered := runs[:0]
		for _, r := range runs {
			if r.Scenario == filter {
				filtered = append(filtered, r)
			}
		}
		runs = filtered
	}
	// Cleanup card data — same fields the alerts page uses for its
	// half of the retention story. Config is best-effort; a broken
	// alert_config.json shouldn't blank the run list.
	cfg, _ := models.LoadAlertConfig(s.Cfg.BotsDir)
	runsDaysEffective := s.Cfg.RunsRetentionDays
	switch cfg.RunsRetentionDays {
	case 0:
	case -1:
		runsDaysEffective = 0
	default:
		runsDaysEffective = cfg.RunsRetentionDays
	}
	s.render(c, http.StatusOK, gin.H{
		"Title":                  "Runs",
		"Page":                   "runs",
		"ContentTemplate":        "content_runs",
		"Runs":                   runs,
		"ScenarioOptions":        scenarioOptions,
		"ScenarioFilter":         filter,
		"Config":                 cfg,
		"RunsRetentionEffective": runsDaysEffective,
		"CleanupMessage":         c.Query("cleanup"),
	})
}

// handleRunsRetentionSave persists the run-dir retention knob from
// the Cleanup card on /runs. Same tri-state as alerts_retention_count:
// "" = unset (use flag default), "0" = disabled (stored as -1),
// positive = days.
func (s *Server) handleRunsRetentionSave(c *gin.Context) {
	cfg, _ := models.LoadAlertConfig(s.Cfg.BotsDir)
	if raw := strings.TrimSpace(c.PostForm("runs_retention_days")); raw != "" {
		n, err := strconv.Atoi(raw)
		if err != nil || n < 0 {
			c.String(http.StatusBadRequest, "runs_retention_days: must be >= 0")
			return
		}
		if n == 0 {
			cfg.RunsRetentionDays = -1
		} else {
			cfg.RunsRetentionDays = n
		}
	} else {
		cfg.RunsRetentionDays = 0
	}
	if err := models.SaveAlertConfig(s.Cfg.BotsDir, cfg); err != nil {
		c.String(http.StatusInternalServerError, "save: %v", err)
		return
	}
	c.Redirect(http.StatusSeeOther, "/runs")
}

// handleRunsCleanupNow fires a synchronous sweep and redirects back
// to /runs with the summary in a flash param. The sweep still trims
// both dimensions (runs + alerts.json) — same operation, invoked from
// a different page. Fine to leave the alerts side firing here too;
// the operator asked to prune "now" and doing it fully matches intent.
func (s *Server) handleRunsCleanupNow(c *gin.Context) {
	if s.Cleanup == nil {
		c.String(http.StatusServiceUnavailable, "cleanup not enabled")
		return
	}
	summary := s.Cleanup.Run()
	c.Redirect(http.StatusSeeOther, "/runs?cleanup="+url.QueryEscape(summary.String()))
}

func (s *Server) handleRunDetail(c *gin.Context) {
	id := c.Param("id")
	run, err := models.LoadRun(s.Cfg.RunsDir, id)
	if err != nil {
		c.String(http.StatusNotFound, "run %q: %v", id, err)
		return
	}
	// Read the last 200 lines of voip_patrol's log so the detail page
	// can show what's happening live. ReadFile error is ignored — empty
	// log is the running-but-no-output-yet state.
	logBytes, _ := os.ReadFile(filepath.Join(run.Dir(s.Cfg.RunsDir), "stdout.log"))
	// pjsua writes its own detailed log alongside stdout.log (SRV/NAPTR
	// resolution, transaction state, transport events). File may not
	// exist on very short-lived runs; the template only shows the link
	// when it's present. Stat over Read since we only need existence.
	pjsuaSize := int64(0)
	if fi, err := os.Stat(filepath.Join(run.Dir(s.Cfg.RunsDir), "results.json.pjsua")); err == nil {
		pjsuaSize = fi.Size()
	}
	s.render(c, http.StatusOK, gin.H{
		"Title":           "Run " + run.ID,
		"Page":            "runs",
		"ContentTemplate": "content_run_detail",
		"Run":             run,
		"WAVs":            run.WAVFiles(s.Cfg.RunsDir),
		"LogTail":         tailLines(string(logBytes), 200),
		"LogBytes":        len(logBytes),
		"PJSUALogBytes":   pjsuaSize,
	})
}

// handleRunLog serves the run's stdout.log as plain text. Optional
// `?tail=N` returns the last N lines (default: full file). Useful both
// directly (operators tailing via curl) and as a fallback when the
// detail page's inline log preview gets truncated.
func (s *Server) handleRunLog(c *gin.Context) {
	id := c.Param("id")
	run, err := models.LoadRun(s.Cfg.RunsDir, id)
	if err != nil {
		c.String(http.StatusNotFound, "run %q: %v", id, err)
		return
	}
	body, _ := os.ReadFile(filepath.Join(run.Dir(s.Cfg.RunsDir), "stdout.log"))
	if tail := c.Query("tail"); tail != "" {
		if n, err := strconv.Atoi(tail); err == nil && n > 0 {
			body = []byte(tailLines(string(body), n))
		}
	}
	c.Data(http.StatusOK, "text/plain; charset=utf-8", body)
}

// handleRunPJSUALog serves pjsua's per-run log (SRV/NAPTR resolution,
// SIP transaction states, transport events). Same tail-N query param
// as handleRunLog. Missing file returns 404 — some very short-lived
// runs never produce one.
func (s *Server) handleRunPJSUALog(c *gin.Context) {
	id := c.Param("id")
	run, err := models.LoadRun(s.Cfg.RunsDir, id)
	if err != nil {
		c.String(http.StatusNotFound, "run %q: %v", id, err)
		return
	}
	path := filepath.Join(run.Dir(s.Cfg.RunsDir), "results.json.pjsua")
	body, err := os.ReadFile(path)
	if err != nil {
		c.String(http.StatusNotFound, "no pjsua log for run %q", id)
		return
	}
	if tail := c.Query("tail"); tail != "" {
		if n, err := strconv.Atoi(tail); err == nil && n > 0 {
			body = []byte(tailLines(string(body), n))
		}
	}
	c.Data(http.StatusOK, "text/plain; charset=utf-8", body)
}

// tailLines returns the last n lines of s. Empty result when s is empty.
// For huge logs we'd want to read from the end of the file; voip_patrol
// logs are bounded (few MB at most for a 60s run), so a whole-string
// pass is fine.
func tailLines(s string, n int) string {
	if s == "" || n <= 0 {
		return ""
	}
	lines := strings.Split(strings.TrimRight(s, "\n"), "\n")
	if len(lines) <= n {
		return s
	}
	return strings.Join(lines[len(lines)-n:], "\n") + "\n"
}

// handleRunWAV serves recorded WAVs out of the run's dir. Path is
// constrained to a single filename (no slashes via filepath.Base) so a
// crafted ":file" param can't escape into the parent dir.
func (s *Server) handleRunWAV(c *gin.Context) {
	id := c.Param("id")
	file := filepath.Base(c.Param("file"))
	run, err := models.LoadRun(s.Cfg.RunsDir, id)
	if err != nil {
		c.String(http.StatusNotFound, "run %q: %v", id, err)
		return
	}
	c.File(filepath.Join(run.Dir(s.Cfg.RunsDir), file))
}

// handleScenarioSave overwrites an existing scenario's XML on disk
// and, as part of the same submit, persists (or clears) the sidecar
// ports file. The scenario detail page submits xml + sip_port +
// rtp_start + rtp_end in one form; treating both as one atomic Save
// matches how users think about "save my edits."
//
// XML is required and must parse; ports are optional. If all three
// port fields are blank, the sidecar is removed — same as the previous
// dedicated /ports endpoint.
func (s *Server) handleScenarioSave(c *gin.Context) {
	name := sanitizeScenarioName(c.Param("name"))
	if name == "" {
		c.String(http.StatusBadRequest, "invalid name")
		return
	}
	xml := c.PostForm("xml")
	if strings.TrimSpace(xml) == "" {
		c.String(http.StatusBadRequest, "empty XML")
		return
	}
	if err := validateXML(xml); err != nil {
		c.String(http.StatusBadRequest, "XML parse error: %v", err)
		return
	}
	// Ports are optional on this route (a create flow doesn't fill
	// them in). parsePorts validates any non-empty value; the
	// per-run overlap check happens in the runner, not here.
	ports, err := parsePorts(c)
	if err != nil {
		c.String(http.StatusBadRequest, "%v", err)
		return
	}
	// Auto-ports checkbox: when set, discard any typed SIP/RTP so the
	// sidecar doesn't pin them. The runner will auto-pick a free pair
	// at Start time. Other sidecar fields (public_address, timeout,
	// transport, nameservers) are unaffected.
	if c.PostForm("auto_ports") != "" {
		ports.SIP = 0
		ports.RTPPortStart = 0
		ports.RTPPortEnd = 0
	}
	// Only allow saving over existing scenarios via this route. Creation
	// goes through POST /scenarios.
	path := filepath.Join(s.Cfg.ScenariosDir, name+".xml")
	if _, err := os.Stat(path); err != nil {
		c.String(http.StatusNotFound, "scenario %q does not exist; create it first", name)
		return
	}
	if err := os.WriteFile(path, []byte(xml), 0o644); err != nil {
		c.String(http.StatusInternalServerError, "write: %v", err)
		return
	}
	sp := models.ScenarioPorts{
		SIP:            ports.SIP,
		RTPPortStart:   ports.RTPPortStart,
		RTPPortEnd:     ports.RTPPortEnd,
		PublicAddress:  ports.PublicAddress,
		TimeoutSeconds: ports.TimeoutSeconds,
		Transport:      ports.Transport,
		Nameservers:    ports.Nameservers,
		AutoRun:        c.PostForm("auto_run") != "",
	}
	if sp == (models.ScenarioPorts{}) {
		if err := models.DeleteScenarioPorts(s.Cfg.ScenariosDir, name); err != nil {
			c.String(http.StatusInternalServerError, "delete ports: %v", err)
			return
		}
	} else {
		if err := models.SaveScenarioPorts(s.Cfg.ScenariosDir, name, sp); err != nil {
			c.String(http.StatusInternalServerError, "save ports: %v", err)
			return
		}
	}

	// Verdict sidecar: parsed like ports — zero = delete, non-zero =
	// save. Negative values are rejected (parseNonNegIntField returns
	// an error) so a typo doesn't silently disable the check.
	verdictFields := []struct {
		key string
		dst *int
	}{
		{"min_rx_voice_ms", new(int)}, {"min_tx_voice_ms", new(int)},
		{"min_rx_level_avg", new(int)}, {"min_tx_level_avg", new(int)},
		{"min_rx_level_peak", new(int)}, {"min_tx_level_peak", new(int)},
		{"max_rx_level_peak", new(int)}, {"max_tx_level_peak", new(int)},
		{"max_tone_detected_ms", new(int)},
	}
	for _, f := range verdictFields {
		v, err := parseNonNegIntField(c.PostForm(f.key), f.key)
		if err != nil {
			c.String(http.StatusBadRequest, "%v", err)
			return
		}
		*f.dst = v
	}
	sv := models.ScenarioVerdict{
		MinRxVoiceMs:      *verdictFields[0].dst,
		MinTxVoiceMs:      *verdictFields[1].dst,
		MinRxLevelAvg:     *verdictFields[2].dst,
		MinTxLevelAvg:     *verdictFields[3].dst,
		MinRxLevelPeak:    *verdictFields[4].dst,
		MinTxLevelPeak:    *verdictFields[5].dst,
		MaxRxLevelPeak:    *verdictFields[6].dst,
		MaxTxLevelPeak:    *verdictFields[7].dst,
		MaxToneDetectedMs: *verdictFields[8].dst,
	}
	if sv.IsZero() {
		if err := models.DeleteScenarioVerdict(s.Cfg.ScenariosDir, name); err != nil {
			c.String(http.StatusInternalServerError, "delete verdict: %v", err)
			return
		}
	} else {
		if err := models.SaveScenarioVerdict(s.Cfg.ScenariosDir, name, sv); err != nil {
			c.String(http.StatusInternalServerError, "save verdict: %v", err)
			return
		}
	}

	c.Redirect(http.StatusSeeOther, "/scenarios/"+name)
}

// parseNonNegIntField parses an optional integer form field. Blank =
// 0 = "unset". Negative values are rejected so a stray "-" doesn't
// silently disable a threshold.
func parseNonNegIntField(raw, name string) (int, error) {
	raw = strings.TrimSpace(raw)
	if raw == "" {
		return 0, nil
	}
	n, err := strconv.Atoi(raw)
	if err != nil {
		return 0, fmt.Errorf("%s: not a number: %q", name, raw)
	}
	if n < 0 {
		return 0, fmt.Errorf("%s: %d is negative", name, n)
	}
	return n, nil
}

// handleScenarioCreate creates a new scenario file. Requires a name
// (used as the .xml basename) and the XML body. Refuses to overwrite
// an existing file — use the save route for that.
func (s *Server) handleScenarioCreate(c *gin.Context) {
	name := sanitizeScenarioName(c.PostForm("name"))
	if name == "" {
		c.String(http.StatusBadRequest, "name required (letters, digits, _ and - only)")
		return
	}
	xml := c.PostForm("xml")
	if strings.TrimSpace(xml) == "" {
		// Provide a useful starter so the editor isn't empty.
		xml = scenarioTemplate
	}
	if err := validateXML(xml); err != nil {
		c.String(http.StatusBadRequest, "XML parse error: %v", err)
		return
	}
	path := filepath.Join(s.Cfg.ScenariosDir, name+".xml")
	if _, err := os.Stat(path); err == nil {
		c.String(http.StatusConflict, "scenario %q already exists", name)
		return
	}
	if err := os.WriteFile(path, []byte(xml), 0o644); err != nil {
		c.String(http.StatusInternalServerError, "write: %v", err)
		return
	}
	c.Redirect(http.StatusSeeOther, "/scenarios/"+name)
}

// handleScenarioDelete removes a scenario's XML file. Refuses only if
// this specific scenario is currently being run — voip_patrol may
// still be reading the file. Other active runs against different
// scenarios don't block the delete.
func (s *Server) handleScenarioDelete(c *gin.Context) {
	name := sanitizeScenarioName(c.Param("name"))
	if name == "" {
		c.String(http.StatusBadRequest, "invalid name")
		return
	}
	if s.Runner.IsScenarioRunning(name) {
		c.String(http.StatusConflict, "scenario %q is currently running; stop the run first", name)
		return
	}
	path := filepath.Join(s.Cfg.ScenariosDir, name+".xml")
	if _, err := os.Stat(path); err != nil {
		c.String(http.StatusNotFound, "scenario %q does not exist", name)
		return
	}
	if err := os.Remove(path); err != nil {
		c.String(http.StatusInternalServerError, "delete: %v", err)
		return
	}
	// Sidecar is best-effort — if it's already gone or was never
	// there, the scenario delete still succeeds.
	_ = models.DeleteScenarioPorts(s.Cfg.ScenariosDir, name)
	c.Redirect(http.StatusSeeOther, "/scenarios")
}

// handleScenarioRenameForm renders the standalone rename page. Kept as
// its own GET so the Rename button is a plain link — no JS/collapse to
// break on LAN deployments where CDN assets may be slow or blocked.
func (s *Server) handleScenarioRenameForm(c *gin.Context) {
	name := sanitizeScenarioName(c.Param("name"))
	if name == "" {
		c.String(http.StatusBadRequest, "invalid name")
		return
	}
	scn, err := models.LoadScenario(s.Cfg.ScenariosDir, name)
	if err != nil {
		c.String(http.StatusNotFound, "scenario %q: %v", name, err)
		return
	}
	if s.Runner.IsScenarioRunning(name) {
		c.String(http.StatusConflict, "scenario %q is currently running; stop the run first", name)
		return
	}
	s.render(c, http.StatusOK, gin.H{
		"Title":           "Rename " + scn.Name,
		"Page":            "scenarios",
		"ContentTemplate": "content_scenario_rename",
		"Scenario":        scn,
	})
}

// handleScenarioRename renames a scenario's XML file and its sidecars,
// then fixes up any bots that referenced the old name. Refuses if the
// scenario is currently running (voip_patrol may still be reading the
// file) or if the destination name already exists. Historical runs
// keep the old scenario name — they are a record of what happened.
func (s *Server) handleScenarioRename(c *gin.Context) {
	oldName := sanitizeScenarioName(c.Param("name"))
	if oldName == "" {
		c.String(http.StatusBadRequest, "invalid name")
		return
	}
	newName := sanitizeScenarioName(c.PostForm("new_name"))
	if newName == "" {
		c.String(http.StatusBadRequest, "new_name required (letters, digits, _ and - only)")
		return
	}
	if newName == oldName {
		c.Redirect(http.StatusSeeOther, "/scenarios/"+oldName)
		return
	}
	if s.Runner.IsScenarioRunning(oldName) {
		c.String(http.StatusConflict, "scenario %q is currently running; stop the run first", oldName)
		return
	}
	oldPath := filepath.Join(s.Cfg.ScenariosDir, oldName+".xml")
	if _, err := os.Stat(oldPath); err != nil {
		c.String(http.StatusNotFound, "scenario %q does not exist", oldName)
		return
	}
	newPath := filepath.Join(s.Cfg.ScenariosDir, newName+".xml")
	if _, err := os.Stat(newPath); err == nil {
		c.String(http.StatusConflict, "scenario %q already exists", newName)
		return
	}
	if err := os.Rename(oldPath, newPath); err != nil {
		c.String(http.StatusInternalServerError, "rename xml: %v", err)
		return
	}
	// Sidecars: best-effort. os.Rename returns ENOENT when the source
	// is absent (no sidecar for this scenario) — that's fine, nothing
	// to move. Any other error gets logged but doesn't roll back the
	// XML rename: the operator can save sidecars again from the UI.
	for _, suffix := range []string{".ports.json", ".verdict.json"} {
		src := filepath.Join(s.Cfg.ScenariosDir, oldName+suffix)
		dst := filepath.Join(s.Cfg.ScenariosDir, newName+suffix)
		if _, err := os.Stat(src); err != nil {
			continue
		}
		_ = os.Rename(src, dst)
	}
	// Rewrite every bot whose Scenario field matches the old name. A
	// bot pointing at a renamed scenario would otherwise fail on its
	// next tick with "scenario not found".
	bots, err := models.ListBots(s.Cfg.BotsDir)
	if err == nil {
		for i := range bots {
			if bots[i].Scenario != oldName {
				continue
			}
			bots[i].Scenario = newName
			_ = models.SaveBot(s.Cfg.BotsDir, &bots[i])
		}
	}
	c.Redirect(http.StatusSeeOther, "/scenarios/"+newName)
}

// handleScenarioCopyForm renders the standalone copy page — a plain GET
// so the Copy button is a link, matching the Rename flow.
func (s *Server) handleScenarioCopyForm(c *gin.Context) {
	name := sanitizeScenarioName(c.Param("name"))
	if name == "" {
		c.String(http.StatusBadRequest, "invalid name")
		return
	}
	scn, err := models.LoadScenario(s.Cfg.ScenariosDir, name)
	if err != nil {
		c.String(http.StatusNotFound, "scenario %q: %v", name, err)
		return
	}
	s.render(c, http.StatusOK, gin.H{
		"Title":           "Copy " + scn.Name,
		"Page":            "scenarios",
		"ContentTemplate": "content_scenario_copy",
		"Scenario":        scn,
	})
}

// handleScenarioCopy duplicates a scenario's XML and sidecars under a
// new name. Unlike rename, copying a currently-running scenario is
// fine — the read is a one-shot snapshot and the new file is
// independent. Refuses if the destination already exists.
func (s *Server) handleScenarioCopy(c *gin.Context) {
	srcName := sanitizeScenarioName(c.Param("name"))
	if srcName == "" {
		c.String(http.StatusBadRequest, "invalid name")
		return
	}
	dstName := sanitizeScenarioName(c.PostForm("new_name"))
	if dstName == "" {
		c.String(http.StatusBadRequest, "new_name required (letters, digits, _ and - only)")
		return
	}
	if dstName == srcName {
		c.String(http.StatusBadRequest, "new_name must differ from source")
		return
	}
	srcPath := filepath.Join(s.Cfg.ScenariosDir, srcName+".xml")
	srcBytes, err := os.ReadFile(srcPath)
	if err != nil {
		c.String(http.StatusNotFound, "scenario %q does not exist", srcName)
		return
	}
	dstPath := filepath.Join(s.Cfg.ScenariosDir, dstName+".xml")
	if _, err := os.Stat(dstPath); err == nil {
		c.String(http.StatusConflict, "scenario %q already exists", dstName)
		return
	}
	if err := os.WriteFile(dstPath, srcBytes, 0o644); err != nil {
		c.String(http.StatusInternalServerError, "write xml: %v", err)
		return
	}
	// Sidecars: best-effort. Missing source sidecar is the normal case
	// (not every scenario has saved ports/verdict). Copy errors on
	// present ones are non-fatal — the operator can re-save via the UI.
	for _, suffix := range []string{".ports.json", ".verdict.json"} {
		src := filepath.Join(s.Cfg.ScenariosDir, srcName+suffix)
		b, err := os.ReadFile(src)
		if err != nil {
			continue
		}
		_ = os.WriteFile(filepath.Join(s.Cfg.ScenariosDir, dstName+suffix), b, 0o644)
	}
	c.Redirect(http.StatusSeeOther, "/scenarios/"+dstName)
}

// handleRunStop asks the runner to kill the currently-executing
// voip_patrol. Refuses if the id doesn't match the current run (a
// stale browser tab firing /runs/<old>/stop shouldn't kill an
// unrelated new run) or if nothing is running at all.
func (s *Server) handleRunStop(c *gin.Context) {
	id := sanitizeRunID(c.Param("id"))
	if id == "" {
		c.String(http.StatusBadRequest, "invalid run id")
		return
	}
	user := c.GetString(ctxUserKey)
	if user == "" {
		user = c.GetHeader("X-Forwarded-Email")
	}
	if user == "" {
		user = "anonymous"
	}
	if err := s.Runner.Stop(id, user); err != nil {
		c.String(http.StatusConflict, "%v", err)
		return
	}
	c.Redirect(http.StatusSeeOther, "/runs/"+id)
}

// handleRunDelete removes a run's directory (run.json, stdout.log,
// results, WAVs). Refuses if the run is still marked "running" so we
// don't yank output from under the runner goroutine.
func (s *Server) handleRunDelete(c *gin.Context) {
	id := sanitizeRunID(c.Param("id"))
	if id == "" {
		c.String(http.StatusBadRequest, "invalid run id")
		return
	}
	run, err := models.LoadRun(s.Cfg.RunsDir, id)
	if err != nil {
		c.String(http.StatusNotFound, "run %q: %v", id, err)
		return
	}
	if run.Status == "running" {
		c.String(http.StatusConflict, "run %q is still running", id)
		return
	}
	if err := os.RemoveAll(run.Dir(s.Cfg.RunsDir)); err != nil {
		c.String(http.StatusInternalServerError, "delete: %v", err)
		return
	}
	c.Redirect(http.StatusSeeOther, "/runs")
}

// parsePorts reads the optional sip_port / rtp_start / rtp_end /
// public_address / timeout_seconds fields from a Run form. Empty port
// = 0 = "use config default" (runner does the fallback). Empty
// public_address = "use scenario-saved or global default". Non-empty
// port values must parse and be inside the unprivileged-port range;
// rtp_start must be <= rtp_end when both are set. public_address must
// parse as an IP. timeout_seconds: blank = unset (0); "0" from the UI
// means "unlimited" and is stored as the -1 sentinel the runner
// understands. Callers turn a non-nil error into a 400.
func parsePorts(c *gin.Context) (controller.Ports, error) {
	var p controller.Ports
	var err error
	if p.SIP, err = parsePortField(c.PostForm("sip_port"), "sip_port"); err != nil {
		return p, err
	}
	if p.RTPPortStart, err = parsePortField(c.PostForm("rtp_start"), "rtp_start"); err != nil {
		return p, err
	}
	if p.RTPPortEnd, err = parsePortField(c.PostForm("rtp_end"), "rtp_end"); err != nil {
		return p, err
	}
	if p.RTPPortStart != 0 && p.RTPPortEnd != 0 && p.RTPPortStart > p.RTPPortEnd {
		return p, fmt.Errorf("rtp_start (%d) must be <= rtp_end (%d)", p.RTPPortStart, p.RTPPortEnd)
	}
	if pa := strings.TrimSpace(c.PostForm("public_address")); pa != "" {
		if net.ParseIP(pa) == nil {
			return p, fmt.Errorf("public_address: not a valid IP: %q", pa)
		}
		p.PublicAddress = pa
	}
	if p.TimeoutSeconds, err = parseTimeoutField(c.PostForm("timeout_seconds")); err != nil {
		return p, err
	}
	if p.Transport, err = parseTransportField(c.PostForm("transport")); err != nil {
		return p, err
	}
	// Nameservers — free-form comma-separated list. We don't validate
	// individual entries as IPs because voip_patrol accepts hostnames
	// too. The runner splits on commas and passes one --nameserver arg
	// per entry; whitespace is normalized there.
	p.Nameservers = strings.TrimSpace(c.PostForm("nameservers"))
	return p, nil
}

// parseTransportField normalizes the transport form value. Empty (or
// the explicit "default" placeholder from the select) means "no override"
// so the scenario-saved value can win. Anything else must be one of
// udp/tcp/tls; unknown values are rejected instead of silently ignored.
func parseTransportField(raw string) (string, error) {
	raw = strings.ToLower(strings.TrimSpace(raw))
	switch raw {
	case "", "default":
		return "", nil
	case "udp", "tcp", "tls":
		return raw, nil
	default:
		return "", fmt.Errorf("transport: %q not in {udp, tcp, tls}", raw)
	}
}

// parseTimeoutField turns the timeout_seconds form value into the
// controller's tri-state int: blank = 0 (unset), "0" = -1 (unlimited),
// positive = seconds. Negative user input is rejected; the -1 sentinel
// is only ever produced from an explicit "0".
func parseTimeoutField(raw string) (int, error) {
	raw = strings.TrimSpace(raw)
	if raw == "" {
		return 0, nil
	}
	n, err := strconv.Atoi(raw)
	if err != nil {
		return 0, fmt.Errorf("timeout_seconds: not a number: %q", raw)
	}
	if n < 0 {
		return 0, fmt.Errorf("timeout_seconds: %d is negative", n)
	}
	if n == 0 {
		return -1, nil
	}
	return n, nil
}

func parsePortField(raw, name string) (int, error) {
	raw = strings.TrimSpace(raw)
	if raw == "" {
		return 0, nil
	}
	n, err := strconv.Atoi(raw)
	if err != nil {
		return 0, fmt.Errorf("%s: not a number: %q", name, raw)
	}
	if n < 1024 || n > 65535 {
		return 0, fmt.Errorf("%s: %d out of range (1024-65535)", name, n)
	}
	return n, nil
}

// sanitizeRunID accepts the shape produced by models.NewRun:
// "YYYYMMDD-HHMMSS-<scenario>", i.e. letters, digits, '_', and '-'.
// Reject any '/' or '.' so a crafted id can't escape RunsDir into a
// sibling path (delete uses RemoveAll — path escape here is serious).
func sanitizeRunID(s string) string {
	s = strings.TrimSpace(s)
	if s == "" || len(s) > 128 {
		return ""
	}
	for _, r := range s {
		ok := (r >= 'a' && r <= 'z') || (r >= 'A' && r <= 'Z') ||
			(r >= '0' && r <= '9') || r == '_' || r == '-'
		if !ok {
			return ""
		}
	}
	return s
}

// sanitizeScenarioName accepts letters, digits, '_', and '-' only. Any
// other character (slashes, dots, spaces, ...) → empty result → 400 at
// the handler. This is the only path validation between the URL/form
// param and the filesystem, so it must be strict.
func sanitizeScenarioName(s string) string {
	s = strings.TrimSpace(s)
	if s == "" || len(s) > 64 {
		return ""
	}
	for _, r := range s {
		ok := (r >= 'a' && r <= 'z') || (r >= 'A' && r <= 'Z') ||
			(r >= '0' && r <= '9') || r == '_' || r == '-'
		if !ok {
			return ""
		}
	}
	return s
}

// validateXML checks the body parses as a well-formed XML document.
// We don't enforce a voip_patrol schema beyond "parses" — that's what
// running the scenario will surface.
func validateXML(body string) error {
	dec := xml.NewDecoder(strings.NewReader(body))
	for {
		_, err := dec.Token()
		if err == io.EOF {
			return nil
		}
		if err != nil {
			return err
		}
	}
}

// scenarioTemplate is what we drop into the editor when an operator
// creates a new scenario with no body. Minimal voip_patrol skeleton
// matching the shape of the existing aizan_test_option4 scenario.
const scenarioTemplate = `<config>
  <actions>
    <action type="codec" disable="all"/>
    <action type="codec" enable="pcmu" priority="250"/>
    <action type="codec" enable="pcma" priority="249"/>

    <action type="call" label="my-scenario"
            transport="udp"
            account="5145550199"
            expected_cause_code="200"
            caller="+15145550199@sbc.example.com"
            callee="+16477988128@sbc.example.com"
            max_duration="60" hangup="55"
            rtp_stats="true"
            energy_stats="true"
            record="true"
            play_dtmf="WW1#"/>

    <action type="wait" complete="true"/>
  </actions>
</config>
`
