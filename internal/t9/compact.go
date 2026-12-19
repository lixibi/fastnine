package t9

import (
	"bytes"
	"compress/flate"
	"container/list"
	"encoding/binary"
	"fmt"
	"io"
	"math"
	"os"
	"sort"
)

// 紧凑词库格式（第五版瘦词库，离线编译见 compact_build.go）：
//
// 目标是进 iOS 键盘扩展：内存上限几十 MB、冷启动要快。旧版 YAML
// 解析建 map 索引要约 8 秒、堆约 300MB；紧凑版把同一份索引
// （键、posting 顺序、扣分、词频、字搭配统计全部无损）序列化成
// 单个二进制文件，运行时 mmap 只读 + 分块解压缓存：
// 打开只解析头部与目录（毫秒级），常驻是目录 + 有界块缓存。
//
// 格式要点（全部小端，与主机字节序无关，iOS arm64 直接读）：
//   - 词条按词排序编号：词前置编码（front-coding），权重 varint，
//     拼音音节 ID 9 位打包（可选段，键盘版可剥掉省约 1.2MB），
//     单字标记位图。按词排序顺带让 LookupWord 二分查找免费。
//   - 索引键排序后前置编码，每键带 posting 数；posting 是
//     entryID 的 zigzag delta varint 流 + 独立的扣分代码字节流
//     （扣分按 (原值, Kind) 编表，float64 逐位还原）。
//   - 字搭配 bigram 按首字分组：次字 delta varint + 计数 varint。
//   - 各段切 2KB 原始块逐块 flate 压缩，随机访问只解压命中的块，
//     LRU 缓存封顶（4096 块 ≈ 8MB，实测解码延迟与旧版同量级）。
//     不用 mmap 时整文件读入内存也只有文件大小（约 13MB），
//     仍在预算内；不用引 x/sys，
//     mmap 走标准库 syscall（linux/darwin/ios），失败自动回退读文件。
//
// 行为一致性：posting 顺序、扣分、词频、bigram 计数全部原样保存，
// 解码分数与旧版逐位一致（评测对拍见 eval/results.md 第五版）。

const (
	compactMagic   = "T9LX"
	compactVersion = 1
	headerSize     = 512
	blockRawSize   = 2048 // 构建默认块大小，实际值存文件头
	keyRestart     = 128  // 每 128 个键一个前置编码重启点
	entryRestart   = 64   // 每 64 个词条一个重启点
	blockCacheCap  = 1024 // 块缓存上限（块数），1024×2KB ≈ 2MB（键盘扩展内存紧）
	infoCacheCap   = 8192
)

// 段编号
const (
	secKeys = iota
	secPostings
	secPenalties
	secWords
	secWeights
	secSyllables
	secSingleBitmap
	secRuneCounts
	secBigram
	secDirectory
	secCount
)

var sectionNames = [secCount]string{
	"keys", "postings", "penalties", "words", "weights",
	"syllables", "singleBitmap", "runeCounts", "bigram", "directory",
}

type sectionInfo struct {
	offset     uint64
	compLen    uint64
	rawLen     uint64
	compressed bool
}

type blockInfo struct {
	compOff   uint64
	compLen   uint32
	rawLen    uint32
	storedRaw bool
}

type keyDirEntry struct {
	restartKey   string
	keysRawOff   uint32
	postingsOff  uint32
	postingIndex uint32
	basePrevID   uint32
}

type entryDirEntry struct {
	restartWord string
	wordsRawOff uint32
	weightsOff  uint32
	syllableIdx uint32
}

type bigramDirEntry struct {
	firstRune  rune
	rawOff     uint32
	firstTotal uint32
	pairCount  uint32
}

type compactLexicon struct {
	data     []byte
	mmapData []byte // 非空时 Close 要 Munmap
	sections [secCount]sectionInfo
	blocks   [secCount][]blockInfo

	entryCount   int
	keyCount     int
	postingCount int
	maxKeyLen    int
	totalWordW   float64
	totalSingleW float64
	hasSyllables bool

	penalties    []float64
	penaltyKinds []string
	blockSize    int
	syllableDict []string
	keyDir       []keyDirEntry
	entryDir     []entryDirEntry
	bigramDir    []bigramDirEntry

	// 非并发安全：解码单线程（打分器缓存同样如此），键盘扩展也是单线程。
	cache     map[uint64]*list.Element
	cacheList *list.List // front = 最近使用
	infoCache map[uint32]entryInfo
}

