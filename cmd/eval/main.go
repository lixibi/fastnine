// eval 评测：把句子转成 T9 数字串喂解码器，量整句首选/前三命中率，
// 并与贪心基线对比。两种打法：精确拼音、前后鼻音模糊（ing/ang/eng 丢 g）。
// 第二版：束搜索产出 top-pool 候选池，神经模型按门控规则重排；
// -neural=false 时与第一版一致。-sweep 扫融合权重（靠模型内分数缓存，
// 同一候选只算一次）。
package main

import (
	"bufio"
	"flag"
	"fmt"
	"os"
	"runtime"
	"strconv"
	"strings"
	"time"

	"t9ime/internal/t9"
)

// fuzzyTyped 模拟前后鼻音不分：ing/ang/eng 一律打成 in/an/en。
func fuzzyTyped(syllables []string) []string {
	out := make([]string, len(syllables))
	for i, s := range syllables {
		for _, suf := range []string{"ing", "ang", "eng"} {
			if strings.HasSuffix(s, suf) {
				s = s[:len(s)-1]
				break
			}
		}
		out[i] = s
	}
	return out
}

type result struct {
	sentence string
	digits   string
	pool     []t9.Candidate
	greedy   string
}

func run(dec *t9.Decoder, lx *t9.Lexicon, sentences []string, fuzzy bool) []result {
	var results []result
	for _, s := range sentences {
		syllables, ok := t9.SentenceToSyllables(lx, s)
		if !ok {
			fmt.Fprintf(os.Stderr, "跳过（词库切不出拼音）: %s\n", s)
			continue
		}
		if fuzzy {
			syllables = fuzzyTyped(syllables)
		}
		digits := t9.SyllablesToT9(syllables)
		r := result{sentence: s, digits: digits, pool: dec.Decode(digits)}
		if g := dec.GreedyDecode(digits); len(g) > 0 {
			r.greedy = g[0].Text
		}
		results = append(results, r)
	}
	return results
}

// batchStats 累计神经打分的前缀共享统计（缓存命中不重复计）。
var batchStats t9.BatchStats
var rerankMaxGap float64

// applyWeight 按权重重排（weight=0 或 model=nil 即第一版原序），返回每句 top5 文本。
func applyWeight(model *t9.NeuralModel, results []result, weight float64) [][]string {
	out := make([][]string, len(results))
	for i, r := range results {
		pool := r.pool
		if model != nil && weight != 0 {
			pool = t9.Rerank(model, pool, t9.RerankConfig{Weight: weight, Stats: &batchStats, MaxGap: rerankMaxGap})
		}
		for j, c := range pool {
			if j >= 5 {
				break
			}
			out[i] = append(out[i], c.Text)
		}
	}
	return out
}

func hits(results []result, tops [][]string) (top1, top3, greedy1, poolRecall int) {
	for i, r := range results {
		if len(tops[i]) > 0 && tops[i][0] == r.sentence {
			top1++
		}
		for j := 0; j < len(tops[i]) && j < 3; j++ {
			if tops[i][j] == r.sentence {
				top3++
				break
			}
		}
		if r.greedy == r.sentence {
			greedy1++
		}
		for _, c := range r.pool {
			if c.Text == r.sentence {
				poolRecall++
				break
			}
		}
	}
	return
}

func report(name string, results []result, tops [][]string) {
	top1, top3, greedy1, poolRecall := hits(results, tops)
	n := len(results)
	fmt.Printf("\n== %s（%d 句）==\n", name, n)
	fmt.Printf("束搜索整句首选命中: %d/%d = %.1f%%\n", top1, n, 100*float64(top1)/float64(n))
	fmt.Printf("束搜索前三命中:     %d/%d = %.1f%%\n", top3, n, 100*float64(top3)/float64(n))
	fmt.Printf("贪心基线首选命中:   %d/%d = %.1f%%\n", greedy1, n, 100*float64(greedy1)/float64(n))
	fmt.Printf("候选池召回（金标准在池内）: %d/%d = %.1f%%\n", poolRecall, n, 100*float64(poolRecall)/float64(n))
	fmt.Println("失败例子（原句 -> 首选 / 贪心）:")
	shown := 0
	for i, r := range results {
		first := ""
		if len(tops[i]) > 0 {
			first = tops[i][0]
		}
		if first != r.sentence && shown < 12 {
			fmt.Printf("  %s [%s] -> %s / %s\n", r.sentence, r.digits, first, r.greedy)
			shown++
		}
	}
}

