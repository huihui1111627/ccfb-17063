// Package core 实现 SLO 额度管理的核心引擎:
// 目标定义、日志摄入、额度计算、燃烧率告警、变更冻结、日报。
package core

import (
	"encoding/json"
	"time"
)

// Status 是一条上报请求日志的状态。
type Status int

const (
	StatusOK      Status = iota // 成功
	StatusFail                  // 失败
	StatusMissing               // 明确标记为缺失: 既不算成功也不算失败
)

func (s Status) String() string {
	switch s {
	case StatusOK:
		return "ok"
	case StatusFail:
		return "fail"
	default:
		return "missing"
	}
}

func (s Status) MarshalJSON() ([]byte, error) { return json.Marshal(s.String()) }

func (s *Status) UnmarshalJSON(b []byte) error {
	var str string
	if err := json.Unmarshal(b, &str); err != nil {
		return err
	}
	switch str {
	case "ok":
		*s = StatusOK
	case "fail":
		*s = StatusFail
	default:
		*s = StatusMissing
	}
	return nil
}

// Event 是一条请求日志。Ts 是请求发生时间, Arrival 是日志到达时间
// (迟到的日志 Arrival 明显晚于 Ts)。
type Event struct {
	Ts        time.Time `json:"ts"`
	Arrival   time.Time `json:"arrival"`
	Service   string    `json:"service"`
	Status    Status    `json:"status"`
	LatencyMs float64   `json:"latency_ms"`
}

// ObjectiveType 目标类型: 成功率 或 延迟达标率。
type ObjectiveType string

const (
	ObjectiveSuccessRate ObjectiveType = "success_rate"
	ObjectiveLatency     ObjectiveType = "latency_ratio"
)

// WindowType 统计周期: 滚动窗口 或 自然月。
type WindowType string

const (
	WindowRolling       WindowType = "rolling"
	WindowCalendarMonth WindowType = "calendar_month"
)

// Objective 一个服务水平目标。
type Objective struct {
	Type               ObjectiveType `json:"type"`                 // success_rate / latency_ratio
	Target             float64       `json:"target"`               // 目标值, 如 0.995
	LatencyThresholdMs float64       `json:"latency_threshold_ms"` // latency_ratio 时的延迟阈值
	Window             WindowType    `json:"window"`               // rolling / calendar_month
	RollingDays        int           `json:"rolling_days"`         // 滚动窗口天数, 默认 30
}

// Allowed 允许的坏请求比例, 如目标 0.995 则允许 0.005。
func (o Objective) Allowed() float64 { return 1 - o.Target }

// RollingWindowDur 滚动窗口长度(自然月目标返回 0)。
func (o Objective) RollingWindowDur() time.Duration {
	d := o.RollingDays
	if d <= 0 {
		d = 30
	}
	return time.Duration(d) * 24 * time.Hour
}

// Classify 判定一条日志对目标是好还是坏。
// 缺失日志两者都不是(不计入分子也不计入分母)。
func (o Objective) Classify(ev Event) (isGood, isBad bool) {
	if ev.Status == StatusMissing {
		return false, false
	}
	if ev.Status == StatusFail {
		return false, true
	}
	if o.Type == ObjectiveLatency {
		if ev.LatencyMs <= o.LatencyThresholdMs {
			return true, false
		}
		return false, true
	}
	return true, false
}

// AlertTier 一档燃烧率告警。短窗口确认"正在烧", 长窗口确认"不是毛刺",
// 两个窗口的燃烧率都超过阈值并持续 ForMin 才触发; 低于阈值持续
// ClearAfterMin 后收回。Notify 是通知方式(可配)。
type AlertTier struct {
	Name           string   `json:"name"`
	BurnRate       float64  `json:"burn_rate"`        // 燃烧率阈值(相对允许坏比例的倍数)
	ShortWindowMin int      `json:"short_window_min"` // 短窗口(分钟)
	LongWindowMin  int      `json:"long_window_min"`  // 长窗口(分钟)
	ForMin         int      `json:"for_min"`          // 条件需持续满足的分钟数
	ClearAfterMin  int      `json:"clear_after_min"`  // 条件消失后多少分钟收回
	Notify         []string `json:"notify"`           // 通知方式, 如 pager/sms/email
}

// ServiceConfig 一个上报服务(排口)的配置。
type ServiceConfig struct {
	ID                  string      `json:"id"`
	Name                string      `json:"name"`
	Objective           Objective   `json:"objective"`
	ExpectedIntervalSec int         `json:"expected_interval_sec"` // 期望上报间隔, 用于缺失检测; 0 关闭
	AlertTiers          []AlertTier `json:"alert_tiers"`           // 为空则用默认档位
	UnfreezeRatio       float64     `json:"unfreeze_ratio"`        // 解冻阈值: 剩余额度回到预算的该比例
}

