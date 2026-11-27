// Package web 提供 SLO 管理工具的 HTTP API 和页面。
package web

import (
	_ "embed"
	"encoding/json"
	"fmt"
	"net/http"
	"sort"
	"strings"
	"time"

	"slotool/internal/core"
)

//go:embed static/index.html
var indexHTML []byte

type Server struct {
	eng *core.Engine
	mux *http.ServeMux
}

func NewServer(eng *core.Engine) *Server {
	s := &Server{eng: eng, mux: http.NewServeMux()}
	s.mux.HandleFunc("GET /", func(w http.ResponseWriter, r *http.Request) {
		if r.URL.Path != "/" {
			http.NotFound(w, r)
			return
		}
		w.Header().Set("Content-Type", "text/html; charset=utf-8")
		w.Write(indexHTML)
	})
	s.mux.HandleFunc("GET /api/overview", s.handleOverview)
	s.mux.HandleFunc("GET /api/services/{id}", s.handleService)
	s.mux.HandleFunc("GET /api/services/{id}/series", s.handleSeries)
	s.mux.HandleFunc("GET /api/alerts", s.handleAlerts)
	s.mux.HandleFunc("GET /api/reports", s.handleReports)
	s.mux.HandleFunc("GET /api/changes", s.handleChanges)
	s.mux.HandleFunc("POST /api/changes", s.handleRegisterChange)
	return s
}

func (s *Server) ListenAndServe(addr string) error {
	return http.ListenAndServe(addr, s.mux)
}

func writeJSON(w http.ResponseWriter, v any) {
	w.Header().Set("Content-Type", "application/json; charset=utf-8")
	json.NewEncoder(w).Encode(v)
}

func objectiveText(o core.Objective) string {
	switch o.Type {
	case core.ObjectiveLatency:
		return fmt.Sprintf("延迟≤%.0fms 的比例 ≥ %.2f%%", o.LatencyThresholdMs, o.Target*100)
	default:
		return fmt.Sprintf("成功率 ≥ %.2f%%", o.Target*100)
	}
}

func windowText(o core.Objective) string {
	if o.Window == core.WindowCalendarMonth {
		return "自然月"
	}
	d := o.RollingDays
	if d <= 0 {
		d = 30
	}
	return fmt.Sprintf("滚动%d天", d)
}

type overviewEntry struct {
	ID           string   `json:"id"`
	Name         string   `json:"name"`
	IsPlant      bool     `json:"is_plant"`
	Outlets      []string `json:"outlets,omitempty"`
	Objective    string   `json:"objective"`
	Window       string   `json:"window"`
	Good         int64    `json:"good"`
	Bad          int64    `json:"bad"`
	Total        int64    `json:"total"`
	Budget       float64  `json:"budget"`
	Remaining    float64  `json:"remaining"`
	UsedPct      float64  `json:"used_pct"`
	BurnRate1h   float64  `json:"burn_rate_1h"`
	EtaMinutes   float64  `json:"eta_minutes"` // -1: 当前无消耗
	Frozen       bool     `json:"frozen"`
	FrozenSince  string   `json:"frozen_since,omitempty"`
	ActiveAlerts []string `json:"active_alerts"`
	OpenGap      bool     `json:"open_gap"`
	GapSince     string   `json:"gap_since,omitempty"`
}

func (s *Server) entry(svc *core.Svc) overviewEntry {
	bi := s.eng.Budget(svc)
	used := 0.0
	if bi.Budget > 0 {
		used = 100 * (1 - bi.Remaining/bi.Budget)
	}
	br := s.eng.BurnRate(svc, 60)
	eta := -1.0
	_, bad1h := s.eng.WindowCounts(svc, 60)
	if bad1h > 0 {
		eta = bi.Remaining / (float64(bad1h) / 60)
	}
	e := overviewEntry{
		ID: svc.ID, Name: svc.Name, IsPlant: svc.IsPlant, Outlets: svc.Outlets,
		Objective: objectiveText(svc.Obj), Window: windowText(svc.Obj),
		Good: bi.Good, Bad: bi.Bad, Total: bi.Total,
		Budget: bi.Budget, Remaining: bi.Remaining, UsedPct: used,
		BurnRate1h: br, EtaMinutes: eta,
		Frozen: svc.Frozen, ActiveAlerts: s.eng.ActiveTiers(svc),
		OpenGap: svc.GapOpen(),
	}
	if svc.Frozen {
		e.FrozenSince = svc.FreezeStart().Format(time.RFC3339)
	}
	if svc.GapOpen() {
		e.GapSince = svc.GapStart().Format(time.RFC3339)
	}
	return e
}

func (s *Server) handleOverview(w http.ResponseWriter, r *http.Request) {
	out := map[string]any{"now": s.eng.Now().Format(time.RFC3339)}
	var svcs []overviewEntry
	for _, svc := range s.eng.Services() {
		svcs = append(svcs, s.entry(svc))
	}
	out["services"] = svcs
	writeJSON(w, out)
}