type cacheItem struct {
	key  uint64
	data []byte
}

// OpenCompactLexicon 打开离线编译的紧凑词库文件（cmd/buildlex 产物）。
// 优先 mmap 只读（不占堆），失败回退整文件读入。
func OpenCompactLexicon(path string) (*Lexicon, error) {
	data, mapped, err := mmapFile(path)
	source := "compact-mmap"
	if err != nil {
		data, err = os.ReadFile(path)
		if err != nil {
			return nil, err
		}
		mapped = nil
		source = "compact-memory"
	}
	lx, err := loadCompactBytes(data)
	if err != nil {
		if mapped != nil {
			_ = munmapFile(mapped)
		}
		return nil, err
	}
	lx.Source = source
	if mapped != nil {
		lx.backend.(*compactLexicon).mmapData = mapped
	}
	return lx, nil
}

// LoadCompactBytes 从内存字节解析紧凑词库（键盘扩展走 nsgo
// ReadAsset 拿到 []byte 时的回退路径；data 会被词库长期引用，
// 调用方不要再改它。堆上多占整个文件大小，能 mmap 就别用这个）。
func LoadCompactBytes(data []byte) (*Lexicon, error) {
	lx, err := loadCompactBytes(data)
	if err != nil {
		return nil, err
	}
	lx.Source = "compact-bytes"
	return lx, nil
}

func loadCompactBytes(data []byte) (*Lexicon, error) {
	if len(data) < headerSize {
		return nil, fmt.Errorf("紧凑词库太短: %d 字节", len(data))
	}
	if string(data[0:4]) != compactMagic {
		return nil, fmt.Errorf("紧凑词库魔数不对: %q", data[0:4])
	}
	le := binary.LittleEndian
	version := le.Uint16(data[4:6])
	if version != compactVersion {
		return nil, fmt.Errorf("紧凑词库版本 %d 不支持（期望 %d）", version, compactVersion)
	}
	flags := le.Uint16(data[6:8])
	c := &compactLexicon{
		data:         data,
		entryCount:   int(le.Uint32(data[8:12])),
		keyCount:     int(le.Uint32(data[12:16])),
		postingCount: int(le.Uint32(data[16:20])),
		maxKeyLen:    int(le.Uint32(data[20:24])),
		totalWordW:   math.Float64frombits(le.Uint64(data[24:32])),
		totalSingleW: math.Float64frombits(le.Uint64(data[32:40])),
		hasSyllables: flags&1 != 0,
		cache:        make(map[uint64]*list.Element),
		cacheList:    list.New(),
		infoCache:    make(map[uint32]entryInfo),
	}
	c.blockSize = int(le.Uint32(data[44:48]))
	if c.blockSize <= 0 {
		c.blockSize = blockRawSize
	}
	secCountInFile := int(le.Uint32(data[40:44]))
	if secCountInFile != secCount {
		return nil, fmt.Errorf("紧凑词库段数 %d 不对（期望 %d）", secCountInFile, secCount)
	}
	off := 48
	for i := 0; i < secCount; i++ {
		c.sections[i] = sectionInfo{
			offset:     le.Uint64(data[off:]),
			compLen:    le.Uint64(data[off+8:]),
			rawLen:     le.Uint64(data[off+16:]),
			compressed: le.Uint32(data[off+24:]) != 0,
		}
		off += 28
		if c.sections[i].offset+c.sections[i].compLen > uint64(len(data)) {
			return nil, fmt.Errorf("紧凑词库段 %s 越界", sectionNames[i])
		}
	}
	// 块表紧跟头部
	pos := headerSize
	for i := 0; i < secCount; i++ {
		sec := c.sections[i]
		nBlocks := 0
		if sec.rawLen > 0 {
			nBlocks = int((sec.rawLen + uint64(c.blockSize) - 1) / uint64(c.blockSize))
		}
		c.blocks[i] = make([]blockInfo, nBlocks)
		for b := 0; b < nBlocks; b++ {
			if pos+16 > len(data) {
				return nil, fmt.Errorf("紧凑词库块表截断")
			}
			compLen := le.Uint32(data[pos+8:])
			c.blocks[i][b] = blockInfo{
				compOff:   le.Uint64(data[pos:]),
				compLen:   compLen &^ (1 << 31),
				rawLen:    le.Uint32(data[pos+12:]),
				storedRaw: compLen&(1<<31) != 0,
			}
			pos += 16
		}
	}
	if err := c.parseDirectory(); err != nil {
		return nil, err
	}
	return &Lexicon{
		backend:      c,
		EntryCount:   c.entryCount,
		KeyCount:     c.keyCount,
		PostingCount: c.postingCount,
		MaxKeyLen:    c.maxKeyLen,
		TotalWordW:   c.totalWordW,
		TotalSingleW: c.totalSingleW,
		HasSyllables: c.hasSyllables,
		Source:       "compact-memory",
	}, nil
}

