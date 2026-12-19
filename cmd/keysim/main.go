// keysim 逐键模拟（第六版）：把评测句数字串逐键喂 Session，
// 量每键延迟（增量解码/重排分开）、退格延迟、最终首选命中，
// 并与整句版（Decode+Rerank）对拍；另扫 MaxGap/MaxScored 策略
// 对最终命中的影响（分数走模型缓存，扫描不重复打分）。
package main

import (
	"bufio"
	"flag"
	"fmt"
	"os"
	"sort"
	"strings"
	"time"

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

func percentile(xs []time.Duration, q float64) time.Duration {
	if len(xs) == 0 {
		return 0
	}
	s := append([]time.Duration(nil), xs...)
	sort.Slice(s, func(i, j int) bool { return s[i] < s[j] })
	i := int(q * float64(len(s)-1))
	return s[i]
}

func mean(xs []time.Duration) time.Duration {
	if len(xs) == 0 {
		return 0
	}
	var sum time.Duration
	for _, x := range xs {
		sum += x
	}
	return sum / time.Duration(len(xs))
}

func main() {
	dataDir := flag.String("data", "data", "词库目录")
	sentPath := flag.String("sentences", "eval/sentences.txt", "评测句文件")
	limit := flag.Int("limit", 0, "只跑前 N 句（0=全部）")
	maxGap := flag.Float64("maxgap", 2.5, "Auto 重排 MaxGap")
	maxScored := flag.Int("maxscored", 8, "Auto 重排 MaxScored（0=不限）")
	minDigits := flag.Int("mindigits", 4, "LevelAuto 起重排键位数")
	sweep := flag.Bool("sweep", false, "扫 MaxGap/MaxScored 对最终命中的影响")
	baseline := flag.Int("baseline", 16, "整串重算基线跑前 N 句（0=不跑）")
	fastOnly := flag.Bool("fastonly", false, "逐键只取Fast候选（扫策略时省时）")
	flag.Parse()

	lx, err := t9.OpenLexiconAuto(*dataDir, false)
	if err != nil {
		fmt.Fprintln(os.Stderr, "加载词库失败:", err)
		os.Exit(1)
	}
	dec := t9.NewDecoder(lx, t9.NewFreqBigramScorer(lx, t9.DefaultScorerParams()),
		t9.DefaultDecoderConfig())
	model, err := t9.LoadNeuralModel(*dataDir + "/sentence-model.safetensors")
	if err != nil {
		fmt.Fprintln(os.Stderr, "加载神经模型失败:", err)
		os.Exit(1)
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
	if *limit > 0 && *limit < len(sentences) {
		sentences = sentences[:*limit]
	}

	cfg := t9.DefaultSessionConfig()
	cfg.AutoMaxGap = *maxGap
	cfg.AutoMaxScored = *maxScored
	cfg.MinRerankDigits = *minDigits
	fmt.Printf("策略: weight=%.1f maxgap=%g maxscored=%d mindigits=%d\n",
		cfg.Weight, cfg.AutoMaxGap, cfg.AutoMaxScored, cfg.MinRerankDigits)

	for _, fuzzy := range []bool{false, true} {
		name := "精确"
		if fuzzy {
			name = "模糊"
		}
		var items []item
		for _, s := range sentences {
			syl, ok := t9.SentenceToSyllables(lx, s)
			if !ok {
				continue
			}
			if fuzzy {
				syl = fuzzyTyped(syl)
			}
			items = append(items, item{s, t9.SyllablesToT9(syl)})
		}

		var pushLat, fastLat, autoLat, backLat, totalLat []time.Duration
		autoHit, fullHit, wholeHit, poolRecall := 0, 0, 0, 0
		var finalPools [][]t9.Candidate
		var totStats t9.SessionStats
		maxMem := 0
		for _, it := range items {
			sess := t9.NewSession(dec, model, cfg)
			var auto []t9.Candidate
			for i := 0; i < len(it.digits); i++ {
				t0 := time.Now()
				sess.PushKey(it.digits[i])
				pushDur := time.Since(t0)
				pushLat = append(pushLat, pushDur)
				t0 = time.Now()
				_ = sess.CandidatesLevel(t9.LevelFast)
				fastLat = append(fastLat, time.Since(t0))
				if !*fastOnly {
					t0 = time.Now()
					auto = sess.Candidates()
					autoDur := time.Since(t0)
					autoLat = append(autoLat, autoDur)
					totalLat = append(totalLat, pushDur+autoDur)
				}
			}
			full := sess.CandidatesLevel(t9.LevelFull)
			if *fastOnly {
				auto = full
			}
			if len(auto) > 0 && auto[0].Text == it.sentence {
				autoHit++
			}
			if len(full) > 0 && full[0].Text == it.sentence {
				fullHit++
			}
			pool := sess.CandidatesLevel(t9.LevelFast)
			finalPools = append(finalPools, pool)
			for _, c := range pool {
				if c.Text == it.sentence {
					poolRecall++
					break
				}
			}
			if m := sess.MemoryBytes(); m > maxMem {
				maxMem = m
			}
			st := sess.Stats()
			totStats.Reranks += st.Reranks
			totStats.ScoredTexts += st.ScoredTexts
			totStats.CacheHits += st.CacheHits
			totStats.Expansions += st.Expansions
			// 退格延迟：退到底再重打（顺带验回退正确性由单测覆盖）
			for len(sess.Digits()) > 0 {
				t0 := time.Now()
				sess.Backspace()
				_ = sess.CandidatesLevel(t9.LevelFast)
				backLat = append(backLat, time.Since(t0))
			}
			// 整句版对拍
			whole := t9.Rerank(model, dec.Decode(it.digits),
				t9.RerankConfig{Weight: 1.0, MaxGap: 6})
			if len(whole) > 0 && whole[0].Text == it.sentence {
				wholeHit++
			}
		}
		n := len(items)
		keys := len(pushLat)
		fmt.Printf("\n== %s（%d 句，%d 键，平均 %.1f 键/句）==\n", name, n, keys, float64(keys)/float64(n))
		fmt.Printf("最终首选: Auto %d/%d=%.1f%%  Full %d/%d=%.1f%%  整句版 %d/%d=%.1f%%  池召回 %d/%d\n",
			autoHit, n, 100*float64(autoHit)/float64(n),
			fullHit, n, 100*float64(fullHit)/float64(n),
			wholeHit, n, 100*float64(wholeHit)/float64(n), poolRecall, n)
		fmt.Printf("每键延迟: PushKey 中位 %v p95 %v | Fast候选 中位 %v p95 %v | Auto候选 中位 %v p95 %v 均值 %v\n",
			percentile(pushLat, .5).Round(time.Microsecond), percentile(pushLat, .95).Round(time.Microsecond),
			percentile(fastLat, .5).Round(time.Microsecond), percentile(fastLat, .95).Round(time.Microsecond),
			percentile(autoLat, .5).Round(time.Microsecond), percentile(autoLat, .95).Round(time.Microsecond),
			mean(autoLat).Round(time.Microsecond))
		if len(totalLat) > 0 {
			fmt.Printf("每键总边际(Push+Auto): 中位 %v p95 %v 均值 %v\n",
				percentile(totalLat, .5).Round(time.Microsecond),
				percentile(totalLat, .95).Round(time.Microsecond), mean(totalLat).Round(time.Microsecond))
		}
		fmt.Printf("退格+Fast候选: 中位 %v p95 %v\n",
			percentile(backLat, .5).Round(time.Microsecond), percentile(backLat, .95).Round(time.Microsecond))
		fmt.Printf("重排 %d 次，打分文本 %d，缓存命中 %d，增量展开假设 %d，会话内存峰值估算 %.0fKB\n",
			totStats.Reranks, totStats.ScoredTexts, totStats.CacheHits,
			totStats.Expansions, float64(maxMem)/1024)

		if *baseline > 0 {
			// 基线：每键整串重解码+整池重排（无增量、无会话缓存）
			var baseLat []time.Duration
			m := *baseline
			if m > n {
				m = n
			}
			for _, it := range items[:m] {
				for i := 1; i <= len(it.digits); i++ {
					model.ClearScoreCache()
					t0 := time.Now()
					pool := dec.Decode(it.digits[:i])
					_ = t9.Rerank(model, pool, t9.RerankConfig{Weight: 1.0, MaxGap: 6})
					baseLat = append(baseLat, time.Since(t0))
				}
			}
			fmt.Printf("整串重算基线（前 %d 句每键）: 中位 %v p95 %v 均值 %v\n",
				m, percentile(baseLat, .5).Round(time.Microsecond),
				percentile(baseLat, .95).Round(time.Microsecond), mean(baseLat).Round(time.Microsecond))
		}

		if *sweep {
			fmt.Println("策略扫描（最终首选命中 / 平均打分个数上限口径）:")
			for _, gap := range []float64{0, 2, 2.5, 3, 4.5, 6} {
				for _, ms := range []int{0, 4, 6, 8, 12, 16, 24} {
					hit := 0
					scored := 0
					for i, pool := range finalPools {
						if len(pool) > 1 && !(len(pool[0].Words) == 1 && pool[0].ChanScore == 0) {
							leaderLen := len([]rune(pool[0].Text))
							cnt := 0
							for _, c := range pool {
								if gap > 0 && pool[0].Total-c.Total > gap {
									continue
								}
								if len([]rune(c.Text)) == leaderLen {
									cnt++
								}
							}
							if ms > 0 && cnt > ms {
								cnt = ms
							}
							if cnt > 1 {
								scored += cnt
							}
						}
						out := t9.Rerank(model, pool, t9.RerankConfig{
							Weight: 1.0, MaxGap: gap, MaxScored: ms})
						if len(out) > 0 && out[0].Text == items[i].sentence {
							hit++
						}
					}
					fmt.Printf("  maxgap=%-4g maxscored=%-3d 首选 %d/%d 平均打分 %.1f\n", gap, ms, hit, n, float64(scored)/float64(n))
				}
			}
		}
	}
}
