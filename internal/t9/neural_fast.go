package t9

import (
	"math"
	"sync"
)

// 神经打分快速路径（第三版：治速度）。
//
// 初版 scoreRef 每个候选整句重算：20 候选 × 11 位置 ≈ 220 次位置前向
// + 200 次词表头。这里三招叠加：
//  1. 前缀共享：候选组织成前缀树，共享前缀只算一次。真实候选池里
//     14 候选 × 10 字 = 140 字，前缀树内部节点只有 16 个，位置前向
//     和词表头都降到约 1/9。叶子节点不做前向（它的分数来自父节点
//     的词表头），兄弟共享父节点的 logsumexp。
//  2. KV 缓存增量：每个位置的 K/V 按层存下（每位置 6 层×2×192×4B
//     = 9216B），新字只算自己一个位置。NeuralSession 供逐键增量用：
//     上文喂一次常驻，每键只重排候选、不重算上文。
//  3. 点积常数：单位置 4 行交错（linear），前沿 4 节点批处理 GEMM
//     （linearBatch4，权重转换摊到 4 个位置）。
//
// 分数与 scoreRef 的差只来自点积累加顺序，1e-6 量级，测试对拍过。
// 不引第三方推理库、不上 cgo、不展开 float32 权重（常驻仍是 int8）。

// evalNode 是一个已求值位置：token 在绝对位置 pos，kv 存各层 K/V，
// hidden 是 ln_f 后的隐状态（预测下一个字用）。前缀树节点复用同一结构。
type evalNode struct {
	token  int
	pos    int
	parent *evalNode
	kv     []float32 // [Layers][2][Embd]，层 l 的 K 在 [l*2E:l*2E+E]，V 紧随
	hidden []float32 // [Embd]

	// 前缀树字段（会话链节点不用）
	r        rune
	children []*evalNode
	childMap map[rune]*evalNode
	terminal []terminalRef
	logSum   float64 // 从根到本节点的累计 logP
}

type terminalRef struct {
	idx    int // 在 out 中的下标
	length int // 候选字数（每字平均分母）
}

type fastScratch struct {
	x, y, qkv, att, tmp []float32 // 单位置：E,E,3E,E,4E
	scores              []float32 // [Context]
	ancestors           []*evalNode
	xs, ys, atts        []float32 // 批处理 [4][E]
	XT                  []float32 // [4E][4]
	qkvT                []float32 // [3E][4]
	yT                  []float32 // [E][4]
	tmpT                []float32 // [4E][4]
	logits              []float32 // [Vocab*4]，单位置用前 Vocab
}

func newFastScratch(m *NeuralModel) *fastScratch {
	E := m.Embd
	return &fastScratch{
		x: make([]float32, E), y: make([]float32, E),
		qkv: make([]float32, 3*E), att: make([]float32, E),
		tmp: make([]float32, 4*E), scores: make([]float32, m.Context),
		xs: make([]float32, 4*E), ys: make([]float32, 4*E), atts: make([]float32, 4*E),
		XT: make([]float32, 16*E), qkvT: make([]float32, 12*E),
		yT: make([]float32, 4*E), tmpT: make([]float32, 16*E),
		logits: make([]float32, m.VocabSize*4),
	}
}

// scratch 池：logits 缓冲 128KB，每次打分新分配会喂 GC，键盘逐键调用要复用。
func (m *NeuralModel) getScratch() *fastScratch {
	if v := m.scratchPool.Get(); v != nil {
		return v.(*fastScratch)
	}
	return newFastScratch(m)
}

func (m *NeuralModel) putScratch(sc *fastScratch) {
	sc.ancestors = sc.ancestors[:0]
	m.scratchPool.Put(sc)
}

func (m *NeuralModel) embed(dst []float32, token, pos int) {
	E := m.Embd
	base := token * E
	if m.tok.fdata != nil {
		for j := 0; j < E; j++ {
			dst[j] = m.tok.fdata[base+j] + m.pos[pos*E+j]
		}
		return
	}
	scale := m.tok.scale[token]
	row := m.tok.data[base : base+E]
	for j := 0; j < E; j++ {
		dst[j] = float32(row[j])*scale + m.pos[pos*E+j]
	}
}