// parseDirectory 解析目录段（扣分表/音节表/三张重启目录）到堆上。
func (c *compactLexicon) parseDirectory() error {
	raw, err := c.readRange(secDirectory, 0, int(c.sections[secDirectory].rawLen))
	if err != nil {
		return err
	}
	r := &byteReader{b: raw}
	le := binary.LittleEndian
	readU32 := func() uint32 { v := le.Uint32(r.b[r.pos:]); r.pos += 4; return v }

	nPen := int(readU32())
	c.penalties = make([]float64, nPen)
	c.penaltyKinds = make([]string, nPen)
	kindNames := []string{"exact", "fuzzy", "jianpin"}
	for i := range c.penalties {
		c.penalties[i] = math.Float64frombits(le.Uint64(r.b[r.pos:]))
		r.pos += 8
		c.penaltyKinds[i] = kindNames[r.b[r.pos]]
		r.pos++
	}
	nSyll := int(readU32())
	syllOffs := make([]uint32, nSyll+1)
	for i := range syllOffs {
		syllOffs[i] = readU32()
	}
	syllBlob := r.b[r.pos : r.pos+int(syllOffs[nSyll])]
	r.pos += int(syllOffs[nSyll])
	c.syllableDict = make([]string, nSyll)
	for i := 0; i < nSyll; i++ {
		c.syllableDict[i] = string(syllBlob[syllOffs[i]:syllOffs[i+1]])
	}

	// keyDir: 记录数组 + 重启键 blob（偏移在记录里）
	nKeyDir := int(readU32())
	type rawKeyDir struct{ keyOff, keysRawOff, postingsOff, postingIndex, basePrevID uint32 }
	rawKD := make([]rawKeyDir, nKeyDir)
	for i := range rawKD {
		rawKD[i] = rawKeyDir{readU32(), readU32(), readU32(), readU32(), readU32()}
	}
	keyBlobLen := int(readU32())
	keyBlob := r.b[r.pos : r.pos+keyBlobLen]
	r.pos += keyBlobLen
	c.keyDir = make([]keyDirEntry, nKeyDir)
	for i, d := range rawKD {
		end := keyBlobLen
		if i+1 < nKeyDir {
			end = int(rawKD[i+1].keyOff)
		}
		c.keyDir[i] = keyDirEntry{
			restartKey:   string(keyBlob[d.keyOff:end]),
			keysRawOff:   d.keysRawOff,
			postingsOff:  d.postingsOff,
			postingIndex: d.postingIndex,
			basePrevID:   d.basePrevID,
		}
	}

	nEntryDir := int(readU32())
	type rawEntryDir struct{ wordOff, wordsRawOff, weightsOff, syllableIdx uint32 }
	rawED := make([]rawEntryDir, nEntryDir)
	for i := range rawED {
		rawED[i] = rawEntryDir{readU32(), readU32(), readU32(), readU32()}
	}
	wordBlobLen := int(readU32())
	wordBlob := r.b[r.pos : r.pos+wordBlobLen]
	r.pos += wordBlobLen
	c.entryDir = make([]entryDirEntry, nEntryDir)
	for i, d := range rawED {
		end := wordBlobLen
		if i+1 < nEntryDir {
			end = int(rawED[i+1].wordOff)
		}
		c.entryDir[i] = entryDirEntry{
			restartWord: string(wordBlob[d.wordOff:end]),
			wordsRawOff: d.wordsRawOff,
			weightsOff:  d.weightsOff,
			syllableIdx: d.syllableIdx,
		}
	}

	nBigram := int(readU32())
	c.bigramDir = make([]bigramDirEntry, nBigram)
	for i := range c.bigramDir {
		c.bigramDir[i] = bigramDirEntry{
			firstRune:  rune(readU32()),
			rawOff:     readU32(),
			firstTotal: readU32(),
			pairCount:  readU32(),
		}
	}
	if r.pos > len(r.b) {
		return fmt.Errorf("紧凑词库目录段截断")
	}
	return nil
}

