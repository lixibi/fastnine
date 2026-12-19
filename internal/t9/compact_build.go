package t9

import (
	"bytes"
	"compress/flate"
	"encoding/binary"
	"fmt"
	"math"
	"os"
	"sort"
	"unicode/utf8"
)

// BuildStats 紧凑词库构建统计（cmd/buildlex 汇报用）。
type BuildStats struct {
	EntryCount   int
	KeyCount     int
	PostingCount int
	FileSize     int
	Sections     []SectionStat
}

type SectionStat struct {
	Name       string
	Raw        int
	Compressed int
}

// BuildCompactLexiconFile 从 YAML 词库离线编译紧凑二进制文件。
// includeSyllables=false 时剥掉拼音段（键盘运行时用不到，省约 1.2MB；
// 评测转拼音需要拼音段，开发版保留）。
func BuildCompactLexiconFile(wordPaths, singlePaths []string, opts LoadOptions, includeSyllables bool, outPath string) (*BuildStats, error) {
	leg, err := buildLegacy(wordPaths, singlePaths, opts)
	if err != nil {
		return nil, err
	}
	data, stats, err := buildCompactBytes(leg, includeSyllables)
	if err != nil {
		return nil, err
	}
	if err := os.WriteFile(outPath, data, 0o644); err != nil {
		return nil, err
	}
	stats.FileSize = len(data)
	return stats, nil
}

