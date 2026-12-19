package t9

import (
	"encoding/binary"
	"encoding/json"
	"fmt"
	"math"
	"os"
	"sync"
)

// 神经重排模型：houko/pinyin-ime-reranker-4M 的纯 Go 推理实现。
// 格式见上游 docs/format.md：safetensors、int8 按输出行对称量化、
// 权重绑定（输出投影复用 tok.weight）、Pre-LN 因果注意力、
// GELU 用精确 erf 形式。
//
// 内存策略：int8 矩阵保持 int8 常驻，不展开成 float32（展开要 24.5MB）；
// 只有 bias / LayerNorm / 位置嵌入 / scale 是 float32（占比很小）。
// 常驻约等于文件大小（4.5MB）加词表映射。iOS 上可改 mmap 只读映射
// 文件、int8 切片直接指过去，连这份拷贝都省掉。

type qmatrix struct {
	rows, cols int
	data       []int8 // 行主序
	scale      []float32
	fdata      []float32 // 可选：展开的 float32（Dequantize 后），与 data 二选一
}

// dotRow 单行点积。reslice + 末元素提示消 bounds check（实测快约 1.6 倍）；
// 累加顺序与初版一致（8 累加器树形合并），分数逐位不变。
func (m *qmatrix) dotRow(row int, x []float32) float32 {
	cols := m.cols
	x = x[:cols]
	_ = x[cols-1]
	if m.fdata != nil {
		w := m.fdata[row*cols : row*cols+cols]
		_ = w[cols-1]
		var s0, s1, s2, s3, s4, s5, s6, s7 float32
		i := 0
		for ; i+8 <= cols; i += 8 {
			s0 += x[i] * w[i]
			s1 += x[i+1] * w[i+1]
			s2 += x[i+2] * w[i+2]
			s3 += x[i+3] * w[i+3]
			s4 += x[i+4] * w[i+4]
			s5 += x[i+5] * w[i+5]
			s6 += x[i+6] * w[i+6]
			s7 += x[i+7] * w[i+7]
		}
		s := ((s0 + s1) + (s2 + s3)) + ((s4 + s5) + (s6 + s7))
		for ; i < cols; i++ {
			s += x[i] * w[i]
		}
		return s
	}
	w := m.data[row*cols : row*cols+cols]
	_ = w[cols-1]
	var s0, s1, s2, s3, s4, s5, s6, s7 float32
	i := 0
	for ; i+8 <= cols; i += 8 {
		s0 += x[i] * float32(w[i])
		s1 += x[i+1] * float32(w[i+1])
		s2 += x[i+2] * float32(w[i+2])
		s3 += x[i+3] * float32(w[i+3])
		s4 += x[i+4] * float32(w[i+4])
		s5 += x[i+5] * float32(w[i+5])
		s6 += x[i+6] * float32(w[i+6])
		s7 += x[i+7] * float32(w[i+7])
	}
	s := ((s0 + s1) + (s2 + s3)) + ((s4 + s5) + (s6 + s7))
	for ; i < cols; i++ {
		s += x[i] * float32(w[i])
	}
	return s * m.scale[row]
}

