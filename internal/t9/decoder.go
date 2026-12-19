package t9

import (
	"sort"
	"strings"
	"unicode/utf8"
)

// DecoderConfig 解码器配置。
type DecoderConfig struct {
	Lambda float64 // P(text)^λ 的 λ，Naimer 用 0.933
	Beam   int     // 束宽（每个数字位置保留的假设数）
	TopN   int     // 输出几个整句候选（重排候选池大小）

	// TailCap 每个位置同尾词最多保留几条假设，<=0 按 1（旧行为）。
	// 旧行为同尾词只留最好一条：对找最高分是支配剪枝没错，
	// 但对候选池召回是灾难——「手机银行不太好」会把同尾的
	// 「手机信号不太好」在句末直接顶掉，神经重排根本见不到它。
	// 第四版诊断：24 句未进池里 17 句金标准分高于池尾分，
	// 就是这么死的。留几条同尾变体给重排挑。
	TailCap int
	// PoolTailCap / PoolHeadCap 最终候选池里同尾词 / 同首词上限，
	// <=0 不限。池子按总分取时近重复假设（只差一个词）会占满名额，
	// 限额逼池子多样化；限额后凑不满 TopN 时第二遍放宽补齐。
	PoolTailCap int
	PoolHeadCap int
}

func DefaultDecoderConfig() DecoderConfig {
	// 第四版默认：beam16/pool32/tailcap4（扫描见 eval/results.md）。
	// 旧配置复现：Beam16 TopN20 TailCap1 PoolTailCap1。
	return DecoderConfig{Lambda: 0.933, Beam: 16, TopN: 32, TailCap: 4}
}

// Candidate 一个整句候选及分数拆解。
type Candidate struct {
	Text        string
	Words       []string
	Digits      int     // 本候选覆盖的数字键位数（选词上屏时消费这么多键）
	WordDigits  []int   // 每词覆盖的键位数，与 Words 一一对应
	LMScore     float64 // Σ log P(word|prev)
	ChanScore   float64 // Σ log P(keys|word) = -Σ通道扣分
	Total       float64 // λ*LMScore + ChanScore
	NeuralScore float64 // 神经模型每字平均 logP（重排后回填）
	HasNeural   bool
	FusedScore  float64 // Total + weight*NeuralScore*字数（重排后回填）
}

// hypothesis 束搜索假设：父指针链，不拷贝词表切片
// （旧版每展开一条就 copy 一份 []string，解码时间大半花在这）。
type hypothesis struct {
	parent    *hypothesis
	word      string // 尾词（句首空假设为 ""）
	keyLen    int    // 尾词覆盖的数字键位数
	head      string // 首词（池多样性限额用）
	lastRune  rune   // 尾词末字（打分器字搭配项用）
	lmScore   float64
	chanScore float64
	total     float64
}

// words 沿父链还原词序（只在选池时对入选者调用）。
func (h *hypothesis) words() []string {
	words, _ := h.wordsAndLens()
	return words
}

// wordsAndLens 还原词序与每词覆盖的键位数。
func (h *hypothesis) wordsAndLens() ([]string, []int) {
	var rev []string
	var revLen []int
	for x := h; x != nil && x.word != ""; x = x.parent {
		rev = append(rev, x.word)
		revLen = append(revLen, x.keyLen)
	}
	out := make([]string, len(rev))
	lens := make([]int, len(rev))
	for i := range rev {
		out[len(rev)-1-i] = rev[i]
		lens[len(rev)-1-i] = revLen[i]
	}
	return out, lens
}

// Decoder 整句束搜索解码器：
//
//	argmax_text  λ·log P(text) + log P(keys|text)
//
// 前面的词能被后面的输入改掉——因为保留的是整句假设，不是逐词定稿。
type Decoder struct {
	lx     *Lexicon
	scorer Scorer
	cfg    DecoderConfig
}

