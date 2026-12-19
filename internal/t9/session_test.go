package t9

import (
	"context"
	"math"
	"os"
	"testing"
)

func samePool(t *testing.T, what string, a, b []Candidate) {
	t.Helper()
	if len(a) != len(b) {
		t.Fatalf("%s: 池大小 %d vs %d\na=%+v\nb=%+v", what, len(a), len(b), a, b)
	}
	for i := range a {
		if a[i].Text != b[i].Text || math.Abs(a[i].Total-b[i].Total) > 1e-12 ||
			a[i].Digits != b[i].Digits {
			t.Fatalf("%s: 第 %d 条不一致 %+v vs %+v", what, i, a[i], b[i])
		}
	}
}

// 增量逐键与整串解码逐位等价：每个前缀都对拍。
func TestSessionIncrementalEqualsDecode(t *testing.T) {
	dec := testDecoder(t)
	for _, digits := range []string{
		"546424264", // jing chang
		"54624264",  // jin chang 模糊
		SyllablesToT9([]string{"wo", "jin", "tian", "wan", "shang", "zhi", "ban"}),
		"92", // 简拼
	} {
		sess := NewSession(dec, nil, DefaultSessionConfig())
		for i := 0; i < len(digits); i++ {
			if !sess.PushKey(digits[i]) {
				t.Fatalf("PushKey(%c) 应成功", digits[i])
			}
			samePool(t, digits[:i+1],
				sess.CandidatesLevel(LevelFast), dec.Decode(digits[:i+1]))
		}
	}
}

// 真词库对拍（紧凑后端）：长句每个前缀都等价。
func TestSessionRealLexiconEqualsDecode(t *testing.T) {
	if testing.Short() {
		t.Skip("-short 跳过真词库对拍")
	}
	lx, err := OpenLexiconAuto("../../data", false)
	if err != nil {
		t.Skip("词库不在:", err)
	}
	defer lx.Close()
	dec := NewDecoder(lx, NewFreqBigramScorer(lx, DefaultScorerParams()), DefaultDecoderConfig())
	for _, sentence := range []string{"我经常去超市买东西", "今天晚上我们一起吃饭", "手机信号不太好"} {
		syl, ok := SentenceToSyllables(lx, sentence)
		if !ok {
			t.Fatalf("切不出拼音: %s", sentence)
		}
		digits := SyllablesToT9(syl)
		sess := NewSession(dec, nil, DefaultSessionConfig())
		for i := 0; i < len(digits); i++ {
			sess.PushKey(digits[i])
			samePool(t, sentence+" "+digits[:i+1],
				sess.CandidatesLevel(LevelFast), dec.Decode(digits[:i+1]))
		}
	}
}

// 退格再重打（含改键）与整串解码一致。
func TestSessionBackspaceRetype(t *testing.T) {
	dec := testDecoder(t)
	digits := SyllablesToT9([]string{"wo", "jin", "tian", "wan", "shang"})
	sess := NewSession(dec, nil, DefaultSessionConfig())
	sess.PushString(digits)
	for i := 0; i < 5; i++ {
		if !sess.Backspace() {
			t.Fatal("退格应成功")
		}
	}
	samePool(t, "退格后", sess.CandidatesLevel(LevelFast), dec.Decode(digits[:len(digits)-5]))
	// 改打别的键再退回来重打原键
	sess.PushString("999")
	sess.Backspace()
	sess.Backspace()
	sess.Backspace()
	sess.PushString(digits[len(digits)-5:])
	samePool(t, "重打后", sess.CandidatesLevel(LevelFast), dec.Decode(digits))
	// 退到底
	for sess.Backspace() {
	}
	if sess.Digits() != "" || sess.Candidates() != nil {
		t.Error("退到底应无数字串无候选")
	}
	if sess.Backspace() {
		t.Error("空串退格应返回 false")
	}
}