// linear dst = W·x + bias（bias 可为 nil）。
// int8 路径 4 行交错：x 每元素只加载一次喂 4 行、每行 2 累加器（奇偶分开），
// 实测比逐行 dotRow 快约 2.7 倍（cols=192）。累加顺序与 dotRow 不同，
// 分数差在 1e-6 量级（测试里量过），不影响排序。
func linear(dst, x []float32, w *qmatrix, bias []float32) {
	if w.fdata != nil {
		for r := 0; r < w.rows; r++ {
			v := w.dotRow(r, x)
			if bias != nil {
				v += bias[r]
			}
			dst[r] = v
		}
		return
	}
	cols := w.cols
	x = x[:cols]
	_ = x[cols-1]
	r := 0
	for ; r+4 <= w.rows; r += 4 {
		w0 := w.data[r*cols : r*cols+cols]
		w1 := w.data[(r+1)*cols : (r+1)*cols+cols]
		w2 := w.data[(r+2)*cols : (r+2)*cols+cols]
		w3 := w.data[(r+3)*cols : (r+3)*cols+cols]
		_ = w0[cols-1]
		_ = w1[cols-1]
		_ = w2[cols-1]
		_ = w3[cols-1]
		var a0, a1, b0, b1, c0, c1, d0, d1 float32
		i := 0
		for ; i+2 <= cols; i += 2 {
			x0, x1 := x[i], x[i+1]
			a0 += x0 * float32(w0[i])
			a1 += x1 * float32(w0[i+1])
			b0 += x0 * float32(w1[i])
			b1 += x1 * float32(w1[i+1])
			c0 += x0 * float32(w2[i])
			c1 += x1 * float32(w2[i+1])
			d0 += x0 * float32(w3[i])
			d1 += x1 * float32(w3[i+1])
		}
		for ; i < cols; i++ {
			xv := x[i]
			a0 += xv * float32(w0[i])
			b0 += xv * float32(w1[i])
			c0 += xv * float32(w2[i])
			d0 += xv * float32(w3[i])
		}
		if bias != nil {
			dst[r] = (a0+a1)*w.scale[r] + bias[r]
			dst[r+1] = (b0+b1)*w.scale[r+1] + bias[r+1]
			dst[r+2] = (c0+c1)*w.scale[r+2] + bias[r+2]
			dst[r+3] = (d0+d1)*w.scale[r+3] + bias[r+3]
		} else {
			dst[r] = (a0 + a1) * w.scale[r]
			dst[r+1] = (b0 + b1) * w.scale[r+1]
			dst[r+2] = (c0 + c1) * w.scale[r+2]
			dst[r+3] = (d0 + d1) * w.scale[r+3]
		}
	}
	for ; r < w.rows; r++ {
		v := w.dotRow(r, x)
		if bias != nil {
			v += bias[r]
		}
		dst[r] = v
	}
}

// linearBatch4 一次算 4 个位置：X 布局 [cols][4]，dst 布局 [rows][4]。
// 权重每行只读一遍、int8→float 转换摊到 4 个位置，实测等效单位置
// 比 linear 再快约 3 倍（批 8 反而慢，寄存器/缓存压力，固定批 4）。
// bias 可为 nil。累加按列顺序单累加器，与 linear 的舍入差 1e-6 量级。
func linearBatch4(dst, X []float32, w *qmatrix, bias []float32) {
	cols := w.cols
	if w.fdata != nil {
		// Dequantize 路径只求正确：逐列抽出走 linear
		x := make([]float32, cols)
		col := make([]float32, w.rows)
		for p := 0; p < 4; p++ {
			for i := 0; i < cols; i++ {
				x[i] = X[i*4+p]
			}
			linear(col, x, w, bias)
			for r := 0; r < w.rows; r++ {
				dst[r*4+p] = col[r]
			}
		}
		return
	}
	for r := 0; r < w.rows; r++ {
		wr := w.data[r*cols : r*cols+cols]
		_ = wr[cols-1]
		var a0, a1, a2, a3 float32
		for i := 0; i < cols; i++ {
			wv := float32(wr[i])
			xr := X[i*4 : i*4+4]
			_ = xr[3]
			a0 += wv * xr[0]
			a1 += wv * xr[1]
			a2 += wv * xr[2]
			a3 += wv * xr[3]
		}
		sc := w.scale[r]
		o := dst[r*4 : r*4+4]
		if bias != nil {
			bv := bias[r]
			o[0], o[1], o[2], o[3] = a0*sc+bv, a1*sc+bv, a2*sc+bv, a3*sc+bv
		} else {
			o[0], o[1], o[2], o[3] = a0*sc, a1*sc, a2*sc, a3*sc
		}
	}
}

type neuralBlock struct {
	ln1w, ln1b []float32
	qkv        qmatrix
	qkvBias    []float32
	proj       qmatrix
	projBias   []float32
	ln2w, ln2b []float32
	fc         qmatrix
	fcBias     []float32
	out        qmatrix
	outBias    []float32
}

// NeuralModel 字符级 Transformer，只做候选打分，不做拼音解码。
type NeuralModel struct {
	VocabSize int
	Layers    int
	Heads     int
	Embd      int
	Context   int
	License   string
	Attrib    string

	tok    qmatrix
	pos    []float32 // [Context][Embd]
	blocks []neuralBlock
	lnFw   []float32
	lnFb   []float32
	ids    map[rune]int

	cacheMu     sync.Mutex
	cache       map[string]float64 // context+"\x00"+candidate -> 每字平均分
	scratchPool sync.Pool          // *fastScratch，打分缓冲复用
}

type stTensor struct {
	Dtype   string `json:"dtype"`
	Shape   []int  `json:"shape"`
	Offsets [2]int `json:"data_offsets"`
}

