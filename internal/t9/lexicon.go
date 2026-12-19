package t9

import (
	"bufio"
	"fmt"
	"math"
	"os"
	"sort"
	"strconv"
	"strings"
	"unicode/utf8"
)

// Entry 词库一条的物化视图：词、拼音（逐字音节）、权重。
// ID 是后端内部编号（旧后端按 YAML 顺序，紧凑后端按词排序），
// 只在同一 Lexicon 实例内有意义，不要跨后端比较。
type Entry struct {
	ID        uint32
	Word      string
	Syllables []string
	Weight    int
	Single    bool // 来自单字表（权重尺度与词表不同，单独归一）
}

// Posting 索引里的一条：指向词条 + 通道扣分。
type Posting struct {
	EntryID uint32
	Penalty float64
	Kind    string // exact / fuzzy / jianpin
}

// entryInfo 解码热路径需要的词条字段（不含拼音）。
type entryInfo struct {
	word      string
	weight    int
	single    bool
	runeCount int
}

// lexiconBackend 词库后端：旧版全内存 map 与紧凑二进制两种实现，
// 解码器/打分器只认这个接口，保证两条路径行为一致。
type lexiconBackend interface {
	lookupPostings(digits string, buf []Posting) []Posting
	entryInfo(id uint32) entryInfo
	entry(id uint32) Entry
	entries() []*Entry
	lookupWord(word string) (Entry, bool)
	bigram(first, second rune) (count, firstTotal float64, ok bool)
	close() error
}

// Lexicon 词库。第五版起默认是紧凑二进制后端（见 compact.go）：
// 离线编译、mmap 只读、分块解压缓存，冷启动毫秒级、常驻几 MB。
// 旧 YAML 全内存后端保留作对照（LoadLexiconLegacy），堆增量约 300MB，
// 只适合开发/评测对照，别进键盘扩展。
type Lexicon struct {
	backend lexiconBackend

	EntryCount   int
	KeyCount     int
	PostingCount int
	MaxKeyLen    int // 索引里最长的键（束搜索展开上限）
	TotalWordW   float64
	TotalSingleW float64
	HasSyllables bool
	Source       string // compact-mmap / compact-memory / yaml-compiled / yaml-legacy
}

// LookupPostings 查一个 T9 数字键的候选（已按先验分截断排序，与旧索引一致）。
func (lx *Lexicon) LookupPostings(digits string) []Posting {
	return lx.backend.lookupPostings(digits, nil)
}

// LookupPostingsInto 同 LookupPostings，复用 buf（解码热路径）。
func (lx *Lexicon) LookupPostingsInto(digits string, buf []Posting) []Posting {
	return lx.backend.lookupPostings(digits, buf)
}

// Entry 物化一条词条（含拼音，紧凑版未带拼音段时 Syllables 为空）。
func (lx *Lexicon) Entry(id uint32) Entry { return lx.backend.entry(id) }

// Entries 物化全部词条（开发/诊断用，键盘运行时别调）。
func (lx *Lexicon) Entries() []*Entry { return lx.backend.entries() }

// LookupWord 按词查最高权重条目（评测转拼音用；同权重取 YAML 中先出现者）。
func (lx *Lexicon) LookupWord(word string) (Entry, bool) {
	return lx.backend.lookupWord(word)
}

func (lx *Lexicon) entryInfo(id uint32) entryInfo { return lx.backend.entryInfo(id) }

func (lx *Lexicon) entryWord(id uint32) string { return lx.backend.entryInfo(id).word }

// LogWeight 词频对数（单字表与词表分别归一到同一尺度附近）。
func (lx *Lexicon) LogWeight(id uint32) float64 {
	info := lx.entryInfo(id)
	total := lx.TotalWordW
	if info.single {
		total = lx.TotalSingleW
	}
	if total <= 0 {
		total = 1
	}
	return math.Log(float64(info.weight)+1) - math.Log(total)
}

// Close 释放 mmap（内存后端为空操作）。
func (lx *Lexicon) Close() error { return lx.backend.close() }

// SentenceToSyllables 用词库最长匹配把句子切成词，拿到逐字拼音（评测用）。
func SentenceToSyllables(lx *Lexicon, sentence string) ([]string, bool) {
	runes := []rune(sentence)
	var syllables []string
	for i := 0; i < len(runes); {
		found := false
		for length := 8; length >= 1; length-- {
			if i+length > len(runes) {
				continue
			}
			if e, ok := lx.LookupWord(string(runes[i : i+length])); ok && len(e.Syllables) == length {
				syllables = append(syllables, e.Syllables...)
				i += length
				found = true
				break
			}
		}
		if !found {
			return nil, false
		}
	}
	return syllables, true
}

// LoadOptions 词库加载选项。
type LoadOptions struct {
	Channel      ChannelConfig
	MaxWordRunes int // 超过这个字数的词不收（长词对整句解码帮助小、索引贵）
	MinWeight    int
	TopPerKey    int // 每个数字键最多保留多少候选
	CustomPath   string
}