// collectAncestors 把根到 node 的链收集到 sc.ancestors（根在前，node 在末）。
func (sc *fastScratch) collectAncestors(node *evalNode) []*evalNode {
	sc.ancestors = sc.ancestors[:0]
	for n := node; n != nil; n = n.parent {
		sc.ancestors = append(sc.ancestors, n)
	}
	for i, j := 0, len(sc.ancestors)-1; i < j; i, j = i+1, j-1 {
		sc.ancestors[i], sc.ancestors[j] = sc.ancestors[j], sc.ancestors[i]
	}
	return sc.ancestors
}

// attend 单位置注意力：q 为本位置查询，ancestors 含本位置（其 kv 已写入）。
func (m *NeuralModel) attend(layer int, q []float32, ancestors []*evalNode, out, scores []float32) {
	E := m.Embd
	headDim := E / m.Heads
	attScale := float32(1.0 / math.Sqrt(float64(headDim)))
	for j := range out {
		out[j] = 0
	}
	seq := len(ancestors)
	for h := 0; h < m.Heads; h++ {
		off := h * headDim
		qq := q[off : off+headDim]
		var maxScore float32 = -1e30
		for j := 0; j < seq; j++ {
			k := ancestors[j].kv[layer*2*E+off : layer*2*E+off+headDim]
			var s float32
			for d := 0; d < headDim; d++ {
				s += qq[d] * k[d]
			}
			s *= attScale
			scores[j] = s
			if s > maxScore {
				maxScore = s
			}
		}
		var sum float32
		for j := 0; j < seq; j++ {
			scores[j] = float32(math.Exp(float64(scores[j] - maxScore)))
			sum += scores[j]
		}
		for j := 0; j < seq; j++ {
			wgt := scores[j] / sum
			v := ancestors[j].kv[layer*2*E+E+off : layer*2*E+E+off+headDim]
			for d := 0; d < headDim; d++ {
				out[off+d] += wgt * v[d]
			}
		}
	}
}

// evalSingle 求值一个位置（KV 增量：只算本位置，注意力读祖先 KV）。
func (m *NeuralModel) evalSingle(node *evalNode, sc *fastScratch) {
	E := m.Embd
	ancestors := sc.collectAncestors(node)
	m.embed(sc.x, node.token, node.pos)
	for li := range m.blocks {
		b := &m.blocks[li]
		layerNorm(sc.y, sc.x, b.ln1w, b.ln1b)
		linear(sc.qkv, sc.y, &b.qkv, b.qkvBias)
		copy(node.kv[li*2*E:li*2*E+E], sc.qkv[E:2*E])
		copy(node.kv[li*2*E+E:li*2*E+2*E], sc.qkv[2*E:3*E])
		m.attend(li, sc.qkv[:E], ancestors, sc.att, sc.scores)
		linear(sc.y, sc.att, &b.proj, b.projBias)
		for j := 0; j < E; j++ {
			sc.x[j] += sc.y[j]
		}
		layerNorm(sc.y, sc.x, b.ln2w, b.ln2b)
		linear(sc.tmp, sc.y, &b.fc, b.fcBias)
		for j := 0; j < 4*E; j++ {
			sc.tmp[j] = geluExact(sc.tmp[j])
		}
		linear(sc.y, sc.tmp, &b.out, b.outBias)
		for j := 0; j < E; j++ {
			sc.x[j] += sc.y[j]
		}
	}
	layerNorm(node.hidden, sc.x, m.lnFw, m.lnFb)
}

// transpose4 src [4][cols] -> dst [cols][4]。
func transpose4(dst, src []float32, cols int) {
	for p := 0; p < 4; p++ {
		row := src[p*cols : p*cols+cols]
		for i := 0; i < cols; i++ {
			dst[i*4+p] = row[i]
		}
	}
}

