package t9

import "testing"

// 第四版治召回：同尾词去重曾把金标准杀在句末。
// 「手机银行不太好」与「手机信号不太好」同尾词「不太好」，
// 旧版句末 prune 同尾只留一条，金标准分数再高也进不了池。
func recallFixture(t *testing.T) *Lexicon {
	t.Helper()
	// 填充词：与「不太好」同音、不同尾词，分数在金标准之上，
	// 保证旧配置下池子被不同尾词占满（否则选池第二遍补齐会把金标准放进来）
	fillers := ""
	for _, c := range "布步部簿埠钚怖哺捕补" {
		fillers += string(c) + "太好\tbu tai hao\t7000\n"
	}
	for _, c := range "号耗浩昊皓镐颢灏嚆嗥" {
		fillers += "不太" + string(c) + "\tbu tai hao\t7000\n"
	}
	words := writeTempDict(t, "words.dict.yaml", "---\n...\n"+
		"手机\tshou ji\t100000\n银行\tyin hang\t1000000\n"+
		"信号\txin hao\t200000\n不太好\tbu tai hao\t80000\n"+fillers)
	singles := writeTempDict(t, "singles.dict.yaml", `---
...
的	de	1000000
`)
	lx, err := LoadLexicon([]string{words}, []string{singles}, DefaultLoadOptions())
	if err != nil {
		t.Fatal(err)
	}
	return lx
}

func poolHas(cands []Candidate, text string) bool {
	for _, c := range cands {
		if c.Text == text {
			return true
		}
	}
	return false
}

func TestSameTailVariantSurvivesPool(t *testing.T) {
	lx := recallFixture(t)
	scorer := NewFreqBigramScorer(lx, DefaultScorerParams())
	digits := SyllablesToT9([]string{"shou", "ji", "xin", "hao", "bu", "tai", "hao"})

	// 旧行为：池同尾限额 1，金标准被同尾的「手机银行不太好」顶掉
	old := NewDecoder(lx, scorer, DecoderConfig{Lambda: 0.933, Beam: 16, TopN: 20, TailCap: 1, PoolTailCap: 1})
	if poolHas(old.Decode(digits), "手机信号不太好") {
		t.Error("旧配置下金标准不应进池（同尾去重）")
	}
	// 新行为：同尾留多条，金标准进池，首选仍是银行版（分数更高）
	neu := NewDecoder(lx, scorer, DecoderConfig{Lambda: 0.933, Beam: 16, TopN: 20, TailCap: 4, PoolTailCap: 4})
	cands := neu.Decode(digits)
	if !poolHas(cands, "手机信号不太好") {
		t.Errorf("新配置下金标准应进池，池=%v", cands)
	}
	if len(cands) == 0 || cands[0].Text != "手机银行不太好" {
		t.Errorf("首选应仍是手机银行不太好，池=%v", cands)
	}
}

func mkHyp(total float64, words ...string) *hypothesis {
	var h *hypothesis
	for _, w := range words {
		head := w
		if h != nil {
			head = h.head
		}
		h = &hypothesis{parent: h, word: w, head: head, total: total}
	}
	return h
}

func TestPruneTailCap(t *testing.T) {
	hs := []*hypothesis{
		mkHyp(3, "甲", "尾"), mkHyp(2, "乙", "尾"),
		mkHyp(1, "丙", "尾"), mkHyp(0, "丁", "别"),
	}
	if got := prune(append([]*hypothesis{}, hs...), 10, 1); len(got) != 2 {
		t.Errorf("tailCap=1 应留 2 条，得 %d", len(got))
	}
	if got := prune(append([]*hypothesis{}, hs...), 10, 2); len(got) != 3 {
		t.Errorf("tailCap=2 应留 3 条，得 %d", len(got))
	}
}

func TestSelectPoolCapsFill(t *testing.T) {
	// 限额凑不满时第二遍放宽补齐，池子不能因为限额变小
	dec := &Decoder{cfg: DecoderConfig{TopN: 3, PoolTailCap: 1, PoolHeadCap: 1}}
	hs := []*hypothesis{
		mkHyp(3, "甲", "尾"), mkHyp(2, "甲", "别"), mkHyp(1, "乙", "尾"),
	}
	out := dec.selectPool(hs)
	if len(out) != 3 {
		t.Errorf("池应补齐到 3，得 %d", len(out))
	}
	if out[0].Text != "甲尾" {
		t.Errorf("首选应是甲尾，得 %s", out[0].Text)
	}
}
