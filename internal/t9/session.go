package t9

import (
	"context"
	"unicode/utf8"
)

// 逐键增量会话（第六版）：真键盘的解码入口，纯 Go、无 UI 依赖。
//
// 增量束搜索与整句 Decoder.Decode 逐位等价，不是近似：
//   - beams[pos] 的全部贡献来自 <pos 的位置，数字串变长时旧位置的束
//     不受影响；新按一键只需补算「落到新末位」的展开
//     （pos 在 [末位-MaxKeyLen, 末位-1]，至多 MaxKeyLen 个位置），
//     展开顺序与整串解码一致（pos 升序），剪枝输入序不变。
//   - 退格不存快照：末位束被剪过就按同样顺序重算一遍
//     （成本与按键同量级），内存零额外快照。
//   - 中间状态候选 = 覆盖已输入全部键位的整句假设池（与整句版同一
//     selectPool），不给未覆盖完的补全：九宫格整句输入下已打的键位
//     就是要表达的拼音全长，补全猜测留给 UI 层联想，不进解码口径。
//     门控规则（同字数才比、整串精确命中不推翻）与整句版共用
//     rerankScored，不冲突。
//
// 神经重排逐键成本控制（分级，防抖归 UI 层）：
//   - LevelFast：只原分数，逐键立刻给（解码增量本身微秒~毫秒级）。
//   - LevelAuto：Candidates() 默认。键位太少（<MinRerankDigits）不重排
//     ——短串候选池小、原分数够用；之后每键重排，但只给同字数、
//     总分距首选 ≤AutoMaxGap、至多 AutoMaxScored 个候选打分，且分数按
//     (上文,候选文本) 在会话内缓存，退格重打/候选未变不重算。
//   - LevelFull：无视 MinRerankDigits 与 MaxScored 全池门控重排
//     （只受 MaxGap 约束），UI 在停顿、按空格上屏前调用；
//     与整句版 Rerank(MaxGap 同值) 同口径、结果一致。
//   - CandidatesContext：ctx 已取消时降级为 LevelFast 返回，
//     UI 快速连打时可丢弃过期重排（打分中途不中断，一次批打分
//     本身有界）。
//
// 上文（已上屏文本）常驻 NeuralSession KV，选词上屏逐字推进；
// 占位 LM 的字搭配项也用上文末字播种，剩余数字串继续解码时
// 第一个词能吃到上文搭配分。

// CandidateLevel 候选计算等级（分级接口，见文件头）。
type CandidateLevel int

const (
	LevelFast CandidateLevel = iota // 只原分数，不打神经分
	LevelAuto                       // 按 SessionConfig 策略自动决定
	LevelFull                       // 全池门控重排
)

// SessionConfig 逐键会话配置。零值字段按 DefaultSessionConfig 补齐
// （Weight 除外：0 表示关神经重排）。
type SessionConfig struct {
	Weight          float64 // 神经融合权重（每字），0=关
	MaxGap          float64 // LevelFull 只给总分距首选 ≤MaxGap 的同字数候选打分，<=0 不限
	AutoMaxGap      float64 // LevelAuto 的 MaxGap（更紧，省逐键延迟），<=0 不限
	AutoMaxScored   int     // LevelAuto 同字数组至多打分个数，<=0 不限
	MinRerankDigits int     // LevelAuto 下键位数少于此不重排
	Context         string  // 初始已上屏上文
}

// DefaultSessionConfig 默认策略（数字由 cmd/keysim 逐键模拟实测选定，
// 见 eval/results.md 第六版）。
func DefaultSessionConfig() SessionConfig {
	return SessionConfig{
		Weight:          1.0,
		MaxGap:          6,
		AutoMaxGap:      2.5,
		AutoMaxScored:   8,
		MinRerankDigits: 4,
	}
}

// SessionStats 会话累计计数（延迟模拟与调策略用）。
type SessionStats struct {
	Pushes      int // 按键数
	Backspaces  int // 退格数
	Commits     int // 上屏次数
	Reranks     int // 实际执行神经重排次数
	ScoredTexts int // 实际打分的候选文本数（缓存命中不计）
	CacheHits   int // 神经分数缓存命中数
	Expansions  int // 增量展开的假设数（按键+退格重算）
}

// Session 一个输入会话：已上屏上文 + 正在打的数字串 + 增量束状态。
// 非并发安全，键盘事件单线程调用。
type Session struct {
	dec   *Decoder
	model *NeuralModel
	cfg   SessionConfig

	committed string
	digits    []byte
	beams     [][]*hypothesis // beams[pos]，pos=0..len(digits)；末位未剪
	version   int             // digits/committed 变化计数，失效池缓存

	neural     *NeuralSession
	scoreCache map[string]float64 // 上文固定期间 候选文本->每字分
	stats      SessionStats

	poolCache   []Candidate
	poolVersion int
	buf         []Posting
}

