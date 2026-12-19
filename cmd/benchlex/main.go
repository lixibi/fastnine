// benchlex 量词库加载时间、堆增量与整句解码延迟，旧 YAML 后端与
// 紧凑二进制后端各跑一个进程对照（-mode legacy|compact），
// 避免同一进程里两份词库的堆互相污染测量。
package main

import (
	"bufio"
	"flag"
	"fmt"
	"os"
	"runtime"
	"runtime/pprof"
	"strings"
	"time"

	"t9ime/internal/t9"
)

func heapMB() float64 {
	runtime.GC()
	var m runtime.MemStats
	runtime.ReadMemStats(&m)
	return float64(m.HeapAlloc) / (1 << 20)
}

func main() {
	mode := flag.String("mode", "compact", "legacy=旧YAML全内存 compact=紧凑二进制")
	dataDir := flag.String("data", "data", "词库目录")
	cpuProfile := flag.String("cpuprofile", "", "CPU profile 输出路径")
	flag.Parse()
	if *cpuProfile != "" {
		f, err := os.Create(*cpuProfile)
		if err != nil {
			fmt.Fprintln(os.Stderr, err)
			os.Exit(1)
		}
		defer f.Close()
		_ = pprof.StartCPUProfile(f)
		defer pprof.StopCPUProfile()
	}

	baseHeap := heapMB()
	t0 := time.Now()
	var lx *t9.Lexicon
	var err error
	opts := t9.DefaultLoadOptions()
	opts.CustomPath = *dataDir + "/custom.txt"
	switch *mode {
	case "legacy":
		lx, err = t9.LoadLexiconLegacy(
			[]string{*dataDir + "/base.dict.yaml"},
			[]string{*dataDir + "/8105.dict.yaml"}, opts)
	case "compact":
		lx, err = t9.OpenCompactLexicon(*dataDir + "/lexicon.t9lx")
	default:
		fmt.Fprintln(os.Stderr, "mode 只能是 legacy 或 compact")
		os.Exit(2)
	}
	if err != nil {
		fmt.Fprintln(os.Stderr, "加载失败:", err)
		os.Exit(1)
	}
	loadTime := time.Since(t0)
	loadHeap := heapMB() - baseHeap
	fmt.Printf("[%s] 来源 %s，词条 %d，键 %d，posting %d\n",
		*mode, lx.Source, lx.EntryCount, lx.KeyCount, lx.PostingCount)
	fmt.Printf("[%s] 加载 %v，堆增量 %.1f MB\n", *mode, loadTime.Round(time.Microsecond), loadHeap)

	// 评测句转数字串（精确 + 前后鼻音模糊两种打法）
	f, err := os.Open("eval/sentences.txt")
	if err != nil {
		fmt.Fprintln(os.Stderr, err)
		os.Exit(1)
	}
	var sentences []string
	sc := bufio.NewScanner(f)
	for sc.Scan() {
		line := strings.TrimSpace(sc.Text())
		if line != "" && !strings.HasPrefix(line, "#") {
			sentences = append(sentences, line)
		}
	}
	f.Close()
	var exactDigits, fuzzyDigits []string
	for _, s := range sentences {
		syl, ok := t9.SentenceToSyllables(lx, s)
		if !ok {
			fmt.Fprintln(os.Stderr, "切不出拼音:", s)
			os.Exit(1)
		}
		exactDigits = append(exactDigits, t9.SyllablesToT9(syl))
		fuzzy := make([]string, len(syl))
		for i, x := range syl {
			for _, suf := range []string{"ing", "ang", "eng"} {
				if strings.HasSuffix(x, suf) {
					x = x[:len(x)-1]
					break
				}
			}
			fuzzy[i] = x
		}
		fuzzyDigits = append(fuzzyDigits, t9.SyllablesToT9(fuzzy))
	}

	// 解码两遍：第一遍冷缓存（紧凑版块缓存/mmap 页未热），第二遍热。
	// 每遍新建解码器+打分器（打分缓存不跨遍），与 eval 的用法一致。
	for pass := 1; pass <= 2; pass++ {
		dec := t9.NewDecoder(lx, t9.NewFreqBigramScorer(lx, t9.DefaultScorerParams()),
			t9.DefaultDecoderConfig())
		run := func(digits []string) (msPer float64, top1 int) {
			t0 := time.Now()
			for i, d := range digits {
				cands := dec.Decode(d)
				if len(cands) > 0 && cands[0].Text == sentences[i] {
					top1++
				}
			}
			return float64(time.Since(t0).Microseconds()) / 1000 / float64(len(digits)), top1
		}
		eMs, eTop := run(exactDigits)
		fMs, fTop := run(fuzzyDigits)
		label := "热"
		if pass == 1 {
			label = "冷"
		}
		fmt.Printf("[%s] 第%d遍(%s) 解码 精确 %.2f ms/句（无重排首选 %d/%d） 模糊 %.2f ms/句（首选 %d/%d），堆增量 %.1f MB\n",
			*mode, pass, label, eMs, eTop, len(sentences), fMs, fTop, len(sentences),
			heapMB()-baseHeap)
	}
	runtime.KeepAlive(lx)
}
