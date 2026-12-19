// recall 召回诊断 + 参数扫描工具（第四版治召回）。
//
// 诊断：金标准没进候选池的句子逐句归因——
//   - 金标准路径是否存在（词库里有没有一种切分能对上数字串）
//   - 路径上的词有没有被索引每键截断（TopPerKey）切掉
//   - 宽束（beam=512/top500）下金标准排第几（区分中途剪枝 vs 池截断）
//   - 金标准总分与池尾分差多少、池子多样性（同首词占比/字数分布）
//
// 扫描：beam × pool 网格，量池召回、重排后首选/前三、解码与重排延迟。
package main

import (
	"bufio"
	"flag"
	"fmt"
	"math"
	"os"
	"sort"
	"strings"
	"time"
	"unicode/utf8"

	"t9ime/internal/t9"
)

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

type item struct {
	sentence string
	digits   string
}

// goldPath 金标准句在词库里最好的切分路径（与解码器同打分），
// 以及路径上每个词在索引里是否还在（没被每键截断切掉）。
type goldPath struct {
	exists    bool
	words     []string
	total     float64
	chanPen   float64
	cutWords  []string // 路径存在但索引里查不到这个词（被截断/变体上限切掉）
	missingAt string   // 路径不存在时卡住的位置说明
}

// findGoldPath DP：在金标准文本上找能对上 digits 的最高分切分。
// 用全部词条（不经索引截断）判定路径存在性，再单独查索引在不在。
func findGoldPath(lx *t9.Lexicon, scorer t9.Scorer, chanCfg t9.ChannelConfig, sentence, digits string, lambda float64) goldPath {
	runes := []rune(sentence)
	// word -> 所有条目（多音字多条）
	byWord := map[string][]*t9.Entry{}
	for _, e := range lx.Entries() {
		byWord[e.Word] = append(byWord[e.Word], e)
	}
	type state struct {
		score float64
		words []string
		keys  []string // 每词实际用的索引键（查截断要用这个，不能猜）
		pen   float64
		ok    bool
	}
	// dp[i][j] 不行：prev 词影响打分，状态要带尾词；句子短，直接 DFS+记忆化按 (runePos, digitPos, prev)
	type key struct {
		rp, dp int
		prev   string
	}
	memo := map[key]state{}
	var dfs func(rp, dp int, prev string) state
	dfs = func(rp, dp int, prev string) state {
		if rp == len(runes) {
			if dp == len(digits) {
				return state{score: 0, ok: true}
			}
			return state{}
		}
		k := key{rp, dp, prev}
		if s, ok := memo[k]; ok {
			return s
		}
		best := state{score: math.Inf(-1)}
		for wl := 1; wl <= 8 && rp+wl <= len(runes); wl++ {
			word := string(runes[rp : rp+wl])
			for _, e := range byWord[word] {
				if len(e.Syllables) != wl {
					continue
				}
				for _, v := range chanCfg.KeyVariants(e.Syllables) {
					if dp+len(v.Digits) > len(digits) || digits[dp:dp+len(v.Digits)] != v.Digits {
						continue
					}
					rest := dfs(rp+wl, dp+len(v.Digits), word)
					if !rest.ok {
						continue
					}
					s := lambda*scorer.Score(lastRune(prev), e.ID) - v.Penalty + rest.score
					if s > best.score {
						best = state{score: s, words: append([]string{word}, rest.words...),
							keys: append([]string{v.Digits}, rest.keys...),
							pen:  v.Penalty + rest.pen, ok: true}
					}
				}
			}
		}
		memo[k] = best
		return best
	}
	st := dfs(0, 0, "")
	if !st.ok {
		// 找最远能走到的字位置
		return goldPath{exists: false, missingAt: "无切分能对上数字串"}
	}
	gp := goldPath{exists: true, words: st.words, total: st.score, chanPen: st.pen}
	// 查索引：按路径实际用的键，看 postings 里还有没有这个词
	for i, w := range st.words {
		found := false
		for _, p := range lx.LookupPostings(st.keys[i]) {
			if lx.Entry(p.EntryID).Word == w {
				found = true
				break
			}
		}
		if !found {
			gp.cutWords = append(gp.cutWords, w)
		}
	}
	return gp
}

