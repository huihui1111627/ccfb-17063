package core

import (
	"fmt"
	"time"
)

// 分钟级环形桶。窗口最长 31 天(滚动 30 天 / 自然月), 环形容量约 45.5 天,
// 窗口内任意两个分钟不会落在同一槽位, 因此窗口计数是精确的。
const (
	ringBits = 16
	ringSize = 1 << ringBits
	ringMask = ringSize - 1
)

type minuteBucket struct {
	min     int64
	good    int64
	bad     int64
	missing int64
}

type tierState struct {
	cond       bool
	condSince  time.Time
	firing     bool
	clearSince time.Time
	alertIdx   int
}

// Svc 一个被管理的服务(排口或厂级虚拟服务)的运行时状态。
type Svc struct {
	ID                  string
	Name                string
	Obj                 Objective
	Tiers               []AlertTier
	UnfreezeRatio       float64
	ExpectedIntervalSec int
	IsPlant             bool
	Outlets             []string

	ring [ringSize]minuteBucket

	// 滚动窗口 / 自然月的运行计数(随时间推进增量维护, 与逐条参照实现一致)
	winGood, winBad int64
	monGood, monBad int64
	monthStartMin   int64

	// 缺失检测(仅排口)
	lastEventTs time.Time
	hasEvent    bool
	gapOpen     bool
	gapStart    time.Time
	Gaps        []Interval

	tiers []tierState

	Frozen          bool
	freezeStart     time.Time
	FreezeIntervals []Interval
}

func (s *Svc) rollingMin() int64 {
	d := s.Obj.RollingDays
	if d <= 0 {
		d = 30
	}
	return int64(d) * 1440
}

// Engine 核心引擎。时间由外部(Tick)驱动, 因此可以用日志回放几个月。
type Engine struct {
	Cfg *Config

	now     time.Time
	nowMin  int64
	started bool

	svcs     map[string]*Svc
	order    []string
	plantsOf map[string][]string

	Alerts    []AlertRecord
	Notifs    []Notification
	Changes   []Change
	FreezeLog []FreezeEvent

	reports       map[string]map[string]*DailyReport
	lastReportDay string

	Series         map[string][]SeriesPoint
	lastSeriesHour int64

	maint map[string][]MaintenanceWindow

	// MinFreezeEvents 窗口内至少这么多有效请求才允许进入冻结,
	// 防止冷启动时窗口太小被个别坏请求触发冻结。
	MinFreezeEvents int64
}

func NewEngine(cfg *Config) *Engine {
	e := &Engine{
		Cfg:             cfg,
		svcs:            map[string]*Svc{},
		plantsOf:        map[string][]string{},
		reports:         map[string]map[string]*DailyReport{},
		Series:          map[string][]SeriesPoint{},
		maint:           map[string][]MaintenanceWindow{},
		MinFreezeEvents: 1000,
	}
	addSvc := func(sc ServiceConfig) {
		s := &Svc{
			ID:                  sc.ID,
			Name:                sc.Name,
			Obj:                 sc.Objective,
			UnfreezeRatio:       sc.UnfreezeRatio,
			ExpectedIntervalSec: sc.ExpectedIntervalSec,
		}
		if s.UnfreezeRatio <= 0 {
			s.UnfreezeRatio = 0.05
		}
		s.Tiers = sc.AlertTiers
		if len(s.Tiers) == 0 {
			s.Tiers = cfg.DefaultTiers
		}
		s.tiers = make([]tierState, len(s.Tiers))
		for i := range s.tiers {
			s.tiers[i].alertIdx = -1
		}
		e.svcs[s.ID] = s
		e.order = append(e.order, s.ID)
	}
	for _, sc := range cfg.Services {
		addSvc(sc)
	}
	for _, pc := range cfg.Plants {
		addSvc(ServiceConfig{
			ID: pc.ID, Name: pc.Name, Objective: pc.Objective,
			AlertTiers: pc.AlertTiers, UnfreezeRatio: pc.UnfreezeRatio,
		})
		s := e.svcs[pc.ID]
		s.IsPlant = true
		s.Outlets = append([]string{}, pc.Outlets...)
		for _, o := range pc.Outlets {
			e.plantsOf[o] = append(e.plantsOf[o], pc.ID)
		}
	}
	for _, mw := range cfg.Maintenance {
		e.maint[mw.Service] = append(e.maint[mw.Service], mw)
	}
	return e
}

