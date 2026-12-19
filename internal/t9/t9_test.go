package t9

import (
	"os"
	"path/filepath"
	"testing"
)

func TestPinyinToT9(t *testing.T) {
	cases := map[string]string{
		"jing": "5464", "chang": "24264", "zhi": "944", "a": "2", "z": "9",
	}
	for in, want := range cases {
		if got := PinyinToT9(in); got != want {
			t.Errorf("PinyinToT9(%q)=%q, want %q", in, got, want)
		}
	}
	if got := SyllablesToT9([]string{"jing", "chang"}); got != "546424264" {
		t.Errorf("经常 T9=%q", got)
	}
	if got := JianpinToT9([]string{"zhi", "ban"}); got != "92" {
		t.Errorf("值班简拼=%q, want 92", got)
	}
}

func TestFuzzyAlternates(t *testing.T) {
	cfg := DefaultChannelConfig()
	has := func(syl, want string) (float64, bool) {
		for _, alt := range cfg.SyllableAlternates(syl) {
			if alt.syllable == want {
				return alt.penalty, true
			}
		}
		return 0, false
	}
	// 前后鼻音双向
	if p, ok := has("jing", "jin"); !ok || p != cfg.NasalFinalPenalty {
		t.Errorf("jing->jin penalty=%v ok=%v", p, ok)
	}
	if _, ok := has("jin", "jing"); !ok {
		t.Error("jin->jing 应存在")
	}
	if _, ok := has("zhang", "zan"); !ok {
		t.Error("zhang->zan（声母+韵母同时模糊）应存在")
	}
	if _, ok := has("nan", "lan"); !ok {
		t.Error("nan->lan（n/l）应存在")
	}
	if p, ok := has("fu", "hu"); !ok || p != cfg.FHPenalty {
		t.Errorf("fu->hu penalty=%v ok=%v", p, ok)
	}
	// zh 不能被当成 z 再变出 zhh 之类的怪音节
	for _, alt := range cfg.SyllableAlternates("zhang") {
		if alt.syllable == "zhhang" || alt.syllable == "zhang" {
			t.Errorf("非法替身 %q", alt.syllable)
		}
	}
}

func TestKeyVariants(t *testing.T) {
	cfg := DefaultChannelConfig()
	variants := cfg.KeyVariants([]string{"jing", "chang"})
	byDigits := map[string]KeyVariant{}
	for _, v := range variants {
		byDigits[v.Digits] = v
	}
	if v := byDigits["546424264"]; v.Kind != "exact" || v.Penalty != 0 {
		t.Errorf("精确键不对: %+v", v)
	}
	// jin chang：只模糊一个音节，扣 NasalFinalPenalty
	if v, ok := byDigits["54624264"]; !ok || v.Penalty != cfg.NasalFinalPenalty {
		t.Errorf("jin chang 变体不对: %+v ok=%v", v, ok)
	}
	// jin can：jing->jin 扣鼻音分，chang->can 扣声母分+鼻音分
	wantJinCan := 2*cfg.NasalFinalPenalty + cfg.InitialPenalty
	if v, ok := byDigits["546226"]; !ok || v.Penalty != wantJinCan {
		t.Errorf("jin can 变体不对: %+v ok=%v", v, ok)
	}
	// 简拼 jc = 52
	if v, ok := byDigits["52"]; !ok || v.Kind != "jianpin" {
		t.Errorf("简拼键不对: %+v ok=%v", v, ok)
	}
}

func writeTempDict(t *testing.T, name, content string) string {
	t.Helper()
	path := filepath.Join(t.TempDir(), name)
	if err := os.WriteFile(path, []byte(content), 0o644); err != nil {
		t.Fatal(err)
	}
	return path
}

func testDecoder(t *testing.T) *Decoder {
	t.Helper()
	words := writeTempDict(t, "words.dict.yaml", `---
...
经常	jing chang	100000
进场	jin chang	1000
金灿	jin can	500
值班	zhi ban	50000
我	wo	90000
今天	jin tian	80000
晚上	wan shang	60000
早上	zao shang	55000
`)
	singles := writeTempDict(t, "singles.dict.yaml", `---
...
的	de	1000000
了	le	800000
`)
	opts := DefaultLoadOptions()
	lx, err := LoadLexicon([]string{words}, []string{singles}, opts)
	if err != nil {
		t.Fatal(err)
	}
	return NewDecoder(lx, NewFreqBigramScorer(lx, DefaultScorerParams()), DefaultDecoderConfig())
}

func TestBeamDecodeExact(t *testing.T) {
	dec := testDecoder(t)
	cands := dec.Decode("546424264") // jing chang
	if len(cands) == 0 || cands[0].Text != "经常" {
		t.Fatalf("精确解码首选应为经常，得到 %+v", cands)
	}
	if cands[0].ChanScore != 0 {
		t.Errorf("精确匹配通道分应为 0，得到 %v", cands[0].ChanScore)
	}
}

func TestBeamDecodeFuzzyNasal(t *testing.T) {
	dec := testDecoder(t)
	// jin chang：进场是精确匹配，经常要扣一个前后鼻音分；
	// 经常词频高得多，整句分应仍胜出——这正是治「金灿压经常」的机制。
	cands := dec.Decode("54624264")
	if len(cands) == 0 || cands[0].Text != "经常" {
		t.Fatalf("模糊解码首选应为经常，得到 %+v", cands)
	}
	if cands[0].ChanScore != -DefaultChannelConfig().NasalFinalPenalty {
		t.Errorf("通道分应扣一个鼻音分，得到 %v", cands[0].ChanScore)
	}
}

func TestBeamDecodeSentence(t *testing.T) {
	dec := testDecoder(t)
	// wo jin tian wan shang zhi ban（我今天晚上值班），整串无空格
	digits := SyllablesToT9([]string{"wo", "jin", "tian", "wan", "shang", "zhi", "ban"})
	cands := dec.Decode(digits)
	if len(cands) == 0 || cands[0].Text != "我今天晚上值班" {
		t.Fatalf("整句解码首选不对: %+v", cands)
	}
	if len(cands) > 1 && cands[0].Total < cands[1].Total {
		t.Error("候选应按总分降序")
	}
}

func TestDecodeJianpinAndNoPath(t *testing.T) {
	dec := testDecoder(t)
	cands := dec.Decode("92") // 值班简拼 zb
	found := false
	for _, c := range cands {
		if c.Text == "值班" {
			found = true
		}
	}
	if !found {
		t.Errorf("简拼 92 应能解出值班，得到 %+v", cands)
	}
	if got := dec.Decode("111"); len(got) != 0 {
		t.Errorf("无路数字串应返回空，得到 %+v", got)
	}
	if got := dec.Decode(""); len(got) != 0 {
		t.Errorf("空输入应返回空，得到 %+v", got)
	}
}
