package t9

import (
	"math"
	"os"
	"testing"
)

func loadTestModel(t *testing.T) *NeuralModel {
	t.Helper()
	path := "../../data/sentence-model.safetensors"
	if _, err := os.Stat(path); err != nil {
		t.Skip("模型文件不在，跳过神经模型测试")
	}
	m, err := LoadNeuralModel(path)
	if err != nil {
		t.Fatalf("加载模型: %v", err)
	}
	return m
}

// 分数快照：固定输入的每字平均 logP。数值来自本实现首次跑通时记录，
// 用来钉住前向计算（GELU 精确形式、首字由前缀末位预测、int8 反量化）。
// 跨架构浮点求和顺序相同（单线程标量），容差放宽到 1e-3。
func TestNeuralScoreSnapshot(t *testing.T) {
	m := loadTestModel(t)
	cases := []struct {
		text string
		want float64
	}{
		{"经常", -4.152694},
		{"金灿", -7.637517},
		{"今天晚上我们一起吃饭", -2.348379},
		{"今天早上我们一起吃饭", -2.502550},
		{"手机信号不太好", -3.896204},
	}
	for _, c := range cases {
		got := m.Score("", c.text)
		if math.Abs(got-c.want) > 1e-3 {
			t.Errorf("Score(%q)=%.6f, want %.6f", c.text, got, c.want)
		}
	}
	// 语义 sanity：常用词应明显高于生僻组合
	if m.Score("", "经常") <= m.Score("", "金灿") {
		t.Errorf("经常 应高于 金灿")
	}
	// 首字必须被打分：只差首字的两个候选分数应不同
	if m.Score("", "经常") == m.Score("", "金常") {
		t.Errorf("首字不同分数却相同，首字可能漏打分")
	}
	// 上文应影响分数
	if m.Score("我们", "经常") == m.Score("", "经常") {
		t.Errorf("上文没有影响分数")
	}
}

func TestGeluExact(t *testing.T) {
	// gelu(1) 精确值 0.841344746...，tanh 近似是 0.84119199，可区分
	if got := geluExact(1); math.Abs(float64(got)-0.84134475) > 1e-6 {
		t.Errorf("geluExact(1)=%v, want 0.84134475", got)
	}
	if got := geluExact(0); got != 0 {
		t.Errorf("geluExact(0)=%v, want 0", got)
	}
}

// 门控 1：首选是整串精确词库命中（单词、零通道扣分）时不推翻。
func TestRerankGateTrustedHit(t *testing.T) {
	m := loadTestModel(t)
	pool := []Candidate{
		{Text: "金灿", Words: []string{"金灿"}, ChanScore: 0, Total: 0},
		{Text: "经常", Words: []string{"经常"}, ChanScore: -2, Total: -1},
	}
	out := Rerank(m, pool, RerankConfig{Weight: 100})
	if out[0].Text != "金灿" {
		t.Errorf("精确词库命中被推翻: %v", out[0].Text)
	}
}

// 门控 2：只比同字数候选，不同字数的位置不动。
func TestRerankGateSameLength(t *testing.T) {
	m := loadTestModel(t)
	pool := []Candidate{
		{Text: "金灿灿", Words: []string{"金灿", "灿"}, ChanScore: -1, Total: 0},
		{Text: "经常", Words: []string{"经常"}, ChanScore: -1, Total: -0.1},
		{Text: "进场", Words: []string{"进场"}, ChanScore: -1, Total: -0.2},
	}
	out := Rerank(m, pool, RerankConfig{Weight: 5})
	if out[0].Text != "金灿灿" {
		t.Errorf("不同字数候选位置被动了: %v", out[0].Text)
	}
	if out[1].Text != "经常" {
		t.Errorf("同字数组内 经常 应排到 进场 前: %v", out[1].Text)
	}
}

// weight=0 时与第一版一致。
func TestRerankWeightZero(t *testing.T) {
	m := loadTestModel(t)
	pool := []Candidate{
		{Text: "进场", Words: []string{"进场"}, Total: 1},
		{Text: "经常", Words: []string{"经常"}, Total: 0},
	}
	out := Rerank(m, pool, RerankConfig{Weight: 0})
	if out[0].Text != "进场" || out[1].Text != "经常" {
		t.Errorf("weight=0 应保持原序: %v %v", out[0].Text, out[1].Text)
	}
}

func BenchmarkNeuralScore(b *testing.B) {
	path := "../../data/sentence-model.safetensors"
	if _, err := os.Stat(path); err != nil {
		b.Skip("模型文件不在")
	}
	m, err := LoadNeuralModel(path)
	if err != nil {
		b.Fatal(err)
	}
	b.ResetTimer()
	for i := 0; i < b.N; i++ {
		_ = m.scoreFast("", "今天晚上我们一起吃饭")
	}
}