// Services 按配置顺序返回所有服务。
func (e *Engine) Services() []*Svc {
	out := make([]*Svc, 0, len(e.order))
	for _, id := range e.order {
		out = append(out, e.svcs[id])
	}
	return out
}

// Service 按 ID 取服务。
func (e *Engine) Service(id string) *Svc { return e.svcs[id] }

// GapOpen 当前是否处于数据缺失中。
func (s *Svc) GapOpen() bool { return s.gapOpen }

// GapStart 当前缺口的开始时间。
func (s *Svc) GapStart() time.Time { return s.gapStart }

// FreezeStart 当前冻结的开始时间(未冻结为零值)。
func (s *Svc) FreezeStart() time.Time { return s.freezeStart }

// ActiveTiers 当前正在告警的档位名。
func (e *Engine) ActiveTiers(s *Svc) []string {
	var out []string
	for i := range s.tiers {
		if s.tiers[i].firing {
			out = append(out, s.Tiers[i].Name)
		}
	}
	return out
}

// Now 引擎当前时间。
func (e *Engine) Now() time.Time { return e.now }

func (e *Engine) inMaintenance(svc string, t time.Time) bool {
	for _, w := range e.maint[svc] {
		if !t.Before(w.Start) && t.Before(w.End) {
			return true
		}
	}
	return false
}

// MaintenanceWindows 返回某服务的维护窗口。
func (e *Engine) MaintenanceWindows(svc string) []MaintenanceWindow {
	return e.maint[svc]
}

// Ingest 摄入一条日志(按到达时间顺序调用, 配合 Tick 推进时间)。
func (e *Engine) Ingest(ev Event) {
	if !e.started {
		e.Tick(ev.Arrival)
	}
	if s, ok := e.svcs[ev.Service]; ok && !s.IsPlant {
		e.ingestOne(s, ev)
	}
	// 厂级虚拟服务: 排口的每条日志同时计入厂级, 计数天然按上报量加权
	for _, pid := range e.plantsOf[ev.Service] {
		e.ingestOne(e.svcs[pid], ev)
	}
}

func (e *Engine) ingestOne(s *Svc, ev Event) {
	m := ev.Ts.Unix() / 60
	inMaint := e.inMaintenance(ev.Service, ev.Ts)
	_, isBad := s.Obj.Classify(ev)

	b := &s.ring[m&ringMask]
	if b.min != m {
		*b = minuteBucket{min: m}
	}
	counted := !inMaint && ev.Status != StatusMissing
	switch {
	case inMaint:
		// 维护窗口内: 不计入额度
	case ev.Status == StatusMissing:
		b.missing++
	case isBad:
		b.bad++
	default:
		b.good++
	}
	// 该分钟已经进入当前窗口: 直接修正运行计数。
	// (未来的分钟在 Tick 推进到它时统一计入)
	if counted && m <= e.nowMin {
		if m > e.nowMin-s.rollingMin() {
			if isBad {
				s.winBad++
			} else {
				s.winGood++
			}
		}
		if m >= s.monthStartMin {
			if isBad {
				s.monBad++
			} else {
				s.monGood++
			}
		}
	}
	// 活性/缺失检测: 只有"准实时"的日志证明服务活着;
	// 迟到的补传日志不影响缺失判定。
	if s.ExpectedIntervalSec > 0 && ev.Arrival.Sub(ev.Ts) < 10*time.Minute && ev.Ts.After(s.lastEventTs) {
		if s.gapOpen {
			s.Gaps = append(s.Gaps, Interval{Start: s.gapStart, End: ev.Ts})
			s.gapOpen = false
		}
		s.lastEventTs = ev.Ts
		s.hasEvent = true
	}
	e.reportEvent(s, ev, inMaint, isBad)
}