// PlantConfig 厂级目标: 额度由各排口按上报量加权(计数天然按量加权)。
type PlantConfig struct {
	ID            string      `json:"id"`
	Name          string      `json:"name"`
	Outlets       []string    `json:"outlets"`
	Objective     Objective   `json:"objective"`
	AlertTiers    []AlertTier `json:"alert_tiers"`
	UnfreezeRatio float64     `json:"unfreeze_ratio"`
}

// MaintenanceWindow 计划维护窗口: 窗口内的日志不计入额度, 也不触发缺失检测。
type MaintenanceWindow struct {
	Service string    `json:"service"`
	Start   time.Time `json:"start"`
	End     time.Time `json:"end"`
	Note    string    `json:"note"`
}

// Config 全局配置。
type Config struct {
	Services     []ServiceConfig     `json:"services"`
	Plants       []PlantConfig       `json:"plants"`
	DefaultTiers []AlertTier         `json:"default_tiers"`
	Maintenance  []MaintenanceWindow `json:"maintenance"`
}

// Interval 一个时间区间。
type Interval struct {
	Start time.Time `json:"start"`
	End   time.Time `json:"end"`
}

// AlertEvidence 触发告警时的依据(两个窗口的燃烧率和计数)。
type AlertEvidence struct {
	ShortBurnRate float64 `json:"short_burn_rate"`
	LongBurnRate  float64 `json:"long_burn_rate"`
	ShortBad      int64   `json:"short_bad"`
	ShortTotal    int64   `json:"short_total"`
	LongBad       int64   `json:"long_bad"`
	LongTotal     int64   `json:"long_total"`
	Threshold     float64 `json:"threshold"`
}

// AlertRecord 一次告警的完整生命周期。
type AlertRecord struct {
	Service     string        `json:"service"`
	ServiceName string        `json:"service_name"`
	Tier        string        `json:"tier"`
	FiredAt     time.Time     `json:"fired_at"`
	ClearedAt   *time.Time    `json:"cleared_at"` // null 表示仍在告警中
	Evidence    AlertEvidence `json:"evidence"`
	Notify      []string      `json:"notify"`
}

// Notification 一次告警通知(发到各配置渠道)。
type Notification struct {
	Ts       time.Time `json:"ts"`
	Service  string    `json:"service"`
	Tier     string    `json:"tier"`
	Channels []string  `json:"channels"`
	Message  string    `json:"message"`
}

// Change 一次变更登记。
type Change struct {
	Ts          time.Time `json:"ts"`
	Service     string    `json:"service"`
	Description string    `json:"description"`
	Emergency   bool      `json:"emergency"`
}

// FreezeEvent 进入/解除冻结的记录。
type FreezeEvent struct {
	Ts        time.Time `json:"ts"`
	Service   string    `json:"service"`
	Enter     bool      `json:"enter"` // true=进入冻结, false=解除
	Remaining float64   `json:"remaining"`
}

// LateEntry 迟到的日志(到达时所属日的日报已关闭, 单独列出)。
type LateEntry struct {
	Ts      time.Time `json:"ts"`
	Arrival time.Time `json:"arrival"`
	Status  string    `json:"status"`
}

// DailyReport 额度日报。Closed 后主数字不再变化, 迟到的日志只进 Late。
type DailyReport struct {
	Service      string      `json:"service"`
	Date         string      `json:"date"`
	Good         int64       `json:"good"`
	Bad          int64       `json:"bad"`
	Missing      int64       `json:"missing"`     // 明确标记缺失的日志数
	Maintenance  int64       `json:"maintenance"` // 维护窗口内被排除的日志数
	GapMinutes   int64       `json:"gap_minutes"` // 检测到的数据缺失分钟数
	Consumed     int64       `json:"consumed"`    // 当日消耗的额度(坏请求数)
	BudgetEnd    float64     `json:"budget_end"`
	RemainingEnd float64     `json:"remaining_end"`
	FrozenEnd    bool        `json:"frozen_end"` // 日终是否处于冻结
	Closed       bool        `json:"closed"`
	Late         []LateEntry `json:"late,omitempty"`
}

// SeriesPoint 额度时间序列的一个点(每小时记录)。
type SeriesPoint struct {
	Ts        time.Time `json:"ts"`
	Remaining float64   `json:"remaining"`
	Budget    float64   `json:"budget"`
	Good      int64     `json:"good"`
	Bad       int64     `json:"bad"`
}

// BudgetInfo 某一时刻的额度状况。
type BudgetInfo struct {
	Good      int64   `json:"good"`
	Bad       int64   `json:"bad"`
	Total     int64   `json:"total"`
	Budget    float64 `json:"budget"`
	Remaining float64 `json:"remaining"`
}