type byteReader struct {
	b   []byte
	pos int
}

// block 取一段的一块原始数据（解压 + LRU 缓存）。
func (c *compactLexicon) block(sec, idx int) ([]byte, error) {
	key := uint64(sec)<<32 | uint64(idx)
	if el, ok := c.cache[key]; ok {
		c.cacheList.MoveToFront(el)
		return el.Value.(cacheItem).data, nil
	}

	bi := c.blocks[sec][idx]
	comp := c.data[bi.compOff : bi.compOff+uint64(bi.compLen)]
	var raw []byte
	if bi.storedRaw || !c.sections[sec].compressed {
		raw = comp
	} else {
		fr := flate.NewReader(bytes.NewReader(comp))
		var err error
		raw, err = io.ReadAll(fr)
		fr.Close()
		if err != nil {
			return nil, fmt.Errorf("解压段 %s 块 %d: %w", sectionNames[sec], idx, err)
		}
		if uint32(len(raw)) != bi.rawLen {
			return nil, fmt.Errorf("段 %s 块 %d 解压长度 %d != %d", sectionNames[sec], idx, len(raw), bi.rawLen)
		}
	}

	el := c.cacheList.PushFront(cacheItem{key: key, data: raw})
	c.cache[key] = el
	for c.cacheList.Len() > blockCacheCap {
		back := c.cacheList.Back()
		delete(c.cache, back.Value.(cacheItem).key)
		c.cacheList.Remove(back)
	}
	return raw, nil
}

// readRange 读一段内 [off, off+n) 原始字节（跨块时拷贝拼装）。
func (c *compactLexicon) readRange(sec int, off, n int) ([]byte, error) {
	if n == 0 || off >= int(c.sections[sec].rawLen) {
		return nil, nil
	}
	if off+n > int(c.sections[sec].rawLen) {
		n = int(c.sections[sec].rawLen) - off // 钳到段尾，调用方按短读处理
	}
	blockIdx := off / c.blockSize
	within := off % c.blockSize
	blk, err := c.block(sec, blockIdx)
	if err != nil {
		return nil, err
	}
	if within+n <= len(blk) {
		return blk[within : within+n], nil
	}
	out := make([]byte, 0, n)
	for len(out) < n {
		blk, err := c.block(sec, (off+len(out))/c.blockSize)
		if err != nil {
			return nil, err
		}
		start := (off + len(out)) % c.blockSize
		take := len(blk) - start
		if take > n-len(out) {
			take = n - len(out)
		}
		if take <= 0 {
			break
		}
		out = append(out, blk[start:start+take]...)
	}
	return out, nil
}

func (c *compactLexicon) byteAt(sec, off int) byte {
	b, err := c.readRange(sec, off, 1)
	if err != nil || len(b) == 0 {
		return 0
	}
	return b[0]
}

// sectionReader 段内顺序读（跨块自动续）。
type sectionReader struct {
	c         *compactLexicon
	sec       int
	pos       int64
	block     []byte
	blockFrom int64 // block 对应的段内起始偏移
}

func (c *compactLexicon) readerAt(sec int, off uint32) *sectionReader {
	return &sectionReader{c: c, sec: sec, pos: int64(off), blockFrom: -1}
}

func (r *sectionReader) refill() error {
	idx := int(r.pos) / r.c.blockSize
	blk, err := r.c.block(r.sec, idx)
	if err != nil {
		return err
	}
	r.block = blk
	r.blockFrom = int64(idx * r.c.blockSize)
	return nil
}