func main() {
	dataDir := flag.String("data", "data", "词库目录")
	mode := flag.String("mode", "diag", "diag=归因诊断 sweep=旧参数扫描 sweep2=新手段扫描")
	beamFlag := flag.Int("beam", 16, "诊断用束宽")
	poolFlag := flag.Int("pool", 20, "诊断用池大小")
	tailCapFlag := flag.Int("tailcap", 1, "诊断用同尾词限额")
	poolTailFlag := flag.Int("pooltailcap", 0, "诊断用池同尾限额")
	poolHeadFlag := flag.Int("poolheadcap", 0, "诊断用池同首限额")
	maxScoredFlag := flag.Int("maxscored", 0, "重排最多打分个数")
	maxGapFlag := flag.Float64("maxgap", 0, "重排打分总分差距上限")
	yamlFlag := flag.Bool("yaml", false, "用旧 YAML 全内存后端（对照；默认紧凑二进制）")
	flag.Parse()

	t0 := time.Now()
	lx, err := t9.OpenLexiconAuto(*dataDir, *yamlFlag)
	if err != nil {
		fmt.Fprintln(os.Stderr, err)
		os.Exit(1)
	}
	fmt.Fprintf(os.Stderr, "词库加载 %v（来源 %s）\n", time.Since(t0).Round(time.Millisecond), lx.Source)
	scorer := t9.NewFreqBigramScorer(lx, t9.DefaultScorerParams())
	chanCfg := t9.DefaultChannelConfig()

	f, _ := os.Open("eval/sentences.txt")
	var sentences []string
	sc := bufio.NewScanner(f)
	for sc.Scan() {
		line := strings.TrimSpace(sc.Text())
		if line != "" && !strings.HasPrefix(line, "#") {
			sentences = append(sentences, line)
		}
	}
	f.Close()

	var exact, fuzzy []item
	for _, s := range sentences {
		syl, ok := t9.SentenceToSyllables(lx, s)
		if !ok {
			fmt.Fprintf(os.Stderr, "跳过 %s\n", s)
			continue
		}
		exact = append(exact, item{s, t9.SyllablesToT9(syl)})
		fuzzy = append(fuzzy, item{s, t9.SyllablesToT9(fuzzyTyped(syl))})
	}

	maxScored = *maxScoredFlag
	maxGap = *maxGapFlag
	cfg := t9.DecoderConfig{Lambda: 0.933, Beam: *beamFlag, TopN: *poolFlag,
		TailCap: *tailCapFlag, PoolTailCap: *poolTailFlag, PoolHeadCap: *poolHeadFlag}
	switch *mode {
	case "diag":
		diag(lx, scorer, chanCfg, exact, "精确", cfg)
		diag(lx, scorer, chanCfg, fuzzy, "模糊", cfg)
	case "sweep", "sweep2", "one":
		model, err := t9.LoadNeuralModel(*dataDir + "/sentence-model.safetensors")
		if err != nil {
			fmt.Fprintln(os.Stderr, err)
			os.Exit(1)
		}
		switch *mode {
		case "sweep":
			sweep(lx, scorer, model, exact, fuzzy)
		case "sweep2":
			sweep2(lx, scorer, model, exact, fuzzy)
		case "one":
			evalCfg(lx, scorer, model, exact, fuzzy, cfg)
		}
	}
}

