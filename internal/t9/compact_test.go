package t9

import (
	"os"
	"path/filepath"
	"sort"
	"strings"
	"testing"
)

// compactTestLexicon 小词库（含同词多条、单字表）构建旧版 + 紧凑版对照。
func compactTestLexicon(t *testing.T, includeSyllables bool) (*legacyLexicon, *Lexicon) {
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
银行	yin hang	70000
信号	xin hao	65000
行	hang	300
行	xing	200
重	zhong	400
重	chong	400
`)
	singles := writeTempDict(t, "singles.dict.yaml", `---
...
的	de	1000000
了	le	800000
行	xing	5000
`)
	leg, err := buildLegacy([]string{words}, []string{singles}, DefaultLoadOptions())
	if err != nil {
		t.Fatal(err)
	}
	data, _, err := buildCompactBytes(leg, includeSyllables)
	if err != nil {
		t.Fatal(err)
	}
	lx, err := loadCompactBytes(data)
	if err != nil {
		t.Fatal(err)
	}
	return leg, lx
}

func TestCompactRoundTripIndex(t *testing.T) {
	leg, lx := compactTestLexicon(t, true)
	compact := lx.backend.(*compactLexicon)

	// 顺序遍历全部键，与旧索引逐条对拍（词/扣分/Kind/顺序）
	seen := 0
	compact.iterateIndex(func(key string, postings []Posting) bool {
		seen++
		want := leg.index[key]
		if len(postings) != len(want) {
			t.Errorf("键 %s posting 数 %d != %d", key, len(postings), len(want))
			return false
		}
		for i, p := range postings {
			gotWord := lx.Entry(p.EntryID).Word
			if gotWord != want[i].entry.Word || p.Penalty != want[i].penalty || p.Kind != want[i].kind {
				t.Errorf("键 %s 第%d条 (%s,%v,%s) != (%s,%v,%s)",
					key, i, gotWord, p.Penalty, p.Kind,
					want[i].entry.Word, want[i].penalty, want[i].kind)
				return false
			}
		}
		return true
	})
	if seen != len(leg.index) {
		t.Errorf("遍历键数 %d != %d", seen, len(leg.index))
	}

	// 随机访问查键（含不存在的键）
	for key := range leg.index {
		got := lx.LookupPostings(key)
		want := leg.index[key]
		if len(got) != len(want) {
			t.Fatalf("LookupPostings(%s) 数 %d != %d", key, len(got), len(want))
		}
		for i, p := range got {
			if lx.Entry(p.EntryID).Word != want[i].entry.Word || p.Penalty != want[i].penalty {
				t.Fatalf("LookupPostings(%s) 第%d条不对", key, i)
			}
		}
	}
	if got := lx.LookupPostings("111"); len(got) != 0 {
		t.Errorf("不存在的键应返回空，得到 %v", got)
	}
}

func TestCompactRoundTripEntriesAndWord(t *testing.T) {
	leg, lx := compactTestLexicon(t, true)

	// 全部词条物化对照（紧凑版按词排序，与旧版按词排序后逐条比）
	legacySorted := make([]*Entry, len(leg.entryList))
	copy(legacySorted, leg.entryList)
	sort.SliceStable(legacySorted, func(i, j int) bool { return legacySorted[i].Word < legacySorted[j].Word })
	got := lx.Entries()
	if len(got) != len(legacySorted) {
		t.Fatalf("词条数 %d != %d", len(got), len(legacySorted))
	}
	for i, e := range got {
		w := legacySorted[i]
		if e.Word != w.Word || e.Weight != w.Weight || e.Single != w.Single ||
			strings.Join(e.Syllables, " ") != strings.Join(w.Syllables, " ") {
			t.Errorf("第%d条 %+v != %+v", i, e, w)
		}
		// 单条随机访问与顺序物化一致
		one := lx.Entry(e.ID)
		if one.Word != e.Word || one.Weight != e.Weight ||
			strings.Join(one.Syllables, " ") != strings.Join(e.Syllables, " ") {
			t.Errorf("Entry(%d) %+v != %+v", e.ID, one, e)
		}
	}

	// LookupWord 与旧版 byWord 取舍一致（含同权重同词取先出现者：重 zhong/chong）
	for word, want := range leg.byWord {
		e, ok := lx.LookupWord(word)
		if !ok {
			t.Errorf("LookupWord(%s) 没找到", word)
			continue
		}
		if e.Weight != want.Weight || strings.Join(e.Syllables, " ") != strings.Join(want.Syllables, " ") {
			t.Errorf("LookupWord(%s) = %+v，旧版 %+v", word, e, want)
		}
	}
	if _, ok := lx.LookupWord("不存在词"); ok {
		t.Error("不存在的词不应查到")
	}

	// bigram 全部对拍
	for pair, wantCount := range leg.charBigram {
		runes := []rune(pair)
		count, firstTotal, ok := lx.backend.bigram(runes[0], runes[1])
		if !ok || count != wantCount || firstTotal != leg.charFirst[runes[0]] {
			t.Errorf("bigram(%s) = %v/%v/%v，旧版 %v/%v",
				pair, count, firstTotal, ok, wantCount, leg.charFirst[runes[0]])
		}
	}
	if _, _, ok := lx.backend.bigram('龘', '龘'); ok {
		t.Error("不存在的 bigram 不应命中")
	}
}

func TestCompactDecodeIdentical(t *testing.T) {
	leg, lx := compactTestLexicon(t, true)
	legacyLx := leg.wrap("yaml-legacy")
	decLegacy := NewDecoder(legacyLx, NewFreqBigramScorer(legacyLx, DefaultScorerParams()), DefaultDecoderConfig())
	decCompact := NewDecoder(lx, NewFreqBigramScorer(lx, DefaultScorerParams()), DefaultDecoderConfig())
	for _, digits := range []string{"546424264", "54624264", "546226", "92", "76", "96465426426264"} {
		a := decLegacy.Decode(digits)
		b := decCompact.Decode(digits)
		if len(a) != len(b) {
			t.Fatalf("%s 候选数 %d != %d", digits, len(a), len(b))
		}
		for i := range a {
			if a[i].Text != b[i].Text || a[i].Total != b[i].Total ||
				a[i].LMScore != b[i].LMScore || a[i].ChanScore != b[i].ChanScore {
				t.Errorf("%s 第%d候选 %+v != %+v", digits, i, a[i], b[i])
			}
		}
	}
}

func TestCompactNoSyllables(t *testing.T) {
	_, lx := compactTestLexicon(t, false)
	if lx.HasSyllables {
		t.Error("剥掉拼音段后 HasSyllables 应为 false")
	}
	e, ok := lx.LookupWord("经常")
	if !ok || len(e.Syllables) != 0 {
		t.Errorf("无拼音版 LookupWord(经常) = %+v ok=%v", e, ok)
	}
	// 解码不受影响
	dec := NewDecoder(lx, NewFreqBigramScorer(lx, DefaultScorerParams()), DefaultDecoderConfig())
	cands := dec.Decode("54624264")
	if len(cands) == 0 || cands[0].Text != "经常" {
		t.Errorf("无拼音版解码首选应为经常，得到 %+v", cands)
	}
	if _, ok := SentenceToSyllables(lx, "经常"); ok {
		t.Error("无拼音版 SentenceToSyllables 应失败")
	}
}

func TestCompactOpenFileAndCorrupt(t *testing.T) {
	leg, _ := compactTestLexicon(t, true)
	data, _, err := buildCompactBytes(leg, true)
	if err != nil {
		t.Fatal(err)
	}
	path := filepath.Join(t.TempDir(), "lexicon.t9lx")
	if err := os.WriteFile(path, data, 0o644); err != nil {
		t.Fatal(err)
	}
	lx, err := OpenCompactLexicon(path)
	if err != nil {
		t.Fatal(err)
	}
	if lx.EntryCount != len(leg.entryList) || lx.KeyCount != len(leg.index) {
		t.Errorf("打开文件计数不对: %+v", lx)
	}
	if got := lx.LookupPostings("546424264"); len(got) == 0 {
		t.Error("打开文件后查键为空")
	}
	if err := lx.Close(); err != nil {
		t.Error(err)
	}

	if _, err := loadCompactBytes([]byte("not a lexicon")); err == nil {
		t.Error("坏文件应报错")
	}
	if _, err := loadCompactBytes(data[:100]); err == nil {
		t.Error("截断文件应报错")
	}
}

// TestCompactFullData 全量真实词库对拍：全部键顺序遍历 + 抽样随机查键 +
// 64 句解码候选池逐项一致。慢（构建旧索引约 8 秒），-short 时跳过。
func TestCompactFullData(t *testing.T) {
	if testing.Short() {
		t.Skip("全量对拍在 -short 时跳过")
	}
	opts := DefaultLoadOptions()
	opts.CustomPath = "../../data/custom.txt"
	leg, err := buildLegacy(
		[]string{"../../data/base.dict.yaml"},
		[]string{"../../data/8105.dict.yaml"}, opts)
	if err != nil {
		t.Fatal(err)
	}
	data, stats, err := buildCompactBytes(leg, true)
	if err != nil {
		t.Fatal(err)
	}
	t.Logf("紧凑文件 %d 字节，词条 %d 键 %d posting %d",
		len(data), stats.EntryCount, stats.KeyCount, stats.PostingCount)
	lx, err := loadCompactBytes(data)
	if err != nil {
		t.Fatal(err)
	}
	compact := lx.backend.(*compactLexicon)

	// 紧凑 ID -> 词（顺序物化一次，避免逐 posting 解码段）
	idWord := make([]string, lx.EntryCount)
	for _, e := range lx.Entries() {
		idWord[e.ID] = e.Word
	}

	seenKeys, seenPostings := 0, 0
	compact.iterateIndex(func(key string, postings []Posting) bool {
		seenKeys++
		want := leg.index[key]
		if len(postings) != len(want) {
			t.Errorf("键 %s posting 数 %d != %d", key, len(postings), len(want))
			return false
		}
		for i, p := range postings {
			seenPostings++
			if idWord[p.EntryID] != want[i].entry.Word ||
				p.Penalty != want[i].penalty || p.Kind != want[i].kind {
				t.Errorf("键 %s 第%d条 (%s,%v,%s) != (%s,%v,%s)",
					key, i, idWord[p.EntryID], p.Penalty, p.Kind,
					want[i].entry.Word, want[i].penalty, want[i].kind)
				return false
			}
		}
		return true
	})
	if seenKeys != len(leg.index) || seenPostings != leg.indexPostings {
		t.Errorf("全量遍历 键 %d/%d posting %d/%d",
			seenKeys, len(leg.index), seenPostings, leg.indexPostings)
	}

	// 抽样随机查键（确定性步长）
	keys := make([]string, 0, len(leg.index))
	for k := range leg.index {
		keys = append(keys, k)
	}
	sort.Strings(keys)
	for i := 0; i < len(keys); i += 997 {
		key := keys[i]
		got := lx.LookupPostings(key)
		want := leg.index[key]
		if len(got) != len(want) {
			t.Fatalf("抽样查键 %s 数 %d != %d", key, len(got), len(want))
		}
		for j, p := range got {
			if idWord[p.EntryID] != want[j].entry.Word || p.Penalty != want[j].penalty {
				t.Fatalf("抽样查键 %s 第%d条不对", key, j)
			}
		}
	}

	// 64 句两种打法解码候选池逐项一致（文本 + 分数逐位）
	legacyLx := leg.wrap("yaml-legacy")
	decLegacy := NewDecoder(legacyLx, NewFreqBigramScorer(legacyLx, DefaultScorerParams()), DefaultDecoderConfig())
	decCompact := NewDecoder(lx, NewFreqBigramScorer(lx, DefaultScorerParams()), DefaultDecoderConfig())
	raw, err := os.ReadFile("../../eval/sentences.txt")
	if err != nil {
		t.Fatal(err)
	}
	for _, line := range strings.Split(string(raw), "\n") {
		sentence := strings.TrimSpace(line)
		if sentence == "" || strings.HasPrefix(sentence, "#") {
			continue
		}
		syl, ok := SentenceToSyllables(lx, sentence)
		if !ok {
			t.Fatalf("切不出拼音: %s", sentence)
		}
		for _, fuzzy := range []bool{false, true} {
			s := syl
			if fuzzy {
				s = make([]string, len(syl))
				for i, x := range syl {
					for _, suf := range []string{"ing", "ang", "eng"} {
						if strings.HasSuffix(x, suf) {
							x = x[:len(x)-1]
							break
						}
					}
					s[i] = x
				}
			}
			digits := SyllablesToT9(s)
			a := decLegacy.Decode(digits)
			b := decCompact.Decode(digits)
			if len(a) != len(b) {
				t.Fatalf("%s fuzzy=%v 候选数 %d != %d", sentence, fuzzy, len(a), len(b))
			}
			for i := range a {
				if a[i].Text != b[i].Text || a[i].Total != b[i].Total {
					t.Fatalf("%s fuzzy=%v 第%d候选 (%s,%v) != (%s,%v)",
						sentence, fuzzy, i, a[i].Text, a[i].Total, b[i].Text, b[i].Total)
				}
			}
		}
	}
}
