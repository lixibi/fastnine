package t9

import (
	"math"
	"os"
	"testing"
)

// 快速路径与初版整句重算对拍：差只应来自点积累加顺序（1e-6 量级）。
func TestFastMatchesRef(t *testing.T) {
	m := loadTestModel(t)
	cases := []struct{ ctx, cand string }{
		{"", "经常"},
		{"", "今天晚上我们一起吃饭"},
		{"", "今天早上我们一起吃饭"},
		{"我们", "经常去超市"},
		{"昨天晚上我", "睡得不太好"},
		{"这是一个比较长的上文用来测试截断逻辑是否正确处理", "经常"},
		{"", "手机信号不太好"},
		{"", "金灿"},
	}
	var maxDiff float64
	for _, c := range cases {
		fast := m.scoreFast(c.ctx, c.cand)
		ref := m.scoreRef(c.ctx, c.cand, &neuralScratch{})
		d := math.Abs(fast - ref)
		if d > maxDiff {
			maxDiff = d
		}
		if d > 1e-4 {
			t.Errorf("scoreFast(%q,%q)=%.6f ref=%.6f diff=%.2e", c.ctx, c.cand, fast, ref, d)
		}
	}
	t.Logf("max |fast-ref| = %.3e", maxDiff)
}

// 前缀树批打分与逐条独立打分一致（含重复候选、前缀即候选、不同长度、长上文分组）。
func TestTrieMatchesIndividual(t *testing.T) {
	m := loadTestModel(t)
	pools := []struct {
		ctx   string
		cands []string
	}{
		{"", []string{"今天晚上我们一起吃饭", "今天早上我们一起吃饭", "今天晚上我们一起吃到", "今天晚上我们一起吃饭"}},
		{"", []string{"经常", "经常去", "经常去超市", "进场", "金灿"}},
		{"我们昨天", []string{"经常去超市买东西", "经常去超市买东东", "经常去超市卖东西"}},
		{"这是一个比较长的上文用来测试截断逻辑是否正确处理看看分组对不对", []string{"经常", "经常去超市", "进场看看"}},
		{"", []string{"", "经常"}},
	}
	for _, p := range pools {
		var stats BatchStats
		got := m.scoreBatchStats(p.ctx, p.cands, 1, &stats)
		for i, c := range p.cands {
			want := m.scoreFast(p.ctx, c)
			if math.Abs(got[i]-want) > 1e-4 {
				t.Errorf("ctx=%q cand=%q trie=%.6f individual=%.6f", p.ctx, c, got[i], want)
			}
		}
		t.Logf("ctx=%q cands=%d totalChars=%d trieNodes=%d internal=%d positions=%d heads=%d transient=%dB",
			p.ctx, stats.Candidates, stats.TotalChars, stats.TrieNodes,
			stats.InternalNodes, stats.Positions, stats.Heads, stats.TransientBytes)
	}
	// 共享率 sanity：长候选池实际位置数应远小于总字数
	pool := []string{
		"今天早上我们一起吃饭", "今天早上我们一起吃到", "今天早上我们一起迟到",
		"今天早上我们一起赤道", "今天早上我们一起持刀", "今天早上我们一起此番",
		"今天早上我们一起刺刀", "今天早上我们一起吃刀", "今天早上我们一起吃好",
		"今天早上我们一起次方", "今天早上我们一起此道", "今天早上我们一起痴汉",
		"今天早上我们一起吃但", "今天早上我们一起刺到",
	}
	var stats BatchStats
	m2 := loadTestModel(t) // 新模型避开缓存
	m2.scoreBatchStats("", pool, 1, &stats)
	if stats.Positions >= stats.TotalChars/4 {
		t.Errorf("共享不足: positions=%d totalChars=%d", stats.Positions, stats.TotalChars)
	}
	t.Logf("真实池14候选: totalChars=%d trieNodes=%d positions=%d heads=%d",
		stats.TotalChars, stats.TrieNodes, stats.Positions, stats.Heads)
}