func diag(lx *t9.Lexicon, scorer t9.Scorer, chanCfg t9.ChannelConfig, items []item, name string, cfg t9.DecoderConfig) {
	dec := t9.NewDecoder(lx, scorer, cfg)
	wide := t9.NewDecoder(lx, scorer, t9.DecoderConfig{Lambda: 0.933, Beam: 512, TopN: 500, TailCap: 8})
	fmt.Printf("\n===== 诊断（%s，beam=%d pool=%d tailcap=%d pooltail=%d poolhead=%d）=====\n",
		name, cfg.Beam, cfg.TopN, cfg.TailCap, cfg.PoolTailCap, cfg.PoolHeadCap)
	inPool, gateBlocked := 0, 0
	type miss struct {
		it       item
		gp       goldPath
		wideRank int // 0=宽束500内也没有
		poolTail float64
		leader   string
		sameLen  int // 池中与金标准同字数个数
		sameHead int // 池中与首选同首词个数
	}
	var misses []miss
	for _, it := range items {
		cands := dec.Decode(it.digits)
		rank := 0
		for i, c := range cands {
			if c.Text == it.sentence {
				rank = i + 1
			}
		}
		if rank > 0 {
			inPool++
			// 门控：金标准字数 != 首选字数则重排推不上去
			if len([]rune(cands[0].Text)) != len([]rune(it.sentence)) && rank > 1 {
				gateBlocked++
				fmt.Printf("  [门控挡] %s 池内第%d，首选 %s（字数 %d vs %d）\n",
					it.sentence, rank, cands[0].Text, len([]rune(cands[0].Text)), len([]rune(it.sentence)))
			}
			continue
		}
		gp := findGoldPath(lx, scorer, chanCfg, it.sentence, it.digits, 0.933)
		wideRank := 0
		for i, c := range wide.Decode(it.digits) {
			if c.Text == it.sentence {
				wideRank = i + 1
				break
			}
		}
		m := miss{it: it, gp: gp, wideRank: wideRank}
		if len(cands) > 0 {
			m.poolTail = cands[len(cands)-1].Total
			m.leader = cands[0].Text
			for _, c := range cands {
				if len([]rune(c.Text)) == len([]rune(it.sentence)) {
					m.sameLen++
				}
				if len(c.Words) > 0 && len(cands[0].Words) > 0 && c.Words[0] == cands[0].Words[0] {
					m.sameHead++
				}
			}
		}
		misses = append(misses, m)
	}
	fmt.Printf("池召回 %d/%d，门控挡住（在池内但字数不同推不上）%d 句，未进池 %d 句\n",
		inPool, len(items), gateBlocked, len(misses))
	// 归因分类
	cats := map[string]int{}
	for _, m := range misses {
		cat := ""
		switch {
		case !m.gp.exists:
			cat = "A 路径不存在(词库缺词/缺读音/切分对不上)"
		case len(m.gp.cutWords) > 0:
			cat = "B 索引截断(词被每键Top80/变体上限切掉)"
		case m.gp.total > m.poolTail:
			cat = "C 多样性剪枝杀掉(金标分高于池尾却没进池:同尾去重/限额)"
		case m.wideRank == 0:
			cat = "D 宽束500也没有(中途剪枝/分数太低)"
		case m.wideRank > cfg.TopN:
			cat = "E 池截断(宽束排位>池大小,分数不够)"
		default:
			cat = "F 中途剪掉(宽束能进池)"
		}
		cats[cat]++
		fmt.Printf("  [%s] %s | 首选=%s 池尾分=%.2f 金标分=%.2f 差=%.2f 宽束排位=%d 切分=%v 通道扣=%.1f 被切词=%v 同字数池内=%d 同首词=%d\n",
			cat[:1], m.it.sentence, m.leader, m.poolTail, m.gp.total, m.poolTail-m.gp.total,
			m.wideRank, m.gp.words, m.gp.chanPen, m.gp.cutWords, m.sameLen, m.sameHead)
	}
	fmt.Println("归因分布:")
	var keys []string
	for k := range cats {
		keys = append(keys, k)
	}
	sort.Strings(keys)
	for _, k := range keys {
		fmt.Printf("  %s: %d\n", k, cats[k])
	}
}

var maxScored int
var maxGap float64