// evalBatch4 同时求值 4 个位置（同层前沿节点，祖先 KV 已就绪）。
// nodes 里允许重复同一节点（前沿不足 4 时填充）：重复写相同的 kv/hidden，无害。
func (m *NeuralModel) evalBatch4(nodes [4]*evalNode, sc *fastScratch) {
	E := m.Embd
	for p, n := range nodes {
		m.embed(sc.xs[p*E:(p+1)*E], n.token, n.pos)
	}
	for li := range m.blocks {
		b := &m.blocks[li]
		for p := 0; p < 4; p++ {
			layerNorm(sc.ys[p*E:(p+1)*E], sc.xs[p*E:(p+1)*E], b.ln1w, b.ln1b)
		}
		transpose4(sc.XT, sc.ys, E)
		linearBatch4(sc.qkvT, sc.XT, &b.qkv, b.qkvBias)
		for p, n := range nodes {
			for d := 0; d < E; d++ {
				n.kv[li*2*E+d] = sc.qkvT[(E+d)*4+p]
				n.kv[li*2*E+E+d] = sc.qkvT[(2*E+d)*4+p]
				sc.qkv[d] = sc.qkvT[d*4+p]
			}
			ancestors := sc.collectAncestors(n)
			m.attend(li, sc.qkv[:E], ancestors, sc.atts[p*E:(p+1)*E], sc.scores)
		}
		transpose4(sc.XT, sc.atts, E)
		linearBatch4(sc.yT, sc.XT, &b.proj, b.projBias)
		for p := 0; p < 4; p++ {
			xs := sc.xs[p*E : (p+1)*E]
			for j := 0; j < E; j++ {
				xs[j] += sc.yT[j*4+p]
			}
			layerNorm(sc.ys[p*E:(p+1)*E], xs, b.ln2w, b.ln2b)
		}
		transpose4(sc.XT, sc.ys, E)
		linearBatch4(sc.tmpT, sc.XT, &b.fc, b.fcBias)
		for j := 0; j < 16*E; j++ {
			sc.tmpT[j] = geluExact(sc.tmpT[j])
		}
		linearBatch4(sc.yT, sc.tmpT, &b.out, b.outBias)
		for p := 0; p < 4; p++ {
			xs := sc.xs[p*E : (p+1)*E]
			for j := 0; j < E; j++ {
				xs[j] += sc.yT[j*4+p]
			}
		}
	}
	for p, n := range nodes {
		layerNorm(n.hidden, sc.xs[p*E:(p+1)*E], m.lnFw, m.lnFb)
	}
}

// evalNodes 求值一层前沿节点：满 4 个走批处理，余 2~3 个填充批处理
// （填充成本低于逐个单算），余 1 个单算。
func (m *NeuralModel) evalNodes(nodes []*evalNode, sc *fastScratch) {
	i := 0
	for i < len(nodes) {
		rem := len(nodes) - i
		switch {
		case rem == 1:
			m.evalSingle(nodes[i], sc)
			i++
		case rem >= 4:
			m.evalBatch4([4]*evalNode{nodes[i], nodes[i+1], nodes[i+2], nodes[i+3]}, sc)
			i += 4
		default: // 2~3：用最后一个填充到 4
			var batch [4]*evalNode
			for p := 0; p < 4; p++ {
				j := i + p
				if j >= len(nodes) {
					j = len(nodes) - 1
				}
				batch[p] = nodes[j]
			}
			m.evalBatch4(batch, sc)
			i = len(nodes)
		}
	}
}

// logSumExp 对 data[offset], data[offset+stride], ... 共 n 个求 logsumexp。
func logSumExp(data []float32, stride, offset, n int) float64 {
	var maxLogit float32 = -1e30
	for v := 0; v < n; v++ {
		if l := data[v*stride+offset]; l > maxLogit {
			maxLogit = l
		}
	}
	var sum float64
	for v := 0; v < n; v++ {
		sum += math.Exp(float64(data[v*stride+offset] - maxLogit))
	}
	return float64(maxLogit) + math.Log(sum)
}

// headSingle 算一个位置的词表 logits（存 sc.logits[:Vocab]）并返回 logsumexp。
func (m *NeuralModel) headSingle(hidden []float32, sc *fastScratch) float64 {
	logits := sc.logits[:m.VocabSize]
	linear(logits, hidden, &m.tok, nil)
	return logSumExp(logits, 1, 0, m.VocabSize)
}