func (r *sectionReader) ReadByte() (byte, error) {
	within := r.pos - r.blockFrom
	if within < 0 || within >= int64(len(r.block)) {
		if err := r.refill(); err != nil {
			return 0, err
		}
		within = r.pos - r.blockFrom
		if within >= int64(len(r.block)) {
			return 0, io.EOF
		}
	}
	r.pos++
	return r.block[within], nil
}

func (r *sectionReader) readFull(buf []byte) error {
	for len(buf) > 0 {
		within := r.pos - r.blockFrom
		if within < 0 || within >= int64(len(r.block)) {
			if err := r.refill(); err != nil {
				return err
			}
			within = r.pos - r.blockFrom
			if within >= int64(len(r.block)) {
				return io.EOF
			}
		}
		n := copy(buf, r.block[within:])
		r.pos += int64(n)
		buf = buf[n:]
	}
	return nil
}

func (r *sectionReader) uvarint() uint64 {
	// 直接在块切片上解码，避免 binary.ReadUvarint 的逐字节接口调用。
	var v uint64
	var shift uint
	for {
		within := r.pos - r.blockFrom
		if within < 0 || within >= int64(len(r.block)) {
			if err := r.refill(); err != nil {
				return v
			}
			within = r.pos - r.blockFrom
			if within >= int64(len(r.block)) {
				return v
			}
		}
		// 块内剩余字节足够时走快速路径
		if avail := int64(len(r.block)) - within; avail >= 10 {
			b := r.block[within : within+10]
			for i := 0; i < 10; i++ {
				c := b[i]
				v |= uint64(c&0x7f) << shift
				if c < 0x80 {
					r.pos += int64(i + 1)
					return v
				}
				shift += 7
			}
			return v
		}
		c := r.block[within]
		r.pos++
		v |= uint64(c&0x7f) << shift
		if c < 0x80 {
			return v
		}
		shift += 7
	}
}

// lookupPostings 二分重启目录 + 段内扫描前置编码键。
func (c *compactLexicon) lookupPostings(digits string, buf []Posting) []Posting {
	if len(c.keyDir) == 0 || digits == "" {
		return buf
	}
	seg := sort.Search(len(c.keyDir), func(i int) bool {
		return c.keyDir[i].restartKey > digits
	}) - 1
	if seg < 0 {
		return buf
	}
	dir := c.keyDir[seg]
	kr := c.readerAt(secKeys, dir.keysRawOff)
	segKeys := keyRestart
	if rem := c.keyCount - seg*keyRestart; rem < segKeys {
		segKeys = rem
	}
	var cur []byte
	var suffixBuf [128]byte
	skipPostings := 0
	foundCount := -1
	for i := 0; i < segKeys; i++ {
		shared, _ := kr.ReadByte()
		suffixLen, _ := kr.ReadByte()
		count, _ := kr.ReadByte()
		suffix := suffixBuf[:suffixLen]
		_ = kr.readFull(suffix)
		cur = append(cur[:shared], suffix...)
		cmp := bytes.Compare(cur, []byte(digits))
		if cmp == 0 {
			foundCount = int(count)
			break
		}
		if cmp > 0 {
			return buf
		}
		skipPostings += int(count)
	}
	if foundCount < 0 {
		return buf
	}
	pr := c.readerAt(secPostings, dir.postingsOff)
	prevID := int64(dir.basePrevID)
	for i := 0; i < skipPostings; i++ {
		zz := pr.uvarint()
		prevID += zigzagDecode(zz)
	}
	postingIndex := int(dir.postingIndex) + skipPostings
	penReader := c.readerAt(secPenalties, uint32(postingIndex))
	for i := 0; i < foundCount; i++ {
		zz := pr.uvarint()
		prevID += zigzagDecode(zz)
		id := uint32(prevID)
		code, _ := penReader.ReadByte()
		buf = append(buf, Posting{EntryID: id, Penalty: c.penalties[code], Kind: c.penaltyKinds[code]})
	}
	return buf
}

// runeCount 词条字数（4 位打包段，字数-1，支持 1~16 字；
// Kind 推导与打分用，避免为数字数解码整个词条）。
func (c *compactLexicon) runeCount(id uint32) int {
	b := c.byteAt(secRuneCounts, int(id)/2)
	if id%2 == 1 {
		b >>= 4
	}
	return int(b&0xf) + 1
}

