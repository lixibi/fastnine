package t9

import "sort"

// 神经重排接入：束搜索先产出较宽候选池，再按门控规则用神经模型重排。
//
// 门控（模型卡实测结论，见 data/SOURCE.md）：
//  1. 整串被词库精确命中的候选不要用模型推翻——本解码器里指
//     首选本身是单个词、通道零扣分（精确拼音、无模糊无简拼）且
//     覆盖整串数字串，此时直接返回原序。
//  2. 只比较覆盖整串按键（本解码器的候选天然全覆盖）、且与首选
//     同字数的候选；不同字数的不参与重排、位置不动。模型分是
//     每字平均对数概率（NeuralModel.Score 已归一）。
//
// 融合：fused = Total + weight * neuralAvg * 字数。
// weight=0 时与第一版完全一致。

// RerankConfig 重排配置。
type RerankConfig struct {
	Weight  float64     // 神经分权重（每字）
	Context string      // 已上屏上文（评测时为空）
	Workers int         // 并行打分线程数，<=0 用 1（前缀共享后单线程为主）
	Stats   *BatchStats // 可选：累计前缀共享统计
	// MaxScored 同字数组最多给前几个打神经分，<=0 不限。
	// 池子变宽后重排延迟主要花在给低排名候选打分上，
	// 截断打分个数能省延迟，代价是排在截断外的金标准推不上来。
	MaxScored int
	// MaxGap 只给总分距首选不超过 MaxGap 的同字数候选打分，<=0 不限。
	// 神经分每字量级有限，差距太大的候选融合后也翻不上来，
	// 跳过打分省延迟；阈值要拿评测验，不能拍脑袋。
	MaxGap float64
}

// Rerank 对候选池重排，返回新顺序（不修改入参切片的顺序语义外内容，
// 但会回填每个候选的 NeuralScore）。pool 应为束搜索的较宽候选（如 top20），
// 调用方再截取 topN 展示。
func Rerank(model *NeuralModel, pool []Candidate, cfg RerankConfig) []Candidate {
	if model == nil {
		out := make([]Candidate, len(pool))
		copy(out, pool)
		return out
	}
	return rerankScored(pool, cfg, func(texts []string) []float64 {
		return model.scoreBatchStats(cfg.Context, texts, cfg.Workers, cfg.Stats)
	})
}

// rerankScored 门控重排核心：score 给同字数组候选文本打每字平均分。
// 整句 Rerank 与逐键 Session（KV 会话+分数缓存）共用同一套门控口径。
func rerankScored(pool []Candidate, cfg RerankConfig, score func(texts []string) []float64) []Candidate {
	out := make([]Candidate, len(pool))
	copy(out, pool)
	if cfg.Weight == 0 || len(out) <= 1 {
		return out
	}
	// 门控 1：首选是整串精确词库命中，不推翻
	leader := out[0]
	if len(leader.Words) == 1 && leader.ChanScore == 0 {
		return out
	}
	leaderLen := len([]rune(leader.Text))
	// 门控 2：只比同字数候选
	var idx []int
	var texts []string
	for i, c := range out {
		if cfg.MaxGap > 0 && leader.Total-c.Total > cfg.MaxGap {
			continue
		}
		if len([]rune(c.Text)) == leaderLen {
			idx = append(idx, i)
			texts = append(texts, c.Text)
		}
	}
	if cfg.MaxScored > 0 && len(idx) > cfg.MaxScored {
		idx = idx[:cfg.MaxScored]
		texts = texts[:cfg.MaxScored]
	}
	if len(idx) <= 1 {
		return out
	}
	scores := score(texts)
	type scored struct {
		pos   int // 在 out 中的原位置
		cand  Candidate
		fused float64
	}
	group := make([]scored, len(idx))
	for k, i := range idx {
		c := out[i]
		c.NeuralScore = scores[k]
		c.HasNeural = true
		group[k] = scored{pos: i, cand: c,
			fused: c.Total + cfg.Weight*scores[k]*float64(leaderLen)}
	}
	sort.SliceStable(group, func(a, b int) bool { return group[a].fused > group[b].fused })
	// 同字数组内重排后放回它们原来占据的位置，不同字数候选位置不动
	for k, i := range idx {
		out[i] = group[k].cand
		out[i].FusedScore = group[k].fused
	}
	return out
}