// Tick 把引擎时间推进到 t, 执行窗口滑动、日报关闭、缺失检测、
// 告警评估、冻结评估和时间序列记录。
func (e *Engine) Tick(t time.Time) {
	if !e.started {
		e.started = true
		e.now = t
		e.nowMin = t.Unix() / 60
		for _, s := range e.svcs {
			s.monthStartMin = monthStartMin(t)
		}
		e.lastReportDay = dayStr(t)
		e.lastSeriesHour = t.Unix() / 3600
		return
	}
	if !t.After(e.now) {
		return
	}
	newMin := t.Unix() / 60
	for _, s := range e.svcs {
		roll := s.rollingMin()
		// 新进入"当前"的分钟: 计入窗口
		for m := e.nowMin + 1; m <= newMin; m++ {
			b := &s.ring[m&ringMask]
			if b.min != m {
				continue
			}
			s.winGood += b.good
			s.winBad += b.bad
			if m >= s.monthStartMin {
				s.monGood += b.good
				s.monBad += b.bad
			}
		}
		// 滑出滚动窗口的分钟: 扣除。窗口为 (now-roll, now],
		// 离开的分钟是 (oldNow-roll, newNow-roll]
		for m := e.nowMin - roll + 1; m <= newMin-roll; m++ {
			b := &s.ring[m&ringMask]
			if b.min != m {
				continue
			}
			s.winGood -= b.good
			s.winBad -= b.bad
		}
		// 自然月翻篇: 从环形桶重建当月计数
		if ms := monthStartMin(t); ms != s.monthStartMin {
			s.monthStartMin = ms
			var g, bb int64
			for m := ms; m <= newMin; m++ {
				b := &s.ring[m&ringMask]
				if b.min != m {
					continue
				}
				g += b.good
				bb += b.bad
			}
			s.monGood, s.monBad = g, bb
		}
	}
	e.now = t
	e.nowMin = newMin

	// 关闭已经过去的每一天的日报(关闭后数字不可变)
	for dayStr(t) != e.lastReportDay {
		e.closeReport(e.lastReportDay)
		e.lastReportDay = nextDay(e.lastReportDay)
	}

	for _, s := range e.svcs {
		e.evalGap(s, t)
		e.evalAlerts(s, t)
		e.evalFreeze(s, t)
	}

	if t.Unix()/3600 != e.lastSeriesHour {
		e.lastSeriesHour = t.Unix() / 3600
		for _, s := range e.svcs {
			bi := e.Budget(s)
			e.Series[s.ID] = append(e.Series[s.ID], SeriesPoint{
				Ts: t, Remaining: bi.Remaining, Budget: bi.Budget,
				Good: bi.Good, Bad: bi.Bad,
			})
		}
	}
}

// Budget 当前周期(滚动窗口或自然月)的额度状况。
func (e *Engine) Budget(s *Svc) BudgetInfo {
	var g, b int64
	if s.Obj.Window == WindowCalendarMonth {
		g, b = s.monGood, s.monBad
	} else {
		g, b = s.winGood, s.winBad
	}
	total := g + b
	budget := s.Obj.Allowed() * float64(total)
	return BudgetInfo{
		Good: g, Bad: b, Total: total,
		Budget: budget, Remaining: budget - float64(b),
	}
}

// WindowCounts 最近 windowMin 分钟的好/坏请求数(用于燃烧率)。
func (e *Engine) WindowCounts(s *Svc, windowMin int64) (good, bad int64) {
	for m := e.nowMin - windowMin + 1; m <= e.nowMin; m++ {
		b := &s.ring[m&ringMask]
		if b.min != m {
			continue
		}
		good += b.good
		bad += b.bad
	}
	return
}

// BurnRate 最近 windowMin 分钟的燃烧率: 实际坏比例 / 允许坏比例。
func (e *Engine) BurnRate(s *Svc, windowMin int64) float64 {
	g, b := e.WindowCounts(s, windowMin)
	return burnRate(g, b, s.Obj.Allowed())
}

func burnRate(good, bad int64, allowed float64) float64 {
	total := good + bad
	if total == 0 || allowed <= 0 {
		return 0
	}
	return (float64(bad) / float64(total)) / allowed
}

// ---- 缺失检测 ----