func zigzagDecode(v uint64) int64 {
	return int64(v>>1) ^ -int64(v&1)
}

func zigzagEncode(d int64) uint64 {
	return uint64(d<<1) ^ uint64(d>>63)
}

// decodeEntrySegment 解码词条所在重启段，返回目标词条信息与段内它之前的音节数之和。
func (c *compactLexicon) decodeEntrySegment(id uint32) (entryInfo, int, int) {
	seg := int(id) / entryRestart
	within := int(id) % entryRestart
	dir := c.entryDir[seg]
	wr := c.readerAt(secWords, dir.wordsRawOff)
	vr := c.readerAt(secWeights, dir.weightsOff)
	var cur []byte
	var suffixBuf [128]byte
	var info entryInfo
	syllBefore, syllCount := 0, 0
	for i := 0; i <= within; i++ {
		shared, _ := wr.ReadByte()
		suffixLen, _ := wr.ReadByte()
		suffix := suffixBuf[:suffixLen]
		_ = wr.readFull(suffix)
		cur = append(cur[:shared], suffix...)
		weight := int(vr.uvarint())
		sc := 0
		if c.hasSyllables {
			sc = int(vr.uvarint())
		}
		if i < within {
			syllBefore += sc
			continue
		}
		word := string(cur)
		info = entryInfo{
			word:      word,
			weight:    weight,
			single:    c.byteAt(secSingleBitmap, int(id)/8)>>(uint(id)%8)&1 == 1,
			runeCount: c.runeCount(id),
		}
		syllCount = sc
	}
	return info, syllBefore, syllCount
}

func (c *compactLexicon) entryInfo(id uint32) entryInfo {
	if info, ok := c.infoCache[id]; ok {
		return info
	}
	info, _, _ := c.decodeEntrySegment(id)
	if len(c.infoCache) >= infoCacheCap {
		c.infoCache = make(map[uint32]entryInfo)
	}
	c.infoCache[id] = info
	return info
}

func (c *compactLexicon) entry(id uint32) Entry {
	info, syllBefore, syllCount := c.decodeEntrySegment(id)
	e := Entry{ID: id, Word: info.word, Weight: info.weight, Single: info.single}
	if c.hasSyllables && syllCount > 0 {
		seg := int(id) / entryRestart
		startIdx := int(c.entryDir[seg].syllableIdx) + syllBefore
		e.Syllables = c.readSyllables(startIdx, syllCount)
	}
	return e
}

// readSyllables 读 9 位打包的音节 ID 序列。
func (c *compactLexicon) readSyllables(startIdx, count int) []string {
	bitPos := startIdx * 9
	bytePos := bitPos / 8
	nBytes := (bitPos%8+count*9+7)/8 + 1
	raw, err := c.readRange(secSyllables, bytePos, nBytes)
	if err != nil {
		return nil
	}
	if len(raw) < nBytes { // 段尾补零（9 位打包的填充位）
		raw = append(append([]byte{}, raw...), make([]byte, nBytes-len(raw))...)
	}
	out := make([]string, count)
	for i := 0; i < count; i++ {
		p := bitPos%8 + i*9
		v := uint32(raw[p/8]) | uint32(raw[p/8+1])<<8 | uint32(raw[p/8+2])<<16
		sid := (v >> uint(p%8)) & 0x1ff
		if int(sid) < len(c.syllableDict) {
			out[i] = c.syllableDict[sid]
		}
	}
	return out
}

func (c *compactLexicon) entries() []*Entry {
	out := make([]*Entry, 0, c.entryCount)
	wr := c.readerAt(secWords, 0)
	vr := c.readerAt(secWeights, 0)
	var cur []byte
	var suffixBuf [128]byte
	syllIdx := 0
	for id := 0; id < c.entryCount; id++ {
		shared, _ := wr.ReadByte()
		suffixLen, _ := wr.ReadByte()
		suffix := suffixBuf[:suffixLen]
		_ = wr.readFull(suffix)
		cur = append(cur[:shared], suffix...)
		weight := int(vr.uvarint())
		sc := 0
		if c.hasSyllables {
			sc = int(vr.uvarint())
		}
		e := &Entry{
			ID:     uint32(id),
			Word:   string(cur),
			Weight: weight,
			Single: c.byteAt(secSingleBitmap, id/8)>>(uint(id)%8)&1 == 1,
		}
		if c.hasSyllables && sc > 0 {
			e.Syllables = c.readSyllables(syllIdx, sc)
		}
		syllIdx += sc
		out = append(out, e)
	}
	return out
}