// NeuralSession KV 缓存会话：上文喂一次常驻，逐字增量推进。
// 键盘逐键场景：已上屏文本进会话，每键用 ScoreBatchWithSession 重排
// 候选，上文不重算。位置满 Context 后 Step 返回 nil，调用方用
// Reset(尾部上文) 重喂（位置嵌入是绝对的，不能静默滑动）。
type NeuralSession struct {
	m           *NeuralModel
	nodes       []*evalNode // 位置链，含 <bos>
	history     []rune      // 已喂的上文字（不含 <bos>）
	sc          *fastScratch
	kvArena     []float32 // 节点 kv 切片的后备数组，Reset/Truncate 复用
	hiddenArena []float32
}

// NewSession 建会话并喂入 <bos>+context（context 超长只留尾部）。
func (m *NeuralModel) NewSession(context string) *NeuralSession {
	s := &NeuralSession{m: m, sc: newFastScratch(m)}
	s.Reset(context)
	return s
}

// Reset 清空并重喂 <bos>+context，返回末位置隐状态。
func (s *NeuralSession) Reset(context string) []float32 {
	s.nodes = s.nodes[:0]
	s.history = s.history[:0]
	s.stepToken(tokBos)
	ctx := []rune(context)
	if len(ctx) > s.m.Context-1 {
		ctx = ctx[len(ctx)-(s.m.Context-1):]
	}
	for _, r := range ctx {
		s.Step(r)
	}
	return s.Hidden()
}

func (s *NeuralSession) stepToken(token int) []float32 {
	m := s.m
	kvSize := m.Layers * 2 * m.Embd
	pos := len(s.nodes)
	if cap(s.kvArena) < (pos+1)*kvSize {
		newCap := max(2*cap(s.kvArena), (pos+1)*kvSize)
		arena := make([]float32, newCap)
		copy(arena, s.kvArena)
		s.kvArena = arena
	}
	if cap(s.hiddenArena) < (pos+1)*m.Embd {
		newCap := max(2*cap(s.hiddenArena), (pos+1)*m.Embd)
		arena := make([]float32, newCap)
		copy(arena, s.hiddenArena)
		s.hiddenArena = arena
	}
	node := &evalNode{
		token:  token,
		pos:    pos,
		kv:     s.kvArena[pos*kvSize : (pos+1)*kvSize],
		hidden: s.hiddenArena[pos*m.Embd : (pos+1)*m.Embd],
	}
	if len(s.nodes) > 0 {
		node.parent = s.nodes[len(s.nodes)-1]
	}
	m.evalSingle(node, s.sc)
	s.nodes = append(s.nodes, node)
	return node.hidden
}

// Step 喂一个字，返回该位置隐状态（预测下一个字用）。
// 位置已满 Context 时返回 nil 不推进。
func (s *NeuralSession) Step(r rune) []float32 {
	if len(s.nodes) >= s.m.Context {
		return nil
	}
	h := s.stepToken(s.m.tokenID(r))
	s.history = append(s.history, r)
	return h
}

// Hidden 末位置隐状态。
func (s *NeuralSession) Hidden() []float32 {
	return s.nodes[len(s.nodes)-1].hidden
}

// Positions 已喂位置数（含 <bos>）。
func (s *NeuralSession) Positions() int { return len(s.nodes) }

// History 已喂上文。
func (s *NeuralSession) History() string { return string(s.history) }

// LogProbNext 末位置对下一个字 r 的 log 概率。
func (s *NeuralSession) LogProbNext(r rune) float64 {
	lse := s.m.headSingle(s.Hidden(), s.sc)
	return float64(s.sc.logits[s.m.tokenID(r)]) - lse
}

// Truncate 回退到只保留前 keep 个上文字（退格用），KV 直接截断复用。
func (s *NeuralSession) Truncate(keep int) {
	if keep < 0 {
		keep = 0
	}
	if keep > len(s.history) {
		keep = len(s.history)
	}
	s.history = s.history[:keep]
	s.nodes = s.nodes[:keep+1]
}