// NewSession 建会话。model 为 nil 时神经重排整体关闭。
func NewSession(dec *Decoder, model *NeuralModel, cfg SessionConfig) *Session {
	s := &Session{dec: dec, model: model, cfg: cfg, scoreCache: map[string]float64{}}
	if model != nil && cfg.Weight != 0 {
		s.neural = model.NewSession(cfg.Context)
	}
	s.committed = cfg.Context
	s.resetBeams()
	return s
}

func (s *Session) seedHypothesis() *hypothesis {
	h := &hypothesis{}
	if s.committed != "" {
		h.lastRune = lastRuneOf(s.committed)
	}
	return h
}

func (s *Session) resetBeams() {
	s.beams = [][]*hypothesis{{s.seedHypothesis()}}
	s.version++
}

// Digits 当前正在打的数字串。
func (s *Session) Digits() string { return string(s.digits) }

// Committed 已上屏上文。
func (s *Session) Committed() string { return s.committed }

// Stats 累计计数。
func (s *Session) Stats() SessionStats { return s.stats }

// PushKey 按一个数字键（'2'..'9'）。非法键返回 false 不推进。
func (s *Session) PushKey(d byte) bool {
	if d < '2' || d > '9' {
		return false
	}
	n := len(s.digits)
	// 末位束第一次被展开前剪枝，与整句解码 pos>0 剪一次同口径。
	if n > 0 {
		s.beams[n] = prune(s.beams[n], s.dec.cfg.Beam, s.dec.cfg.TailCap)
	}
	s.digits = append(s.digits, d)
	newEnd := n + 1
	s.beams = append(s.beams, nil)
	s.expandLanding(newEnd)
	s.stats.Pushes++
	s.version++
	return true
}

// expandLanding 补算所有落到 end 的展开（pos 升序，与整串解码一致）。
func (s *Session) expandLanding(end int) {
	digits := string(s.digits)
	lo := end - s.dec.lx.MaxKeyLen
	if lo < 0 {
		lo = 0
	}
	for pos := lo; pos < end; pos++ {
		before := len(s.beams[end])
		s.beams[end], s.buf = s.dec.appendExpansions(
			s.beams[end], digits, pos, end-pos, s.beams[pos], s.buf)
		s.stats.Expansions += len(s.beams[end]) - before
	}
}

// PushString 连续按一串数字键，返回成功键数（非法字符跳过）。
func (s *Session) PushString(digits string) int {
	n := 0
	for i := 0; i < len(digits); i++ {
		if s.PushKey(digits[i]) {
			n++
		}
	}
	return n
}

// Backspace 退一键。数字串已空返回 false（删已上屏文字归宿主，
// 之后用 SetContext 同步上文）。
func (s *Session) Backspace() bool {
	n := len(s.digits)
	if n == 0 {
		return false
	}
	s.digits = s.digits[:n-1]
	s.beams = s.beams[:n] // 0..n-1
	if n-1 > 0 {
		// beams[n-1] 已被剪过，按原顺序重算未剪版本，
		// 这样再按别的键与整串解码逐位一致。
		s.beams[n-1] = nil
		s.expandLanding(n - 1)
	}
	s.stats.Backspaces++
	s.version++
	return true
}

// ResetComposing 清空正在打的数字串，保留上文。
func (s *Session) ResetComposing() {
	s.digits = s.digits[:0]
	s.resetBeams()
}

// Reset 全部清空：数字串、上文、神经 KV、分数缓存。
func (s *Session) Reset() {
	s.committed = ""
	s.digits = s.digits[:0]
	if s.neural != nil {
		s.neural.Reset("")
	}
	s.scoreCache = map[string]float64{}
	s.resetBeams()
}

// SetContext 同步已上屏上文（宿主删字/切应用后调用）：
// 神经 KV 重喂、分数缓存清空，正在打的数字串按新上文末字重建束。
func (s *Session) SetContext(text string) {
	s.committed = text
	if s.neural != nil {
		s.neural.Reset(text)
	}
	s.scoreCache = map[string]float64{}
	s.rebuild()
}

// rebuild 按当前 digits 从零增量重建束（上屏剩余串/换上文时用，
// 键位数有限，成本与逐键打一遍相同）。
func (s *Session) rebuild() {
	digits := string(s.digits)
	s.digits = s.digits[:0]
	s.resetBeams()
	s.PushString(digits)
}

// Commit 选整句候选上屏：消费 c.Digits 个键位（候选池里的候选
// 覆盖全部键位，消费完剩余为空；若候选只覆盖前缀，剩余数字串
// 保留继续解码）。上文推进神经 KV。
func (s *Session) Commit(c Candidate) bool {
	consume := c.Digits
	if consume <= 0 {
		consume = len(s.digits)
	}
	return s.CommitText(c.Text, consume)
}