func LoadNeuralModel(path string) (*NeuralModel, error) {
	raw, err := os.ReadFile(path)
	if err != nil {
		return nil, err
	}
	return ParseNeuralModel(raw)
}

func ParseNeuralModel(raw []byte) (*NeuralModel, error) {
	if len(raw) < 8 {
		return nil, fmt.Errorf("模型文件太短")
	}
	hlen := binary.LittleEndian.Uint64(raw[:8])
	if hlen > uint64(len(raw)-8) || hlen > 16<<20 {
		return nil, fmt.Errorf("模型头部长度不合理: %d", hlen)
	}
	var header map[string]json.RawMessage
	if err := json.Unmarshal(raw[8:8+hlen], &header); err != nil {
		return nil, fmt.Errorf("解析模型头部: %w", err)
	}
	data := raw[8+hlen:]

	var meta map[string]string
	if rawMeta, ok := header["__metadata__"]; ok {
		if err := json.Unmarshal(rawMeta, &meta); err != nil {
			return nil, fmt.Errorf("解析 __metadata__: %w", err)
		}
	}
	if meta["format"] != "chinese-ime-lm" {
		return nil, fmt.Errorf("不是 chinese-ime-lm 格式: %q", meta["format"])
	}
	if meta["precision"] != "int8" {
		return nil, fmt.Errorf("只支持 int8 精度，文件是 %q", meta["precision"])
	}
	var cfg struct {
		Vocab   int `json:"vocab"`
		NLayer  int `json:"n_layer"`
		NHead   int `json:"n_head"`
		NEmbd   int `json:"n_embd"`
		Context int `json:"context"`
	}
	if err := json.Unmarshal([]byte(meta["config"]), &cfg); err != nil {
		return nil, fmt.Errorf("解析 config: %w", err)
	}
	// 维度当作不可信输入先限界，再做任何乘法展开
	if cfg.Vocab <= 0 || cfg.Vocab > 1<<20 || cfg.NLayer <= 0 || cfg.NLayer > 64 ||
		cfg.NHead <= 0 || cfg.NHead > 64 || cfg.NEmbd <= 0 || cfg.NEmbd > 4096 ||
		cfg.Context <= 0 || cfg.Context > 4096 || cfg.NEmbd%cfg.NHead != 0 {
		return nil, fmt.Errorf("模型 config 不合理: %+v", cfg)
	}
	var vocab []string
	if err := json.Unmarshal([]byte(meta["vocab"]), &vocab); err != nil {
		return nil, fmt.Errorf("解析 vocab: %w", err)
	}
	if len(vocab) != cfg.Vocab {
		return nil, fmt.Errorf("vocab 长度 %d 与 config %d 不符", len(vocab), cfg.Vocab)
	}

	tensors := map[string]stTensor{}
	for name, rawT := range header {
		if name == "__metadata__" {
			continue
		}
		var t stTensor
		if err := json.Unmarshal(rawT, &t); err != nil {
			return nil, fmt.Errorf("解析张量 %s: %w", name, err)
		}
		if t.Offsets[0] < 0 || t.Offsets[1] < t.Offsets[0] || t.Offsets[1] > len(data) {
			return nil, fmt.Errorf("张量 %s 偏移越界 %v（数据段 %d 字节）", name, t.Offsets, len(data))
		}
		tensors[name] = t
	}

	m := &NeuralModel{
		VocabSize: cfg.Vocab, Layers: cfg.NLayer, Heads: cfg.NHead,
		Embd: cfg.NEmbd, Context: cfg.Context,
		License: meta["license"], Attrib: meta["attribution"],
		ids: make(map[rune]int, cfg.Vocab),
	}
	for i, s := range vocab {
		r := []rune(s)
		if len(r) == 1 { // 跳过 <pad>/<unk>/<bos> 等保留 token
			m.ids[r[0]] = i
		}
	}

	f32 := func(name string, want int) ([]float32, error) {
		t, ok := tensors[name]
		if !ok {
			return nil, fmt.Errorf("缺张量 %s", name)
		}
		if t.Dtype != "F32" || t.Offsets[1]-t.Offsets[0] != want*4 {
			return nil, fmt.Errorf("张量 %s 应为 F32[%d]，实际 %s %v", name, want, t.Dtype, t.Shape)
		}
		out := make([]float32, want)
		seg := data[t.Offsets[0]:t.Offsets[1]]
		for i := range out {
			out[i] = math.Float32frombits(binary.LittleEndian.Uint32(seg[i*4:]))
		}
		return out, nil
	}
	qmat := func(name string, rows, cols int) (qmatrix, error) {
		t, ok := tensors[name]
		if !ok {
			return qmatrix{}, fmt.Errorf("缺张量 %s", name)
		}
		if t.Dtype != "I8" || len(t.Shape) != 2 || t.Shape[0] != rows || t.Shape[1] != cols ||
			t.Offsets[1]-t.Offsets[0] != rows*cols {
			return qmatrix{}, fmt.Errorf("张量 %s 应为 I8[%d,%d]，实际 %s %v", name, rows, cols, t.Dtype, t.Shape)
		}
		scale, err := f32(name+".scale", rows)
		if err != nil {
			return qmatrix{}, err
		}
		seg := data[t.Offsets[0]:t.Offsets[1]]
		idata := make([]int8, len(seg))
		for i, b := range seg {
			idata[i] = int8(b)
		}
		return qmatrix{rows: rows, cols: cols, data: idata, scale: scale}, nil
	}

	var err error
	E := cfg.NEmbd
	if m.tok, err = qmat("tok.weight", cfg.Vocab, E); err != nil {
		return nil, err
	}
	if m.pos, err = f32("pos.weight", cfg.Context*E); err != nil {
		return nil, err
	}
	if m.lnFw, err = f32("ln_f.weight", E); err != nil {
		return nil, err
	}
	if m.lnFb, err = f32("ln_f.bias", E); err != nil {
		return nil, err
	}
	m.blocks = make([]neuralBlock, cfg.NLayer)
	for i := range m.blocks {
		b := &m.blocks[i]
		p := fmt.Sprintf("blocks.%d.", i)
		steps := []struct {
			dst  *[]float32
			name string
			n    int
		}{
			{&b.ln1w, p + "ln1.weight", E}, {&b.ln1b, p + "ln1.bias", E},
			{&b.qkvBias, p + "qkv.bias", 3 * E},
			{&b.projBias, p + "proj.bias", E},
			{&b.ln2w, p + "ln2.weight", E}, {&b.ln2b, p + "ln2.bias", E},
			{&b.fcBias, p + "fc.bias", 4 * E},
			{&b.outBias, p + "out.bias", E},
		}
		for _, s := range steps {
			if *s.dst, err = f32(s.name, s.n); err != nil {
				return nil, err
			}
		}
		if b.qkv, err = qmat(p+"qkv.weight", 3*E, E); err != nil {
			return nil, err
		}
		if b.proj, err = qmat(p+"proj.weight", E, E); err != nil {
			return nil, err
		}
		if b.fc, err = qmat(p+"fc.weight", 4*E, E); err != nil {
			return nil, err
		}
		if b.out, err = qmat(p+"out.weight", E, 4*E); err != nil {
			return nil, err
		}
	}
	return m, nil
}