// Clone 深拷贝会话（KV 与链），之后两边独立推进。
func (s *NeuralSession) Clone() *NeuralSession {
	c := &NeuralSession{m: s.m, sc: newFastScratch(s.m)}
	c.history = append(c.history, s.history...)
	kvSize := s.m.Layers * 2 * s.m.Embd
	c.kvArena = append([]float32(nil), s.kvArena[:len(s.nodes)*kvSize]...)
	c.hiddenArena = append([]float32(nil), s.hiddenArena[:len(s.nodes)*s.m.Embd]...)
	for i, n := range s.nodes {
		nn := &evalNode{token: n.token, pos: n.pos,
			kv:     c.kvArena[i*kvSize : (i+1)*kvSize],
			hidden: c.hiddenArena[i*s.m.Embd : (i+1)*s.m.Embd]}
		if i > 0 {
			nn.parent = c.nodes[i-1]
		}
		c.nodes = append(c.nodes, nn)
	}
	return c
}

// Bytes 会话常驻字节估算：每位置 KV Layers×2×Embd×4B（本模型 9216B）。
func (s *NeuralSession) Bytes() int {
	n := len(s.nodes) * (s.m.Layers*2*s.m.Embd*4 + 64)
	n += s.m.Embd * 4
	return n
}

// BatchStats 一次（或累计多次）批打分的共享统计。
type BatchStats struct {
	Candidates     int // 实际计算的候选数（缓存命中不计）
	TotalChars     int // 候选总字数（逐条打分要算的位置量级）
	TrieNodes      int // 前缀树节点数（不含根）
	InternalNodes  int // 内部节点数（含根）= 词表头次数
	Positions      int // 实际位置前向次数（含新喂的上文位置）
	Heads          int // 词表头次数
	TransientBytes int // 前缀树瞬时内存估算（KV arena+hidden+logits 缓冲）
}

func (s *BatchStats) add(o BatchStats) {
	s.Candidates += o.Candidates
	s.TotalChars += o.TotalChars
	s.TrieNodes += o.TrieNodes
	s.InternalNodes += o.InternalNodes
	s.Positions += o.Positions
	s.Heads += o.Heads
	s.TransientBytes += o.TransientBytes
}

// scoreTrie 在已求值的根节点下用前缀树给候选打分，分数写入 out[idx]。
// rootPositions 是根之前新喂的位置数（上文），计入 Positions；
// 会话复用时传 0（上文已缓存，量边际成本）。
func (m *NeuralModel) scoreTrie(rootIn *evalNode, rootPositions int, cands []string, idx []int, out []float64, stats *BatchStats) {
	// 根节点拷贝一份挂树，不污染会话链
	rootCopy := *rootIn
	rootCopy.children, rootCopy.childMap, rootCopy.terminal = nil, nil, nil
	rootCopy.logSum = 0
	root := &rootCopy

	var st BatchStats
	st.Candidates = len(cands)
	st.Positions = rootPositions
	nodes := 0
	for ci, cand := range cands {
		runes := []rune(cand)
		st.TotalChars += len(runes)
		cur := root
		for _, r := range runes {
			if cur.childMap == nil {
				cur.childMap = map[rune]*evalNode{}
			}
			nx, ok := cur.childMap[r]
			if !ok {
				nx = &evalNode{r: r, token: m.tokenID(r), pos: cur.pos + 1, parent: cur}
				cur.childMap[r] = nx
				cur.children = append(cur.children, nx)
				nodes++
			}
			cur = nx
		}
		cur.terminal = append(cur.terminal, terminalRef{idx: idx[ci], length: len(runes)})
	}
	st.TrieNodes = nodes

	// 内部节点 arena 分配 kv/hidden
	var internal []*evalNode
	var collect func(n *evalNode)
	collect = func(n *evalNode) {
		for _, c := range n.children {
			if len(c.children) > 0 {
				internal = append(internal, c)
				collect(c)
			}
		}
	}
	collect(root)
	kvSize := m.Layers * 2 * m.Embd
	kvArena := make([]float32, len(internal)*kvSize)
	hiddenArena := make([]float32, len(internal)*m.Embd)
	for i, n := range internal {
		n.kv = kvArena[i*kvSize : (i+1)*kvSize]
		n.hidden = hiddenArena[i*m.Embd : (i+1)*m.Embd]
	}
	st.InternalNodes = len(internal) + 1
	st.Heads = len(internal) + 1
	st.Positions += len(internal)
	st.TransientBytes = (len(kvArena)+len(hiddenArena))*4 + m.VocabSize*4*4 + nodes*128

	sc := m.getScratch()
	defer m.putScratch(sc)
	frontier := []*evalNode{root}
	for len(frontier) > 0 {
		m.headFrontier(frontier, sc)
		var next []*evalNode
		for _, n := range frontier {
			for _, c := range n.children {
				if len(c.children) > 0 {
					next = append(next, c)
				}
			}
		}
		if len(next) > 0 {
			m.evalNodes(next, sc)
		}
		frontier = next
	}
	// 终点分数：logSum / 字数。终点可能是叶子或内部节点，logSum 都已赋值。
	var assign func(n *evalNode)
	assign = func(n *evalNode) {
		for _, t := range n.terminal {
			if t.length > 0 {
				out[t.idx] = n.logSum / float64(t.length)
			} else {
				out[t.idx] = 0
			}
		}
		for _, c := range n.children {
			assign(c)
		}
	}
	assign(root)
	if stats != nil {
		stats.add(st)
	}
}

