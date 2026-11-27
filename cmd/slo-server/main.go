// slo-server: 回放日志后启动 SLO 管理网页。
// 默认用固定种子生成演示日志; 也可以用 -logs 指定 JSONL 日志文件、
// -config 指定配置文件。
package main

import (
	"bufio"
	"encoding/json"
	"flag"
	"fmt"
	"os"
	"sort"
	"time"

	"slotool/internal/core"
	"slotool/internal/gen"
	"slotool/internal/web"
)

func main() {
	addr := flag.String("addr", ":8080", "监听地址")
	seed := flag.Int64("seed", 42, "演示日志种子")
	logsFile := flag.String("logs", "", "请求日志文件(JSONL), 为空则生成演示数据")
	configFile := flag.String("config", "", "配置文件(JSON), 为空则用内置演示配置")
	flag.Parse()

	cfg := gen.DemoConfig()
	if *configFile != "" {
		b, err := os.ReadFile(*configFile)
		if err != nil {
			fmt.Fprintln(os.Stderr, "读配置失败:", err)
			os.Exit(1)
		}
		cfg = &core.Config{}
		if err := json.Unmarshal(b, cfg); err != nil {
			fmt.Fprintln(os.Stderr, "解析配置失败:", err)
			os.Exit(1)
		}
	}

	var events []core.Event
	if *logsFile != "" {
		events = readLogs(*logsFile)
	} else {
		fmt.Println("生成演示日志(种子", *seed, ")...")
		events, _ = gen.Generate(*seed)
	}
	sort.SliceStable(events, func(i, j int) bool { return events[i].Arrival.Before(events[j].Arrival) })

	eng := core.NewEngine(cfg)
	start := events[0].Arrival.Truncate(5 * time.Minute)
	end := events[len(events)-1].Arrival
	fmt.Printf("回放 %d 条日志 (%s ~ %s)...\n", len(events), start.Format("2006-01-02"), end.Format("2006-01-02"))
	t0 := time.Now()
	idx := 0
	for t := start; !t.After(end); t = t.Add(5 * time.Minute) {
		for idx < len(events) && !events[idx].Arrival.After(t) {
			eng.Ingest(events[idx])
			idx++
		}
		eng.Tick(t)
	}
	fmt.Printf("回放完成, 耗时 %s; 告警 %d 次, 冻结事件 %d 次\n",
		time.Since(t0).Round(time.Millisecond), len(eng.Alerts), len(eng.FreezeLog))

	fmt.Println("网页地址: http://localhost" + *addr)
	if err := web.NewServer(eng).ListenAndServe(*addr); err != nil {
		fmt.Fprintln(os.Stderr, err)
		os.Exit(1)
	}
}

func readLogs(path string) []core.Event {
	f, err := os.Open(path)
	if err != nil {
		fmt.Fprintln(os.Stderr, "打开日志失败:", err)
		os.Exit(1)
	}
	defer f.Close()
	var events []core.Event
	sc := bufio.NewScanner(f)
	sc.Buffer(make([]byte, 1024*1024), 1024*1024)
	for sc.Scan() {
		var ev core.Event
		if err := json.Unmarshal(sc.Bytes(), &ev); err == nil && ev.Service != "" {
			events = append(events, ev)
		}
	}
	if len(events) == 0 {
		fmt.Fprintln(os.Stderr, "日志文件为空")
		os.Exit(1)
	}
	return events
}