func (c *compactLexicon) lookupWord(word string) (Entry, bool) {
	if len(c.entryDir) == 0 {
		return Entry{}, false
	}
	seg := sort.Search(len(c.entryDir), func(i int) bool {
		return c.entryDir[i].restartWord > word
	}) - 1
	if seg < 0 {
		return Entry{}, false
	}
	dir := c.entryDir[seg]
	wr := c.readerAt(secWords, dir.wordsRawOff)
	vr := c.readerAt(secWeights, dir.weightsOff)
	var cur []byte
	var suffixBuf [128]byte
	syllIdx := int(dir.syllableIdx)
	var best *Entry
	for id := seg * entryRestart; id < c.entryCount; id++ {
		shared, _ := wr.ReadByte()
		suffixLen, _ := wr.ReadByte()
		suffix := suffixBuf[:suffixLen]
		_ = wr.readFull(suffix)
		cur = append(cur[:shared], suffix...)
		weight := int(vr.uvarint())
		sc := 0
		if c.hasSyllables {
			sc = int(vr.uvarint())
		}
		w := string(cur)
		if w > word {
			break
		}
		if w == word {
			e := Entry{
				ID:     uint32(id),
				Word:   w,
				Weight: weight,
				Single: c.byteAt(secSingleBitmap, id/8)>>(uint(id)%8)&1 == 1,
			}
			if c.hasSyllables && sc > 0 {
				e.Syllables = c.readSyllables(syllIdx, sc)
			}
			// 同词条目在段内按 YAML 原序排列：只在权重严格更大时替换，
			// 与旧版 byWord 的取舍逐项一致。
			if best == nil || weight > best.Weight {
				cp := e
				best = &cp
			}
		}
		syllIdx += sc
	}
	if best == nil {
		return Entry{}, false
	}
	return *best, true
}

func (c *compactLexicon) bigram(first, second rune) (float64, float64, bool) {
	i := sort.Search(len(c.bigramDir), func(i int) bool {
		return c.bigramDir[i].firstRune >= first
	})
	if i >= len(c.bigramDir) || c.bigramDir[i].firstRune != first {
		return 0, 0, false
	}
	dir := c.bigramDir[i]
	r := c.readerAt(secBigram, dir.rawOff)
	prev := int64(0)
	for n := 0; n < int(dir.pairCount); n++ {
		delta := r.uvarint()
		count := r.uvarint()
		prev += int64(delta)
		if rune(prev) == second {
			return float64(count), float64(dir.firstTotal), true
		}
		if rune(prev) > second {
			break
		}
	}
	return 0, float64(dir.firstTotal), false
}

func (c *compactLexicon) close() error {
	if c.mmapData != nil {
		err := munmapFile(c.mmapData)
		c.mmapData = nil
		return err
	}
	return nil
}

// iterateIndex 顺序遍历全部键与 posting（测试对拍用）。
func (c *compactLexicon) iterateIndex(fn func(key string, postings []Posting) bool) {
	kr := c.readerAt(secKeys, 0)
	pr := c.readerAt(secPostings, 0)
	var cur []byte
	var suffixBuf [128]byte
	prevID := int64(0)
	postingIndex := 0
	for ki := 0; ki < c.keyCount; ki++ {
		shared, _ := kr.ReadByte()
		suffixLen, _ := kr.ReadByte()
		count, _ := kr.ReadByte()
		suffix := suffixBuf[:suffixLen]
		_ = kr.readFull(suffix)
		cur = append(cur[:shared], suffix...)
		postings := make([]Posting, 0, count)
		for i := 0; i < int(count); i++ {
			prevID += zigzagDecode(pr.uvarint())
			id := uint32(prevID)
			code := c.byteAt(secPenalties, postingIndex)
			postingIndex++
			postings = append(postings, Posting{EntryID: id, Penalty: c.penalties[code], Kind: c.penaltyKinds[code]})
		}
		if !fn(string(cur), postings) {
			return
		}
	}
}
