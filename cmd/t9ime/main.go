// t9ime 中文九宫格拼音解码原型命令行 demo。
//
// 用法：
//
//	go run ./cmd/t9ime 54624264          # jin chang（模糊）-> 经常
//	go run ./cmd/t9ime -i                # 交互模式，逐行输入数字串
//	go run ./cmd/t9ime -lambda 0.933 -beam 16 546424264
package main

import (
	"bufio"
	"flag"
	"fmt"
	"os"
	"strings"
	"time"

	"t9ime/internal/t9"
)

func main() {
	dataDir := flag.String("data", "data", "词库目录")
	lambda := flag.Float64("lambda", 0.933, "P(text)^λ 的 λ")
	beam := flag.Int("beam", 16, "束宽")
	interactive := flag.Bool("i", false, "交互模式")
	neural := flag.Bool("neural", true, "启用神经重排（false=第一版）")
	weight := flag.Float64("weight", 1.0, "神经分融合权重（每字）")
	poolSize := flag.Int("pool", 32, "重排候选池大小")
	tailCap := flag.Int("tailcap", 4, "同尾词保留条数（1=旧行为）")
	poolTailCap := flag.Int("pooltailcap", 0, "池同尾词上限（1 可复现旧版）")
	poolHeadCap := flag.Int("poolheadcap", 0, "池同首词上限")
	maxGap := flag.Float64("maxgap", 6, "重排打分总分差距上限")
	yaml := flag.Bool("yaml", false, "用旧 YAML 全内存后端（对照；默认紧凑二进制）")
	flag.Parse()

	start := time.Now()
	lx, err := t9.OpenLexiconAuto(*dataDir, *yaml)
	if err != nil {
		fmt.Fprintln(os.Stderr, "加载词库失败:", err)
		os.Exit(1)
	}
	fmt.Fprintf(os.Stderr, "词库 %d 条，索引键 %d 个、posting %d 条，来源 %s，加载 %v\n",
		lx.EntryCount, lx.KeyCount, lx.PostingCount, lx.Source, time.Since(start).Round(time.Millisecond))

	topN := 5
	if *neural {
		topN = *poolSize
	}
	dec := t9.NewDecoder(lx, t9.NewFreqBigramScorer(lx, t9.DefaultScorerParams()),
		t9.DecoderConfig{Lambda: *lambda, Beam: *beam, TopN: topN, TailCap: *tailCap, PoolTailCap: *poolTailCap, PoolHeadCap: *poolHeadCap})
	var model *t9.NeuralModel
	if *neural {
		model, err = t9.LoadNeuralModel(*dataDir + "/sentence-model.safetensors")
		if err != nil {
			fmt.Fprintln(os.Stderr, "加载神经模型失败:", err)
			os.Exit(1)
		}
	}

	decode := func(digits string) {
		t0 := time.Now()
		cands := dec.Decode(digits)
		if model != nil {
			cands = t9.Rerank(model, cands, t9.RerankConfig{Weight: *weight, MaxGap: *maxGap})
			if len(cands) > 5 {
				cands = cands[:5]
			}
		}
		if len(cands) == 0 {
			fmt.Printf("%s -> （无候选，这串数字对不上任何词）\n", digits)
			return
		}
		fmt.Printf("%s  (%v)\n", digits, time.Since(t0).Round(time.Microsecond))
		for i, c := range cands {
			extra := ""
			if c.HasNeural {
				extra = fmt.Sprintf(" + %.1f×神经 %.2f/字 = 融合 %.2f", *weight, c.NeuralScore, c.FusedScore)
			}
			fmt.Printf("  %d. %s  [%s]  总分 %.2f = %.3f×LM %.2f + 通道 %.2f%s\n",
				i+1, c.Text, strings.Join(c.Words, "/"), c.Total, *lambda, c.LMScore, c.ChanScore, extra)
		}
	}

	if *interactive {
		fmt.Fprintln(os.Stderr, "输入 T9 数字串回车解码，空行退出。例：54624264（jin chang 模糊->经常）、76（什么简拼）")
		sc := bufio.NewScanner(os.Stdin)
		for {
			fmt.Fprint(os.Stderr, "> ")
			if !sc.Scan() {
				break
			}
			line := strings.TrimSpace(sc.Text())
			if line == "" {
				break
			}
			decode(line)
		}
		return
	}
	if flag.NArg() == 0 {
		fmt.Fprintln(os.Stderr, "用法: t9ime <T9数字串> 或 t9ime -i")
		os.Exit(2)
	}
	for _, arg := range flag.Args() {
		decode(arg)
	}
}