// headFrontier 给一层前沿节点算词表头，把子节点 logSum 赋值。
// 兄弟共享父节点的 logsumexp，只算一次。
func (m *NeuralModel) headFrontier(frontier []*evalNode, sc *fastScratch) {
	i := 0
	for i < len(frontier) {
		rem := len(frontier) - i
		if rem == 1 {
			n := frontier[i]
			lse := m.headSingle(n.hidden, sc)
			for _, c := range n.children {
				c.logSum = n.logSum + float64(sc.logits[c.token]) - lse
			}
			i++
			continue
		}
		// 批 4（余 2~3 填充重复节点，重复赋值同值无害）
		var batch [4]*evalNode
		for p := 0; p < 4; p++ {
			j := i + p
			if j >= len(frontier) {
				j = len(frontier) - 1
			}
			batch[p] = frontier[j]
			copy(sc.ys[p*m.Embd:(p+1)*m.Embd], batch[p].hidden)
		}
		transpose4(sc.XT, sc.ys, m.Embd)
		logits := sc.logits[:m.VocabSize*4]
		linearBatch4(logits, sc.XT, &m.tok, nil)
		for p, n := range batch {
			lse := logSumExp(logits, 4, p, m.VocabSize)
			for _, c := range n.children {
				c.logSum = n.logSum + float64(logits[c.token*4+p]) - lse
			}
		}
		i += 4
		if i > len(frontier) {
			i = len(frontier)
		}
	}
}

// effectiveContext 按 scoreRef 的截断规则算候选实际用的上文。
// 候选本身超长返回 ok=false（走 scoreRef 兜底）。
func (m *NeuralModel) effectiveContext(context, candidate string) (string, bool) {
	candLen := len([]rune(candidate))
	maxCtx := m.Context - 1 - candLen
	if maxCtx < 0 {
		return "", false
	}
	ctx := []rune(context)
	if len(ctx) > maxCtx {
		ctx = ctx[len(ctx)-maxCtx:]
	}
	return string(ctx), true
}

// scoreFast 单候选快速打分（不走缓存），与 scoreRef 对拍差 1e-6 量级。
func (m *NeuralModel) scoreFast(context, candidate string) float64 {
	if candidate == "" {
		return 0
	}
	effCtx, ok := m.effectiveContext(context, candidate)
	if !ok {
		return m.scoreRef(context, candidate, &neuralScratch{})
	}
	sess := m.NewSession(effCtx)
	out := make([]float64, 1)
	m.scoreTrie(sess.nodes[len(sess.nodes)-1], sess.Positions(),
		[]string{candidate}, []int{0}, out, nil)
	return out[0]
}

