package core

import "time"

// Reference 是逐条请求累计的参照实现: 不做任何增量优化,
// 每次查询都遍历全部日志逐条判定。验收时用它校验引擎的
// 流式额度计算, 两者结果必须完全一致。
type Reference struct {
	objs    map[string]Objective
	belongs map[string]map[string]bool // 服务 -> 构成它的排口集合(排口含自身)
	maint   map[string][]MaintenanceWindow
	events  []Event
}

func NewReference(cfg *Config) *Reference {
	r := &Reference{
		objs:    map[string]Objective{},
		belongs: map[string]map[string]bool{},
		maint:   map[string][]MaintenanceWindow{},
	}
	for _, sc := range cfg.Services {
		r.objs[sc.ID] = sc.Objective
		r.belongs[sc.ID] = map[string]bool{sc.ID: true}
	}
	for _, pc := range cfg.Plants {
		r.objs[pc.ID] = pc.Objective
		set := map[string]bool{}
		for _, o := range pc.Outlets {
			set[o] = true
		}
		r.belongs[pc.ID] = set
	}
	for _, mw := range cfg.Maintenance {
		r.maint[mw.Service] = append(r.maint[mw.Service], mw)
	}
	return r
}

// Add 逐条追加日志。调用方必须按到达时间顺序追加
// (查询利用这一点在到达时间超过截断点时提前结束遍历)。
func (r *Reference) Add(ev Event) { r.events = append(r.events, ev) }

func inMaintList(ws []MaintenanceWindow, t time.Time) bool {
	for _, w := range ws {
		if !t.Before(w.Start) && t.Before(w.End) {
			return true
		}
	}
	return false
}

// WindowCounts 逐条遍历, 统计 now 时刻目标周期内的好/坏请求数。
// 只计入到达时间不晚于 now 的日志; 分钟对齐方式与引擎一致。
func (r *Reference) WindowCounts(svc string, now time.Time) (good, bad int64) {
	obj := r.objs[svc]
	nowMin := now.Unix() / 60
	var startMin int64
	if obj.Window == WindowCalendarMonth {
		startMin = monthStartMin(now)
	} else {
		d := obj.RollingDays
		if d <= 0 {
			d = 30
		}
		startMin = nowMin - int64(d)*1440 + 1
	}
	set := r.belongs[svc]
	for _, ev := range r.events {
		if ev.Arrival.After(now) {
			break // 按到达顺序追加, 后面的都还没到
		}
		if !set[ev.Service] {
			continue
		}
		m := ev.Ts.Unix() / 60
		if m < startMin || m > nowMin {
			continue
		}
		if inMaintList(r.maint[ev.Service], ev.Ts) {
			continue
		}
		g, b := obj.Classify(ev)
		if g {
			good++
		}
		if b {
			bad++
		}
	}
	return
}

// DayCounts 逐条遍历, 统计某天(按日志发生时间)的各类计数,
// 只计入到达时间不晚于 cutoff 的日志, 用于校验日报主数字。
func (r *Reference) DayCounts(svc, day string, cutoff time.Time) (good, bad, missing, maint int64) {
	set := r.belongs[svc]
	obj := r.objs[svc]
	for _, ev := range r.events {
		if ev.Arrival.After(cutoff) {
			break // 按到达顺序追加
		}
		if !set[ev.Service] {
			continue
		}
		if dayStr(ev.Ts) != day {
			continue
		}
		if inMaintList(r.maint[ev.Service], ev.Ts) {
			maint++
			continue
		}
		if ev.Status == StatusMissing {
			missing++
			continue
		}
		g, b := obj.Classify(ev)
		if g {
			good++
		}
		if b {
			bad++
		}
	}
	return
}
