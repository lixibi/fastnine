package t9

import "math"

// Scorer 语言模型 P(text) 的打分接口（对数域）。
// 第一版实现是词频 + 字搭配近似 bigram；神经重排在候选池层做，
// 不走这个接口。词条用后端内部 ID 指代（见 Entry.ID）。
type Scorer interface {
	// Score 给定前一个词的末字（句首为 0），返回 log P(word | prev) 的近似。
	// 只传末字：字搭配项只依赖它，缓存命中率更高、免字符串哈希。
	Score(prevLastRune rune, entryID uint32) float64
	// Unigram 无上下文先验分（索引截断、贪心基线用）。
	Unigram(entryID uint32) float64
}

// ScorerParams 词频+搭配打分器的权重。
type ScorerParams struct {
	WordPenalty   float64 // 每多切一个词扣多少（鼓励长词整句）
	PerRuneBonus  float64 // 每字奖励（抵消长词词频天然偏低）
	BigramWeight  float64 // 字搭配（prev 末字 + word 首字）权重
	SinglePenalty float64 // 单字额外扣分（单字表权重尺度校正）
}

func DefaultScorerParams() ScorerParams {
	return ScorerParams{
		WordPenalty:   1.0,
		PerRuneBonus:  0.6,
		BigramWeight:  0.35,
		SinglePenalty: 2.0,
	}
}

// FreqBigramScorer 第一版占位语言模型：
//
//	log P(word|prev) ≈ LogWeight(word) + PerRuneBonus*字数 - WordPenalty
//	                   + BigramWeight * log P(word首字 | prev末字)
//
// 字搭配概率从词库内部相邻字统计近似（词库本身就是搭配集合）。
// 这不是真 bigram 语料统计，README 里明说了，神经模型在重排层补。
type FreqBigramScorer struct {
	lx     *Lexicon
	params ScorerParams
	// 解码热路径缓存：束搜索每句要打几十万次分，Unigram 与字搭配项
	// 都是纯函数，缓存后分数逐位不变。非并发安全（解码单线程）。
	unigramCache map[uint32]float64
	bigramCache  map[[2]rune]float64
	scoreCache   map[scoreKey]float64
}

func NewFreqBigramScorer(lx *Lexicon, params ScorerParams) *FreqBigramScorer {
	return &FreqBigramScorer{lx: lx, params: params,
		unigramCache: map[uint32]float64{}, bigramCache: map[[2]rune]float64{},
		scoreCache: map[scoreKey]float64{}}
}

func (s *FreqBigramScorer) Unigram(entryID uint32) float64 {
	if v, ok := s.unigramCache[entryID]; ok {
		return v
	}
	info := s.lx.entryInfo(entryID)
	score := s.lx.LogWeight(entryID) + s.params.PerRuneBonus*float64(info.runeCount) - s.params.WordPenalty
	if info.single {
		score -= s.params.SinglePenalty
	}
	s.unigramCache[entryID] = score
	return score
}

type scoreKey struct {
	prev rune
	id   uint32
}

func (s *FreqBigramScorer) Score(prev rune, entryID uint32) float64 {
	if v, ok := s.scoreCache[scoreKey{prev, entryID}]; ok {
		return v
	}
	score := s.scoreUncached(prev, entryID)
	s.scoreCache[scoreKey{prev, entryID}] = score
	return score
}

func (s *FreqBigramScorer) scoreUncached(prev rune, entryID uint32) float64 {
	score := s.Unigram(entryID)
	if prev == 0 || s.params.BigramWeight == 0 {
		return score
	}
	wordRunes := []rune(s.lx.entryWord(entryID))
	if len(wordRunes) == 0 {
		return score
	}
	key := [2]rune{prev, wordRunes[0]}
	if v, ok := s.bigramCache[key]; ok {
		return score + v
	}
	count, firstTotal, _ := s.lx.backend.bigram(key[0], key[1])
	var term float64
	if count > 0 && firstTotal > 0 {
		// log P(首字|prev末字)，范围约 [-12, 0]；没搭配记录则不奖不罚（回退）
		term = s.params.BigramWeight * math.Log(count/firstTotal)
	} else {
		term = -s.params.BigramWeight * 6 // 完全没见过的搭配，轻罚
	}
	s.bigramCache[key] = term
	return score + term
}