const (
	tokPad = 0
	tokUnk = 1
	tokBos = 2
)

func (m *NeuralModel) tokenID(r rune) int {
	if id, ok := m.ids[r]; ok {
		return id
	}
	return tokUnk
}

type neuralScratch struct {
	x, y, qkv, att, tmp []float32
}

func layerNorm(dst, x, w, b []float32) {
	n := len(x)
	var mean float32
	for _, v := range x {
		mean += v
	}
	mean /= float32(n)
	var variance float32
	for _, v := range x {
		d := v - mean
		variance += d * d
	}
	variance /= float32(n)
	inv := float32(1.0 / math.Sqrt(float64(variance)+1e-5))
	for i, v := range x {
		dst[i] = (v-mean)*inv*w[i] + b[i]
	}
}

func geluExact(x float32) float32 {
	return float32(0.5 * float64(x) * (1 + math.Erf(float64(x)/math.Sqrt2)))
}

// forward 跑完整序列，返回每个位置经 ln_f 后的隐状态 [seq][Embd]。
func (m *NeuralModel) forward(tokens []int, sc *neuralScratch) []float32 {
	seq := len(tokens)
	E := m.Embd
	if cap(sc.x) < seq*E {
		sc.x = make([]float32, seq*E)
		sc.y = make([]float32, seq*E)
		sc.qkv = make([]float32, seq*3*E)
		sc.att = make([]float32, seq*E)
		sc.tmp = make([]float32, seq*4*E)
	}
	x := sc.x[:seq*E]
	y := sc.y[:seq*E]
	qkv := sc.qkv[:seq*3*E]
	att := sc.att[:seq*E]
	tmp := sc.tmp[:seq*4*E]

	for i, id := range tokens {
		row := x[i*E : (i+1)*E]
		base := id * E
		if m.tok.fdata != nil {
			for j := 0; j < E; j++ {
				row[j] = m.tok.fdata[base+j] + m.pos[i*E+j]
			}
		} else {
			scale := m.tok.scale[id]
			for j := 0; j < E; j++ {
				row[j] = float32(m.tok.data[base+j])*scale + m.pos[i*E+j]
			}
		}
	}

	headDim := E / m.Heads
	attScale := float32(1.0 / math.Sqrt(float64(headDim)))
	for li := range m.blocks {
		b := &m.blocks[li]
		for i := 0; i < seq; i++ {
			layerNorm(y[i*E:(i+1)*E], x[i*E:(i+1)*E], b.ln1w, b.ln1b)
			linear(qkv[i*3*E:(i+1)*3*E], y[i*E:(i+1)*E], &b.qkv, b.qkvBias)
		}
		// 因果注意力
		for i := 0; i < seq; i++ {
			out := att[i*E : (i+1)*E]
			for j := range out {
				out[j] = 0
			}
			for h := 0; h < m.Heads; h++ {
				off := h * headDim
				q := qkv[i*3*E+off : i*3*E+off+headDim]
				// softmax over j<=i
				var maxScore float32 = -1e30
				scores := make([]float32, i+1)
				for j := 0; j <= i; j++ {
					k := qkv[j*3*E+E+off : j*3*E+E+off+headDim]
					var s float32
					for d := 0; d < headDim; d++ {
						s += q[d] * k[d]
					}
					s *= attScale
					scores[j] = s
					if s > maxScore {
						maxScore = s
					}
				}
				var sum float32
				for j := range scores {
					scores[j] = float32(math.Exp(float64(scores[j] - maxScore)))
					sum += scores[j]
				}
				for j := 0; j <= i; j++ {
					wgt := scores[j] / sum
					v := qkv[j*3*E+2*E+off : j*3*E+2*E+off+headDim]
					for d := 0; d < headDim; d++ {
						out[off+d] += wgt * v[d]
					}
				}
			}
		}
		for i := 0; i < seq; i++ {
			linear(y[i*E:(i+1)*E], att[i*E:(i+1)*E], &b.proj, b.projBias)
			for j := 0; j < E; j++ {
				x[i*E+j] += y[i*E+j]
			}
			layerNorm(y[i*E:(i+1)*E], x[i*E:(i+1)*E], b.ln2w, b.ln2b)
			linear(tmp[i*4*E:(i+1)*4*E], y[i*E:(i+1)*E], &b.fc, b.fcBias)
			for j := 0; j < 4*E; j++ {
				tmp[i*4*E+j] = geluExact(tmp[i*4*E+j])
			}
			linear(y[i*E:(i+1)*E], tmp[i*4*E:(i+1)*4*E], &b.out, b.outBias)
			for j := 0; j < E; j++ {
				x[i*E+j] += y[i*E+j]
			}
		}
	}
	hidden := make([]float32, seq*E)
	for i := 0; i < seq; i++ {
		layerNorm(hidden[i*E:(i+1)*E], x[i*E:(i+1)*E], m.lnFw, m.lnFb)
	}
	return hidden
}

