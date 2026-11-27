// slo-gen: 用固定种子生成请求日志(JSONL), 内含突发故障、缓慢劣化、
// 维护窗口、数据缺失、迟到日志等场景, 供回放或验收使用。
package main

import (
	"encoding/json"
	"flag"
	"fmt"
	"os"

	"slotool/internal/gen"
)

func main() {
	seed := flag.Int64("seed", 42, "随机种子")
	out := flag.String("out", "", "输出文件, 为空则写到标准输出")
	flag.Parse()

	events, man := gen.Generate(*seed)
	w := os.Stdout
	if *out != "" {
		f, err := os.Create(*out)
		if err != nil {
			fmt.Fprintln(os.Stderr, err)
			os.Exit(1)
		}
		defer f.Close()
		w = f
	}
	enc := json.NewEncoder(w)
	for _, ev := range events {
		enc.Encode(ev)
	}
	fmt.Fprintf(os.Stderr, "生成 %d 条日志 (%s ~ %s)\n", len(events),
		man.Start.Format("2006-01-02"), man.End.Format("2006-01-02"))
}