// scoreBatchStats 批打分核心：缓存命中直接取，未命中的按有效上文分组
// 建前缀树。workers>1 时未命中候选切块并行（块内共享前缀）。
func (m *NeuralModel) scoreBatchStats(context string, candidates []string, workers int, stats *BatchStats) []float64 {
	out := make([]float64, len(candidates))
	var miss []int
	m.cacheMu.Lock()
	for i, c := range candidates {
		if m.cache != nil {
			if v, ok := m.cache[context+"\x00"+c]; ok {
				out[i] = v
				continue
			}
		}
		miss = append(miss, i)
	}
	m.cacheMu.Unlock()
	if len(miss) == 0 {
		return out
	}
	if workers <= 0 {
		workers = 1
	}
	if workers > len(miss) {
		workers = len(miss)
	}
	chunkStats := make([]BatchStats, workers)
	var wg sync.WaitGroup
	chunk := (len(miss) + workers - 1) / workers
	for w := 0; w < workers; w++ {
		lo, hi := w*chunk, (w+1)*chunk
		if lo >= len(miss) {
			break
		}
		if hi > len(miss) {
			hi = len(miss)
		}
		wg.Add(1)
		go func(w, lo, hi int) {
			defer wg.Done()
			m.scoreMissChunk(context, candidates, miss[lo:hi], out, &chunkStats[w])
		}(w, lo, hi)
	}
	wg.Wait()
	if stats != nil {
		for _, cs := range chunkStats {
			stats.add(cs)
		}
	}
	m.cacheMu.Lock()
	if m.cache == nil {
		m.cache = map[string]float64{}
	}
	if len(m.cache) > 10000 {
		m.cache = map[string]float64{}
	}
	for _, i := range miss {
		m.cache[context+"\x00"+candidates[i]] = out[i]
	}
	m.cacheMu.Unlock()
	return out
}

// scoreMissChunk 处理一块未命中候选：按有效上文分组，每组一棵前缀树。
func (m *NeuralModel) scoreMissChunk(context string, candidates []string, miss []int, out []float64, stats *BatchStats) {
	type group struct {
		ctx  string
		idx  []int
		cand []string
	}
	var groups []*group
	byCtx := map[string]*group{}
	for _, i := range miss {
		c := candidates[i]
		if c == "" {
			out[i] = 0
			continue
		}
		effCtx, ok := m.effectiveContext(context, c)
		if !ok {
			out[i] = m.scoreRef(context, c, &neuralScratch{})
			continue
		}
		g := byCtx[effCtx]
		if g == nil {
			g = &group{ctx: effCtx}
			byCtx[effCtx] = g
			groups = append(groups, g)
		}
		g.idx = append(g.idx, i)
		g.cand = append(g.cand, c)
	}
	for _, g := range groups {
		sess := m.NewSession(g.ctx)
		m.scoreTrie(sess.nodes[len(sess.nodes)-1], sess.Positions(), g.cand, g.idx, out, stats)
	}
}

// ScoreBatchWithSession 用已喂好上文的会话给候选打分（逐键增量入口）：
// 上文 KV 复用，只算候选前缀树。候选放不进剩余位置时退回
// Score(会话上文, 候选) 的截断语义。不走分数缓存。
func (m *NeuralModel) ScoreBatchWithSession(sess *NeuralSession, candidates []string, workers int, stats *BatchStats) []float64 {
	out := make([]float64, len(candidates))
	maxLen := 0
	for _, c := range candidates {
		if l := len([]rune(c)); l > maxLen {
			maxLen = l
		}
	}
	if sess.Positions()+maxLen > m.Context {
		for i, c := range candidates {
			out[i] = m.Score(sess.History(), c)
		}
		return out
	}
	if workers <= 0 {
		workers = 1
	}
	if workers > len(candidates) {
		workers = len(candidates)
	}
	if workers <= 1 {
		idx := make([]int, len(candidates))
		for i := range idx {
			idx[i] = i
		}
		m.scoreTrie(sess.nodes[len(sess.nodes)-1], 0, candidates, idx, out, stats)
		return out
	}
	chunkStats := make([]BatchStats, workers)
	var wg sync.WaitGroup
	chunk := (len(candidates) + workers - 1) / workers
	for w := 0; w < workers; w++ {
		lo, hi := w*chunk, (w+1)*chunk
		if lo >= len(candidates) {
			break
		}
		if hi > len(candidates) {
			hi = len(candidates)
		}
		wg.Add(1)
		go func(w, lo, hi int) {
			defer wg.Done()
			idx := make([]int, hi-lo)
			for i := range idx {
				idx[i] = lo + i
			}
			m.scoreTrie(sess.nodes[len(sess.nodes)-1], 0, candidates[lo:hi], idx, out, &chunkStats[w])
		}(w, lo, hi)
	}
	wg.Wait()
	if stats != nil {
		for _, cs := range chunkStats {
			stats.add(cs)
		}
	}
	return out
}