func evalCfg(lx *t9.Lexicon, scorer t9.Scorer, model *t9.NeuralModel, exact, fuzzy []item, cfg t9.DecoderConfig) {
	dec := t9.NewDecoder(lx, scorer, cfg)
	run := func(items []item) (recall, top1, top3 int, decMs, rerMs float64) {
		var pools [][]t9.Candidate
		t0 := time.Now()
		for _, it := range items {
			pools = append(pools, dec.Decode(it.digits))
		}
		decMs = float64(time.Since(t0).Microseconds()) / 1000 / float64(len(items))
		model.ClearScoreCache()
		t0 = time.Now()
		for i, it := range items {
			for _, c := range pools[i] {
				if c.Text == it.sentence {
					recall++
					break
				}
			}
			out := t9.Rerank(model, pools[i], t9.RerankConfig{Weight: 1.0, MaxScored: maxScored, MaxGap: maxGap})
			if len(out) > 0 && out[0].Text == it.sentence {
				top1++
			}
			for j := 0; j < len(out) && j < 3; j++ {
				if out[j].Text == it.sentence {
					top3++
					break
				}
			}
		}
		rerMs = float64(time.Since(t0).Microseconds()) / 1000 / float64(len(items))
		return
	}
	er, e1, e3, ed, erm := run(exact)
	fr, f1, f3, fd, frm := run(fuzzy)
	fmt.Printf("beam=%-4d pool=%-4d tailcap=%-2d pooltail=%-2d poolhead=%-2d | 召回 %d/%d 首选 %d/%d 前三 %d/%d | 解码 %.1f/%.1fms 重排 %.1f/%.1fms\n",
		cfg.Beam, cfg.TopN, cfg.TailCap, cfg.PoolTailCap, cfg.PoolHeadCap,
		er, fr, e1, f1, e3, f3, ed, fd, erm, frm)
}

func sweep(lx *t9.Lexicon, scorer t9.Scorer, model *t9.NeuralModel, exact, fuzzy []item) {
	fmt.Println("\n旧手段扫描（tailcap=1 同尾只留一条）: 精确/模糊")
	for _, beam := range []int{16, 32, 64, 128} {
		for _, pool := range []int{20, 50, 100} {
			evalCfg(lx, scorer, model, exact, fuzzy,
				t9.DecoderConfig{Lambda: 0.933, Beam: beam, TopN: pool, TailCap: 1})
		}
	}
}

func sweep2(lx *t9.Lexicon, scorer t9.Scorer, model *t9.NeuralModel, exact, fuzzy []item) {
	fmt.Println("\n新手段扫描: 精确/模糊")
	cfgs := []t9.DecoderConfig{
		{Lambda: 0.933, Beam: 16, TopN: 20, TailCap: 1}, // 旧配置复现
		{Lambda: 0.933, Beam: 16, TopN: 16, TailCap: 1}, // 旧实际池大小
		{Lambda: 0.933, Beam: 16, TopN: 20, TailCap: 4}, // 只放同尾
		{Lambda: 0.933, Beam: 32, TopN: 20, TailCap: 4},
		{Lambda: 0.933, Beam: 32, TopN: 50, TailCap: 4},
		{Lambda: 0.933, Beam: 64, TopN: 50, TailCap: 4},
		{Lambda: 0.933, Beam: 64, TopN: 50, TailCap: 8},
		{Lambda: 0.933, Beam: 64, TopN: 100, TailCap: 8},
		{Lambda: 0.933, Beam: 128, TopN: 100, TailCap: 8},
		{Lambda: 0.933, Beam: 64, TopN: 50, TailCap: 4, PoolTailCap: 4},
		{Lambda: 0.933, Beam: 64, TopN: 50, TailCap: 4, PoolTailCap: 4, PoolHeadCap: 10},
		{Lambda: 0.933, Beam: 64, TopN: 50, TailCap: 4, PoolTailCap: 8, PoolHeadCap: 25},
		{Lambda: 0.933, Beam: 32, TopN: 50, TailCap: 4, PoolTailCap: 4, PoolHeadCap: 10},
		{Lambda: 0.933, Beam: 32, TopN: 20, TailCap: 4, PoolTailCap: 4, PoolHeadCap: 10},
	}
	for _, cfg := range cfgs {
		evalCfg(lx, scorer, model, exact, fuzzy, cfg)
	}
}

func lastRune(s string) rune {
	r, _ := utf8.DecodeLastRuneInString(s)
	return r
}