func NewDecoder(lx *Lexicon, scorer Scorer, cfg DecoderConfig) *Decoder {
	if cfg.Beam <= 0 {
		cfg.Beam = 16
	}
	if cfg.TopN <= 0 {
		cfg.TopN = 5
	}
	if cfg.TailCap <= 0 {
		cfg.TailCap = 1
	}
	return &Decoder{lx: lx, scorer: scorer, cfg: cfg}
}

// Decode 输入 T9 数字串（空格会被忽略），输出 top-N 整句候选。
// 无路可走（某段数字任何词都对不上）时返回空。
func (d *Decoder) Decode(digits string) []Candidate {
	digits = strings.ReplaceAll(digits, " ", "")
	n := len(digits)
	if n == 0 {
		return nil
	}
	// beams[pos] = 到达 pos 的假设集合
	beams := make([][]*hypothesis, n+1)
	beams[0] = []*hypothesis{{}}
	for pos := 0; pos < n; pos++ {
		if len(beams[pos]) == 0 {
			continue
		}
		// 到达 pos 的假设到此已全部到齐（贡献都来自 <pos），展开前剪一次。
		// 旧版每步把未来位置反复排序剪枝，束宽一大解码延迟爆炸；
		// 剪一次与反复剪的最终保留集相同（都是全集 top-beam+同尾限额）。
		// 句末位置不剪，全部留给 selectPool 选池（见下）。
		if pos > 0 {
			beams[pos] = prune(beams[pos], d.cfg.Beam, d.cfg.TailCap)
		}
		maxLen := d.lx.MaxKeyLen
		if pos+maxLen > n {
			maxLen = n - pos
		}
		var buf []Posting
		for length := 1; length <= maxLen; length++ {
			next := pos + length
			beams[next], buf = d.appendExpansions(beams[next], digits, pos, length, beams[pos], buf)
		}
	}
	// 句末假设不按束宽剪：旧版句末也剪，池子实际只有 beam 条
	// 且每种尾词只剩一条，召回被卡死。句末总量有界
	// （各位置束宽×每键 posting 上限），selectPool 统一选池。
	return d.selectPool(beams[n])
}

// appendExpansions 把 src 假设在 pos 处按 length 位键展开一词，
// 新假设追加到 dst。整句解码与逐键增量共用，保证两者展开顺序一致
// （同一落点按 pos 升序、假设序、posting 序追加），增量结果与
// 整串重算逐位相同。buf 是 posting 复用缓冲，返回更新后的 buf。
func (d *Decoder) appendExpansions(dst []*hypothesis, digits string, pos, length int, src []*hypothesis, buf []Posting) ([]*hypothesis, []Posting) {
	if len(src) == 0 || pos+length > len(digits) {
		return dst, buf
	}
	postings := d.lx.LookupPostingsInto(digits[pos:pos+length], buf[:0])
	buf = postings
	for _, h := range src {
		for _, p := range postings {
			word := d.lx.entryWord(p.EntryID)
			lm := h.lmScore + d.scorer.Score(h.lastRune, p.EntryID)
			chanScore := h.chanScore - p.Penalty
			head := h.head
			if head == "" {
				head = word
			}
			dst = append(dst, &hypothesis{
				parent:    h,
				word:      word,
				keyLen:    length,
				head:      head,
				lastRune:  lastRuneOf(word),
				lmScore:   lm,
				chanScore: chanScore,
				total:     d.cfg.Lambda*lm + chanScore,
			})
		}
	}
	return dst, buf
}