// Score 返回 log P(candidate | context) 的每字平均值。
// 候选首字由前缀（<bos>+context）最后一个位置预测，不漏首字。
func (m *NeuralModel) Score(context, candidate string) float64 {
	key := context + "\x00" + candidate
	m.cacheMu.Lock()
	if m.cache != nil {
		if v, ok := m.cache[key]; ok {
			m.cacheMu.Unlock()
			return v
		}
	}
	m.cacheMu.Unlock()
	v := m.scoreFast(context, candidate)
	m.cacheMu.Lock()
	if m.cache == nil {
		m.cache = map[string]float64{}
	}
	if len(m.cache) > 10000 {
		m.cache = map[string]float64{}
	}
	m.cache[key] = v
	m.cacheMu.Unlock()
	return v
}

// scoreRef 初版整句重算实现，保留作正确性参照（测试里与快速路径对拍）。
// 快速路径见 neural_fast.go：KV 缓存增量 + 候选前缀树共享。
func (m *NeuralModel) scoreRef(context, candidate string, sc *neuralScratch) float64 {
	cand := []rune(candidate)
	if len(cand) == 0 {
		return 0
	}
	ctx := []rune(context)
	// 右截断 context，为候选留位置：1(bos)+len(ctx)+len(cand) <= Context
	maxCtx := m.Context - 1 - len(cand)
	if maxCtx < 0 {
		// 候选本身超长：只打最后 Context-1 个字（原型阶段不会发生）
		cand = cand[len(cand)-(m.Context-1):]
		maxCtx = 0
	}
	if len(ctx) > maxCtx {
		ctx = ctx[len(ctx)-maxCtx:]
	}
	tokens := make([]int, 0, 1+len(ctx)+len(cand))
	tokens = append(tokens, tokBos)
	for _, r := range ctx {
		tokens = append(tokens, m.tokenID(r))
	}
	prefixLen := len(tokens)
	for _, r := range cand {
		tokens = append(tokens, m.tokenID(r))
	}
	hidden := m.forward(tokens, sc)
	E := m.Embd
	var total float64
	for j, r := range cand {
		// 预测 cand[j] 的是位置 prefixLen-1+j 的隐状态
		h := hidden[(prefixLen-1+j)*E : (prefixLen+j)*E]
		target := m.tokenID(r)
		var maxLogit float32 = -1e30
		logits := make([]float32, m.VocabSize)
		for v := 0; v < m.VocabSize; v++ {
			logits[v] = m.tok.dotRow(v, h)
			if logits[v] > maxLogit {
				maxLogit = logits[v]
			}
		}
		var sum float64
		for _, l := range logits {
			sum += math.Exp(float64(l - maxLogit))
		}
		total += float64(logits[target]-maxLogit) - math.Log(sum)
	}
	return total / float64(len(cand))
}