func (e *Engine) evalGap(s *Svc, t time.Time) {
	if s.ExpectedIntervalSec <= 0 || !s.hasEvent || s.gapOpen {
		return
	}
	if e.inMaintenance(s.ID, t) {
		// 维护窗口不算缺失, 活性计时随之顺延
		s.lastEventTs = t
		return
	}
	// 活性时间落在维护窗口内的, 顺延到维护结束时刻
	for _, w := range e.maint[s.ID] {
		if s.lastEventTs.Before(w.End) && !w.End.After(t) && w.End.After(s.lastEventTs) {
			s.lastEventTs = w.End
		}
	}
	thresh := time.Duration(s.ExpectedIntervalSec*3) * time.Second
	if thresh < 3*time.Minute {
		thresh = 3 * time.Minute
	}
	if t.Sub(s.lastEventTs) > thresh {
		s.gapOpen = true
		s.gapStart = s.lastEventTs
	}
}

// ---- 告警 ----

func (e *Engine) evalAlerts(s *Svc, t time.Time) {
	if len(s.Tiers) == 0 {
		return
	}
	allowed := s.Obj.Allowed()
	inMaint := e.inMaintenance(s.ID, t)
	for i := range s.Tiers {
		tier := &s.Tiers[i]
		ts := &s.tiers[i]
		cond := false
		var ev AlertEvidence
		if !inMaint {
			sg, sb := e.WindowCounts(s, int64(tier.ShortWindowMin))
			lg, lb := e.WindowCounts(s, int64(tier.LongWindowMin))
			brS := burnRate(sg, sb, allowed)
			brL := burnRate(lg, lb, allowed)
			cond = brS >= tier.BurnRate && brL >= tier.BurnRate
			ev = AlertEvidence{
				ShortBurnRate: brS, LongBurnRate: brL,
				ShortBad: sb, ShortTotal: sg + sb,
				LongBad: lb, LongTotal: lg + lb,
				Threshold: tier.BurnRate,
			}
		}
		if cond {
			if !ts.cond {
				ts.cond = true
				ts.condSince = t
			}
			if !ts.firing && t.Sub(ts.condSince) >= time.Duration(tier.ForMin)*time.Minute {
				ts.firing = true
				ts.clearSince = time.Time{}
				rec := AlertRecord{
					Service: s.ID, ServiceName: s.Name, Tier: tier.Name,
					FiredAt: t, Evidence: ev, Notify: append([]string{}, tier.Notify...),
				}
				e.Alerts = append(e.Alerts, rec)
				ts.alertIdx = len(e.Alerts) - 1
				e.Notifs = append(e.Notifs, Notification{
					Ts: t, Service: s.ID, Tier: tier.Name,
					Channels: append([]string{}, tier.Notify...),
					Message: fmt.Sprintf("[%s] %s 额度燃烧过快: 短窗口燃烧率 %.1f, 长窗口 %.1f (阈值 %.1f)",
						tier.Name, s.Name, ev.ShortBurnRate, ev.LongBurnRate, ev.Threshold),
				})
			}
		} else {
			ts.cond = false
			if ts.firing {
				if ts.clearSince.IsZero() {
					ts.clearSince = t
				}
				if t.Sub(ts.clearSince) >= time.Duration(tier.ClearAfterMin)*time.Minute {
					ts.firing = false
					ct := t
					e.Alerts[ts.alertIdx].ClearedAt = &ct
					ts.clearSince = time.Time{}
				}
			}
		}
	}
}

// ---- 冻结 ----

func (e *Engine) evalFreeze(s *Svc, t time.Time) {
	bi := e.Budget(s)
	if !s.Frozen {
		if bi.Total >= e.MinFreezeEvents && bi.Remaining <= 0 {
			s.Frozen = true
			s.freezeStart = t
			e.FreezeLog = append(e.FreezeLog, FreezeEvent{Ts: t, Service: s.ID, Enter: true, Remaining: bi.Remaining})
		}
	} else if bi.Total > 0 && bi.Remaining >= s.UnfreezeRatio*bi.Budget {
		s.Frozen = false
		s.FreezeIntervals = append(s.FreezeIntervals, Interval{Start: s.freezeStart, End: t})
		e.FreezeLog = append(e.FreezeLog, FreezeEvent{Ts: t, Service: s.ID, Enter: false, Remaining: bi.Remaining})
	}
}