func DefaultLoadOptions() LoadOptions {
	return LoadOptions{
		Channel:      DefaultChannelConfig(),
		MaxWordRunes: 8,
		MinWeight:    1,
		TopPerKey:    80,
	}
}

// ---------- 旧版全内存后端（YAML 解析 + map 索引，保留作对照） ----------

type legacyPosting struct {
	entry   *Entry
	penalty float64
	kind    string
}

type legacyLexicon struct {
	entryList     []*Entry
	index         map[string][]legacyPosting
	byWord        map[string]*Entry
	charBigram    map[string]float64
	charFirst     map[rune]float64
	totalWordW    float64
	totalSingleW  float64
	maxKeyLen     int
	indexPostings int
}

// parseDictFile 解析 rime dict.yaml：... 之后每行 词\t拼音(空格分隔)\t权重。
func parseDictFile(path string, single bool, opts LoadOptions, out *[]*Entry) error {
	f, err := os.Open(path)
	if err != nil {
		return err
	}
	defer f.Close()
	sc := bufio.NewScanner(f)
	sc.Buffer(make([]byte, 1024*1024), 1024*1024)
	started := false
	for sc.Scan() {
		line := sc.Text()
		if strings.HasPrefix(line, "...") {
			started = true
			continue
		}
		if !started || line == "" || strings.HasPrefix(line, "#") {
			continue
		}
		parts := strings.Split(line, "\t")
		if len(parts) < 3 {
			continue
		}
		word := strings.TrimSpace(parts[0])
		syllables := strings.Fields(parts[1])
		weight, err := strconv.Atoi(strings.TrimSpace(parts[2]))
		if err != nil || weight < opts.MinWeight {
			continue
		}
		n := utf8.RuneCountInString(word)
		if n == 0 || n > opts.MaxWordRunes || len(syllables) != n {
			continue // 音节数对不上字数（儿化、多音合并等）先跳过
		}
		ok := true
		for _, s := range syllables {
			for i := 0; i < len(s); i++ {
				if s[i] < 'a' || s[i] > 'z' {
					ok = false
				}
			}
		}
		if !ok {
			continue
		}
		*out = append(*out, &Entry{Word: word, Syllables: syllables, Weight: weight, Single: single})
	}
	return sc.Err()
}

// parseCustomFile 个人词库：每行 词\t拼音\t权重（无 yaml 头）。
func parseCustomFile(path string, out *[]*Entry) error {
	f, err := os.Open(path)
	if err != nil {
		return err
	}
	defer f.Close()
	sc := bufio.NewScanner(f)
	for sc.Scan() {
		line := strings.TrimSpace(sc.Text())
		if line == "" || strings.HasPrefix(line, "#") {
			continue
		}
		parts := strings.Split(line, "\t")
		if len(parts) < 3 {
			continue
		}
		weight, err := strconv.Atoi(strings.TrimSpace(parts[2]))
		if err != nil {
			continue
		}
		*out = append(*out, &Entry{
			Word:      strings.TrimSpace(parts[0]),
			Syllables: strings.Fields(parts[1]),
			Weight:    weight,
		})
	}
	return sc.Err()
}

// buildLegacy 加载词表文件并建旧版索引。wordPaths 是词表，singlePaths 是单字表。
func buildLegacy(wordPaths, singlePaths []string, opts LoadOptions) (*legacyLexicon, error) {
	var entries []*Entry
	for _, p := range wordPaths {
		if err := parseDictFile(p, false, opts, &entries); err != nil {
			return nil, err
		}
	}
	for _, p := range singlePaths {
		if err := parseDictFile(p, true, opts, &entries); err != nil {
			return nil, err
		}
	}
	if opts.CustomPath != "" {
		if err := parseCustomFile(opts.CustomPath, &entries); err != nil {
			return nil, err
		}
	}
	for i, e := range entries {
		e.ID = uint32(i)
	}

	leg := &legacyLexicon{
		entryList:  entries,
		index:      make(map[string][]legacyPosting),
		byWord:     make(map[string]*Entry),
		charBigram: make(map[string]float64),
		charFirst:  make(map[rune]float64),
	}
	for _, e := range entries {
		if e.Single {
			leg.totalSingleW += float64(e.Weight)
		} else {
			leg.totalWordW += float64(e.Weight)
		}
		if old, ok := leg.byWord[e.Word]; !ok || e.Weight > old.Weight {
			leg.byWord[e.Word] = e
		}
		runes := []rune(e.Word)
		for i := 0; i+1 < len(runes); i++ {
			leg.charBigram[string(runes[i:i+2])] += float64(e.Weight)
			leg.charFirst[runes[i]] += float64(e.Weight)
		}
	}

	// 建索引：精确键 + 模糊变体键 + 简拼键
	for _, e := range entries {
		for _, v := range opts.Channel.KeyVariants(e.Syllables) {
			leg.index[v.Digits] = append(leg.index[v.Digits], legacyPosting{entry: e, penalty: v.Penalty, kind: v.Kind})
			if len(v.Digits) > leg.maxKeyLen {
				leg.maxKeyLen = len(v.Digits)
			}
		}
	}
	// 每个键按先验分（词频 - 通道扣分）排序并截断，控制展开规模
	scorer := NewFreqBigramScorer(leg.wrap("yaml-legacy"), DefaultScorerParams())
	unigram := func(e *Entry) float64 { return scorer.Unigram(e.ID) }
	for key, postings := range leg.index {
		sort.Slice(postings, func(i, j int) bool {
			si := unigram(postings[i].entry) - postings[i].penalty
			sj := unigram(postings[j].entry) - postings[j].penalty
			return si > sj
		})
		if len(postings) > opts.TopPerKey {
			postings = postings[:opts.TopPerKey]
		}
		leg.index[key] = postings
		leg.indexPostings += len(postings)
	}
	return leg, nil
}