func (s *Server) handleService(w http.ResponseWriter, r *http.Request) {
	svc := s.eng.Service(r.PathValue("id"))
	if svc == nil {
		http.Error(w, `{"error":"unknown service"}`, http.StatusNotFound)
		return
	}
	detail := map[string]any{
		"entry":            s.entry(svc),
		"tiers":            svc.Tiers,
		"unfreeze_ratio":   svc.UnfreezeRatio,
		"freeze_intervals": svc.FreezeIntervals,
		"gaps":             svc.Gaps,
		"maintenance":      s.eng.MaintenanceWindows(svc.ID),
	}
	// 厂级: 各排口的上报量权重
	if svc.IsPlant {
		type weight struct {
			Outlet string  `json:"outlet"`
			Total  int64   `json:"total"`
			Weight float64 `json:"weight"`
		}
		var ws []weight
		bi := s.eng.Budget(svc)
		for _, o := range svc.Outlets {
			ob := s.eng.Budget(s.eng.Service(o))
			w := 0.0
			if bi.Total > 0 {
				w = float64(ob.Total) / float64(bi.Total)
			}
			ws = append(ws, weight{Outlet: o, Total: ob.Total, Weight: w})
		}
		detail["outlet_weights"] = ws
	}
	writeJSON(w, detail)
}

func (s *Server) handleSeries(w http.ResponseWriter, r *http.Request) {
	svc := s.eng.Service(r.PathValue("id"))
	if svc == nil {
		http.Error(w, `{"error":"unknown service"}`, http.StatusNotFound)
		return
	}
	gran := r.URL.Query().Get("gran")
	bucketSec := int64(3600) // 按天看: 每小时一个点
	switch gran {
	case "week":
		bucketSec = 6 * 3600 // 按周看: 每6小时一个点
	case "month":
		bucketSec = 24 * 3600 // 按月看: 每天一个点
	}
	type point struct {
		Ts        string  `json:"ts"`
		Remaining float64 `json:"remaining"`
		Budget    float64 `json:"budget"`
		UsedPct   float64 `json:"used_pct"`
	}
	agg := map[int64]*point{}
	var order []int64
	for _, p := range s.eng.Series[svc.ID] {
		k := p.Ts.Unix() / bucketSec
		pt, ok := agg[k]
		if !ok {
			pt = &point{Ts: time.Unix(k*bucketSec, 0).UTC().Format(time.RFC3339)}
			agg[k] = pt
			order = append(order, k)
		}
		// 取时段末尾的值
		pt.Remaining = p.Remaining
		pt.Budget = p.Budget
	}
	sort.Slice(order, func(i, j int) bool { return order[i] < order[j] })
	points := make([]point, 0, len(order))
	for _, k := range order {
		pt := agg[k]
		if pt.Budget > 0 {
			pt.UsedPct = 100 * (1 - pt.Remaining/pt.Budget)
		}
		points = append(points, *pt)
	}
	// 冻结区间(含进行中的)
	freezes := append([]core.Interval{}, svc.FreezeIntervals...)
	if svc.Frozen {
		freezes = append(freezes, core.Interval{Start: svc.FreezeStart(), End: s.eng.Now()})
	}
	gaps := append([]core.Interval{}, svc.Gaps...)
	if svc.GapOpen() {
		gaps = append(gaps, core.Interval{Start: svc.GapStart(), End: s.eng.Now()})
	}
	type alertSpan struct {
		Tier      string  `json:"tier"`
		FiredAt   string  `json:"fired_at"`
		ClearedAt *string `json:"cleared_at"`
	}
	var alerts []alertSpan
	for _, a := range s.eng.Alerts {
		if a.Service != svc.ID {
			continue
		}
		sp := alertSpan{Tier: a.Tier, FiredAt: a.FiredAt.Format(time.RFC3339)}
		if a.ClearedAt != nil {
			c := a.ClearedAt.Format(time.RFC3339)
			sp.ClearedAt = &c
		}
		alerts = append(alerts, sp)
	}
	writeJSON(w, map[string]any{
		"points":      points,
		"freezes":     freezes,
		"gaps":        gaps,
		"maintenance": s.eng.MaintenanceWindows(svc.ID),
		"alerts":      alerts,
	})
}

func (s *Server) handleAlerts(w http.ResponseWriter, r *http.Request) {
	writeJSON(w, map[string]any{
		"alerts":        s.eng.Alerts,
		"notifications": s.eng.Notifs,
	})
}

func (s *Server) handleReports(w http.ResponseWriter, r *http.Request) {
	svcID := r.URL.Query().Get("service")
	date := r.URL.Query().Get("date")
	if svcID == "" {
		http.Error(w, `{"error":"service required"}`, http.StatusBadRequest)
		return
	}
	if date != "" {
		rep := s.eng.Report(svcID, date)
		if rep == nil {
			http.Error(w, `{"error":"no report"}`, http.StatusNotFound)
			return
		}
		writeJSON(w, rep)
		return
	}
	writeJSON(w, s.eng.Reports(svcID))
}

func (s *Server) handleChanges(w http.ResponseWriter, r *http.Request) {
	svcID := r.URL.Query().Get("service")
	var out []core.Change
	for _, c := range s.eng.Changes {
		if svcID == "" || c.Service == svcID {
			out = append(out, c)
		}
	}
	writeJSON(w, out)
}

func (s *Server) handleRegisterChange(w http.ResponseWriter, r *http.Request) {
	var req struct {
		Service     string `json:"service"`
		Description string `json:"description"`
		Emergency   bool   `json:"emergency"`
	}
	if err := json.NewDecoder(r.Body).Decode(&req); err != nil || req.Service == "" {
		http.Error(w, `{"error":"bad request"}`, http.StatusBadRequest)
		return
	}
	if err := s.eng.RegisterChange(req.Service, req.Description, req.Emergency); err != nil {
		w.Header().Set("Content-Type", "application/json; charset=utf-8")
		w.WriteHeader(http.StatusConflict)
		json.NewEncoder(w).Encode(map[string]string{"error": err.Error()})
		return
	}
	writeJSON(w, map[string]string{"status": "ok"})
}

var _ = strings.TrimSpace