// RegisterChange 登记变更。冻结期间只允许登记过的紧急修复。
func (e *Engine) RegisterChange(svcID, desc string, emergency bool) error {
	s := e.svcs[svcID]
	if s == nil {
		return fmt.Errorf("未知服务 %q", svcID)
	}
	if s.Frozen && !emergency {
		return fmt.Errorf("服务 %q 额度已耗尽处于变更冻结中, 只允许登记过的紧急修复", svcID)
	}
	e.Changes = append(e.Changes, Change{Ts: e.now, Service: svcID, Description: desc, Emergency: emergency})
	return nil
}

// ---- 日报 ----

func (e *Engine) reportEvent(s *Svc, ev Event, inMaint, isBad bool) {
	day := dayStr(ev.Ts)
	rm := e.reports[s.ID]
	if rm == nil {
		rm = map[string]*DailyReport{}
		e.reports[s.ID] = rm
	}
	rep := rm[day]
	if rep == nil {
		rep = &DailyReport{Service: s.ID, Date: day, Closed: day < e.lastReportDay}
		rm[day] = rep
	}
	if rep.Closed {
		// 日报已关闭: 迟到的日志计入当天但单独列出, 主数字不变
		rep.Late = append(rep.Late, LateEntry{Ts: ev.Ts, Arrival: ev.Arrival, Status: ev.Status.String()})
		return
	}
	switch {
	case inMaint:
		rep.Maintenance++
	case ev.Status == StatusMissing:
		rep.Missing++
	case isBad:
		rep.Bad++
	default:
		rep.Good++
	}
}

func (e *Engine) closeReport(day string) {
	dayStart, _ := time.Parse("2006-01-02", day)
	dayEnd := dayStart.Add(24 * time.Hour)
	for _, s := range e.svcs {
		rm := e.reports[s.ID]
		if rm == nil {
			rm = map[string]*DailyReport{}
			e.reports[s.ID] = rm
		}
		rep := rm[day]
		if rep == nil {
			rep = &DailyReport{Service: s.ID, Date: day}
			rm[day] = rep
		}
		if rep.Closed {
			continue
		}
		gaps := s.Gaps
		if s.gapOpen {
			gaps = append(append([]Interval{}, s.Gaps...), Interval{Start: s.gapStart, End: e.now})
		}
		var gapMin int64
		for _, g := range gaps {
			st := maxTime(g.Start, dayStart)
			en := minTime(g.End, dayEnd)
			if en.After(st) {
				gapMin += int64(en.Sub(st).Minutes())
			}
		}
		rep.GapMinutes = gapMin
		bi := e.Budget(s)
		rep.BudgetEnd = bi.Budget
		rep.RemainingEnd = bi.Remaining
		rep.Consumed = rep.Bad
		rep.FrozenEnd = s.Frozen
		rep.Closed = true
	}
}

// Reports 返回某服务的全部日报(按日期升序)。
func (e *Engine) Reports(svcID string) []*DailyReport {
	rm := e.reports[svcID]
	out := make([]*DailyReport, 0, len(rm))
	for _, r := range rm {
		out = append(out, r)
	}
	for i := 0; i+1 < len(out); i++ {
		for j := i + 1; j < len(out); j++ {
			if out[j].Date < out[i].Date {
				out[i], out[j] = out[j], out[i]
			}
		}
	}
	return out
}

// Report 返回某服务某天的日报。
func (e *Engine) Report(svcID, day string) *DailyReport {
	return e.reports[svcID][day]
}

// ---- 工具 ----

func dayStr(t time.Time) string { return t.UTC().Format("2006-01-02") }

func nextDay(day string) string {
	d, _ := time.Parse("2006-01-02", day)
	return d.Add(24 * time.Hour).Format("2006-01-02")
}

func monthStartMin(t time.Time) int64 {
	y, m, _ := t.UTC().Date()
	return time.Date(y, m, 1, 0, 0, 0, 0, time.UTC).Unix() / 60
}

func maxTime(a, b time.Time) time.Time {
	if a.After(b) {
		return a
	}
	return b
}

func minTime(a, b time.Time) time.Time {
	if a.Before(b) {
		return a
	}
	return b
}