func (leg *legacyLexicon) lookupPostings(digits string, buf []Posting) []Posting {
	for _, p := range leg.index[digits] {
		buf = append(buf, Posting{EntryID: p.entry.ID, Penalty: p.penalty, Kind: p.kind})
	}
	return buf
}

func (leg *legacyLexicon) entryInfo(id uint32) entryInfo {
	e := leg.entryList[id]
	return entryInfo{word: e.Word, weight: e.Weight, single: e.Single,
		runeCount: utf8.RuneCountInString(e.Word)}
}

func (leg *legacyLexicon) entry(id uint32) Entry { return *leg.entryList[id] }

func (leg *legacyLexicon) entries() []*Entry { return leg.entryList }

func (leg *legacyLexicon) lookupWord(word string) (Entry, bool) {
	e, ok := leg.byWord[word]
	if !ok {
		return Entry{}, false
	}
	return *e, true
}

func (leg *legacyLexicon) bigram(first, second rune) (float64, float64, bool) {
	count := leg.charBigram[string([]rune{first, second})]
	return count, leg.charFirst[first], count > 0
}

func (leg *legacyLexicon) close() error { return nil }

func (leg *legacyLexicon) wrap(source string) *Lexicon {
	return &Lexicon{
		backend:      leg,
		EntryCount:   len(leg.entryList),
		KeyCount:     len(leg.index),
		PostingCount: leg.indexPostings,
		MaxKeyLen:    leg.maxKeyLen,
		TotalWordW:   leg.totalWordW,
		TotalSingleW: leg.totalSingleW,
		HasSyllables: true,
		Source:       source,
	}
}

// LoadLexiconLegacy 旧路径：YAML 解析 + 全内存 map 索引（约 8 秒、堆约 300MB）。
// 只作对照/诊断，运行时请用紧凑二进制（OpenCompactLexicon）。
func LoadLexiconLegacy(wordPaths, singlePaths []string, opts LoadOptions) (*Lexicon, error) {
	leg, err := buildLegacy(wordPaths, singlePaths, opts)
	if err != nil {
		return nil, err
	}
	return leg.wrap("yaml-legacy"), nil
}

// LoadLexicon 从 YAML 构建后立即编译成紧凑格式在内存使用（开发路径，
// 行为与二进制文件一致；冷启动仍要付 YAML 解析时间，键盘请用
// OpenCompactLexicon 打开离线编译好的文件）。
func LoadLexicon(wordPaths, singlePaths []string, opts LoadOptions) (*Lexicon, error) {
	leg, err := buildLegacy(wordPaths, singlePaths, opts)
	if err != nil {
		return nil, err
	}
	data, _, err := buildCompactBytes(leg, true)
	if err != nil {
		return nil, fmt.Errorf("编译紧凑词库: %w", err)
	}
	lx, err := loadCompactBytes(data)
	if err != nil {
		return nil, err
	}
	lx.Source = "yaml-compiled"
	return lx, nil
}

// OpenLexiconAuto 命令行工具共用入口：dataDir 下有 lexicon.t9lx
// （cmd/buildlex 产物）就打开紧凑版；forceYAML 时走旧全内存后端对照；
// 没有二进制时从 YAML 编译到内存用。
func OpenLexiconAuto(dataDir string, forceYAML bool) (*Lexicon, error) {
	opts := DefaultLoadOptions()
	opts.CustomPath = dataDir + "/custom.txt"
	if forceYAML {
		return LoadLexiconLegacy(
			[]string{dataDir + "/base.dict.yaml"},
			[]string{dataDir + "/8105.dict.yaml"}, opts)
	}
	compactPath := dataDir + "/lexicon.t9lx"
	if _, err := os.Stat(compactPath); err == nil {
		return OpenCompactLexicon(compactPath)
	}
	return LoadLexicon(
		[]string{dataDir + "/base.dict.yaml"},
		[]string{dataDir + "/8105.dict.yaml"}, opts)
}