// selectPool 从句末全部假设里选 TopN 候选池：按总分降序、整句文本去重，
// 同尾词/同首词限额保多样性；限额后凑不满时第二遍放宽补齐。
func (d *Decoder) selectPool(hsIn []*hypothesis) []Candidate {
	if len(hsIn) == 0 {
		return nil
	}
	// 拷贝再排序：逐键会话的末位束还要留给下一键剪枝/展开，
	// 原地排序会改变剪枝的输入序（同分时结果可能漂移）。
	hs := make([]*hypothesis, len(hsIn))
	copy(hs, hsIn)
	sort.Slice(hs, func(i, j int) bool { return hs[i].total > hs[j].total })
	var out []Candidate
	seenText := map[string]bool{}
	tailCount := map[string]int{}
	headCount := map[string]int{}
	// 第一遍带限额，第二遍放宽补齐
	for pass := 0; pass < 2 && len(out) < d.cfg.TopN; pass++ {
		for _, h := range hs {
			if len(out) >= d.cfg.TopN {
				break
			}
			words, lens := h.wordsAndLens()
			text := strings.Join(words, "")
			if seenText[text] {
				continue
			}
			if pass == 0 {
				tail, head := h.word, h.head
				if d.cfg.PoolTailCap > 0 && tailCount[tail] >= d.cfg.PoolTailCap {
					continue
				}
				if d.cfg.PoolHeadCap > 0 && headCount[head] >= d.cfg.PoolHeadCap {
					continue
				}
				tailCount[tail]++
				headCount[head]++
			}
			seenText[text] = true
			digitsCovered := 0
			for _, l := range lens {
				digitsCovered += l
			}
			out = append(out, Candidate{
				Text:       text,
				Words:      words,
				Digits:     digitsCovered,
				WordDigits: lens,
				LMScore:    h.lmScore,
				ChanScore:  h.chanScore,
				Total:      h.total,
			})
		}
	}
	// 第二遍补齐的可能分数低于第一遍入选者，整体按总分重排
	sort.SliceStable(out, func(i, j int) bool { return out[i].Total > out[j].Total })
	return out
}

// prune 按总分排序、同尾词限额 tailCap 条、截断到束宽。
func prune(hs []*hypothesis, beam, tailCap int) []*hypothesis {
	if len(hs) == 0 {
		return hs
	}
	sort.Slice(hs, func(i, j int) bool { return hs[i].total > hs[j].total })
	out := hs[:0]
	tailCount := map[string]int{}
	for _, h := range hs {
		if tailCount[h.word] >= tailCap {
			continue
		}
		tailCount[h.word]++
		out = append(out, h)
		if len(out) >= beam {
			break
		}
	}
	return out
}

// GreedyDecode 基线：从左到右贪心，每步选「每数字平均分」最高的词
// （不按平均分的话单字永远赢，基线就成了稻草人），
// 不看上下文、不回头。用来量整句束搜索到底值多少。
func (d *Decoder) GreedyDecode(digits string) []Candidate {
	digits = strings.ReplaceAll(digits, " ", "")
	n := len(digits)
	pos := 0
	var words []string
	var wordDigits []int
	var lm, chanScore float64
	var buf []Posting
	for pos < n {
		maxLen := d.lx.MaxKeyLen
		if pos+maxLen > n {
			maxLen = n - pos
		}
		bestScore := -1e18
		var best *Posting
		bestLen := 0
		for length := 1; length <= maxLen; length++ {
			postings := d.lx.LookupPostingsInto(digits[pos:pos+length], buf[:0])
			buf = postings
			for i := range postings {
				p := &postings[i]
				s := (d.scorer.Unigram(p.EntryID) - p.Penalty) / float64(length)
				if s > bestScore {
					bestScore = s
					cp := *p
					best = &cp
					bestLen = length
				}
			}
		}
		if best == nil {
			return nil
		}
		words = append(words, d.lx.entryWord(best.EntryID))
		wordDigits = append(wordDigits, bestLen)
		lm += d.scorer.Unigram(best.EntryID)
		chanScore -= best.Penalty
		pos += bestLen
	}
	return []Candidate{{
		Text:       strings.Join(words, ""),
		Words:      words,
		Digits:     n,
		WordDigits: wordDigits,
		LMScore:    lm,
		ChanScore:  chanScore,
		Total:      d.cfg.Lambda*lm + chanScore,
	}}
}

// lastRuneOf 词的末字（空词为 0）。
func lastRuneOf(word string) rune {
	r, _ := utf8.DecodeLastRuneInString(word)
	return r
}