func main() {
	dataDir := flag.String("data", "data", "词库目录")
	sentPath := flag.String("sentences", "eval/sentences.txt", "评测句文件")
	lambda := flag.Float64("lambda", 0.933, "λ")
	beam := flag.Int("beam", 16, "束宽")
	bigramW := flag.Float64("bigram", 0.35, "字搭配权重")
	wordPen := flag.Float64("wordpenalty", 1.0, "每词扣分")
	perRune := flag.Float64("perrune", 0.6, "每字奖励")
	singlePen := flag.Float64("singlepenalty", 2.0, "单字扣分")
	neural := flag.Bool("neural", true, "启用神经重排（false=第一版）")
	modelPath := flag.String("model", "", "神经模型路径（默认 <data>/sentence-model.safetensors）")
	poolSize := flag.Int("pool", 32, "重排候选池大小")
	tailCap := flag.Int("tailcap", 4, "同尾词保留条数（1=旧行为）")
	poolTailCap := flag.Int("pooltailcap", 0, "池同尾词上限（1 可复现旧版）")
	poolHeadCap := flag.Int("poolheadcap", 0, "池同首词上限")
	maxGap := flag.Float64("maxgap", 6, "重排打分总分差距上限")
	weight := flag.Float64("weight", 1.0, "神经分融合权重（每字）")
	sweep := flag.String("sweep", "", "扫权重，逗号分隔，如 0,0.5,1,2,3,5,8,100")
	yaml := flag.Bool("yaml", false, "用旧 YAML 全内存后端（对照；默认紧凑二进制）")
	flag.Parse()
	rerankMaxGap = *maxGap

	lx, err := t9.OpenLexiconAuto(*dataDir, *yaml)
	if err != nil {
		fmt.Fprintln(os.Stderr, "加载词库失败:", err)
		os.Exit(1)
	}
	params := t9.ScorerParams{WordPenalty: *wordPen, PerRuneBonus: *perRune, BigramWeight: *bigramW, SinglePenalty: *singlePen}
	topN := 5
	if *neural {
		topN = *poolSize
	}
	dec := t9.NewDecoder(lx, t9.NewFreqBigramScorer(lx, params),
		t9.DecoderConfig{Lambda: *lambda, Beam: *beam, TopN: topN, TailCap: *tailCap, PoolTailCap: *poolTailCap, PoolHeadCap: *poolHeadCap})

	var model *t9.NeuralModel
	if *neural {
		mp := *modelPath
		if mp == "" {
			mp = *dataDir + "/sentence-model.safetensors"
		}
		var before, after runtime.MemStats
		runtime.GC()
		runtime.ReadMemStats(&before)
		t0 := time.Now()
		model, err = t9.LoadNeuralModel(mp)
		if err != nil {
			fmt.Fprintln(os.Stderr, "加载神经模型失败:", err)
			os.Exit(1)
		}
		runtime.GC()
		runtime.ReadMemStats(&after)
		fmt.Fprintf(os.Stderr, "神经模型 %s：%d层/%d维/词表%d，加载 %v，堆增量 %.1fMB（估算常驻 %.1fMB），许可证 %s\n",
			mp, model.Layers, model.Embd, model.VocabSize,
			time.Since(t0).Round(time.Millisecond),
			float64(int64(after.HeapAlloc)-int64(before.HeapAlloc))/(1<<20),
			float64(model.ResidentBytes())/(1<<20), model.License)
	}

	f, err := os.Open(*sentPath)
	if err != nil {
		fmt.Fprintln(os.Stderr, err)
		os.Exit(1)
	}
	defer f.Close()
	var sentences []string
	sc := bufio.NewScanner(f)
	for sc.Scan() {
		line := strings.TrimSpace(sc.Text())
		if line != "" && !strings.HasPrefix(line, "#") {
			sentences = append(sentences, line)
		}
	}
	exact := run(dec, lx, sentences, false)
	fuzzy := run(dec, lx, sentences, true)

	if *sweep != "" && model != nil {
		fmt.Println("\n== 权重扫描（首选/前三，64句）==")
		fmt.Println("weight  精确首选 精确前三  模糊首选 模糊前三")
		for _, part := range strings.Split(*sweep, ",") {
			w, err := strconv.ParseFloat(strings.TrimSpace(part), 64)
			if err != nil {
				fmt.Fprintln(os.Stderr, "权重解析失败:", part)
				os.Exit(2)
			}
			t0 := time.Now()
			e1, e3, _, _ := hits(exact, applyWeight(model, exact, w))
			f1, f3, _, _ := hits(fuzzy, applyWeight(model, fuzzy, w))
			fmt.Printf("%-7g %d/%d    %d/%d     %d/%d    %d/%d   (%v)\n",
				w, e1, len(exact), e3, len(exact), f1, len(fuzzy), f3, len(fuzzy),
				time.Since(t0).Round(time.Millisecond))
		}
	}

	t0 := time.Now()
	exactTops := applyWeight(model, exact, *weight)
	fuzzyTops := applyWeight(model, fuzzy, *weight)
	if model != nil {
		fmt.Fprintf(os.Stderr, "重排打分耗时（含缓存命中）: %v\n", time.Since(t0).Round(time.Millisecond))
	}
	report("精确拼音打法", exact, exactTops)
	report("前后鼻音模糊打法（ing/ang/eng 丢 g）", fuzzy, fuzzyTops)
	if model != nil && batchStats.Candidates > 0 {
		fmt.Printf("\n神经打分共享统计（实际计算部分）: 候选 %d 个/总字数 %d，前缀树节点 %d，位置前向 %d，词表头 %d\n",
			batchStats.Candidates, batchStats.TotalChars, batchStats.TrieNodes,
			batchStats.Positions, batchStats.Heads)
	}
}
