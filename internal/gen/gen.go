// Package gen 提供演示/验收用的配置和固定种子的日志生成器,
// 日志中夹着突发故障、缓慢劣化、维护窗口、数据缺失、迟到日志等场景。
package gen

import (
	"math/rand"
	"sort"
	"time"

	"slotool/internal/core"
)

// Start 仿真起点, Days 仿真天数。
var Start = time.Date(2026, 1, 1, 0, 0, 0, 0, time.UTC)

const Days = 92

func day(d int) time.Time { return Start.Add(time.Duration(d) * 24 * time.Hour) }

// DemoTiers 默认三档告警: 烧得越快通知越急。
func DemoTiers() []core.AlertTier {
	return []core.AlertTier{
		{Name: "fast", BurnRate: 14, ShortWindowMin: 30, LongWindowMin: 60, ForMin: 10, ClearAfterMin: 15,
			Notify: []string{"pager:值班电话", "sms:值班短信"}},
		{Name: "medium", BurnRate: 4, ShortWindowMin: 120, LongWindowMin: 360, ForMin: 15, ClearAfterMin: 30,
			Notify: []string{"sms:值班短信", "email:环保运维组"}},
		{Name: "slow", BurnRate: 1.5, ShortWindowMin: 360, LongWindowMin: 1440, ForMin: 30, ClearAfterMin: 60,
			Notify: []string{"email:环保运维组"}},
	}
}

// DemoConfig 演示配置: 4 个排口 + 1 个厂级目标。
func DemoConfig() *core.Config {
	return &core.Config{
		Services: []core.ServiceConfig{
			{ID: "outlet-1", Name: "1号排口-上报服务", ExpectedIntervalSec: 60,
				Objective: core.Objective{Type: core.ObjectiveSuccessRate, Target: 0.995, Window: core.WindowRolling, RollingDays: 30}},
			{ID: "outlet-2", Name: "2号排口-上报服务", ExpectedIntervalSec: 60,
				Objective: core.Objective{Type: core.ObjectiveSuccessRate, Target: 0.99, Window: core.WindowRolling, RollingDays: 30}},
			{ID: "outlet-3", Name: "3号排口-上报服务", ExpectedIntervalSec: 60,
				Objective: core.Objective{Type: core.ObjectiveLatency, Target: 0.99, LatencyThresholdMs: 2000, Window: core.WindowCalendarMonth}},
			{ID: "outlet-4", Name: "4号排口-上报服务", ExpectedIntervalSec: 60,
				Objective: core.Objective{Type: core.ObjectiveSuccessRate, Target: 0.995, Window: core.WindowRolling, RollingDays: 30}},
		},
		Plants: []core.PlantConfig{
			{ID: "plant-a", Name: "厂级-汇总目标", Outlets: []string{"outlet-1", "outlet-2", "outlet-3"},
				Objective: core.Objective{Type: core.ObjectiveSuccessRate, Target: 0.99, Window: core.WindowRolling, RollingDays: 30},
				// 厂级坏比例被各排口流量稀释, 用更短的窗口捕捉单排口突发
				AlertTiers: []core.AlertTier{
					{Name: "medium", BurnRate: 4, ShortWindowMin: 60, LongWindowMin: 180, ForMin: 15, ClearAfterMin: 30,
						Notify: []string{"sms:值班短信", "email:环保运维组"}},
					{Name: "slow", BurnRate: 1.5, ShortWindowMin: 360, LongWindowMin: 1440, ForMin: 30, ClearAfterMin: 60,
						Notify: []string{"email:环保运维组"}},
				}},
		},
		DefaultTiers: DemoTiers(),
		Maintenance: []core.MaintenanceWindow{
			{Service: "outlet-1", Start: day(50), End: day(51), Note: "计划维护: 数采仪升级"},
		},
	}
}

// Manifest 生成日志里的场景清单, 验收程序据此断言。
type Manifest struct {
	Start, End    time.Time
	Glitches      []core.Interval // 人为毛刺: 一次都不能触发告警
	Burst         core.Interval   // 突发故障 (outlet-1)
	SlowDeg       core.Interval   // 缓慢劣化 (outlet-2)
	LatencyDeg    core.Interval   // 延迟劣化 (outlet-3)
	Exhaustion    core.Interval   // 额度耗尽->冻结 (outlet-4)
	Maintenance   []core.Interval // 计划维护 (outlet-1)
	Gap           core.Interval   // 非计划数据缺失 (outlet-1)
	LateEventDays map[string]int  // 某天有多少条迟到日志 (outlet-2)
	MissingDay    string          // 明确标记缺失的日期 (outlet-2)
	MissingCount  int
}

func inIv(iv core.Interval, t time.Time) bool {
	return !t.Before(iv.Start) && t.Before(iv.End)
}