func buildCompactBytes(leg *legacyLexicon, includeSyllables bool) ([]byte, *BuildStats, error) {
	// 词条按 (词, YAML 原序) 排序编号：词前置编码压缩好，
	// LookupWord 可二分，同词取舍与旧版一致。
	order := make([]*Entry, len(leg.entryList))
	copy(order, leg.entryList)
	sort.SliceStable(order, func(i, j int) bool { return order[i].Word < order[j].Word })
	newID := make(map[*Entry]uint32, len(order))
	for i, e := range order {
		newID[e] = uint32(i)
		if rc := utf8.RuneCountInString(e.Word); rc < 1 || rc > 16 {
			return nil, nil, fmt.Errorf("词条 %q 字数 %d 超出紧凑格式范围 1~16", e.Word, rc)
		}
		if len(e.Word) > 255 {
			return nil, nil, fmt.Errorf("词条 %q 字节数超限", e.Word)
		}
	}

	// 音节表
	syllID := map[string]int{}
	var syllDict []string
	if includeSyllables {
		for _, e := range order {
			for _, s := range e.Syllables {
				if _, ok := syllID[s]; !ok {
					syllID[s] = len(syllDict)
					syllDict = append(syllDict, s)
				}
			}
		}
		if len(syllDict) > 512 {
			return nil, nil, fmt.Errorf("音节种类 %d 超过 9 位打包上限 512", len(syllDict))
		}
	}

	// 扣分表（原值 float64，逐位还原）
	// 扣分代码按 (扣分, Kind) 编：读的时候不用再推导 Kind。
	type penKind struct {
		penalty float64
		kind    string
	}
	penSet := map[penKind]bool{}
	for _, postings := range leg.index {
		for _, p := range postings {
			penSet[penKind{p.penalty, p.kind}] = true
		}
	}
	penalties := make([]penKind, 0, len(penSet))
	for p := range penSet {
		penalties = append(penalties, p)
	}
	sort.Slice(penalties, func(i, j int) bool {
		if penalties[i].penalty != penalties[j].penalty {
			return penalties[i].penalty < penalties[j].penalty
		}
		return penalties[i].kind < penalties[j].kind
	})
	if len(penalties) > 256 {
		return nil, nil, fmt.Errorf("扣分种类 %d 超过字节代码上限", len(penalties))
	}
	penCode := make(map[penKind]byte, len(penalties))
	for i, p := range penalties {
		penCode[p] = byte(i)
	}

	raw := make([][]byte, secCount)

	// ---- 词条段：words 前置编码 / weights varint / syllables 9位 / 位图 / 字数 ----
	var wordsBuf, weightsBuf bytes.Buffer
	type entryDirRaw struct {
		wordOff, wordsRawOff, weightsOff, syllableIdx uint32
	}
	var entryDirs []entryDirRaw
	var entryWordBlob bytes.Buffer
	syllableIdx := 0
	var syllBits bytes.Buffer
	var syllAcc uint32
	var syllNbits uint
	singleBitmap := make([]byte, (len(order)+7)/8)
	runeCounts := make([]byte, (len(order)+1)/2)
	var prevWord string
	for i, e := range order {
		if i%entryRestart == 0 {
			entryDirs = append(entryDirs, entryDirRaw{
				wordOff:     uint32(entryWordBlob.Len()),
				wordsRawOff: uint32(wordsBuf.Len()),
				weightsOff:  uint32(weightsBuf.Len()),
				syllableIdx: uint32(syllableIdx),
			})
			entryWordBlob.WriteString(e.Word)
			prevWord = ""
		}
		shared := commonPrefix(prevWord, e.Word)
		wordsBuf.WriteByte(byte(shared))
		wordsBuf.WriteByte(byte(len(e.Word) - shared))
		wordsBuf.WriteString(e.Word[shared:])
		prevWord = e.Word

		writeUvarint(&weightsBuf, uint64(e.Weight))
		if includeSyllables {
			writeUvarint(&weightsBuf, uint64(len(e.Syllables)))
			for _, s := range e.Syllables {
				syllAcc |= uint32(syllID[s]) << syllNbits
				syllNbits += 9
				for syllNbits >= 8 {
					syllBits.WriteByte(byte(syllAcc))
					syllAcc >>= 8
					syllNbits -= 8
				}
			}
			syllableIdx += len(e.Syllables)
		}
		if e.Single {
			singleBitmap[i/8] |= 1 << (uint(i) % 8)
		}
		rc := utf8.RuneCountInString(e.Word) - 1
		if i%2 == 0 {
			runeCounts[i/2] |= byte(rc)
		} else {
			runeCounts[i/2] |= byte(rc) << 4
		}
	}
	if syllNbits > 0 {
		syllBits.WriteByte(byte(syllAcc))
	}
	raw[secWords] = wordsBuf.Bytes()
	raw[secWeights] = weightsBuf.Bytes()
	if includeSyllables {
		raw[secSyllables] = syllBits.Bytes()
	}
	raw[secSingleBitmap] = singleBitmap
	raw[secRuneCounts] = runeCounts

	// ---- 索引段：keys 前置编码 / postings delta varint / penalties 字节 ----
	keys := make([]string, 0, len(leg.index))
	for k := range leg.index {
		keys = append(keys, k)
	}
	sort.Strings(keys)
	var keysBuf, postingsBuf, penaltiesBuf bytes.Buffer
	type keyDirRaw struct {
		keyOff, keysRawOff, postingsOff, postingIndex, basePrevID uint32
	}
	var keyDirs []keyDirRaw
	var keyBlob bytes.Buffer
	prevID := int64(0)
	postingIndex := 0
	var prevKey string
	for ki, key := range keys {
		postings := leg.index[key]
		if len(postings) > 255 {
			return nil, nil, fmt.Errorf("键 %s posting 数 %d 超过 255（TopPerKey 太大）", key, len(postings))
		}
		if ki%keyRestart == 0 {
			keyDirs = append(keyDirs, keyDirRaw{
				keyOff:       uint32(keyBlob.Len()),
				keysRawOff:   uint32(keysBuf.Len()),
				postingsOff:  uint32(postingsBuf.Len()),
				postingIndex: uint32(postingIndex),
				basePrevID:   uint32(prevID),
			})
			keyBlob.WriteString(key)
			prevKey = ""
		}
		shared := commonPrefix(prevKey, key)
		keysBuf.WriteByte(byte(shared))
		keysBuf.WriteByte(byte(len(key) - shared))
		keysBuf.WriteByte(byte(len(postings)))
		keysBuf.WriteString(key[shared:])
		prevKey = key
		for _, p := range postings {
			id := int64(newID[p.entry])
			writeUvarint(&postingsBuf, zigzagEncode(id-prevID))
			prevID = id
			penaltiesBuf.WriteByte(penCode[penKind{p.penalty, p.kind}])
			postingIndex++
		}
	}
	raw[secKeys] = keysBuf.Bytes()
	raw[secPostings] = postingsBuf.Bytes()
	raw[secPenalties] = penaltiesBuf.Bytes()

	// ---- bigram 段：按首字分组 ----
	type pair struct {
		second rune
		count  uint64
	}
	groups := map[rune][]pair{}
	for p, count := range leg.charBigram {
		runes := []rune(p)
		if len(runes) != 2 || count != math.Trunc(count) || count < 0 {
			return nil, nil, fmt.Errorf("bigram 计数异常 %q %v", p, count)
		}
		groups[runes[0]] = append(groups[runes[0]], pair{runes[1], uint64(count)})
	}
	firsts := make([]rune, 0, len(groups))
	for f := range groups {
		firsts = append(firsts, f)
	}
	sort.Slice(firsts, func(i, j int) bool { return firsts[i] < firsts[j] })
	var bigramBuf bytes.Buffer
	type bigramDirRaw struct {
		firstRune, rawOff, firstTotal, pairCount uint32
	}
	var bigramDirs []bigramDirRaw
	for _, f := range firsts {
		pairs := groups[f]
		sort.Slice(pairs, func(i, j int) bool { return pairs[i].second < pairs[j].second })
		firstTotal := leg.charFirst[f]
		if firstTotal != math.Trunc(firstTotal) || firstTotal > math.MaxUint32 {
			return nil, nil, fmt.Errorf("bigram 首字总量异常 %q %v", f, firstTotal)
		}
		bigramDirs = append(bigramDirs, bigramDirRaw{
			firstRune:  uint32(f),
			rawOff:     uint32(bigramBuf.Len()),
			firstTotal: uint32(firstTotal),
			pairCount:  uint32(len(pairs)),
		})
		prev := int64(0)
		for _, pr := range pairs {
			writeUvarint(&bigramBuf, uint64(int64(pr.second)-prev))
			writeUvarint(&bigramBuf, pr.count)
			prev = int64(pr.second)
		}
	}
	raw[secBigram] = bigramBuf.Bytes()

	// ---- 目录段 ----
	var dirBuf bytes.Buffer
	le := binary.LittleEndian
	writeU32 := func(v uint32) {
		var b [4]byte
		le.PutUint32(b[:], v)
		dirBuf.Write(b[:])
	}
	writeU32(uint32(len(penalties)))
	kindCode := map[string]byte{"exact": 0, "fuzzy": 1, "jianpin": 2}
	for _, p := range penalties {
		var b [8]byte
		le.PutUint64(b[:], math.Float64bits(p.penalty))
		dirBuf.Write(b[:])
		dirBuf.WriteByte(kindCode[p.kind])
	}
	writeU32(uint32(len(syllDict)))
	off := 0
	for _, s := range syllDict {
		writeU32(uint32(off))
		off += len(s)
	}
	writeU32(uint32(off))
	for _, s := range syllDict {
		dirBuf.WriteString(s)
	}
	writeU32(uint32(len(keyDirs)))
	for _, d := range keyDirs {
		writeU32(d.keyOff)
		writeU32(d.keysRawOff)
		writeU32(d.postingsOff)
		writeU32(d.postingIndex)
		writeU32(d.basePrevID)
	}
	writeU32(uint32(keyBlob.Len()))
	dirBuf.Write(keyBlob.Bytes())
	writeU32(uint32(len(entryDirs)))
	for _, d := range entryDirs {
		writeU32(d.wordOff)
		writeU32(d.wordsRawOff)
		writeU32(d.weightsOff)
		writeU32(d.syllableIdx)
	}
	writeU32(uint32(entryWordBlob.Len()))
	dirBuf.Write(entryWordBlob.Bytes())
	writeU32(uint32(len(bigramDirs)))
	for _, d := range bigramDirs {
		writeU32(d.firstRune)
		writeU32(d.rawOff)
		writeU32(d.firstTotal)
		writeU32(d.pairCount)
	}
	raw[secDirectory] = dirBuf.Bytes()

	// ---- 组装文件：头部 + 块表 + 各段分块压缩 ----
	compressed := [secCount]bool{
		secKeys: true, secPostings: true, secPenalties: true,
		secWords: true, secWeights: true, secSyllables: true,
		secBigram: true,
		// 位图/字数/目录不压缩：小且随机访问频繁
	}
	type blockData struct {
		data      []byte
		rawLen    int
		storedRaw bool
	}
	sectionBlocks := make([][]blockData, secCount)
	stats := &BuildStats{
		EntryCount:   len(order),
		KeyCount:     len(keys),
		PostingCount: postingIndex,
	}
	totalBlocks := 0
	for i := 0; i < secCount; i++ {
		compTotal := 0
		for start := 0; start < len(raw[i]); start += blockRawSize {
			end := start + blockRawSize
			if end > len(raw[i]) {
				end = len(raw[i])
			}
			chunk := raw[i][start:end]
			bd := blockData{data: chunk, rawLen: len(chunk), storedRaw: true}
			if compressed[i] {
				var buf bytes.Buffer
				w, _ := flate.NewWriter(&buf, flate.BestCompression)
				_, _ = w.Write(chunk)
				_ = w.Close()
				if buf.Len() < len(chunk) {
					bd = blockData{data: buf.Bytes(), rawLen: len(chunk)}
				}
			}
			sectionBlocks[i] = append(sectionBlocks[i], bd)
			compTotal += len(bd.data)
			totalBlocks++
		}
		stats.Sections = append(stats.Sections, SectionStat{
			Name: sectionNames[i], Raw: len(raw[i]), Compressed: compTotal,
		})
	}

	header := make([]byte, headerSize)
	copy(header[0:4], compactMagic)
	le.PutUint16(header[4:6], compactVersion)
	var flags uint16
	if includeSyllables {
		flags |= 1
	}
	le.PutUint16(header[6:8], flags)
	le.PutUint32(header[8:12], uint32(len(order)))
	le.PutUint32(header[12:16], uint32(len(keys)))
	le.PutUint32(header[16:20], uint32(postingIndex))
	le.PutUint32(header[20:24], uint32(leg.maxKeyLen))
	le.PutUint64(header[24:32], math.Float64bits(leg.totalWordW))
	le.PutUint64(header[32:40], math.Float64bits(leg.totalSingleW))
	le.PutUint32(header[40:44], secCount)
	le.PutUint32(header[44:48], blockRawSize)

	// 段数据偏移：头部 + 块表之后依次排
	dataOff := headerSize + totalBlocks*16
	sectionOffsets := make([]uint64, secCount)
	sectionCompLens := make([]uint64, secCount)
	for i := 0; i < secCount; i++ {
		sectionOffsets[i] = uint64(dataOff)
		for _, bd := range sectionBlocks[i] {
			dataOff += len(bd.data)
			sectionCompLens[i] += uint64(len(bd.data))
		}
	}
	off = 48
	for i := 0; i < secCount; i++ {
		le.PutUint64(header[off:], sectionOffsets[i])
		le.PutUint64(header[off+8:], sectionCompLens[i])
		le.PutUint64(header[off+16:], uint64(len(raw[i])))
		if compressed[i] {
			le.PutUint32(header[off+24:], 1)
		}
		off += 28
	}

	var out bytes.Buffer
	out.Write(header)
	// 块表
	for i := 0; i < secCount; i++ {
		blockOff := sectionOffsets[i]
		for _, bd := range sectionBlocks[i] {
			var b [16]byte
			le.PutUint64(b[0:], blockOff)
			compLen := uint32(len(bd.data))
			if bd.storedRaw {
				compLen |= 1 << 31
			}
			le.PutUint32(b[8:], compLen)
			le.PutUint32(b[12:], uint32(bd.rawLen))
			out.Write(b[:])
			blockOff += uint64(len(bd.data))
		}
	}
	for i := 0; i < secCount; i++ {
		for _, bd := range sectionBlocks[i] {
			out.Write(bd.data)
		}
	}
	data := out.Bytes()
	stats.FileSize = len(data)
	return data, stats, nil
}

func commonPrefix(a, b string) int {
	n := len(a)
	if len(b) < n {
		n = len(b)
	}
	i := 0
	for i < n && a[i] == b[i] {
		i++
	}
	return i
}

func writeUvarint(buf *bytes.Buffer, v uint64) {
	var tmp [binary.MaxVarintLen64]byte
	n := binary.PutUvarint(tmp[:], v)
	buf.Write(tmp[:n])
}