// CommitFirstWord 只上屏候选的第一个词，剩余键位继续解码
// （逐词选词的键盘交互）。
func (s *Session) CommitFirstWord(c Candidate) bool {
	if len(c.Words) == 0 || len(c.WordDigits) == 0 {
		return false
	}
	return s.CommitText(c.Words[0], c.WordDigits[0])
}

// CommitText 上屏 text 并消费前 consume 个键位。
func (s *Session) CommitText(text string, consume int) bool {
	if text == "" || consume < 0 || consume > len(s.digits) {
		return false
	}
	rest := string(s.digits[consume:])
	s.committed += text
	if s.neural != nil {
		for _, r := range text {
			if s.neural.Step(r) == nil {
				// KV 满：按尾部上文重喂（位置嵌入绝对，不能滑动）
				s.neural.Reset(s.committed)
				break
			}
		}
	}
	// 上文变了，旧分数缓存作废
	s.scoreCache = map[string]float64{}
	s.digits = append(s.digits[:0], rest...)
	s.stats.Commits++
	s.rebuild()
	return true
}

// Candidates 当前候选（LevelAuto 策略）。
func (s *Session) Candidates() []Candidate {
	return s.CandidatesLevel(LevelAuto)
}

// CandidatesLevel 按等级取候选：覆盖全部已输入键位的整句假设池，
// 带分数拆解；重排时回填 NeuralScore/FusedScore。
func (s *Session) CandidatesLevel(level CandidateLevel) []Candidate {
	return s.candidates(context.Background(), level)
}

// CandidatesContext 同 CandidatesLevel，ctx 已取消时降级 LevelFast。
func (s *Session) CandidatesContext(ctx context.Context, level CandidateLevel) []Candidate {
	return s.candidates(ctx, level)
}

func (s *Session) candidates(ctx context.Context, level CandidateLevel) []Candidate {
	if len(s.digits) == 0 {
		return nil
	}
	pool := s.pool()
	rerank := false
	switch level {
	case LevelFull:
		rerank = true
	case LevelAuto:
		rerank = len(s.digits) >= s.cfg.MinRerankDigits
	}
	if !rerank || s.model == nil || s.cfg.Weight == 0 || s.neural == nil {
		return pool
	}
	if ctx.Err() != nil {
		return pool
	}
	s.stats.Reranks++
	maxGap, maxScored := s.cfg.AutoMaxGap, s.cfg.AutoMaxScored
	if level == LevelFull {
		maxGap, maxScored = s.cfg.MaxGap, 0 // Full 与整句版同口径
	}
	return rerankScored(pool, RerankConfig{
		Weight:    s.cfg.Weight,
		MaxGap:    maxGap,
		MaxScored: maxScored,
	}, s.scoreTexts)
}

// pool 当前键位的候选池（原分数序），按 version 缓存。
func (s *Session) pool() []Candidate {
	if s.poolVersion == s.version && s.poolCache != nil {
		return s.poolCache
	}
	s.poolCache = s.dec.selectPool(s.beams[len(s.digits)])
	s.poolVersion = s.version
	return s.poolCache
}

// scoreTexts 神经打分：会话缓存命中直接取，未命中的用 KV 会话
// 前缀树批打分（上文不重算），结果入缓存。
func (s *Session) scoreTexts(texts []string) []float64 {
	out := make([]float64, len(texts))
	var miss []int
	var missTexts []string
	for i, t := range texts {
		if v, ok := s.scoreCache[t]; ok {
			out[i] = v
			s.stats.CacheHits++
			continue
		}
		miss = append(miss, i)
		missTexts = append(missTexts, t)
	}
	if len(miss) == 0 {
		return out
	}
	scores := s.model.ScoreBatchWithSession(s.neural, missTexts, 1, nil)
	s.stats.ScoredTexts += len(missTexts)
	if len(s.scoreCache) > 4096 {
		s.scoreCache = map[string]float64{}
	}
	for k, i := range miss {
		out[i] = scores[k]
		s.scoreCache[missTexts[k]] = scores[k]
	}
	return out
}

// Hypotheses 当前束状态保留的假设总数（内存估算与诊断用）。
func (s *Session) Hypotheses() int {
	n := 0
	for _, b := range s.beams {
		n += len(b)
	}
	return n
}

// MemoryBytes 会话增量内存估算（不含词库与模型常驻）：
// 束假设（每条约 96B 结构体+词字符串头）+ 神经 KV + 分数缓存。
func (s *Session) MemoryBytes() int {
	n := s.Hypotheses() * 96
	for _, b := range s.beams {
		n += cap(b) * 8
	}
	if s.neural != nil {
		n += s.neural.Bytes()
	}
	n += len(s.scoreCache) * 64
	n += len(s.committed) + len(s.digits)
	return n
}

// ContextRunes 已上屏上文字数（诊断用）。
func (s *Session) ContextRunes() int {
	return utf8.RuneCountInString(s.committed)
}