// Generate 用固定种子生成几个月的请求日志, 按到达时间排序。
func Generate(seed int64) ([]core.Event, *Manifest) {
	rnd := rand.New(rand.NewSource(seed))
	start, end := day(0), day(Days)
	m := &Manifest{
		Start: start, End: end,
		Glitches: []core.Interval{
			{Start: day(36).Add(3*time.Hour + 17*time.Minute), End: day(36).Add(3*time.Hour + 20*time.Minute)},   // 3min 30%错误
			{Start: day(38).Add(11*time.Hour + 42*time.Minute), End: day(38).Add(11*time.Hour + 43*time.Minute)}, // 1min 100%错误
			{Start: day(40).Add(22*time.Hour + 5*time.Minute), End: day(40).Add(22*time.Hour + 10*time.Minute)},  // 5min 10%错误
			{Start: day(58).Add(6*time.Hour + 30*time.Minute), End: day(58).Add(6*time.Hour + 33*time.Minute)},   // 3min 30%错误
		},
		Burst:         core.Interval{Start: day(44).Add(14 * time.Hour), End: day(44).Add(16 * time.Hour)},
		SlowDeg:       core.Interval{Start: day(40), End: day(50)},
		LatencyDeg:    core.Interval{Start: day(46).Add(6 * time.Hour), End: day(47).Add(8 * time.Hour)},
		Exhaustion:    core.Interval{Start: day(36), End: day(44)},
		Maintenance:   []core.Interval{{Start: day(50), End: day(51)}},
		Gap:           core.Interval{Start: day(60).Add(8 * time.Hour), End: day(60).Add(16 * time.Hour)},
		LateEventDays: map[string]int{},
		MissingDay:    day(65).Format("2006-01-02"),
		MissingCount:  30,
	}
	glitchProb := []float64{0.30, 1.00, 0.10, 0.30}

	// outlet-2 迟到日志: 这些分钟的正常日志"丢失", 30/48 小时后补传
	// (保证到达时所属日的日报已关闭)
	lateDrop := map[int64]time.Duration{} // 分钟 -> 迟到时长
	for i := 0; i < 20; i++ {
		lateDrop[day(55).Add(time.Duration(i*72)*time.Minute).Unix()/60] = 30 * time.Hour
	}
	for i := 0; i < 10; i++ {
		lateDrop[day(70).Add(time.Duration(i*144)*time.Minute).Unix()/60] = 48 * time.Hour
	}
	m.LateEventDays[day(55).Format("2006-01-02")] = 20
	m.LateEventDays[day(70).Format("2006-01-02")] = 10

	outlets := []string{"outlet-1", "outlet-2", "outlet-3", "outlet-4"}
	var events []core.Event

	mkEvent := func(svc string, min time.Time, failProb, latBadProb float64) core.Event {
		ts := min.Add(time.Duration(rnd.Intn(50)) * time.Second)
		st := core.StatusOK
		if rnd.Float64() < failProb {
			st = core.StatusFail
		}
		lat := 300 + rnd.Float64()*900
		if rnd.Float64() < latBadProb {
			lat = 2400 + rnd.Float64()*400
		}
		return core.Event{
			Ts: ts, Arrival: ts.Add(time.Duration(rnd.Intn(10)) * time.Second),
			Service: svc, Status: st, LatencyMs: lat,
		}
	}

	for min := start; min.Before(end); min = min.Add(time.Minute) {
		for _, svc := range outlets {
			// 计划维护 / 非计划缺失: 没有日志
			if svc == "outlet-1" && (inIv(m.Maintenance[0], min) || inIv(m.Gap, min)) {
				continue
			}
			failProb := 0.0001 // 正常错误率 0.01%
			latBadProb := 0.0
			switch svc {
			case "outlet-1":
				if inIv(m.Burst, min) {
					failProb = 0.20
				}
				for i, g := range m.Glitches {
					if inIv(g, min) {
						failProb = glitchProb[i]
					}
				}
			case "outlet-2":
				if inIv(m.SlowDeg, min) {
					frac := float64(min.Sub(m.SlowDeg.Start)) / float64(m.SlowDeg.End.Sub(m.SlowDeg.Start))
					failProb = 0.005 + 0.035*frac // 0.5% -> 4% 缓慢劣化
				}
			case "outlet-3":
				if inIv(m.LatencyDeg, min) {
					latBadProb = 0.10 // 10% 请求延迟超过 2000ms
				}
			case "outlet-4":
				if inIv(m.Exhaustion, min) {
					failProb = 0.03 // 持续 3% 错误, 耗尽额度
				}
			}
			if late, ok := lateDrop[min.Unix()/60]; ok && svc == "outlet-2" {
				// 正常日志丢失, 迟到补传
				ev := mkEvent(svc, min, failProb, latBadProb)
				ev.Arrival = ev.Ts.Add(late)
				events = append(events, ev)
				continue
			}
			events = append(events, mkEvent(svc, min, failProb, latBadProb))
		}
	}

	// 明确标记为缺失的日志(既不算成功也不算失败)
	for i := 0; i < m.MissingCount; i++ {
		ts := day(65).Add(time.Duration(i*48) * time.Minute).Add(time.Duration(rnd.Intn(30)) * time.Second)
		events = append(events, core.Event{
			Ts: ts, Arrival: ts.Add(time.Duration(rnd.Intn(10)) * time.Second),
			Service: "outlet-2", Status: core.StatusMissing,
		})
	}

	sort.SliceStable(events, func(i, j int) bool { return events[i].Arrival.Before(events[j].Arrival) })
	return events, m
}