// 选词上屏：整句上屏清空键位；只上屏首词剩余继续。
func TestSessionCommit(t *testing.T) {
	dec := testDecoder(t)
	digits := SyllablesToT9([]string{"wo", "jin", "tian", "wan", "shang", "zhi", "ban"})
	sess := NewSession(dec, nil, DefaultSessionConfig())
	sess.PushString(digits)
	cands := sess.CandidatesLevel(LevelFast)
	if len(cands) == 0 || cands[0].Text != "我今天晚上值班" {
		t.Fatalf("首选不对: %+v", cands)
	}
	if cands[0].Digits != len(digits) {
		t.Errorf("候选覆盖键位 %d, want %d", cands[0].Digits, len(digits))
	}
	// 只上屏首词「我」
	if !sess.CommitFirstWord(cands[0]) {
		t.Fatal("CommitFirstWord 应成功")
	}
	if sess.Committed() != "我" {
		t.Errorf("上文=%q, want 我", sess.Committed())
	}
	rest := digits[cands[0].WordDigits[0]:]
	if sess.Digits() != rest {
		t.Errorf("剩余键位=%q, want %q", sess.Digits(), rest)
	}
	restCands := sess.CandidatesLevel(LevelFast)
	if len(restCands) == 0 || restCands[0].Text != "今天晚上值班" {
		t.Errorf("剩余串首选不对: %+v", restCands)
	}
	// 整句上屏
	if !sess.Commit(restCands[0]) {
		t.Fatal("Commit 应成功")
	}
	if sess.Committed() != "我今天晚上值班" || sess.Digits() != "" {
		t.Errorf("上屏后 committed=%q digits=%q", sess.Committed(), sess.Digits())
	}
	// 上屏后继续打新句
	sess.PushString("54624264")
	c2 := sess.CandidatesLevel(LevelFast)
	if len(c2) == 0 || c2[0].Text != "经常" {
		t.Errorf("新句首选不对: %+v", c2)
	}
	// Reset 全清
	sess.Reset()
	if sess.Committed() != "" || sess.Digits() != "" {
		t.Error("Reset 后应全空")
	}
	// 非法键
	if sess.PushKey('1') || sess.PushKey('0') || sess.PushKey('a') {
		t.Error("非法键应返回 false")
	}
}

// 神经重排逐键：LevelFull 与整句 Rerank 一致；Auto 短串不重排；
// 分数缓存退格重打命中。
func TestSessionNeuralLevels(t *testing.T) {
	path := "../../data/sentence-model.safetensors"
	if _, err := os.Stat(path); err != nil {
		t.Skip("模型文件不在")
	}
	model, err := LoadNeuralModel(path)
	if err != nil {
		t.Fatal(err)
	}
	dec := testDecoder(t)
	cfg := DefaultSessionConfig()
	sess := NewSession(dec, model, cfg)
	digits := SyllablesToT9([]string{"jin", "tian", "wan", "shang"}) // 今天晚上
	sess.PushString(digits[:3])
	short := sess.Candidates() // 3 键 < MinRerankDigits，不重排
	for _, c := range short {
		if c.HasNeural {
			t.Error("短串 Auto 不应打神经分")
		}
	}
	sess.PushString(digits[3:])
	full := sess.CandidatesLevel(LevelFull)
	whole := Rerank(model, dec.Decode(digits), RerankConfig{Weight: cfg.Weight, MaxGap: cfg.MaxGap})
	if len(full) != len(whole) {
		t.Fatalf("Full 池大小 %d vs 整句 %d", len(full), len(whole))
	}
	for i := range full {
		if full[i].Text != whole[i].Text {
			t.Fatalf("Full 第 %d 条 %q vs 整句 %q", i, full[i].Text, whole[i].Text)
		}
		if full[i].HasNeural && math.Abs(full[i].NeuralScore-whole[i].NeuralScore) > 1e-9 {
			t.Errorf("神经分不一致: %v vs %v", full[i].NeuralScore, whole[i].NeuralScore)
		}
	}
	// 退格再重打同键：分数缓存应命中
	hitsBefore := sess.Stats().CacheHits
	sess.Backspace()
	sess.PushKey(digits[len(digits)-1])
	_ = sess.CandidatesLevel(LevelFull)
	if sess.Stats().CacheHits <= hitsBefore {
		t.Error("退格重打后分数缓存应命中")
	}
	// ctx 取消降级 Fast
	ctx, cancel := context.WithCancel(context.Background())
	cancel()
	degraded := sess.CandidatesContext(ctx, LevelFull)
	for _, c := range degraded {
		if c.HasNeural {
			t.Error("ctx 取消应降级为 Fast（无神经分）")
		}
	}
	// 上屏推进 KV 后继续打：上文进会话
	if !sess.Commit(full[0]) {
		t.Fatal("Commit 应成功")
	}
	if sess.Committed() != full[0].Text {
		t.Errorf("上文=%q want %q", sess.Committed(), full[0].Text)
	}
	sess.PushString("54624264")
	c2 := sess.CandidatesLevel(LevelFull)
	if len(c2) == 0 {
		t.Error("上屏后新句应有候选")
	}
}