// KV 会话增量与整句打分一致；Clone/Truncate 语义。
func TestSessionIncremental(t *testing.T) {
	m := loadTestModel(t)
	// 逐字喂上文+候选，LogProbNext 累计应等于 scoreFast
	ctx, cand := "我们昨天", "经常去超市"
	sess := m.NewSession(ctx)
	var total float64
	for _, r := range cand {
		total += sess.LogProbNext(r)
		if sess.Step(r) == nil {
			t.Fatal("Step 提前满")
		}
	}
	got := total / float64(len([]rune(cand)))
	want := m.scoreFast(ctx, cand)
	if math.Abs(got-want) > 1e-4 {
		t.Errorf("session incremental=%.6f scoreFast=%.6f", got, want)
	}
	// ScoreBatchWithSession 与逐条一致，且不重算上文（Positions 不含上文）
	sess2 := m.NewSession("我们昨天晚上")
	pool := []string{"经常去超市买东西", "经常去超市卖东西", "经常去超市买东东"}
	var stats BatchStats
	gotPool := m.ScoreBatchWithSession(sess2, pool, 1, &stats)
	for i, c := range pool {
		w := m.scoreFast("我们昨天晚上", c)
		if math.Abs(gotPool[i]-w) > 1e-4 {
			t.Errorf("withSession %q=%.6f want=%.6f", c, gotPool[i], w)
		}
	}
	if stats.Positions > 12 {
		t.Errorf("会话复用不应重算上文: positions=%d", stats.Positions)
	}
	// Clone 独立推进
	a := m.NewSession("今天")
	b := a.Clone()
	a.Step('晚')
	b.Step('早')
	if a.LogProbNext('上') == b.LogProbNext('上') {
		t.Errorf("clone 后推进应互不影响")
	}
	// Truncate 回退后重喂同字，隐状态应复现
	c := m.NewSession("今天")
	h1 := append([]float32(nil), c.Step('晚')...)
	c.Truncate(2)
	h2 := c.Step('晚')
	for i := range h1 {
		if h1[i] != h2[i] {
			t.Fatalf("truncate 重喂隐状态不一致 at %d", i)
		}
	}
	if c.History() != "今天晚" || c.Positions() != 4 {
		t.Errorf("history/positions 不对: %q %d", c.History(), c.Positions())
	}
	t.Logf("session bytes(pos=%d)=%d, per-position KV=%dB",
		c.Positions(), c.Bytes(), m.Layers*2*m.Embd*4)
}

// 并行切块与单线程结果一致（容差内）。
func TestScoreBatchParallelMatches(t *testing.T) {
	m := loadTestModel(t)
	pool := pool20()
	single := m.scoreBatchStats("", pool, 1, nil)
	m2 := loadTestModel(t)
	par := m2.scoreBatchStats("", pool, 4, nil)
	for i := range pool {
		if math.Abs(single[i]-par[i]) > 1e-4 {
			t.Errorf("pool[%d] single=%.6f parallel=%.6f", i, single[i], par[i])
		}
	}
}

// pool20 模拟 20 候选池：同字数、共享长前缀（真实池形态）。
func pool20() []string {
	return []string{
		"今天早上我们一起吃饭", "今天早上我们一起吃到", "今天早上我们一起迟到",
		"今天早上我们一起赤道", "今天早上我们一起持刀", "今天早上我们一起此番",
		"今天早上我们一起刺刀", "今天早上我们一起吃刀", "今天早上我们一起吃好",
		"今天早上我们一起次方", "今天早上我们一起此道", "今天早上我们一起痴汉",
		"今天早上我们一起吃但", "今天早上我们一起刺到", "今天早上我们一起吃面",
		"今天早上我们一起吃鱼", "今天早上我们一起吃肉", "今天早上我们一起吃菜",
		"今天早上我们一起吃瓜", "今天早上我们一起吃糖",
	}
}

func benchModel(b *testing.B) *NeuralModel {
	b.Helper()
	path := "../../data/sentence-model.safetensors"
	if _, err := os.Stat(path); err != nil {
		b.Skip("模型文件不在")
	}
	m, err := LoadNeuralModel(path)
	if err != nil {
		b.Fatal(err)
	}
	return m
}

// 单候选 10 字：快速路径 vs 初版整句重算。
func BenchmarkNeuralScoreFast(b *testing.B) {
	m := benchModel(b)
	b.ResetTimer()
	for i := 0; i < b.N; i++ {
		_ = m.scoreFast("", "今天晚上我们一起吃饭")
	}
}

func BenchmarkNeuralScoreRef(b *testing.B) {
	m := benchModel(b)
	sc := &neuralScratch{}
	b.ResetTimer()
	for i := 0; i < b.N; i++ {
		_ = m.scoreRef("", "今天晚上我们一起吃饭", sc)
	}
}

// 20 候选池单线程（前缀树，不走缓存：每轮新模型太贵，改清缓存）。
func BenchmarkNeuralPool20Trie(b *testing.B) {
	m := benchModel(b)
	pool := pool20()
	b.ResetTimer()
	for i := 0; i < b.N; i++ {
		m.cache = nil
		_ = m.scoreBatchStats("", pool, 1, nil)
	}
}

func BenchmarkNeuralPool20Parallel4(b *testing.B) {
	m := benchModel(b)
	pool := pool20()
	b.ResetTimer()
	for i := 0; i < b.N; i++ {
		m.cache = nil
		_ = m.scoreBatchStats("", pool, 4, nil)
	}
}

// 逐键边际成本：上文已进会话缓存，每键重排 20 候选池。
func BenchmarkNeuralKeystrokeRerank(b *testing.B) {
	m := benchModel(b)
	sess := m.NewSession("我们昨天晚上回家以后")
	pool := pool20()
	b.ResetTimer()
	for i := 0; i < b.N; i++ {
		_ = m.ScoreBatchWithSession(sess, pool, 1, nil)
	}
}

// 逐键单步边际：喂一个字 + 算下一个字的词表头。
func BenchmarkNeuralStepHead(b *testing.B) {
	m := benchModel(b)
	sess := m.NewSession("我们昨天晚上回家以后")
	keep := len([]rune(sess.History()))
	b.ResetTimer()
	for i := 0; i < b.N; i++ {
		sess.Step('经')
		_ = sess.LogProbNext('常')
		sess.Truncate(keep)
	}
}