// ScoreBatch 给多个候选打分（同一 context），结果顺序与输入一致。
// 候选组织成前缀树共享前向（见 neural_fast.go），单线程通常已够快；
// workers>1 时把候选切块并行（块内仍共享前缀，块间重复算公共前缀）。
// workers<=0 按 1（iOS 键盘扩展线程受限，单线程为主）。
func (m *NeuralModel) ScoreBatch(context string, candidates []string, workers int) []float64 {
	return m.scoreBatchStats(context, candidates, workers, nil)
}

// ClearScoreCache 清空候选分数缓存（评测测冷延迟、或上文语境变化时用）。
func (m *NeuralModel) ClearScoreCache() {
	m.cacheMu.Lock()
	m.cache = nil
	m.cacheMu.Unlock()
}

// Dequantize 把所有 int8 矩阵展开成 float32 并释放 int8。
// 常驻从约 4.5MB 涨到约 18MB（本模型参数量），换取更快的点积。
// iOS 键盘扩展默认不要开；桌面评测可选。
func (m *NeuralModel) Dequantize() {
	conv := func(q *qmatrix) {
		if q.fdata != nil {
			return
		}
		q.fdata = make([]float32, len(q.data))
		for r := 0; r < q.rows; r++ {
			s := q.scale[r]
			base := r * q.cols
			for c := 0; c < q.cols; c++ {
				q.fdata[base+c] = float32(q.data[base+c]) * s
			}
		}
		q.data = nil
	}
	conv(&m.tok)
	for i := range m.blocks {
		b := &m.blocks[i]
		conv(&b.qkv)
		conv(&b.proj)
		conv(&b.fc)
		conv(&b.out)
	}
	m.cacheMu.Lock()
	m.cache = nil
	m.cacheMu.Unlock()
}

// ResidentBytes 估算模型常驻内存（int8 矩阵 + float32 参数 + 词表映射粗估）。
func (m *NeuralModel) ResidentBytes() int {
	n := len(m.tok.data) + len(m.tok.fdata)*4 + len(m.tok.scale)*4 + len(m.pos)*4
	for i := range m.blocks {
		b := &m.blocks[i]
		for _, q := range []*qmatrix{&b.qkv, &b.proj, &b.fc, &b.out} {
			n += len(q.data) + len(q.fdata)*4 + len(q.scale)*4
		}
		n += (len(b.ln1w) + len(b.ln1b) + len(b.qkvBias) + len(b.projBias) +
			len(b.ln2w) + len(b.ln2b) + len(b.fcBias) + len(b.outBias)) * 4
	}
	n += (len(m.lnFw) + len(m.lnFb)) * 4
	n += len(m.ids) * 32 // map 粗估
	return n
}
